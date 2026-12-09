package nntp

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	secondUsername = "second-user"
	secondPassword = "second-password"
	strict340      = "340 Send article to be posted. End with <CR-LF>.<CR-LF>"
	fixtureDate    = "Thu, 01 Jan 2026 00:00:00 +0000"
)

var fixtureNow = time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)

// fakeClock is the server clock in posting tests. Unless manual, a wait
// passes at once and moves the clock by its length; a manual clock holds
// every wait until Advance passes its deadline, and reports each wait on
// waiting.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	manual  bool
	waiters []fakeWaiter
	waiting chan time.Duration
}

type fakeWaiter struct {
	deadline time.Time
	channel  chan time.Time
}

func newFakeClock(manual bool) *fakeClock {
	return &fakeClock{now: fixtureNow, manual: manual, waiting: make(chan time.Duration, 64)}
}

func (clock *fakeClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}

func (clock *fakeClock) After(duration time.Duration) <-chan time.Time {
	channel := make(chan time.Time, 1)
	clock.mu.Lock()
	if !clock.manual {
		clock.now = clock.now.Add(duration)
		channel <- clock.now
		clock.mu.Unlock()
		return channel
	}
	clock.waiters = append(clock.waiters, fakeWaiter{deadline: clock.now.Add(duration), channel: channel})
	clock.mu.Unlock()
	clock.waiting <- duration
	return channel
}

func (clock *fakeClock) Advance(duration time.Duration) {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.now = clock.now.Add(duration)
	kept := clock.waiters[:0]
	for _, waiter := range clock.waiters {
		if waiter.deadline.After(clock.now) {
			kept = append(kept, waiter)
			continue
		}
		waiter.channel <- clock.now
	}
	clock.waiters = kept
}

func (clock *fakeClock) elapsed() time.Duration {
	return clock.Now().Sub(fixtureNow)
}

func startPostingServer(t *testing.T, posting PostingConfig, clock *fakeClock) *Server {
	t.Helper()
	server := startFixtureServer(t, Config{
		DataDir:           t.TempDir(),
		ListenAddr:        "127.0.0.1:0",
		Credentials:       Credentials{Username: fixtureUsername, Password: fixturePassword},
		Accounts:          []Credentials{{Username: secondUsername, Password: secondPassword}},
		EnableTestControl: true,
		Posting:           posting,
	})
	server.setClock(clock)
	return server
}

func strictServer(t *testing.T, posting PostingConfig) (*Server, net.Conn) {
	t.Helper()
	posting.Mode = PostingStrict
	server := startPostingServer(t, posting, newFakeClock(false))
	client := dialFixtureClient(t, server.PlaintextAddr())
	authenticateFixtureClient(t, client)
	return server, client
}

// dialGreeting connects and returns the greeting, whatever it is.
func dialGreeting(t *testing.T, address string) (net.Conn, string) {
	t.Helper()
	connection, err := net.DialTimeout("tcp", address, 2*time.Second)
	if err != nil {
		t.Fatalf("dial server: %v", err)
	}
	t.Cleanup(func() { _ = connection.Close() })
	client := &fixtureConnection{Conn: connection, reader: bufio.NewReader(connection)}
	return client, readClientLine(t, client)
}

func login(t *testing.T, client net.Conn, username, password string) string {
	t.Helper()
	writeClientLine(t, client, "AUTHINFO USER "+username)
	expectClientLine(t, client, "381 Password required")
	writeClientLine(t, client, "AUTHINFO PASS "+password)
	return readClientLine(t, client)
}

// expectClosed reads until the server closes the connection, failing on any
// further reply line.
func expectClosed(t *testing.T, client net.Conn) {
	t.Helper()
	fixture := client.(*fixtureConnection)
	line, err := fixture.reader.ReadString('\n')
	if err == nil {
		t.Fatalf("connection still open, read %q", strings.TrimRight(line, "\r\n"))
	}
	var netErr net.Error
	if !errors.Is(err, io.EOF) && !errors.As(err, &netErr) && !strings.Contains(err.Error(), "reset") {
		t.Fatalf("unexpected read error: %v", err)
	}
}

// expectAlive proves the session still parses commands.
func expectAlive(t *testing.T, client net.Conn) {
	t.Helper()
	writeClientLine(t, client, "DATE")
	if line := readClientLine(t, client); !strings.HasPrefix(line, "111 ") {
		t.Fatalf("next command answered %q, want 111", line)
	}
}

