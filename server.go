package nntp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Server is an independently configured synthetic NNTP server.
type Server struct {
	config Config
	store  *articleStore

	plaintext net.Listener
	tls       net.Listener
	caPath    string

	closeOnce sync.Once
	closed    chan struct{}
	serveWG   sync.WaitGroup
	clients   sync.Map

	activeConnections atomic.Int64
	// sessions counts the connections that are NNTP sessions: every one
	// except a control channel, which says MODE CONTROL as its first command.
	// It is what the active and peak counters report, so a harness reading
	// them over its own connection is not among what it reads.
	sessions atomic.Int64
	chaosMu  sync.RWMutex
	chaos    ChaosConfig
	// holdRemaining and holdReleased are the armed hold, guarded by chaosMu.
	// holdReleased is closed when a configuration without a hold replaces the
	// one that armed it, which releases every body blocked on it at once; it
	// is nil whenever no hold is armed.
	holdRemaining int
	holdReleased  chan struct{}
	randomMu      sync.Mutex
	random        *rand.Rand
	metrics       metricState

	// postingMu guards the live posting settings and the Xref numbers.
	postingMu       sync.RWMutex
	posting         PostingConfig
	articleNumbers  map[string]int64
	faults          *faultState
	events          *eventLog
	postingCounters postingCounters
	connectionIDs   atomic.Uint64
	// exemptSessions counts control channels and peer feeds, which no
	// limit counts.
	exemptSessions atomic.Int64
	peersOnce      sync.Once
	peers          *peerOffers
	generatedIDs   atomic.Uint64
	startedAt      time.Time
	clockMu        sync.RWMutex
	clock          serverClock
}

// Start binds configured listeners and serves until Close or context
// cancellation. Empty ListenAddr defaults to a loopback-only listener.
func Start(ctx context.Context, config Config) (*Server, error) {
	config, err := config.normalized()
	if err != nil {
		return nil, err
	}
	store, err := openArticleStore(config.DataDir)
	if err != nil {
		return nil, err
	}
	plaintext, err := net.Listen("tcp", config.ListenAddr)
	if err != nil {
		return nil, fmt.Errorf("listen for plaintext NNTP: %w", err)
	}
	server := &Server{
		config:    config,
		store:     store,
		plaintext: plaintext,
		closed:    make(chan struct{}),
		random:    rand.New(rand.NewSource(config.ChaosSeed)),

		posting:        config.Posting,
		articleNumbers: make(map[string]int64),
		faults:         newFaultState(),
		events:         newEventLog(),
		startedAt:      time.Now(),
		clock:          realClock{},
	}
	server.setChaosLocked(config.Chaos)
	server.metrics.reset(0)
	server.postingCounters.reset()
	if config.TLS.ListenAddr != "" {
		tlsConfig, caPath, tlsErr := config.TLS.load()
		if tlsErr != nil {
			_ = plaintext.Close()
			return nil, tlsErr
		}
		listener, listenErr := tls.Listen("tcp", config.TLS.ListenAddr, tlsConfig)
		if listenErr != nil {
			_ = plaintext.Close()
			return nil, fmt.Errorf("listen for TLS NNTP: %w", listenErr)
		}
		server.tls = listener
		server.caPath = caPath
	}
	server.serveWG.Add(1)
	go server.acceptLoop(server.plaintext)
	if server.tls != nil {
		server.serveWG.Add(1)
		go server.acceptLoop(server.tls)
	}
	go func() {
		select {
		case <-ctx.Done():
			_ = server.Close()
		case <-server.closed:
		}
	}()
	return server, nil
}

// PlaintextAddr returns the bound plaintext listener address.
func (server *Server) PlaintextAddr() string {
	if server.plaintext == nil {
		return ""
	}
	return server.plaintext.Addr().String()
}

// TLSAddr returns the bound implicit-TLS listener address, if enabled.
func (server *Server) TLSAddr() string {
	if server.tls == nil {
		return ""
	}
	return server.tls.Addr().String()
}

