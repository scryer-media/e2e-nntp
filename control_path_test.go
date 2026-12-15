package nntp

import (
	"bufio"
	"net"
	"strings"
	"testing"
	"time"
)

const controlReady = "200 Control channel, not counted as a session"

// dialControl opens a test-control channel the way a harness should: it
// sends MODE CONTROL at once, then reads the greeting, whatever it is (none
// when a greeting fault drops it), and the MODE reply.
func dialControl(t *testing.T, address string, expectGreeting string) net.Conn {
	t.Helper()
	connection, err := net.DialTimeout("tcp", address, 2*time.Second)
	if err != nil {
		t.Fatalf("dial server: %v", err)
	}
	t.Cleanup(func() { _ = connection.Close() })
	client := &fixtureConnection{Conn: connection, reader: bufio.NewReader(connection)}
	writeClientLine(t, client, "MODE CONTROL")
	if expectGreeting != "" {
		expectClientLine(t, client, expectGreeting)
	}
	expectClientLine(t, client, controlReady)
	authenticateFixtureClient(t, client)
	return client
}

func TestControlChannelGetsPastStickyGreetingFaults(t *testing.T) {
	server := startPostingServer(t, PostingConfig{}, newFakeClock(false))
	first := dialControl(t, server.PlaintextAddr(), "200 e2e-nntp ready (posting ok)")
	control(t, first, "FAULT ADD greeting reply=502 sticky text=Service closed")

	ordinary, greeting := dialGreeting(t, server.PlaintextAddr())
	if greeting != "502 Service closed" {
		t.Fatalf("greeting = %q", greeting)
	}
	writeClientLine(t, ordinary, "AUTHINFO USER "+fixtureUsername)
	expectClosed(t, ordinary)

	second := dialControl(t, server.PlaintextAddr(), "502 Service closed")
	control(t, second, "FAULT CLEAR ALL")
	control(t, second, "FAULT ADD greeting action=drop sticky")
	third := dialControl(t, server.PlaintextAddr(), "")
	control(t, third, "RESET")
	dialFixtureClient(t, server.PlaintextAddr())
}

func TestControlChannelIsExemptFromAuthFaultsAndLimits(t *testing.T) {
	server := startPostingServer(t, PostingConfig{}, newFakeClock(false))
	controlClient := dialControl(t, server.PlaintextAddr(), "200 e2e-nntp ready (posting ok)")
	control(t, controlClient, "FAULT ADD auth reply=481 sticky text=Locked out")
	dialControl(t, server.PlaintextAddr(), "200 e2e-nntp ready (posting ok)")
	ordinary := dialFixtureClient(t, server.PlaintextAddr())
	if line := login(t, ordinary, fixtureUsername, fixturePassword); line != "481 Locked out" {
		t.Fatalf("ordinary login = %q", line)
	}
	control(t, controlClient, "RESET")

	// Two control channels are open; neither counts toward either limit.
	control(t, controlClient, "LIMIT USER n=1 reply=481 text=One at a time")
	seat := dialFixtureClient(t, server.PlaintextAddr())
	authenticateFixtureClient(t, seat)
	// ordinary and seat are the only sessions that count.
	control(t, controlClient, "LIMIT GREETING n=2 reply=502 text=Full")
	refused, greeting := dialGreeting(t, server.PlaintextAddr())
	if greeting != "502 Full" {
		t.Fatalf("second ordinary greeting = %q", greeting)
	}
	writeClientLine(t, refused, "QUIT")
	expectClosed(t, refused)
	// A control channel is never refused by a limit, and holds no seat.
	late := dialControl(t, server.PlaintextAddr(), "502 Full")
	control(t, late, "LIMIT")
	readClientBody(t, late)
	if line := login(t, ordinary, fixtureUsername, fixturePassword); line != "481 One at a time" {
		t.Fatalf("second ordinary login = %q", line)
	}
	keepOpen(t, ordinary, seat)
}