func strictArticle(messageID string) []string {
	return []string{
		"From: Fixture Poster <poster@example.test>",
		"Newsgroups: alt.binaries.test",
		"Subject: fixture post",
		"Message-ID: <" + messageID + ">",
		"Date: " + fixtureDate,
		"",
		"body line",
	}
}

// sendArticle writes the lines and the terminator.
func sendArticle(t *testing.T, client net.Conn, lines []string) {
	t.Helper()
	for _, line := range lines {
		writeClientLine(t, client, line)
	}
	writeClientLine(t, client, ".")
}

func strictPost(t *testing.T, client net.Conn, lines []string) string {
	t.Helper()
	writeClientLine(t, client, "POST")
	expectClientLine(t, client, strict340)
	sendArticle(t, client, lines)
	return readClientLine(t, client)
}

func compatPost(t *testing.T, client net.Conn, messageID string) string {
	t.Helper()
	writeClientLine(t, client, "POST")
	expectClientLine(t, client, "340 Send article, end with .")
	sendArticle(t, client, []string{"Message-ID: <" + messageID + ">", "", "one"})
	return readClientLine(t, client)
}

func control(t *testing.T, client net.Conn, line string) string {
	t.Helper()
	writeClientLine(t, client, line)
	reply := readClientLine(t, client)
	if !strings.HasPrefix(reply, "290 ") {
		t.Fatalf("%s answered %q", line, reply)
	}
	return reply
}

func replaceLine(lines []string, prefix, replacement string) []string {
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.HasPrefix(line, prefix) {
			if replacement != "" {
				out = append(out, replacement)
			}
			continue
		}
		out = append(out, line)
	}
	return out
}

func insertHeader(lines []string, header string) []string {
	return append([]string{header}, lines...)
}

