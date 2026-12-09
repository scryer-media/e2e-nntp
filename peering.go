package nntp

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

// peerDialTimeout bounds connecting to a peer on loopback.
const peerDialTimeout = 5 * time.Second

func loopbackAddress(address string) bool {
	host, port, err := net.SplitHostPort(address)
	if err != nil || port == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// offerToPeers offers a stored article to every configured peer except the
// one it came from, after the peer delay, without holding up the session
// that stored it. Each offer is recorded as a "peer" event.
func (server *Server) offerToPeers(messageID, from string) {
	settings := server.postingSettings()
	if len(settings.Peers) == 0 {
		return
	}
	server.serveWG.Add(1)
	go func() {
		defer server.serveWG.Done()
		if settings.PeerDelay > 0 && !server.waitUnreleased(settings.PeerDelay) {
			return
		}
		article, found := server.store.load(messageID)
		if !found {
			return
		}
		for _, peer := range settings.Peers {
			reply := "skipped: sender"
			if peer != from {
				reply = server.offer(peer, messageID, article)
			}
			server.events.add(PostingEvent{Time: server.now(), Command: "IHAVE", MessageID: messageID, Stage: "peer", Reply: peer + " " + reply})
		}
	}()
}

// offer sends one article to a peer with IHAVE and returns the peer's last
// reply, or the error that ended the offer.
func (server *Server) offer(peer, messageID string, article []byte) string {
	connection, err := net.DialTimeout("tcp", peer, peerDialTimeout)
	if err != nil {
		return "error: " + err.Error()
	}
	server.clients.Store(connection, struct{}{})
	defer server.clients.Delete(connection)
	defer connection.Close()
	select {
	case <-server.closed:
		// Close has already closed its clients; this one would not be.
		return "error: server closed"
	default:
	}
	reader := bufio.NewReader(connection)
	writer := bufio.NewWriter(connection)
	exchange := func(line string, codes ...string) (string, error) {
		if line != "" {
			writeLine(writer, line)
		}
		reply, err := reader.ReadString('\n')
		if err != nil {
			return "", err
		}
		reply = strings.TrimRight(reply, "\r\n")
		for _, code := range codes {
			if strings.HasPrefix(reply, code+" ") {
				return reply, nil
			}
		}
		return reply, errors.New(reply)
	}
	credentials := server.config.Credentials
	steps := []struct {
		line  string
		codes []string
	}{
		{"", []string{"200", "201"}},
		{"MODE PEER " + server.PlaintextAddr(), []string{"200"}},
		{"AUTHINFO USER " + credentials.Username, []string{"381"}},
		{"AUTHINFO PASS " + credentials.Password, []string{"281"}},
	}
	for _, step := range steps {
		if reply, err := exchange(step.line, step.codes...); err != nil {
			if reply != "" {
				return reply
			}
			return "error: " + err.Error()
		}
	}
	reply, err := exchange("IHAVE <"+messageID+">", "335")
	if err != nil {
		if reply != "" {
			return reply
		}
		return "error: " + err.Error()
	}
	writeDotStuffed(writer, article, true)
	reply, err = exchange("")
	if reply == "" {
		return fmt.Sprintf("error: %v", err)
	}
	writeLine(writer, "QUIT")
	return reply
}
