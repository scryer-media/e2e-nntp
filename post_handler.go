package nntp

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

// session is one client connection's state.
type session struct {
	id             uint64
	reader         *bufio.Reader
	writer         *bufio.Writer
	tls            bool
	authenticated  bool
	user           string
	claimed        string
	pendingUser    string
	reauthRequired bool
	// control marks the test-control channel: MODE CONTROL as the first
	// command. Limits and auth faults never apply to it.
	control bool
	// peerFrom is the address a peer announced with MODE PEER; articles it
	// sends are not offered back to it.
	peerFrom string
	// peer marks a feed from another instance: MODE PEER as the first
	// command. Greeting, auth, command and limit faults never apply to it.
	peer          bool
	groupSelected bool
	posts         int
	checks        int
	logins        int
	bucket        rateBucket
}

// fireUnlessExempt fires a greeting, auth or command fault for a session
// that is neither the control channel nor a peer feed.
func (server *Server) fireUnlessExempt(sess *session, event faultEvent) *Fault {
	if sess.control || sess.peer {
		return nil
	}
	return server.fire(event)
}

func (server *Server) postingSettings() PostingConfig {
	server.postingMu.RLock()
	defer server.postingMu.RUnlock()
	return server.posting
}

// eventReplyLimit bounds the reply text one event keeps.
const eventReplyLimit = 200

func (server *Server) record(sess *session, command, messageID, stage, reply string, stored bool, fault int) {
	if len(reply) > eventReplyLimit {
		reply = reply[:eventReplyLimit]
	}
	server.events.add(PostingEvent{
		Time:       server.now(),
		Connection: sess.id,
		User:       sess.user,
		Command:    command,
		MessageID:  messageID,
		Stage:      stage,
		Reply:      reply,
		Stored:     stored,
		Fault:      fault,
	})
}

func (server *Server) countRefusal(reason string) {
	server.postingCounters.update(func(metrics *PostingMetrics) { metrics.Refused[reason]++ })
}

// reply writes a reply line and records it as a posting event.
func (server *Server) postReply(sess *session, command, messageID, stage, line string, stored bool, fault int) {
	writeLine(sess.writer, line)
	server.record(sess, command, messageID, stage, line, stored, fault)
}

// handlePosting serves POST and IHAVE. It reports false when the session must
// end.
func (server *Server) handlePosting(sess *session, command, argument string) bool {
	settings := server.postingSettings()
	ihave := command == "IHAVE"
	if ihave && !settings.IHave {
		writeLine(sess.writer, "500 Unknown command")
		return true
	}
	server.postingCounters.update(func(metrics *PostingMetrics) {
		if ihave {
			metrics.IHaveCommands++
		} else {
			metrics.PostCommands++
		}
	})
	if settings.RequireTLS && !sess.tls {
		server.countRefusal("encryption_required")
		server.postReply(sess, command, "", "command", "483 Encryption required", false, 0)
		return true
	}
	if !sess.authenticated {
		server.countRefusal("authentication_required")
		server.postReply(sess, command, "", "command", "480 Authentication required", false, 0)
		return true
	}
	messageID := ""
	if ihave {
		if settings.strict() {
			core, ok := parseMessageID(argument)
			if !ok {
				server.postReply(sess, command, "", "command", "501 Syntax error in message-id", false, 0)
				return true
			}
			messageID = core
		} else if messageID = stripBrackets(argument); messageID == "" {
			server.postReply(sess, command, "", "command", "501 Usage: IHAVE <message-id>", false, 0)
			return true
		}
	} else if settings.strict() && argument != "" {
		server.postReply(sess, command, "", "command", "501 POST takes no arguments", false, 0)
		return true
	}
	if !settings.userMayPost(sess.user) {
		server.countRefusal("posting_not_permitted")
		if ihave {
			server.postReply(sess, command, messageID, "command", "502 Transfer permission denied", false, 0)
		} else {
			server.postReply(sess, command, messageID, "command", "440 Posting not permitted", false, 0)
		}
		return true
	}
	sess.posts++
	event := faultEvent{command: command, messageID: messageID, user: sess.user, ordinal: sess.posts}
	event.stage = FaultCommand
	if fault := server.fireUnlessExempt(sess, event); fault != nil {
		switch fault.Action {
		case ActionReply, ActionMalformed, ActionOverlong, ActionGarbage:
			reply := fault.wireReply()
			writeRaw(sess.writer, []byte(reply+"\r\n"))
			server.record(sess, command, messageID, "command", reply, false, fault.ID)
			return !fault.Close
		case ActionDrop:
			server.record(sess, command, messageID, "command", "", false, fault.ID)
			return false
		case ActionStall:
			server.record(sess, command, messageID, "command-stall", "", false, fault.ID)
			if !server.wait(fault.Delay) {
				return false
			}
		}
	}
	if ihave && server.store.exists(messageID) {
		server.postingCounters.update(func(metrics *PostingMetrics) { metrics.Duplicates++ })
		server.countRefusal("duplicate_offer")
		server.postReply(sess, command, messageID, "command", "435 Duplicate", false, 0)
		return true
	}
	if ihave {
		writeLine(sess.writer, "335 Send it; end with <CR-LF>.<CR-LF>")
		server.postingCounters.update(func(metrics *PostingMetrics) { metrics.Sent335++ })
	} else {
		if settings.strict() {
			writeLine(sess.writer, "340 Send article to be posted. End with <CR-LF>.<CR-LF>")
		} else {
			writeLine(sess.writer, "340 Send article, end with .")
		}
		server.postingCounters.update(func(metrics *PostingMetrics) { metrics.Sent340++ })
	}
	return server.receiveArticle(sess, settings, command, messageID, event)
}