func TestStrictRefusals(t *testing.T) {
	longID := "<" + strings.Repeat("a", 250) + "@example.test>"
	cases := []struct {
		name    string
		posting PostingConfig
		lines   func(id string) []string
		raw     string
		reply   string
		reason  string
	}{
		{name: "missing from", lines: func(id string) []string { return replaceLine(strictArticle(id), "From:", "") }, reply: "441 Missing From header", reason: "missing_from"},
		{name: "empty from", lines: func(id string) []string { return replaceLine(strictArticle(id), "From:", "From:") }, reply: "441 Missing From header", reason: "missing_from"},
		{name: "missing newsgroups", lines: func(id string) []string { return replaceLine(strictArticle(id), "Newsgroups:", "") }, reply: "441 Missing Newsgroups header", reason: "missing_newsgroups"},
		{name: "empty newsgroups", lines: func(id string) []string { return replaceLine(strictArticle(id), "Newsgroups:", "Newsgroups: ") }, reply: "441 Missing Newsgroups header", reason: "missing_newsgroups"},
		{name: "missing subject", lines: func(id string) []string { return replaceLine(strictArticle(id), "Subject:", "") }, reply: "441 Missing Subject header", reason: "missing_subject"},
		{name: "empty subject", lines: func(id string) []string { return replaceLine(strictArticle(id), "Subject:", "Subject:") }, reply: "441 Missing Subject header", reason: "missing_subject"},
		{name: "malformed from", lines: func(id string) []string { return replaceLine(strictArticle(id), "From:", "From: not an address") }, reply: "441 Malformed From header", reason: "malformed_from"},
		{name: "invalid newsgroup", lines: func(id string) []string {
			return replaceLine(strictArticle(id), "Newsgroups:", "Newsgroups: alt..binaries")
		}, reply: "441 Invalid newsgroup name", reason: "invalid_newsgroup"},
		{name: "unknown newsgroup", posting: PostingConfig{Groups: []string{"alt.binaries.test"}}, lines: func(id string) []string {
			return replaceLine(strictArticle(id), "Newsgroups:", "Newsgroups: alt.binaries.other")
		}, reply: "441 Unknown newsgroup", reason: "unknown_newsgroup"},
		{name: "crosspost limit", posting: PostingConfig{MaxGroups: 1}, lines: func(id string) []string {
			return replaceLine(strictArticle(id), "Newsgroups:", "Newsgroups: alt.binaries.test,alt.binaries.other")
		}, reply: "441 Too many newsgroups", reason: "too_many_newsgroups"},
		{name: "message-id without brackets", lines: func(id string) []string {
			return replaceLine(strictArticle(id), "Message-ID:", "Message-ID: "+id)
		}, reply: "441 Malformed Message-ID", reason: "malformed_message_id"},
		{name: "message-id with no domain", lines: func(id string) []string {
			return replaceLine(strictArticle(id), "Message-ID:", "Message-ID: <no-domain>")
		}, reply: "441 Malformed Message-ID", reason: "malformed_message_id"},
		{name: "message-id over 250 octets", lines: func(id string) []string {
			return replaceLine(strictArticle(id), "Message-ID:", "Message-ID: "+longID)
		}, reply: "441 Malformed Message-ID", reason: "malformed_message_id"},
		{name: "header line over 998 octets", lines: func(id string) []string {
			return insertHeader(strictArticle(id), "X-Long: "+strings.Repeat("x", 991))
		}, reply: "441 Header line too long", reason: "header_line_too_long"},
		{name: "body line over 998 octets", lines: func(id string) []string {
			return append(strictArticle(id), strings.Repeat("y", 999))
		}, reply: "441 Body line too long", reason: "body_line_too_long"},
		{name: "header with no colon", lines: func(id string) []string { return insertHeader(strictArticle(id), "NoColonHere") }, reply: "441 Malformed header line", reason: "malformed_header"},
		{name: "header with no space", lines: func(id string) []string { return insertHeader(strictArticle(id), "X-Test:value") }, reply: "441 Malformed header line", reason: "malformed_header"},
		{name: "orphan continuation", lines: func(id string) []string { return insertHeader(strictArticle(id), " continued") }, reply: "441 Continuation line with no header", reason: "orphan_continuation"},
		{name: "control byte", lines: func(id string) []string { return insertHeader(strictArticle(id), "X-Test: a\x01b") }, reply: "441 Invalid character in header", reason: "invalid_header_character"},
		{name: "nul", lines: func(id string) []string { return insertHeader(strictArticle(id), "X-Test: a\x00b") }, reply: "441 Invalid character in header", reason: "invalid_header_character"},
		{name: "bare cr", lines: func(id string) []string { return insertHeader(strictArticle(id), "X-Test: a\rb") }, reply: "441 Bare CR or LF in header", reason: "bare_cr_lf_in_header"},
		{name: "bare lf", raw: "X-Test: bare\n", lines: strictArticle, reply: "441 Bare CR or LF in header", reason: "bare_cr_lf_in_header"},
		{name: "no blank line", lines: func(id string) []string { return strictArticle(id)[:5] }, reply: "441 No blank line after headers", reason: "no_header_separator"},
		{name: "empty body", lines: func(id string) []string { return strictArticle(id)[:6] }, reply: "441 Empty article body", reason: "empty_body"},
		{name: "article over the size limit", posting: PostingConfig{MaxArticleBytes: 300}, lines: func(id string) []string {
			return append(strictArticle(id), strings.Repeat("z", 400))
		}, reply: "441 Article too large", reason: "article_too_large"},
		{name: "unparsable date", lines: func(id string) []string { return replaceLine(strictArticle(id), "Date:", "Date: yesterday") }, reply: "441 Malformed Date header", reason: "malformed_date"},
		{name: "date in the future", lines: func(id string) []string {
			return replaceLine(strictArticle(id), "Date:", "Date: Sat, 03 Jan 2026 00:00:00 +0000")
		}, reply: "441 Date header out of range", reason: "date_out_of_range"},
		{name: "date in the past", lines: func(id string) []string {
			return replaceLine(strictArticle(id), "Date:", "Date: Mon, 01 Jan 1990 00:00:00 +0000")
		}, reply: "441 Date header out of range", reason: "date_out_of_range"},
		{name: "narrow date window", posting: PostingConfig{DatePast: time.Hour}, lines: func(id string) []string {
			return replaceLine(strictArticle(id), "Date:", "Date: Wed, 31 Dec 2025 22:00:00 +0000")
		}, reply: "441 Date header out of range", reason: "date_out_of_range"},
		{name: "duplicate subject", lines: func(id string) []string { return insertHeader(strictArticle(id), "Subject: again") }, reply: "441 Duplicate Subject header", reason: "duplicate_header"},
		{name: "duplicate message-id header", lines: func(id string) []string {
			return insertHeader(strictArticle(id), "Message-ID: <other@example.test>")
		}, reply: "441 Duplicate Message-ID header", reason: "duplicate_header"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			server, client := strictServer(t, testCase.posting)
			messageID := "refused@example.test"
			writeClientLine(t, client, "POST")
			expectClientLine(t, client, strict340)
			if testCase.raw != "" {
				if _, err := fmt.Fprint(client, testCase.raw); err != nil {
					t.Fatalf("write raw header: %v", err)
				}
			}
			sendArticle(t, client, testCase.lines(messageID))
			expectClientLine(t, client, testCase.reply)
			expectAlive(t, client)
			writeClientLine(t, client, "STAT <"+messageID+">")
			expectClientLine(t, client, "430 No such article")
			metrics, err := server.PostingMetrics()
			if err != nil {
				t.Fatal(err)
			}
			if metrics.Refused[testCase.reason] != 1 || metrics.Accepted != 0 {
				t.Fatalf("metrics = %+v, want one %s refusal", metrics, testCase.reason)
			}
		})
	}
}