// CACertificatePath reports the generated test CA path. It is empty when
// TLS is disabled or caller-supplied certificate material is used.
func (server *Server) CACertificatePath() string {
	return server.caPath
}

// Close stops listeners and live client sessions. It is safe to call more
// than once and waits for all session goroutines to return.
func (server *Server) Close() error {
	var closeErr error
	server.closeOnce.Do(func() {
		close(server.closed)
		for _, listener := range []net.Listener{server.plaintext, server.tls} {
			if listener != nil {
				closeErr = errors.Join(closeErr, listener.Close())
			}
		}
		server.clients.Range(func(key, _ any) bool {
			// A session may close its own connection while Close runs;
			// that connection is already where Close wants it.
			if connection, ok := key.(net.Conn); ok {
				if err := connection.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
					closeErr = errors.Join(closeErr, err)
				}
			}
			return true
		})
		server.serveWG.Wait()
	})
	return closeErr
}

func (server *Server) acceptLoop(listener net.Listener) {
	defer server.serveWG.Done()
	for {
		connection, err := listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			select {
			case <-server.closed:
				return
			case <-time.After(25 * time.Millisecond):
				continue
			}
		}
		server.serveWG.Add(1)
		go func() {
			defer server.serveWG.Done()
			server.handleConnection(connection)
		}()
	}
}