// receiveArticle reads the article after the 340 or 335 and answers it.
func (server *Server) receiveArticle(sess *session, settings PostingConfig, command, offeredID string, event faultEvent) bool {
	ihave := command == "IHAVE"
	strict := settings.strict()
	event.stage = FaultArticle
	articleFault := server.fire(event)
	progress := &articleProgress{server: server, sess: sess, settings: settings, command: command, messageID: offeredID, fault: articleFault}
	generatedID := ""
	options := articleOptions{
		strict:   strict,
		progress: progress.step,
		finishHeaders: func(lines []string) []string {
			fields := parseHeaderFields(lines)
			if field, found := findField(fields, "Message-ID"); found {
				if core, ok := parseMessageID(field.value); ok {
					progress.messageID = core
				} else {
					progress.messageID = stripBrackets(field.value)
				}
			}
			if progress.fault == nil && progress.messageID != "" && !ihave {
				idEvent := event
				idEvent.messageID = progress.messageID
				idEvent.requireID = true
				progress.fault = server.fire(idEvent)
			}
			if !strict {
				return lines
			}
			block, generated := server.strictHeaderBlock(lines, fields, settings, !ihave)
			if generated != "" {
				generatedID = generated
				progress.messageID = generated
			}
			return block
		},
	}
	if strict {
		options.maxBytes = settings.MaxArticleBytes
	}
	result, err := readArticle(sess.reader, server.config.DataDir, options)
	server.postingCounters.update(func(metrics *PostingMetrics) { metrics.BytesReceived += result.wireBytes })
	messageID := progress.messageID
	if result.closed {
		return false
	}
	if err != nil {
		reply := "441 Posting failed"
		if ihave {
			reply = "436 Transfer failed"
		}
		server.countRefusal(refuseIncomplete.reason)
		server.postReply(sess, command, messageID, "article", reply, false, 0)
		return !errors.Is(err, errLineTooLong)
	}
	refused := server.judgeArticle(result, settings, command, offeredID, generatedID, &messageID)
	if refused != nil {
		_ = os.Remove(result.tempPath)
		code := "441 "
		if ihave {
			code = "437 "
		}
		if refused.reason == refuseDuplicateMessageID.reason {
			server.postingCounters.update(func(metrics *PostingMetrics) { metrics.Duplicates++ })
		}
		server.countRefusal(refused.reason)
		server.postReply(sess, command, messageID, "reply", code+refused.text, false, 0)
		return true
	}

	event.stage = FaultReply
	event.messageID = messageID
	event.requireID = false
	if fault := server.fire(event); fault != nil {
		return server.faultedReply(sess, settings, command, messageID, result.tempPath, fault)
	}
	return server.acceptArticle(sess, settings, command, messageID, result.tempPath, event)
}