func TestStrictDuplicateMessageID(t *testing.T) {
	server, client := strictServer(t, PostingConfig{})
	expected := "240 <dup@example.test> Article posted"
	if reply := strictPost(t, client, strictArticle("dup@example.test")); reply != expected {
		t.Fatalf("first post = %q", reply)
	}
	if reply := strictPost(t, client, strictArticle("dup@example.test")); reply != "441 Duplicate Message-ID" {
		t.Fatalf("second post = %q", reply)
	}
	expectAlive(t, client)
	metrics, _ := server.PostingMetrics()
	if metrics.Duplicates != 1 || metrics.Accepted != 1 || metrics.Refused["duplicate_message_id"] != 1 {
		t.Fatalf("metrics = %+v", metrics)
	}
}

func TestStrictAcceptsAndStoresTheArticle(t *testing.T) {
	_, client := strictServer(t, PostingConfig{})
	lines := append(strictArticle("stored@example.test"), "..stuffed", ".unstuffed", "Path: ")
	lines = insertHeader(lines, "Path: ")
	lines = insertHeader(lines, "X-Eight-Bit: caf\xc3\xa9")
	if reply := strictPost(t, client, lines); reply != "240 <stored@example.test> Article posted" {
		t.Fatalf("post = %q", reply)
	}
	writeClientLine(t, client, "BODY <stored@example.test>")
	expectClientLine(t, client, "222 0 <stored@example.test>")
	expectClientLine(t, client, "body line")
	expectClientLine(t, client, "..stuffed")
	expectClientLine(t, client, "unstuffed")
	expectClientLine(t, client, "Path: ")
	expectClientLine(t, client, ".")
	writeClientLine(t, client, "HEAD <stored@example.test>")
	expectClientLine(t, client, "221 0 <stored@example.test>")
	head := readClientBody(t, client)
	if head[0] != "X-Eight-Bit: caf\xc3\xa9" || head[1] != "Path: " || len(head) != 8 {
		t.Fatalf("headers changed with injection off: %q", head)
	}
}

func TestStrictGeneratesMessageIDAndDate(t *testing.T) {
	server, client := strictServer(t, PostingConfig{})
	lines := replaceLine(replaceLine(strictArticle("unused@example.test"), "Message-ID:", ""), "Date:", "")
	reply := strictPost(t, client, lines)
	expectedID := fmt.Sprintf("e2e.%d.1@e2e-nntp", server.startedAt.Unix())
	if reply != "240 <"+expectedID+"> Article posted" {
		t.Fatalf("post = %q, want generated id %s", reply, expectedID)
	}
	writeClientLine(t, client, "HEAD <"+expectedID+">")
	expectClientLine(t, client, "221 0 <"+expectedID+">")
	head := strings.Join(readClientBody(t, client), "\n")
	if !strings.Contains(head, "Message-ID: <"+expectedID+">") || !strings.Contains(head, "Date: "+fixtureDate) {
		t.Fatalf("generated headers missing: %q", head)
	}
}