func (server *Server) handleConnection(connection net.Conn) {
	server.clients.Store(connection, struct{}{})
	defer server.clients.Delete(connection)
	defer connection.Close()

	server.metrics.attempted.Add(1)
	active := server.activeConnections.Add(1)
	defer server.activeConnections.Add(-1)
	defer func() {
		if recovered := recover(); recovered != nil {
			// A malformed synthetic input must close only this session.
			_ = recovered
		}
	}()

	sess := &session{
		id:     server.connectionIDs.Add(1),
		writer: bufio.NewWriterSize(connection, 64*1024),
		reader: bufio.NewReaderSize(connection, 64*1024),
	}
	_, sess.tls = connection.(*tls.Conn)
	defer func() {
		if sess.claimed != "" {
			server.releaseUser(sess.claimed)
			server.record(sess, "", "", "release", "", false, 0)
		}
	}()
	writer, reader := sess.writer, sess.reader
	chaos := server.currentChaos()
	if chaos.MaxConnections > 0 && int(active) > chaos.MaxConnections {
		server.metrics.rejected.Add(1)
		writeLine(writer, "502 Too many connections")
		return
	}
	// A refused greeting closes the connection only after its first line,
	// and only when that line is not MODE CONTROL: the test-control channel
	// always gets in, whatever faults and limits are armed.
	pending := ""
	refused := false
	if limit := server.greetingLimit(); limit.limit > 0 && int(active-server.exemptSessions.Load()) > limit.limit {
		server.postReply(sess, "", "", "greeting", strconv.Itoa(limit.code)+" "+limit.text, false, 0)
		refused = true
	} else {
		server.metrics.accepted.Add(1)
		if server.roll(chaos.Greet400Percent) {
			writeLine(writer, "400 service temporarily unavailable")
			return
		}
		if fault := server.fire(faultEvent{stage: FaultGreeting}); fault != nil {
			if fault.Action == ActionReply {
				server.postReply(sess, "", "", "greeting", fault.replyLine(), false, fault.ID)
			} else {
				server.record(sess, "", "", "greeting", "", false, fault.ID)
			}
			refused = true
		}
	}
	if refused {
		line, err := readLine(reader)
		command, argument := splitCommand(line)
		exempt := isPeerDeclaration(command, argument) || (server.config.EnableTestControl && isControlDeclaration(command, argument))
		if err != nil || !exempt {
			server.metrics.rejected.Add(1)
			return
		}
		pending = line
	} else {
		if server.roll(chaos.Greet201Percent) || server.postingSettings().PostingDisabled {
			writeLine(writer, "201 e2e-nntp ready (no posting)")
		} else {
			writeLine(writer, "200 e2e-nntp ready (posting ok)")
		}
		if server.roll(chaos.DropConnection) {
			return
		}
	}

	classified, control := false, false
	for {
		line, err := pending, error(nil)
		if pending == "" {
			line, err = readLine(reader)
		}
		pending = ""
		if err != nil {
			if errors.Is(err, errLineTooLong) {
				writeLine(writer, "501 Line too long")
			}
			return
		}
		strict := server.postingSettings().strict()
		if strict && len(line) > maxCommandLineOctets {
			writeLine(writer, "501 Command line too long")
			continue
		}
		command, argument := splitCommand(line)
		if !classified {
			classified = true
			control = isControlDeclaration(command, argument)
			sess.control = control
			sess.peer = isPeerDeclaration(command, argument)
			if sess.control || sess.peer {
				server.exemptSessions.Add(1)
				defer server.exemptSessions.Add(-1)
			} else {
				server.metrics.recordPeak(server.sessions.Add(1))
				defer server.sessions.Add(-1)
			}
		}
		chaos = server.currentChaos()
		switch command {
		case "CAPABILITIES":
			server.writeCapabilities(sess)
		case "MODE":
			if control && isControlDeclaration(command, argument) {
				writeLine(writer, "200 Control channel, not counted as a session")
				continue
			}
			if mode, address, _ := strings.Cut(argument, " "); strings.EqualFold(mode, "PEER") && address != "" {
				sess.peerFrom = strings.TrimSpace(address)
				writeLine(writer, peerNoted)
				continue
			}
			if strict && strings.EqualFold(strings.TrimSpace(argument), "READER") {
				if server.postingSettings().userMayPost(sess.user) {
					writeLine(writer, "200 Posting allowed")
				} else {
					writeLine(writer, "201 Posting prohibited")
				}
				continue
			}
			writeLine(writer, "200 Reader mode acknowledged")
		case "AUTHINFO":
			if !server.handleAuthentication(sess, argument, chaos) {
				return
			}
		case "DATE":
			writeLine(writer, "111 "+time.Now().UTC().Format("20060102150405"))
		case "HELP":
			if !strict {
				writeLine(writer, "500 Unknown command")
				continue
			}
			writeLine(writer, "100 Help text follows")
			writeDotStuffed(writer, []byte(strictHelpText), true)
		case "QUIT":
			writeLine(writer, "205 Goodbye")
			return
		case "GROUP":
			if !requireAuthentication(writer, sess.authenticated) {
				continue
			}
			if strict && strings.TrimSpace(argument) == "" {
				writeLine(writer, "501 Usage: GROUP <newsgroup>")
				continue
			}
			if strings.TrimSpace(argument) != defaultGroup {
				writeLine(writer, "411 No such group")
				continue
			}
			sess.groupSelected = true
			count := server.store.count()
			writeLine(writer, fmt.Sprintf("211 %d 1 %d %s", count, count, defaultGroup))
		case "STAT", "HEAD", "BODY", "ARTICLE":
			if !requireAuthentication(writer, sess.authenticated) {
				continue
			}
			messageID := stripBrackets(argument)
			if strict {
				core, refusal := strictArticleArgument(sess, argument)
				if refusal != "" {
					writeLine(writer, refusal)
					continue
				}
				messageID = core
			}
			if command == "BODY" && sess.reauthRequired {
				writeLine(writer, "480 Authentication required")
				continue
			}
			if answered, keep := server.answerCheck(sess, command, messageID); answered {
				if !keep {
					return
				}
				continue
			}
			if !server.serveArticleCommand(sess, command, messageID, chaos) {
				return
			}
		case "POST", "IHAVE":
			if !server.handlePosting(sess, command, argument) {
				return
			}
		case "CHAOS", "METRICS", "DELETE", "DELETEID", "RELOAD", "POSTING", "FAULT", "LIMIT", "EVENTS", "RESET":
			if !server.config.EnableTestControl {
				writeLine(writer, "500 Unknown command")
				continue
			}
			if !requireAuthentication(writer, sess.authenticated) {
				continue
			}
			server.handleControl(writer, command, argument)
		default:
			writeLine(writer, "500 Unknown command")
		}
	}
}