// judgeArticle applies the mode's acceptance rules. It sets messageID to the
// id the article is stored under.
func (server *Server) judgeArticle(result articleResult, settings PostingConfig, command, offeredID, generatedID string, messageID *string) *refusal {
	ihave := command == "IHAVE"
	if !settings.strict() {
		*messageID = messageIDFromHeaders(strings.Join(result.headerLines, "\n"))
		if *messageID == "" && ihave {
			*messageID = offeredID
		}
		if *messageID == "" {
			return &refuseIncomplete
		}
		return nil
	}
	if result.refused != nil {
		return result.refused
	}
	fields := parseHeaderFields(result.headerLines)
	if refused := checkFields(fields, settings, server.now()); refused != nil {
		return refused
	}
	if result.bodyLines == 0 {
		return &refuseEmptyBody
	}
	if field, found := findField(fields, "Message-ID"); found {
		*messageID, _ = parseMessageID(field.value)
	} else if ihave {
		return &refuseMissingMessageID
	} else {
		*messageID = generatedID
	}
	if ihave && *messageID != offeredID {
		return &refuseMessageIDMismatch
	}
	if server.store.exists(*messageID) {
		return &refuseDuplicateMessageID
	}
	return nil
}

func (server *Server) successReply(settings PostingConfig, command, messageID string) string {
	switch {
	case command == "IHAVE":
		return "235 Article transferred OK"
	case settings.strict():
		return "240 <" + messageID + "> Article posted"
	}
	return "240 Article received"
}

// commit stores the article, arming any propagation fault first so the
// article is never visible before its hold. It returns the refusal when the
// store refuses it.
func (server *Server) commit(sess *session, settings PostingConfig, messageID, temporaryPath string, event faultEvent) *refusal {
	event.stage = FaultPropagation
	event.messageID = messageID
	fault := server.fire(event)
	if fault != nil {
		server.hide(messageID, fault)
		server.record(sess, event.command, messageID, "propagation", "", false, fault.ID)
	}
	if err := server.store.commit(messageID, temporaryPath); err != nil {
		_ = os.Remove(temporaryPath)
		if fault != nil {
			server.faults.mu.Lock()
			delete(server.faults.hidden, messageID)
			server.faults.mu.Unlock()
		}
		if errors.Is(err, os.ErrExist) {
			server.postingCounters.update(func(metrics *PostingMetrics) { metrics.Duplicates++ })
			if settings.strict() {
				return &refuseDuplicateMessageID
			}
			return &refusal{refuseDuplicateMessageID.reason, "Duplicate article"}
		}
		return &refuseStorage
	}
	server.postingCounters.update(func(metrics *PostingMetrics) { metrics.Stored++ })
	server.offerToPeers(messageID, sess.peerFrom)
	return nil
}

func (server *Server) acceptArticle(sess *session, settings PostingConfig, command, messageID, temporaryPath string, event faultEvent) bool {
	if refused := server.commit(sess, settings, messageID, temporaryPath, event); refused != nil {
		code := "441 "
		if command == "IHAVE" {
			code = "437 "
		}
		server.countRefusal(refused.reason)
		server.postReply(sess, command, messageID, "reply", code+refused.text, false, 0)
		return true
	}
	server.postingCounters.update(func(metrics *PostingMetrics) { metrics.Accepted++ })
	server.postReply(sess, command, messageID, "reply", server.successReply(settings, command, messageID), true, 0)
	return true
}