func TestInjectionHeaders(t *testing.T) {
	_, client := strictServer(t, PostingConfig{Inject: true, PathIdentity: "news.example.test"})
	lines := strictArticle("injected@example.test")
	for _, header := range []string{"Path: client.example.test!not-for-mail", "Xref: other.example.test alt.binaries.test:9", "NNTP-Posting-Host: client.example.test", "Injection-Info: client.example.test"} {
		lines = insertHeader(lines, header)
	}
	if reply := strictPost(t, client, lines); reply != "240 <injected@example.test> Article posted" {
		t.Fatalf("post = %q", reply)
	}
	if reply := strictPost(t, client, replaceLine(strictArticle("injected-2@example.test"), "Date:", "")); reply != "240 <injected-2@example.test> Article posted" {
		t.Fatalf("second post = %q", reply)
	}
	writeClientLine(t, client, "HEAD <injected@example.test>")
	expectClientLine(t, client, "221 0 <injected@example.test>")
	head := readClientBody(t, client)
	want := []string{
		"Path: news.example.test!.POSTED!client.example.test!not-for-mail",
		"From: Fixture Poster <poster@example.test>",
		"Newsgroups: alt.binaries.test",
		"Subject: fixture post",
		"Message-ID: <injected@example.test>",
		"Date: " + fixtureDate,
		"Injection-Date: " + fixtureDate,
		"Xref: news.example.test alt.binaries.test:1",
		".",
	}
	if strings.Join(head, "\n") != strings.Join(want, "\n") {
		t.Fatalf("injected headers:\n%s\nwant:\n%s", strings.Join(head, "\n"), strings.Join(want, "\n"))
	}
	writeClientLine(t, client, "HEAD <injected-2@example.test>")
	expectClientLine(t, client, "221 0 <injected-2@example.test>")
	head = readClientBody(t, client)
	if head[0] != "Path: news.example.test!.POSTED!not-for-mail" || head[len(head)-2] != "Xref: news.example.test alt.binaries.test:2" || head[len(head)-4] != "Date: "+fixtureDate {
		t.Fatalf("second injected headers: %q", head)
	}
}

func TestPostingDisabledGreets201AndRefusesPost(t *testing.T) {
	server := startPostingServer(t, PostingConfig{Mode: PostingStrict, PostingDisabled: true}, newFakeClock(false))
	client, greeting := dialGreeting(t, server.PlaintextAddr())
	if greeting != "201 e2e-nntp ready (no posting)" {
		t.Fatalf("greeting = %q", greeting)
	}
	if reply := login(t, client, fixtureUsername, fixturePassword); reply != "281 Authentication accepted" {
		t.Fatalf("login = %q", reply)
	}
	writeClientLine(t, client, "MODE READER")
	expectClientLine(t, client, "201 Posting prohibited")
	writeClientLine(t, client, "CAPABILITIES")
	expectClientLine(t, client, "101 Capability list:")
	for _, line := range readClientBody(t, client) {
		if line == "POST" {
			t.Fatal("CAPABILITIES lists POST while posting is off")
		}
	}
	writeClientLine(t, client, "POST")
	expectClientLine(t, client, "440 Posting not permitted")
	expectAlive(t, client)
}

func TestNoPostUserGets440(t *testing.T) {
	server := startPostingServer(t, PostingConfig{NoPostUsers: []string{secondUsername}}, newFakeClock(false))
	client := dialFixtureClient(t, server.PlaintextAddr())
	if reply := login(t, client, secondUsername, secondPassword); reply != "281 Authentication accepted" {
		t.Fatalf("login = %q", reply)
	}
	writeClientLine(t, client, "POST")
	expectClientLine(t, client, "440 Posting not permitted")
	other := dialFixtureClient(t, server.PlaintextAddr())
	authenticateFixtureClient(t, other)
	if reply := compatPost(t, other, "allowed@example.test"); reply != "240 Article received" {
		t.Fatalf("allowed post = %q", reply)
	}
}

func TestRequireTLSAnswers483OnPlaintext(t *testing.T) {
	server := startPostingServer(t, PostingConfig{RequireTLS: true}, newFakeClock(false))
	client := dialFixtureClient(t, server.PlaintextAddr())
	writeClientLine(t, client, "AUTHINFO USER "+fixtureUsername)
	expectClientLine(t, client, "483 Encryption required")
	writeClientLine(t, client, "POST")
	expectClientLine(t, client, "483 Encryption required")
	expectAlive(t, client)
}