const strictHelpText = "CAPABILITIES\r\nMODE READER\r\nAUTHINFO USER <name>\r\nAUTHINFO PASS <password>\r\nGROUP <newsgroup>\r\nSTAT|HEAD|BODY|ARTICLE <message-id>\r\nPOST\r\nIHAVE <message-id>\r\nDATE\r\nHELP\r\nQUIT\r\n"

// serveArticleCommand serves STAT, HEAD, BODY and ARTICLE as the server
// always has, and records the status line it sent as a posting event. It
// reports false when the session must end.
func (server *Server) serveArticleCommand(sess *session, command, messageID string, chaos ChaosConfig) bool {
	writer := sess.writer
	keep := true
	var reply string
	switch command {
	case "STAT":
		server.metrics.recordStat(messageID)
		exists := false
		switch {
		case server.roll(chaos.StatShortPercent):
			server.metrics.recordStatChaos(messageID)
			reply = "22"
		case func() bool { exists = server.store.exists(messageID); return server.roll(chaos.StatBadCodePercent) }():
			server.metrics.recordStatChaos(messageID)
			if exists {
				reply = "2\xff3 0 <" + messageID + ">"
			} else {
				reply = "4\xff0 No such article"
			}
		case exists:
			reply = "223 0 <" + messageID + ">"
		default:
			reply = "430 No such article"
		}
		writeRaw(writer, []byte(reply+"\r\n"))
	case "HEAD":
		reply = server.statusLine(messageID, "221")
		server.handleHead(writer, messageID)
	case "BODY":
		switch {
		case server.roll(chaos.ReauthBodyPercent):
			sess.reauthRequired = true
			reply = "480 Authentication required"
			writeLine(writer, reply)
		case server.roll(chaos.DropConnection):
			keep = false
		case server.roll(chaos.TimeoutBodyPercent):
			time.Sleep(90 * time.Second)
			keep = false
		default:
			reply = server.statusLine(messageID, "222")
			keep = server.handleBody(writer, messageID, chaos)
		}
	case "ARTICLE":
		reply = server.statusLine(messageID, "220")
		server.handleArticle(writer, messageID)
	}
	server.record(sess, command, messageID, "check", reply, false, 0)
	return keep
}

// statusLine is the status line HEAD, BODY or ARTICLE sends for an article.
func (server *Server) statusLine(messageID, found string) string {
	if server.store.exists(messageID) {
		return found + " 0 <" + messageID + ">"
	}
	return "430 No such article"
}

// writeCapabilities lists what this session may use. Compat mode keeps the
// historical list, less POST when the session may not post; strict mode lists
// only what the server implements.
func (server *Server) writeCapabilities(sess *session) {
	settings := server.postingSettings()
	writer := sess.writer
	writeLine(writer, "101 Capability list:")
	writeLine(writer, "VERSION 2")
	if settings.strict() {
		writeLine(writer, "IMPLEMENTATION e2e-nntp")
		if !sess.authenticated {
			writeLine(writer, "AUTHINFO USER")
		}
	} else {
		writeLine(writer, "AUTHINFO USER")
		writeLine(writer, "READER")
	}
	if server.config.Pipelining {
		writeLine(writer, "PIPELINING")
	}
	if settings.userMayPost(sess.user) {
		writeLine(writer, "POST")
	}
	if settings.IHave && settings.userMayPost(sess.user) {
		writeLine(writer, "IHAVE")
	}
	writeLine(writer, ".")
}

// isPeerDeclaration reports a connection's MODE PEER <address>, which makes
// it a peer feed only when it is the connection's first command.
func isPeerDeclaration(command, argument string) bool {
	mode, address, _ := strings.Cut(strings.TrimSpace(argument), " ")
	return command == "MODE" && strings.EqualFold(mode, "PEER") && strings.TrimSpace(address) != ""
}

// isControlDeclaration reports a connection's MODE CONTROL, which only counts
// when it is the connection's first command.
func isControlDeclaration(command, argument string) bool {
	return command == "MODE" && strings.EqualFold(strings.TrimSpace(argument), "CONTROL")
}