// faultedReply answers an article that passed validation as a reply-stage
// fault says, storing it or not as armed.
func (server *Server) faultedReply(sess *session, settings PostingConfig, command, messageID, temporaryPath string, fault *Fault) bool {
	event := faultEvent{command: command, messageID: messageID, user: sess.user, ordinal: sess.posts}
	if fault.Action == ActionStall {
		server.record(sess, command, messageID, "reply-stall", "", false, fault.ID)
		if !server.wait(fault.Delay) {
			_ = os.Remove(temporaryPath)
			return false
		}
		if fault.Code == 0 {
			return server.acceptArticle(sess, settings, command, messageID, temporaryPath, event)
		}
	}
	stored := false
	if fault.Store {
		stored = server.commit(sess, settings, messageID, temporaryPath, event) == nil
	} else {
		_ = os.Remove(temporaryPath)
	}
	if fault.Action == ActionDrop {
		server.record(sess, command, messageID, "reply", "", stored, fault.ID)
		return false
	}
	reply := fault.wireReply()
	writeRaw(sess.writer, []byte(reply+"\r\n"))
	server.record(sess, command, messageID, "reply", reply, stored, fault.ID)
	return !fault.Close
}

// wireReply is what a reply-carrying fault sends: its reply line, or a
// malformed, overlong or garbage reply.
func (fault *Fault) wireReply() string {
	switch fault.Action {
	case ActionMalformed:
		return "2X0 article posted"
	case ActionOverlong:
		code := fault.Code
		if code == 0 {
			code = 441
		}
		return strconv.Itoa(code) + " " + strings.Repeat("x", 16*1024)
	case ActionGarbage:
		code := fault.Code
		if code == 0 {
			code = 299
		}
		return strconv.Itoa(code) + " garbage follows\r\n%%% not a reply\r\n\x01\x02 binary noise\r\n."
	}
	return fault.replyLine()
}

// strictHeaderBlock returns the header lines a strict server stores: the
// posted lines, plus a generated Message-ID and Date when the article lacks
// them, and the injection headers when injection is on.
func (server *Server) strictHeaderBlock(lines []string, fields []headerField, settings PostingConfig, generate bool) ([]string, string) {
	identity := settings.pathIdentity()
	now := server.now()
	block := lines
	if settings.Inject {
		path := "not-for-mail"
		if field, found := findField(fields, "Path"); found && field.value != "" {
			path = field.value
		}
		block = []string{"Path: " + identity + "!.POSTED!" + path}
		for _, field := range fields {
			lower := strings.ToLower(field.name)
			if lower == "path" || lower == "xref" || strings.HasPrefix(lower, "injection-") || strings.HasPrefix(lower, "nntp-posting-") {
				continue
			}
			block = append(block, field.lines...)
		}
	} else {
		block = append([]string(nil), lines...)
	}
	generated := ""
	if _, found := findField(fields, "Message-ID"); !found && generate {
		generated = fmt.Sprintf("e2e.%d.%d@%s", server.startedAt.Unix(), server.generatedIDs.Add(1), identity)
		block = append(block, "Message-ID: <"+generated+">")
	}
	if _, found := findField(fields, "Date"); !found && generate {
		block = append(block, "Date: "+now.UTC().Format(time.RFC1123Z))
	}
	if settings.Inject {
		block = append(block, "Injection-Date: "+now.UTC().Format(time.RFC1123Z))
		if field, found := findField(fields, "Newsgroups"); found {
			if groups, ok := parseNewsgroups(field.value); ok {
				xref := "Xref: " + identity
				for _, group := range groups {
					xref += " " + group + ":" + strconv.FormatInt(server.nextArticleNumber(group), 10)
				}
				block = append(block, xref)
			}
		}
	}
	return block, generated
}

func (server *Server) nextArticleNumber(group string) int64 {
	server.postingMu.Lock()
	defer server.postingMu.Unlock()
	server.articleNumbers[group]++
	return server.articleNumbers[group]
}

// articleProgress applies article-stage faults and rate limits as the
// article is read.
type articleProgress struct {
	server      *Server
	sess        *session
	settings    PostingConfig
	command     string
	messageID   string
	fault       *Fault
	done        bool
	lastStep    time.Time
	userBucket  *rateBucket
	interjected bool
}