func TestStrictCapabilitiesAndCommandHygiene(t *testing.T) {
	server := startPostingServer(t, PostingConfig{Mode: PostingStrict, IHave: true}, newFakeClock(false))
	client := dialFixtureClient(t, server.PlaintextAddr())
	writeClientLine(t, client, "CAPABILITIES")
	expectClientLine(t, client, "101 Capability list:")
	before := strings.Join(readClientBody(t, client), ",")
	if before != "VERSION 2,IMPLEMENTATION e2e-nntp,AUTHINFO USER,POST,IHAVE,." {
		t.Fatalf("capabilities before login = %s", before)
	}
	authenticateFixtureClient(t, client)
	writeClientLine(t, client, "CAPABILITIES")
	expectClientLine(t, client, "101 Capability list:")
	if after := strings.Join(readClientBody(t, client), ","); after != "VERSION 2,IMPLEMENTATION e2e-nntp,POST,IHAVE,." {
		t.Fatalf("capabilities after login = %s", after)
	}
	writeClientLine(t, client, "AUTHINFO USER "+fixtureUsername)
	expectClientLine(t, client, "502 Command unavailable")
	writeClientLine(t, client, "MODE READER")
	expectClientLine(t, client, "200 Posting allowed")
	writeClientLine(t, client, "HELP")
	expectClientLine(t, client, "100 Help text follows")
	readClientBody(t, client)
	writeClientLine(t, client, "FROBNICATE")
	expectClientLine(t, client, "500 Unknown command")
	writeClientLine(t, client, "POST extra")
	expectClientLine(t, client, "501 POST takes no arguments")
	writeClientLine(t, client, "STAT")
	expectClientLine(t, client, "412 No newsgroup selected")
	writeClientLine(t, client, "STAT 12")
	expectClientLine(t, client, "412 No newsgroup selected")
	writeClientLine(t, client, "GROUP alt.binaries.test")
	expectClientLine(t, client, "211 0 1 0 alt.binaries.test")
	writeClientLine(t, client, "HEAD")
	expectClientLine(t, client, "420 No current article selected")
	writeClientLine(t, client, "ARTICLE 12")
	expectClientLine(t, client, "423 No article with that number")
	writeClientLine(t, client, "BODY not-an-id")
	expectClientLine(t, client, "501 Syntax error in message-id")

	// 512 octets including CRLF is the longest command line.
	writeClientLine(t, client, "XLONG "+strings.Repeat("a", 512-2-6))
	expectClientLine(t, client, "500 Unknown command")
	writeClientLine(t, client, "XLONG "+strings.Repeat("a", 512-2-5))
	expectClientLine(t, client, "501 Command line too long")
	expectAlive(t, client)
}

func TestCompatKeepsLongCommandLines(t *testing.T) {
	server := startPostingServer(t, PostingConfig{}, newFakeClock(false))
	client := dialFixtureClient(t, server.PlaintextAddr())
	writeClientLine(t, client, "XLONG "+strings.Repeat("a", 1000))
	expectClientLine(t, client, "500 Unknown command")
	writeClientLine(t, client, "CAPABILITIES")
	expectClientLine(t, client, "101 Capability list:")
	if capabilities := strings.Join(readClientBody(t, client), ","); capabilities != "VERSION 2,AUTHINFO USER,READER,POST,." {
		t.Fatalf("compat capabilities = %s", capabilities)
	}
}

func TestStrictHeaderLineLimitIs998Octets(t *testing.T) {
	_, client := strictServer(t, PostingConfig{})
	exact := "X-Long: " + strings.Repeat("x", 998-8)
	if reply := strictPost(t, client, insertHeader(strictArticle("exact@example.test"), exact)); reply != "240 <exact@example.test> Article posted" {
		t.Fatalf("998-octet header = %q", reply)
	}
	if reply := strictPost(t, client, append(strictArticle("body-exact@example.test"), strings.Repeat("b", 998))); reply != "240 <body-exact@example.test> Article posted" {
		t.Fatalf("998-octet body line = %q", reply)
	}
	if reply := strictPost(t, client, insertHeader(strictArticle("over@example.test"), exact+"x")); reply != "441 Header line too long" {
		t.Fatalf("999-octet header = %q", reply)
	}
}