// credentialsMatch checks the configured login and every further account.
func (server *Server) credentialsMatch(username, password string) bool {
	matched := server.config.Credentials.matches(username, password)
	for _, account := range server.config.Accounts {
		matched = account.matches(username, password) || matched
	}
	return matched
}

// handleAuthentication serves AUTHINFO. It reports false when the session
// must end.
func (server *Server) handleAuthentication(sess *session, argument string, chaos ChaosConfig) bool {
	writer := sess.writer
	settings := server.postingSettings()
	if settings.RequireTLS && !sess.tls {
		writeLine(writer, "483 Encryption required")
		return true
	}
	if settings.strict() && sess.authenticated {
		writeLine(writer, "502 Command unavailable")
		return true
	}
	fields := strings.Fields(argument)
	if len(fields) < 2 {
		writeLine(writer, "501 Usage: AUTHINFO USER <username> | AUTHINFO PASS <password>")
		return true
	}
	subcommand := strings.ToUpper(fields[0])
	value := strings.Join(fields[1:], " ")
	switch subcommand {
	case "USER":
		writeLine(writer, "381 Password required")
		sess.pendingUser = value
	case "PASS":
		if sess.pendingUser == "" {
			writeLine(writer, "482 Authentication commands issued out of sequence")
			return true
		}
		user := sess.pendingUser
		sess.logins++
		if fault := server.fireUnlessExempt(sess, faultEvent{stage: FaultAuth, user: user, ordinal: sess.logins}); fault != nil {
			sess.pendingUser, sess.authenticated = "", false
			if fault.Action == ActionDrop {
				server.record(sess, "AUTHINFO", "", "auth", "", false, fault.ID)
				return false
			}
			server.postReply(sess, "AUTHINFO", "", "auth", fault.replyLine(), false, fault.ID)
			return !fault.Close
		}
		if server.roll(chaos.RejectAuthPercent) || !server.credentialsMatch(user, value) {
			writeLine(writer, "481 Authentication failed")
			sess.pendingUser, sess.authenticated, sess.reauthRequired = "", false, true
			return true
		}
		if sess.claimed != "" {
			server.releaseUser(sess.claimed)
			sess.claimed = ""
		}
		if sess.control || sess.peer {
			// The control channel and a peer feed hold no seat and are never
			// refused one.
		} else if limit := server.claimUser(user); limit != nil {
			sess.pendingUser, sess.authenticated = "", false
			server.postReply(sess, "AUTHINFO", "", "auth", strconv.Itoa(limit.code)+" "+limit.text, false, 0)
			return !limit.close
		}
		if !sess.control && !sess.peer {
			sess.claimed = user
		}
		writeLine(writer, "281 Authentication accepted")
		sess.pendingUser, sess.authenticated, sess.reauthRequired, sess.user = "", true, false, user
	default:
		writeLine(writer, "501 Unknown AUTHINFO command")
	}
	return true
}