// step runs before the first line and after every line. It reports false
// when the connection must close.
func (progress *articleProgress) step(consumed int64, lineBytes int) bool {
	server, sess := progress.server, progress.sess
	if fault := progress.fault; fault != nil && !progress.done && consumed >= fault.Bytes {
		progress.done = true
		switch fault.Action {
		case ActionDrop:
			server.record(sess, progress.command, progress.messageID, "article", "", false, fault.ID)
			return false
		case ActionStall:
			server.record(sess, progress.command, progress.messageID, "article-stall", "", false, fault.ID)
			if !server.wait(fault.Delay) {
				return false
			}
		case ActionInterject:
			line := fault.replyLine()
			writeLine(sess.writer, line)
			server.record(sess, progress.command, progress.messageID, "article", line, false, fault.ID)
			if fault.Then == "close" {
				return false
			}
		}
	}
	if lineBytes == 0 {
		return true
	}
	var pause time.Duration
	now := server.now()
	if rate := progress.settings.RateBytesPerSecond; rate > 0 {
		pause = sess.bucket.reserve(now, lineBytes, rate)
	}
	if rate := progress.settings.UserRateBytesPerSecond; rate > 0 {
		if progress.userBucket == nil {
			progress.userBucket = server.userBucket(sess.user)
		}
		if userPause := progress.userBucket.reserve(now, lineBytes, rate); userPause > pause {
			pause = userPause
		}
	}
	if pause > 0 {
		return server.waitUnreleased(pause)
	}
	return true
}

// waitUnreleased waits on the server clock; a stall release does not cut a
// rate pause short.
func (server *Server) waitUnreleased(duration time.Duration) bool {
	server.clockMu.RLock()
	timer := server.clock.After(duration)
	server.clockMu.RUnlock()
	select {
	case <-timer:
		return true
	case <-server.closed:
		return false
	}
}

type articleOptions struct {
	strict   bool
	maxBytes int64
	// progress runs before the first line and after each line with the bytes
	// read so far; false closes the connection.
	progress func(consumed int64, lineBytes int) bool
	// finishHeaders returns the header lines to store once the blank line
	// after them arrives.
	finishHeaders func(lines []string) []string
}

type articleResult struct {
	tempPath    string
	headerLines []string
	refused     *refusal
	wireBytes   int64
	bodyLines   int
	closed      bool
}