func TestIHave(t *testing.T) {
	server := startPostingServer(t, PostingConfig{Mode: PostingStrict}, newFakeClock(false))
	client := dialFixtureClient(t, server.PlaintextAddr())
	authenticateFixtureClient(t, client)
	writeClientLine(t, client, "IHAVE <transfer@example.test>")
	expectClientLine(t, client, "500 Unknown command")
	control(t, client, "POSTING ihave=on")

	writeClientLine(t, client, "IHAVE <transfer@example.test>")
	expectClientLine(t, client, "335 Send it; end with <CR-LF>.<CR-LF>")
	sendArticle(t, client, strictArticle("transfer@example.test"))
	expectClientLine(t, client, "235 Article transferred OK")

	writeClientLine(t, client, "IHAVE <transfer@example.test>")
	expectClientLine(t, client, "435 Duplicate")

	writeClientLine(t, client, "IHAVE <offered@example.test>")
	expectClientLine(t, client, "335 Send it; end with <CR-LF>.<CR-LF>")
	sendArticle(t, client, strictArticle("different@example.test"))
	expectClientLine(t, client, "437 Message-ID does not match IHAVE")

	writeClientLine(t, client, "IHAVE <nofrom@example.test>")
	expectClientLine(t, client, "335 Send it; end with <CR-LF>.<CR-LF>")
	sendArticle(t, client, replaceLine(strictArticle("nofrom@example.test"), "From:", ""))
	expectClientLine(t, client, "437 Missing From header")

	writeClientLine(t, client, "IHAVE <noid@example.test>")
	expectClientLine(t, client, "335 Send it; end with <CR-LF>.<CR-LF>")
	sendArticle(t, client, replaceLine(strictArticle("noid@example.test"), "Message-ID:", ""))
	expectClientLine(t, client, "437 Missing Message-ID header")

	writeClientLine(t, client, "IHAVE no-brackets")
	expectClientLine(t, client, "501 Syntax error in message-id")

	control(t, client, "FAULT ADD reply reply=436")
	writeClientLine(t, client, "IHAVE <later@example.test>")
	expectClientLine(t, client, "335 Send it; end with <CR-LF>.<CR-LF>")
	sendArticle(t, client, strictArticle("later@example.test"))
	expectClientLine(t, client, "436 Transfer not possible; try again later")
	writeClientLine(t, client, "STAT <later@example.test>")
	expectClientLine(t, client, "430 No such article")

	control(t, client, "POSTING posting=off")
	writeClientLine(t, client, "IHAVE <denied@example.test>")
	expectClientLine(t, client, "502 Transfer permission denied")
	expectAlive(t, client)

	metrics, _ := server.PostingMetrics()
	if metrics.IHaveCommands != 8 || metrics.Sent335 != 5 || metrics.Accepted != 1 {
		t.Fatalf("metrics = %+v", metrics)
	}
}

func TestPostingControlReadsBackAndRestores(t *testing.T) {
	server := startPostingServer(t, PostingConfig{}, newFakeClock(false))
	client := dialFixtureClient(t, server.PlaintextAddr())
	authenticateFixtureClient(t, client)
	compat := "290 mode=compat,inject=off,path=e2e-nntp,groups=,max_bytes=0,max_groups=0,date_future=24h0m0s,date_past=262800h0m0s,posting=on,no_post_users=,require_tls=off,ihave=off,rate=0,user_rate=0,peers=,peer_delay=0s"
	if reply := control(t, client, "POSTING"); reply != compat {
		t.Fatalf("POSTING = %q", reply)
	}
	strict := control(t, client, "POSTING mode=strict,groups=alt.binaries.test;alt.test,date_past=off,max_groups=2")
	if !strings.HasPrefix(strict, "290 mode=strict,") || !strings.Contains(strict, "groups=alt.binaries.test;alt.test") || !strings.Contains(strict, "date_past=off") {
		t.Fatalf("POSTING after change = %q", strict)
	}
	writeClientLine(t, client, "POSTING mode=loud")
	if reply := readClientLine(t, client); !strings.HasPrefix(reply, "501 Invalid posting configuration") {
		t.Fatalf("bad mode = %q", reply)
	}
	if reply := control(t, client, "POSTING default"); reply != compat {
		t.Fatalf("POSTING default = %q", reply)
	}
	control(t, client, "POSTING mode=strict")
	control(t, client, "RESET")
	if reply := control(t, client, "POSTING"); reply != compat {
		t.Fatalf("POSTING after RESET = %q", reply)
	}
}

func TestParsePosting(t *testing.T) {
	config, err := ParsePosting("mode=strict,inject=on,path=news.example.test,groups=a.b;c.d,max_bytes=10,max_groups=2,date_future=1h,date_past=off,posting=off,no_post_users=x;y,require_tls=on,ihave=on,rate=5,user_rate=6,peers=127.0.0.1:1190;localhost:1191,peer_delay=2s")
	if err != nil {
		t.Fatal(err)
	}
	if config.String() != "mode=strict,inject=on,path=news.example.test,groups=a.b;c.d,max_bytes=10,max_groups=2,date_future=1h0m0s,date_past=off,posting=off,no_post_users=x;y,require_tls=on,ihave=on,rate=5,user_rate=6,peers=127.0.0.1:1190;localhost:1191,peer_delay=2s" {
		t.Fatalf("round trip = %s", config.String())
	}
	reparsed, err := ParsePosting(config.String())
	if err != nil || reparsed.String() != config.String() {
		t.Fatalf("reparse = %s (%v)", reparsed.String(), err)
	}
	for _, bad := range []string{"mode=loud", "groups=a..b", "max_bytes=-1", "nonsense", "path=bad path", "peers=news.example.test:119", "peers=127.0.0.1", "peer_delay=-1s"} {
		if _, err := ParsePosting(bad); err == nil {
			t.Fatalf("ParsePosting(%q) accepted", bad)
		}
	}
	if config, err := ParsePosting(""); err != nil || config.String() != (PostingConfig{}).String() {
		t.Fatalf("empty posting = %+v (%v)", config, err)
	}
}