// handleBody serves one BODY. It reports false when the session must end: a
// body dropped mid-transfer leaves an unterminated reply on the wire, so the
// connection closes the way a real server's does, and a server shutting down
// ends the session it interrupted.
func (server *Server) handleBody(writer *bufio.Writer, messageID string, chaos ChaosConfig) bool {
	article, exists := server.store.load(messageID)
	if !exists {
		writeLine(writer, "430 No such article")
		return true
	}
	body := articleBody(article)
	if server.roll(chaos.CorruptBodyPercent) {
		body = corrupt(body, server)
	}
	writeLine(writer, "222 0 <"+messageID+">")
	if released := server.heldBody(messageID); released != nil {
		select {
		case <-released:
		case <-server.closed:
			return false
		}
	}
	if chaos.SlowBodyMilliseconds == 0 && chaos.HoldBodyLines == 0 && chaos.DropMidBodyPercent == 0 && chaos.BadTermPercent == 0 && chaos.SplitTermPercent == 0 {
		writeDotStuffed(writer, body, true)
		server.metrics.recordBody(messageID, len(body))
		return true
	}
	// Split the way writeDotStuffed does, so the per-line path serves exactly
	// the lines the fast path serves: the empty element after the final
	// newline is dropped (an empty body serves no lines), and each line loses
	// its carriage return.
	lines := strings.Split(string(body), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	for _, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		if chaos.HoldBodyLines > 0 {
			if released := server.spendHoldLine(); released != nil {
				select {
				case <-released:
				case <-server.closed:
					return false
				}
			}
		}
		if chaos.SlowBodyMilliseconds > 0 {
			time.Sleep(time.Duration(chaos.SlowBodyMilliseconds) * time.Millisecond)
		}
		writeLine(writer, dotStuff(line))
		if server.roll(chaos.DropMidBodyPercent) {
			return false
		}
	}
	if server.roll(chaos.BadTermPercent) {
		writeRaw(writer, []byte(".\r"))
		return true
	}
	if server.roll(chaos.SplitTermPercent) {
		writeRaw(writer, []byte("."))
		time.Sleep(10 * time.Millisecond)
		writeRaw(writer, []byte("\r\n"))
	} else {
		writeLine(writer, ".")
	}
	server.metrics.recordBody(messageID, len(body))
	return true
}

// handleHead answers HEAD with the article's header block only. Weaver's
// health probe re-checks every STAT miss with HEAD, so a server that answers
// 500 here turns every probe on a job with a missing article inconclusive.
func (server *Server) handleHead(writer *bufio.Writer, messageID string) {
	article, exists := server.store.load(messageID)
	if !exists {
		writeLine(writer, "430 No such article")
		return
	}
	writeLine(writer, "221 0 <"+messageID+">")
	writeDotStuffed(writer, articleHeaders(messageID, article), true)
}

func (server *Server) handleArticle(writer *bufio.Writer, messageID string) {
	article, exists := server.store.load(messageID)
	if !exists {
		writeLine(writer, "430 No such article")
		return
	}
	writeLine(writer, "220 0 <"+messageID+">")
	writeDotStuffed(writer, article, true)
}

func (server *Server) handleControl(writer *bufio.Writer, command, argument string) {
	switch command {
	case "CHAOS":
		config, err := ParseChaos(argument)
		if err != nil || server.SetChaos(config) != nil {
			writeLine(writer, "501 Invalid chaos configuration")
			return
		}
		writeLine(writer, "290 Chaos mode updated")
	case "METRICS":
		server.handleMetrics(writer, argument)
	case "DELETE":
		fields := strings.Fields(argument)
		if len(fields) == 0 || len(fields) > 2 {
			writeLine(writer, "501 Usage: DELETE <prefix> [percentage]")
			return
		}
		percentage := 100
		if len(fields) == 2 {
			if _, err := fmt.Sscan(fields[1], &percentage); err != nil {
				writeLine(writer, "501 Invalid percentage")
				return
			}
		}
		matched, deleted, err := server.DeleteByPrefix(fields[0], percentage)
		if err != nil {
			writeLine(writer, "501 Invalid percentage")
			return
		}
		writeLine(writer, fmt.Sprintf("290 Deleted %d of %d matching articles", deleted, matched))
	case "DELETEID":
		messageID := stripBrackets(argument)
		if messageID == "" {
			writeLine(writer, "501 Usage: DELETEID <message-id>")
			return
		}
		deleted, err := server.DeleteID(messageID)
		if err != nil {
			writeLine(writer, "500 Delete failed")
			return
		}
		if deleted {
			writeLine(writer, "290 Article deleted")
		} else {
			writeLine(writer, "290 Article already absent")
		}
	case "RELOAD":
		count, err := server.Reload()
		if err != nil {
			writeLine(writer, "500 Reload failed")
			return
		}
		writeLine(writer, fmt.Sprintf("290 Reloaded %d articles", count))
	case "POSTING", "FAULT", "LIMIT", "EVENTS", "RESET":
		server.handlePostingControl(writer, command, argument)
	}
}

const metricsUsage = "501 Usage: METRICS BODY [prefix] | METRICS STAT [prefix] | METRICS CONNECTIONS | METRICS POSTING | METRICS RESET"

