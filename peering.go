package nntp

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"
)

const (
	peerDeclaration = "MODE PEER"
	peerNoted       = "200 Peer noted"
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

// peerOffers tracks the offers this server has scheduled, so RESET can
// cancel them. Offers belong to a generation; RESET ends the generation and
// waits until none of its offers is left running.
type peerOffers struct {
	mu         sync.Mutex
	idle       *sync.Cond
	generation uint64
	cancel     chan struct{}
	running    map[uint64]int
	// open holds connections of the current generation that have not yet
	// sent their article's terminator; RESET closes them.
	open map[net.Conn]struct{}
}

func (server *Server) peerState() *peerOffers {
	server.peersOnce.Do(func() {
		state := &peerOffers{cancel: make(chan struct{}), running: make(map[uint64]int), open: make(map[net.Conn]struct{})}
		state.idle = sync.NewCond(&state.mu)
		server.peers = state
	})
	return server.peers
}

// cancelPeerOffers ends every offer scheduled so far: offers waiting out
// peer_delay or not yet sending are dropped, and an article already sent in
// full waits for the peer's reply. It returns when none is left running.
func (server *Server) cancelPeerOffers() {
	state := server.peerState()
	state.mu.Lock()
	defer state.mu.Unlock()
	ended := state.generation
	state.generation++
	close(state.cancel)
	state.cancel = make(chan struct{})
	for connection := range state.open {
		_ = connection.Close()
	}
	state.open = make(map[net.Conn]struct{})
	for state.running[ended] > 0 {
		state.idle.Wait()
	}
	delete(state.running, ended)
}

// offerToPeers offers a stored article to every configured peer except the
// one it came from, after the peer delay, without holding up the session
// that stored it. Each offer is recorded as a "peer" event.
func (server *Server) offerToPeers(messageID, from string) {
	settings := server.postingSettings()
	if len(settings.Peers) == 0 {
		return
	}
	state := server.peerState()
	state.mu.Lock()
	generation, cancel := state.generation, state.cancel
	state.running[generation]++
	state.mu.Unlock()
	server.serveWG.Add(1)
	go func() {
		defer server.serveWG.Done()
		defer func() {
			state.mu.Lock()
			state.running[generation]--
			state.idle.Broadcast()
			state.mu.Unlock()
		}()
		record := func(peer, reply string) {
			server.events.add(PostingEvent{Time: server.now(), Command: "IHAVE", MessageID: messageID, Stage: "peer", Reply: peer + " " + reply})
		}
		cancelled := func() bool {
			select {
			case <-cancel:
				return true
			default:
				return false
			}
		}
		if settings.PeerDelay > 0 {
			server.clockMu.RLock()
			timer := server.clock.After(settings.PeerDelay)
			server.clockMu.RUnlock()
			select {
			case <-timer:
			case <-cancel:
			case <-server.closed:
				return
			}
		}
		article, found := server.store.load(messageID)
		for _, peer := range settings.Peers {
			switch {
			case cancelled():
				record(peer, "cancelled: reset")
			case peer == from:
				record(peer, "skipped: sender")
			case found:
				record(peer, server.offer(peer, messageID, article, generation))
			}
		}
	}()
}

// track registers an offer's connection with its generation, or reports
// false when that generation has ended.
func (state *peerOffers) track(connection net.Conn, generation uint64) bool {
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.generation != generation {
		return false
	}
	state.open[connection] = struct{}{}
	return true
}

// commit removes a connection from those RESET closes, once its article is
// about to be sent whole; it reports false when RESET came first.
func (state *peerOffers) commit(connection net.Conn) bool {
	state.mu.Lock()
	defer state.mu.Unlock()
	if _, open := state.open[connection]; !open {
		return false
	}
	delete(state.open, connection)
	return true
}

func (state *peerOffers) untrack(connection net.Conn) {
	state.mu.Lock()
	delete(state.open, connection)
	state.mu.Unlock()
}

// offer sends one article to a peer with IHAVE and returns the peer's last
// reply, or the error that ended the offer. It sends MODE PEER before reading
// the greeting, so a refused greeting does not refuse the feed.
func (server *Server) offer(peer, messageID string, article []byte, generation uint64) string {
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
	state := server.peerState()
	if !state.track(connection, generation) {
		return "cancelled: reset"
	}
	defer state.untrack(connection)
	reader := bufio.NewReader(connection)
	writer := bufio.NewWriter(connection)
	failed := func(reply string, err error) string {
		if !state.track(connection, generation) {
			return "cancelled: reset"
		}
		if reply != "" {
			return reply
		}
		return "error: " + err.Error()
	}
	read := func() (string, error) {
		reply, err := reader.ReadString('\n')
		return strings.TrimRight(reply, "\r\n"), err
	}
	exchange := func(line string, codes ...string) (string, error) {
		writeLine(writer, line)
		reply, err := read()
		if err != nil {
			return "", err
		}
		for _, code := range codes {
			if strings.HasPrefix(reply, code+" ") {
				return reply, nil
			}
		}
		return reply, errors.New(reply)
	}
	// The greeting, or a refused greeting's reply, may come before the
	// answer to MODE PEER.
	writeLine(writer, peerDeclaration+" "+server.PlaintextAddr())
	for lines := 0; ; lines++ {
		reply, err := read()
		if err != nil {
			return failed("", err)
		}
		if reply == peerNoted {
			break
		}
		if lines == 1 {
			return failed(reply, nil)
		}
	}
	credentials := server.config.Credentials
	steps := []struct {
		line  string
		codes []string
	}{
		{"AUTHINFO USER " + credentials.Username, []string{"381"}},
		{"AUTHINFO PASS " + credentials.Password, []string{"281"}},
		{"IHAVE <" + messageID + ">", []string{"335"}},
	}
	for _, step := range steps {
		if reply, err := exchange(step.line, step.codes...); err != nil {
			return failed(reply, err)
		}
	}
	if !state.commit(connection) {
		return "cancelled: reset"
	}
	writeDotStuffed(writer, article, true)
	reply, err := read()
	if err != nil || reply == "" {
		return fmt.Sprintf("error: %v", err)
	}
	writeLine(writer, "QUIT")
	return reply
}