func TestPostingMetricsAndEvents(t *testing.T) {
	server, client := strictServer(t, PostingConfig{})
	strictPost(t, client, strictArticle("first@example.test"))
	strictPost(t, client, replaceLine(strictArticle("second@example.test"), "From:", ""))
	writeClientLine(t, client, "METRICS POSTING")
	reply := readClientLine(t, client)
	var metrics PostingMetrics
	if err := json.Unmarshal([]byte(strings.TrimPrefix(reply, "290 ")), &metrics); err != nil {
		t.Fatalf("decode %q: %v", reply, err)
	}
	if metrics.PostCommands != 2 || metrics.Sent340 != 2 || metrics.Accepted != 1 || metrics.Stored != 1 || metrics.Refused["missing_from"] != 1 || metrics.BytesReceived == 0 {
		t.Fatalf("metrics = %+v", metrics)
	}
	whole, err := server.Metrics()
	if err != nil || whole.Posting.Accepted != 1 {
		t.Fatalf("Metrics().Posting = %+v (%v)", whole.Posting, err)
	}

	writeClientLine(t, client, "EVENTS 2")
	expectClientLine(t, client, "290 2 posting events follow")
	events := readClientBody(t, client)
	if len(events) != 3 {
		t.Fatalf("events = %q", events)
	}
	if !strings.Contains(events[0], `id="first@example.test" stage=reply stored=true fault=0 reply="240 <first@example.test> Article posted"`) ||
		!strings.Contains(events[0], `user="fixture-user" cmd=POST`) || !strings.Contains(events[0], "time=2026-01-01T00:00:00Z") {
		t.Fatalf("first event = %q", events[0])
	}
	if !strings.Contains(events[1], `id="second@example.test" stage=reply stored=false fault=0 reply="441 Missing From header"`) {
		t.Fatalf("second event = %q", events[1])
	}
	writeClientLine(t, client, "EVENTS 0")
	expectClientLine(t, client, eventsUsage)

	control(t, client, "METRICS RESET")
	writeClientLine(t, client, "EVENTS")
	expectClientLine(t, client, "290 0 posting events follow")
	expectClientLine(t, client, ".")
	if metrics, _ := server.PostingMetrics(); metrics.PostCommands != 0 || len(metrics.Refused) != 0 {
		t.Fatalf("metrics after reset = %+v", metrics)
	}
}

func TestEventLogIsBounded(t *testing.T) {
	log := newEventLog()
	for index := 0; index < postingEventLimit+10; index++ {
		log.add(PostingEvent{Stage: fmt.Sprint(index)})
	}
	events, _ := log.last(0)
	if len(events) != postingEventLimit || events[0].Stage != "10" || events[len(events)-1].Sequence != postingEventLimit+10 {
		t.Fatalf("events kept = %d, first %q", len(events), events[0].Stage)
	}
	last, _ := log.last(3)
	if len(last) != 3 || last[2].Stage != fmt.Sprint(postingEventLimit+9) {
		t.Fatalf("last 3 = %+v", last)
	}
}

func TestPostingGoControlNeedsTestControl(t *testing.T) {
	server := startFixtureServer(t, Config{DataDir: t.TempDir(), ListenAddr: "127.0.0.1:0", Credentials: Credentials{Username: fixtureUsername, Password: fixturePassword}})
	checks := []error{
		server.SetPosting(PostingConfig{}),
		server.ResetPosting(),
		server.SetGreetingLimit(1, 502, "full"),
	}
	_, err := server.AddFault(Fault{Stage: FaultReply, Action: ActionReply, Code: 441})
	checks = append(checks, err)
	_, err = server.Faults()
	checks = append(checks, err)
	_, _, err = server.PostingEvents(1)
	checks = append(checks, err)
	_, err = server.PostingMetrics()
	checks = append(checks, err)
	for index, err := range checks {
		if !errors.Is(err, ErrTestControlDisabled) {
			t.Fatalf("check %d = %v", index, err)
		}
	}
	client := dialFixtureClient(t, server.PlaintextAddr())
	authenticateFixtureClient(t, client)
	for _, command := range []string{"POSTING", "FAULT LIST", "LIMIT", "EVENTS", "RESET"} {
		writeClientLine(t, client, command)
		expectClientLine(t, client, "500 Unknown command")
	}
}