// readArticle reads one article to its terminator into a temporary file in
// directory. Compat mode trims any trailing CR and LF from each line and
// removes the first dot of a line that starts with two; strict mode removes
// exactly the line ending and the first dot of any line that starts with one,
// and records the first structural refusal while reading on to the
// terminator.
func readArticle(reader *bufio.Reader, directory string, options articleOptions) (articleResult, error) {
	var result articleResult
	temporary, err := os.CreateTemp(directory, ".incoming-*")
	if err != nil {
		return result, fmt.Errorf("create temporary article: %w", err)
	}
	result.tempPath = temporary.Name()
	writer := bufio.NewWriter(temporary)
	cleanup := func(cause error) (articleResult, error) {
		_ = writer.Flush()
		_ = temporary.Close()
		_ = os.Remove(result.tempPath)
		result.tempPath = ""
		return result, cause
	}
	refuse := func(reason *refusal) {
		if result.refused == nil {
			result.refused = reason
		}
	}
	var written int64
	discard := false
	write := func(text string) error {
		if discard {
			return nil
		}
		count, writeErr := writer.WriteString(text)
		written += int64(count)
		if options.maxBytes > 0 && written > options.maxBytes {
			refuse(&refuseTooLarge)
			discard = true
		}
		return writeErr
	}
	if !options.progress(0, 0) {
		result.closed = true
		return cleanup(nil)
	}
	inHeaders := true
	headerBytes := 0
	for {
		raw, readErr := readLine(reader)
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return cleanup(errors.New("posting connection ended before terminator"))
			}
			return cleanup(readErr)
		}
		result.wireBytes += int64(len(raw))
		var line, ending string
		if options.strict {
			if strings.HasSuffix(raw, "\r\n") {
				line, ending = raw[:len(raw)-2], "\r\n"
			} else {
				line, ending = raw[:len(raw)-1], "\n"
			}
		} else {
			line = strings.TrimRight(raw, "\r\n")
		}
		if line == "." {
			break
		}
		if options.strict && strings.HasPrefix(line, ".") {
			line = line[1:]
		} else if strings.HasPrefix(line, "..") {
			line = line[1:]
		}
		if inHeaders {
			if line == "" {
				inHeaders = false
				for _, header := range options.finishHeaders(result.headerLines) {
					if writeErr := write(header + "\r\n"); writeErr != nil {
						return cleanup(writeErr)
					}
				}
				if writeErr := write("\r\n"); writeErr != nil {
					return cleanup(writeErr)
				}
			} else {
				if options.strict {
					if reason := checkHeaderLine(line, ending, len(result.headerLines) > 0); reason != nil {
						refuse(reason)
					}
					headerBytes += len(line)
					if headerBytes > maxStrictHeaderBlock {
						refuse(&refuseHeaderBlockTooLong)
					}
				}
				if headerBytes <= maxStrictHeaderBlock {
					result.headerLines = append(result.headerLines, line)
				}
			}
		} else {
			if options.strict && len(line) > maxArticleLineOctets {
				refuse(&refuseBodyLineTooLong)
			}
			result.bodyLines++
			if writeErr := write(line + "\r\n"); writeErr != nil {
				return cleanup(writeErr)
			}
		}
		if !options.progress(result.wireBytes, len(raw)) {
			result.closed = true
			return cleanup(nil)
		}
	}
	if inHeaders {
		if options.strict {
			refuse(&refuseNoSeparator)
		} else {
			for _, header := range result.headerLines {
				if writeErr := write(header + "\r\n"); writeErr != nil {
					return cleanup(writeErr)
				}
			}
		}
	}
	if err := writer.Flush(); err != nil {
		return cleanup(err)
	}
	if err := temporary.Sync(); err != nil {
		return cleanup(err)
	}
	if err := temporary.Close(); err != nil {
		return cleanup(err)
	}
	return result, nil
}

// answerCheck applies check-stage faults and propagation holds to STAT, HEAD,
// BODY and ARTICLE. It reports whether it answered, and whether the session
// stays open.
func (server *Server) answerCheck(sess *session, command, messageID string) (answered, keep bool) {
	sess.checks++
	fault := server.fire(faultEvent{stage: FaultCheck, command: command, messageID: messageID, user: sess.user, ordinal: sess.checks})
	if fault != nil {
		var line string
		switch {
		case fault.Action == ActionStatID && fault.StatID == "none":
			line = "223 0"
		case fault.Action == ActionStatID:
			line = "223 0 <substituted." + messageID + ">"
		default:
			line = fault.replyLine()
		}
		server.postReply(sess, command, messageID, "check", line, false, fault.ID)
		return true, !fault.Close
	}
	if server.hiddenNow(messageID) {
		server.record(sess, command, messageID, "check", "430 No such article", false, 0)
		writeLine(sess.writer, "430 No such article")
		return true, true
	}
	return false, true
}

// strictArticleArgument answers the forms of STAT, HEAD, BODY and ARTICLE a
// strict server refuses before a lookup: no argument, an article number, or
// an argument that is not a message-id. It returns the id to look up.
func strictArticleArgument(sess *session, argument string) (string, string) {
	argument = strings.TrimSpace(argument)
	if argument == "" {
		if !sess.groupSelected {
			return "", "412 No newsgroup selected"
		}
		return "", "420 No current article selected"
	}
	if _, err := strconv.ParseUint(argument, 10, 64); err == nil {
		if !sess.groupSelected {
			return "", "412 No newsgroup selected"
		}
		return "", "423 No article with that number"
	}
	core, ok := parseMessageID(argument)
	if !ok {
		return "", "501 Syntax error in message-id"
	}
	return core, ""
}