func TestCommandStageBrokenReplies(t *testing.T) {
	server := startPostingServer(t, PostingConfig{}, newFakeClock(false))
	client := dialFixtureClient(t, server.PlaintextAddr())
	authenticateFixtureClient(t, client)
	control(t, client, "FAULT ADD command action=malformed")
	writeClientLine(t, client, "POST")
	expectClientLine(t, client, "2X0 article posted")
	control(t, client, "FAULT ADD command action=overlong reply=340")
	writeClientLine(t, client, "POST")
	if line := readClientLine(t, client); line != "340 "+strings.Repeat("x", 16*1024) {
		t.Fatalf("overlong reply has %d octets", len(line))
	}
	control(t, client, "FAULT ADD command action=garbage close")
	writeClientLine(t, client, "POST")
	expectClientLine(t, client, "299 garbage follows")
	expectClientLine(t, client, "%%% not a reply")
	expectClientLine(t, client, "\x01\x02 binary noise")
	expectClientLine(t, client, ".")
	expectClosed(t, client)
	metrics, _ := server.PostingMetrics()
	if metrics.Sent340 != 0 || metrics.FaultsFired["command_garbage"] != 1 || metrics.FaultsFired["command_malformed"] != 1 {
		t.Fatalf("metrics = %+v", metrics)
	}
}

func TestResetRestoresStartChaos(t *testing.T) {
	directory := t.TempDir()
	server := startFixtureServer(t, Config{DataDir: directory, ListenAddr: "127.0.0.1:0", Credentials: Credentials{Username: fixtureUsername, Password: fixturePassword}, EnableTestControl: true})
	client := dialFixtureClient(t, server.PlaintextAddr())
	authenticateFixtureClient(t, client)
	compatPost(t, client, "chaos@example.test")
	control(t, client, "CHAOS stat_short=100")
	writeClientLine(t, client, "STAT <chaos@example.test>")
	expectClientLine(t, client, "22")
	control(t, client, "RESET")
	writeClientLine(t, client, "STAT <chaos@example.test>")
	expectClientLine(t, client, "223 0 <chaos@example.test>")
}

func TestArticleChecksAreEvents(t *testing.T) {
	server := startPostingServer(t, PostingConfig{}, newFakeClock(false))
	client := dialFixtureClient(t, server.PlaintextAddr())
	authenticateFixtureClient(t, client)
	compatPost(t, client, "seen@example.test")
	for _, command := range []string{"STAT", "HEAD", "BODY", "ARTICLE"} {
		writeClientLine(t, client, command+" <seen@example.test>")
		readClientLine(t, client)
		if command != "STAT" {
			readClientBody(t, client)
		}
	}
	writeClientLine(t, client, "STAT <absent@example.test>")
	expectClientLine(t, client, "430 No such article")
	events, _, _ := server.PostingEvents(5)
	want := []string{
		`cmd=STAT id="seen@example.test" stage=check stored=false fault=0 reply="223 0 <seen@example.test>"`,
		`cmd=HEAD id="seen@example.test" stage=check stored=false fault=0 reply="221 0 <seen@example.test>"`,
		`cmd=BODY id="seen@example.test" stage=check stored=false fault=0 reply="222 0 <seen@example.test>"`,
		`cmd=ARTICLE id="seen@example.test" stage=check stored=false fault=0 reply="220 0 <seen@example.test>"`,
		`cmd=STAT id="absent@example.test" stage=check stored=false fault=0 reply="430 No such article"`,
	}
	if len(events) != len(want) {
		t.Fatalf("events = %+v", events)
	}
	for index, event := range events {
		if !strings.Contains(event.Line(), want[index]) {
			t.Fatalf("event %d = %q, want %q", index, event.Line(), want[index])
		}
	}
	metrics, _ := server.Metrics()
	if metrics.StatCounts["seen@example.test"] != 1 || metrics.BodyCounts["seen@example.test"] != 1 {
		t.Fatalf("metrics = %+v", metrics)
	}
}