func (server *Server) handleMetrics(writer *bufio.Writer, argument string) {
	fields := strings.Fields(argument)
	if len(fields) == 0 || len(fields) > 2 {
		writeLine(writer, metricsUsage)
		return
	}
	switch strings.ToUpper(fields[0]) {
	case "RESET":
		if len(fields) != 1 {
			writeLine(writer, "501 Usage: METRICS RESET")
			return
		}
		_ = server.ResetMetrics()
		writeLine(writer, "290 Metrics reset")
	case "POSTING":
		if len(fields) != 1 {
			writeLine(writer, "501 Usage: METRICS POSTING")
			return
		}
		encoded, err := json.Marshal(server.postingCounters.snapshot())
		if err != nil {
			writeLine(writer, "500 Metrics encoding failed")
			return
		}
		writeLine(writer, "290 "+string(encoded))
	case "BODY", "STAT", "CONNECTIONS":
		metrics, _ := server.Metrics()
		prefix := ""
		if len(fields) == 2 {
			prefix = fields[1]
		}
		var payload any
		switch strings.ToUpper(fields[0]) {
		case "BODY":
			payload = map[string]any{
				"body_counts":          filterCounts(metrics.BodyCounts, prefix),
				"body_bytes":           metrics.BodyBytes,
				"body_transfers":       metrics.BodyTransfers,
				"body_first_unix_nano": metrics.BodyFirstUnixNano,
				"body_last_unix_nano":  metrics.BodyLastUnixNano,
			}
		case "STAT":
			payload = map[string]any{
				"stat_counts":     filterCounts(metrics.StatCounts, prefix),
				"stat_chaos_hits": server.metrics.statChaosHits(prefix),
			}
		case "CONNECTIONS":
			payload = map[string]any{
				"attempted":        metrics.ConnectionAttempts,
				"accepted":         metrics.ConnectionAccepted,
				"rejected":         metrics.ConnectionRejected,
				"active":           metrics.ActiveConnections,
				"peak_active":      metrics.PeakConnections,
				"configured_limit": metrics.ConfiguredLimit,
			}
		}
		encoded, err := json.Marshal(payload)
		if err != nil {
			writeLine(writer, "500 Metrics encoding failed")
			return
		}
		writeLine(writer, "290 "+string(encoded))
	default:
		writeLine(writer, metricsUsage)
	}
}

func filterCounts(counts map[string]int, prefix string) map[string]int {
	filtered := make(map[string]int)
	for messageID, count := range counts {
		if prefix == "" || strings.HasPrefix(messageID, prefix) {
			filtered[messageID] = count
		}
	}
	return filtered
}

func (server *Server) currentChaos() ChaosConfig {
	server.chaosMu.RLock()
	defer server.chaosMu.RUnlock()
	return server.chaos
}

// setChaosLocked installs a configuration and arms or releases the holds
// with it. The caller holds chaosMu. Both kinds of hold share one released
// channel: it is closed when the new configuration drops hold_body or stops
// naming an ID the old one held, which releases every held body at once, and
// a fresh channel is armed if the new configuration still holds anything.
func (server *Server) setChaosLocked(config ChaosConfig) {
	previous := server.chaos
	config.HoldMessageIDs = append([]string(nil), config.HoldMessageIDs...)
	server.chaos = config
	dropped := previous.HoldBodyLines > 0 && config.HoldBodyLines == 0
	for _, messageID := range previous.HoldMessageIDs {
		if !config.holdsMessageID(messageID) {
			dropped = true
			break
		}
	}
	if dropped && server.holdReleased != nil {
		close(server.holdReleased)
		server.holdReleased = nil
	}
	server.holdRemaining = config.HoldBodyLines
	if config.HoldBodyLines > 0 || len(config.HoldMessageIDs) > 0 {
		if server.holdReleased == nil {
			server.holdReleased = make(chan struct{})
		}
		return
	}
	if server.holdReleased != nil {
		close(server.holdReleased)
		server.holdReleased = nil
	}
}

// holdsMessageID reports whether the configuration holds this article's body.
func (config ChaosConfig) holdsMessageID(messageID string) bool {
	messageID = stripBrackets(messageID)
	for _, held := range config.HoldMessageIDs {
		if stripBrackets(held) == messageID {
			return true
		}
	}
	return false
}

// heldBody returns the channel a held article's body waits on, or nil when
// the live configuration does not hold this article.
func (server *Server) heldBody(messageID string) <-chan struct{} {
	server.chaosMu.RLock()
	defer server.chaosMu.RUnlock()
	if server.holdReleased == nil || !server.chaos.holdsMessageID(messageID) {
		return nil
	}
	return server.holdReleased
}

// spendHoldLine spends one body line of the armed hold. It returns nil when
// the line may go out, and otherwise the channel the hold's release closes.
func (server *Server) spendHoldLine() <-chan struct{} {
	server.chaosMu.Lock()
	defer server.chaosMu.Unlock()
	if server.holdReleased == nil {
		return nil
	}
	if server.holdRemaining > 0 {
		server.holdRemaining--
		return nil
	}
	return server.holdReleased
}

func (server *Server) roll(percent int) bool {
	if percent <= 0 {
		return false
	}
	if percent >= 100 {
		return true
	}
	server.randomMu.Lock()
	defer server.randomMu.Unlock()
	return server.random.Intn(100) < percent
}

// errLineTooLong reports a client line that exceeds the session's read buffer.
// The buffer is the hard cap on per-line memory: NNTP commands are at most 512
// octets and article lines at most 1,000, so a longer line is either a broken
// client or an attempt to make the server buffer an unbounded amount of data
// before authenticating.
var errLineTooLong = errors.New("line exceeds maximum length")

// readLine returns the next line including its terminator, or errLineTooLong
// when the line does not fit in the reader's buffer. Callers close the session
// on that error; the unread remainder of the line must never be reinterpreted
// as further commands or article content.
func readLine(reader *bufio.Reader) (string, error) {
	line, err := reader.ReadSlice('\n')
	if err != nil {
		if errors.Is(err, bufio.ErrBufferFull) {
			return "", errLineTooLong
		}
		return "", err
	}
	return string(line), nil
}

func splitCommand(line string) (string, string) {
	line = strings.TrimRight(line, "\r\n")
	command, argument, found := strings.Cut(line, " ")
	if !found {
		return strings.ToUpper(command), ""
	}
	return strings.ToUpper(command), strings.TrimSpace(argument)
}

func requireAuthentication(writer *bufio.Writer, authenticated bool) bool {
	if authenticated {
		return true
	}
	writeLine(writer, "480 Authentication required")
	return false
}

func writeLine(writer *bufio.Writer, line string) {
	_, _ = writer.WriteString(line + "\r\n")
	_ = writer.Flush()
}

func writeRaw(writer *bufio.Writer, contents []byte) {
	_, _ = writer.Write(contents)
	_ = writer.Flush()
}

func writeDotStuffed(writer *bufio.Writer, contents []byte, terminator bool) {
	lines := bytes.Split(contents, []byte("\n"))
	if len(lines) > 0 && len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}
	for _, line := range lines {
		line = bytes.TrimSuffix(line, []byte("\r"))
		if bytes.HasPrefix(line, []byte(".")) {
			_ = writer.WriteByte('.')
		}
		_, _ = writer.Write(line)
		_, _ = writer.WriteString("\r\n")
	}
	if terminator {
		_, _ = writer.WriteString(".\r\n")
	}
	_ = writer.Flush()
}

func dotStuff(line string) string {
	if strings.HasPrefix(line, ".") {
		return "." + line
	}
	return line
}

func corrupt(contents []byte, server *Server) []byte {
	if len(contents) < 2 {
		return contents
	}
	copyOfContents := append([]byte(nil), contents...)
	server.randomMu.Lock()
	position := server.random.Intn(len(copyOfContents))
	server.randomMu.Unlock()
	copyOfContents[position] ^= 0xff
	return copyOfContents
}
