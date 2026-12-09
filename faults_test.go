package nntp

import (
	"bufio"
	"fmt"
	"math/rand"
	"net"
	"strings"
	"testing"
	"time"
)

// selectorDriver performs one event of a fault stage as user on its
// connection and reports whether the armed fault fired.
type selectorDriver struct {
	fault string
	text  string
	login bool
	event func(t *testing.T, client net.Conn, username, messageID string) bool
}

var selectorDrivers = map[string]selectorDriver{
	"command": {fault: "command reply=400", text: "Command fault", login: true, event: func(t *testing.T, client net.Conn, _, messageID string) bool {
		writeClientLine(t, client, "POST")
		if line := readClientLine(t, client); line == "400 Command fault" {
			return true
		} else if line != "340 Send article, end with ." {
			t.Fatalf("POST answered %q", line)
		}
		sendArticle(t, client, []string{"Message-ID: <" + messageID + ">", "", "one"})
		expectClientLine(t, client, "240 Article received")
		return false
	}},
	"article": {fault: "article action=interject reply=400 then=read", text: "Article fault", login: true, event: func(t *testing.T, client net.Conn, _, messageID string) bool {
		writeClientLine(t, client, "POST")
		expectClientLine(t, client, "340 Send article, end with .")
		sendArticle(t, client, []string{"Message-ID: <" + messageID + ">", "", "one"})
		line := readClientLine(t, client)
		fired := line == "400 Article fault"
		if fired {
			line = readClientLine(t, client)
		}
		if line != "240 Article received" {
			t.Fatalf("article answered %q", line)
		}
		return fired
	}},
	"reply": {fault: "reply family=failed", login: true, event: func(t *testing.T, client net.Conn, _, messageID string) bool {
		switch reply := compatPost(t, client, messageID); reply {
		case "441 Posting failed":
			return true
		case "240 Article received":
			return false
		default:
			t.Fatalf("post answered %q", reply)
			return false
		}
	}},
	"check": {fault: "check reply=412", login: true, event: func(t *testing.T, client net.Conn, _, messageID string) bool {
		compatPost(t, client, messageID)
		writeClientLine(t, client, "STAT <"+messageID+">")
		switch line := readClientLine(t, client); line {
		case "412 No newsgroup selected":
			return true
		case "223 0 <" + messageID + ">":
			return false
		default:
			t.Fatalf("STAT answered %q", line)
			return false
		}
	}},
	"auth": {fault: "auth reply=481", text: "Account locked", event: func(t *testing.T, client net.Conn, username, _ string) bool {
		password := fixturePassword
		if username == secondUsername {
			password = secondPassword
		}
		switch line := login(t, client, username, password); line {
		case "481 Account locked":
			return true
		case "281 Authentication accepted":
			return false
		default:
			t.Fatalf("login answered %q", line)
			return false
		}
	}},
}

// faultCommand arms the driver's fault with the selector options; text= goes
// last because it takes the rest of the line.
func faultCommand(driver selectorDriver, options string) string {
	command := strings.TrimSpace("FAULT ADD " + driver.fault + " " + options)
	if driver.text != "" {
		command += " text=" + driver.text
	}
	return command
}

type selectorEvent struct {
	user string
	id   string
}

func chanceExpectation(seed int64, percent, events int) []bool {
	random := rand.New(rand.NewSource(seed))
	fired := make([]bool, events)
	for index := range fired {
		fired[index] = random.Intn(100) < percent
	}
	return fired
}

// TestFaultSelectors arms each selector on each stage that a client can
// drive, runs a sequence of events, and checks exactly which fired. Sticky
// faults are then cleared by FAULT CLEAR <id> and by RESET.
func TestFaultSelectors(t *testing.T) {
	fixture, second := fixtureUsername, secondUsername
	plain := func(count int) []selectorEvent {
		events := make([]selectorEvent, count)
		for index := range events {
			events[index] = selectorEvent{user: fixture}
		}
		return events
	}
	selectors := []struct {
		name    string
		options string
		events  []selectorEvent
		want    []bool
		sticky  bool
		skip    map[string]bool
	}{
		{name: "once", options: "", events: plain(2), want: []bool{true, false}},
		{name: "next N", options: "count=2", events: plain(3), want: []bool{true, true, false}},
		{name: "sticky", options: "sticky", events: plain(3), want: []bool{true, true, true}, sticky: true},
		{name: "message-id", options: "msgid=target@example.test sticky", sticky: true,
			events: []selectorEvent{{user: fixture}, {user: fixture, id: "target@example.test"}, {user: fixture}},
			want:   []bool{false, true, false}, skip: map[string]bool{"auth": true, "command": true}},
		{name: "kth on a connection", options: "kth=2 sticky", events: plain(3), want: []bool{false, true, false}, sticky: true},
		{name: "user", options: "user=" + second + " sticky", sticky: true,
			events: []selectorEvent{{user: fixture}, {user: second}, {user: fixture}, {user: second}},
			want:   []bool{false, true, false, true}},
		{name: "one in N", options: "every=2 sticky", events: plain(4), want: []bool{false, true, false, true}, sticky: true},
		{name: "seeded chance", options: "chance=50 seed=7 sticky", events: plain(8), want: chanceExpectation(7, 50, 8), sticky: true},
	}
	for stage, driver := range selectorDrivers {
		for _, selector := range selectors {
			if selector.skip[stage] {
				continue
			}
			t.Run(stage+"/"+selector.name, func(t *testing.T) {
				server := startPostingServer(t, PostingConfig{}, newFakeClock(false))
				controlClient := dialFixtureClient(t, server.PlaintextAddr())
				authenticateFixtureClient(t, controlClient)
				armed := control(t, controlClient, faultCommand(driver, selector.options))
				var faultID int
				if _, err := fmt.Sscanf(armed, "290 Fault %d armed", &faultID); err != nil {
					t.Fatalf("armed reply %q: %v", armed, err)
				}
				clients := map[string]net.Conn{}
				client := func(username string) net.Conn {
					if connection, found := clients[username]; found {
						return connection
					}
					connection := dialFixtureClient(t, server.PlaintextAddr())
					if driver.login {
						password := fixturePassword
						if username == second {
							password = secondPassword
						}
						if line := login(t, connection, username, password); line != "281 Authentication accepted" {
							t.Fatalf("login %s = %q", username, line)
						}
					}
					clients[username] = connection
					return connection
				}
				serial := 0
				run := func(event selectorEvent) bool {
					serial++
					messageID := event.id
					if messageID == "" {
						messageID = fmt.Sprintf("event-%d@example.test", serial)
					}
					return driver.event(t, client(event.user), event.user, messageID)
				}
				for index, event := range selector.events {
					if fired := run(event); fired != selector.want[index] {
						t.Fatalf("event %d (%+v) fired=%t, want %t", index+1, event, fired, selector.want[index])
					}
				}
				if !selector.sticky {
					return
				}
				// Every selector above fires on its last listed event's twin;
				// once cleared, that event no longer fires.
				last := selector.events[len(selector.events)-1]
				control(t, controlClient, fmt.Sprintf("FAULT CLEAR %d", faultID))
				writeClientLine(t, controlClient, "FAULT LIST")
				expectClientLine(t, controlClient, "290 0 faults follow")
				expectClientLine(t, controlClient, ".")
				if run(last) {
					t.Fatal("fault fired after FAULT CLEAR")
				}
				control(t, controlClient, faultCommand(driver, "sticky"))
				control(t, controlClient, "RESET")
				if run(selectorEvent{user: fixture}) {
					t.Fatal("fault fired after RESET")
				}
			})
		}
	}
}

func TestParseFault(t *testing.T) {
	fault, err := ParseFault("reply family=duplicate store=yes msgid=<a@b.test> user=poster kth=3 every=2 sticky close")
	if err != nil {
		t.Fatal(err)
	}
	if fault.Stage != FaultReply || fault.Action != ActionReply || fault.Code != 441 || fault.Text != "Posting failed - duplicate message-id" ||
		!fault.Store || fault.MessageID != "a@b.test" || fault.User != "poster" || fault.Kth != 3 || fault.Every != 2 || !fault.Sticky || !fault.Close {
		t.Fatalf("parsed = %+v", fault)
	}
	fault, err = ParseFault("command reply=502 close text=Too many connections, slow down")
	if err != nil || fault.Text != "Too many connections, slow down" || fault.Count != 1 {
		t.Fatalf("parsed text = %+v (%v)", fault, err)
	}
	for _, bad := range []string{
		"", "nowhere action=reply reply=441", "reply", "reply action=hide never", "command action=stall",
		"article action=interject reply=400", "propagation action=hide", "check action=statid statid=maybe",
		"reply reply=99", "reply reply=441 chance=10", "greeting reply=400 user=someone", "auth reply=481 msgid=x@y.test",
		"reply family=unknown", "reply reply=441 frobnicate", "reply reply=441 count=0",
	} {
		if _, err := ParseFault(bad); err == nil {
			t.Fatalf("ParseFault(%q) accepted", bad)
		}
	}
}

func TestFaultListShowsArmedFaults(t *testing.T) {
	server := startPostingServer(t, PostingConfig{}, newFakeClock(false))
	client := dialFixtureClient(t, server.PlaintextAddr())
	authenticateFixtureClient(t, client)
	control(t, client, "FAULT ADD reply family=toomany store=yes count=2")
	control(t, client, "FAULT ADD check action=statid statid=none msgid=x@example.test sticky")
	writeClientLine(t, client, "FAULT LIST")
	expectClientLine(t, client, "290 2 faults follow")
	expectClientLine(t, client, "id=1 stage=reply action=reply count=2 reply=441 store=yes fired=0 text=Too many connections")
	expectClientLine(t, client, "id=2 stage=check action=statid sticky msgid=x@example.test cmd=STAT statid=none fired=0")
	expectClientLine(t, client, ".")
	control(t, client, "FAULT CLEAR ALL")
	writeClientLine(t, client, "FAULT CLEAR 9")
	expectClientLine(t, client, "290 Fault 9 already absent")
	writeClientLine(t, client, "FAULT ADD reply")
	if line := readClientLine(t, client); !strings.HasPrefix(line, "501 Invalid fault: ") {
		t.Fatalf("bad fault answered %q", line)
	}
}

func TestCommandFaults(t *testing.T) {
	server := startPostingServer(t, PostingConfig{}, newFakeClock(false))
	client := dialFixtureClient(t, server.PlaintextAddr())
	authenticateFixtureClient(t, client)
	control(t, client, "FAULT ADD command reply=440 text=Posting suspended")
	writeClientLine(t, client, "POST")
	expectClientLine(t, client, "440 Posting suspended")
	expectAlive(t, client)

	control(t, client, "FAULT ADD command reply=502 close")
	writeClientLine(t, client, "POST")
	expectClientLine(t, client, "502 Service unavailable")
	expectClosed(t, client)

	client = dialFixtureClient(t, server.PlaintextAddr())
	authenticateFixtureClient(t, client)
	control(t, client, "FAULT ADD command action=drop")
	writeClientLine(t, client, "POST")
	expectClosed(t, client)

	metrics, _ := server.PostingMetrics()
	if metrics.FaultsFired["command_reply"] != 2 || metrics.FaultsFired["command_drop"] != 1 || metrics.Sent340 != 0 {
		t.Fatalf("metrics = %+v", metrics)
	}
}

func TestStallsWaitOnTheClockAndAreReleasedByClear(t *testing.T) {
	clock := newFakeClock(true)
	server := startPostingServer(t, PostingConfig{}, clock)
	controlClient := dialFixtureClient(t, server.PlaintextAddr())
	authenticateFixtureClient(t, controlClient)
	client := dialFixtureClient(t, server.PlaintextAddr())
	authenticateFixtureClient(t, client)

	// A command stall ends when its time passes.
	control(t, controlClient, "FAULT ADD command action=stall delay=1m")
	writeClientLine(t, client, "POST")
	if waited := <-clock.waiting; waited != time.Minute {
		t.Fatalf("stall waited %v", waited)
	}
	clock.Advance(time.Minute)
	expectClientLine(t, client, "340 Send article, end with .")
	sendArticle(t, client, []string{"Message-ID: <stalled-1@example.test>", "", "one"})
	expectClientLine(t, client, "240 Article received")

	// An article stall is released by FAULT CLEAR before its time.
	control(t, controlClient, "FAULT ADD article action=stall delay=1h bytes=10 sticky")
	writeClientLine(t, client, "POST")
	expectClientLine(t, client, "340 Send article, end with .")
	sendArticle(t, client, []string{"Message-ID: <stalled-2@example.test>", "", "one"})
	<-clock.waiting
	control(t, controlClient, "FAULT CLEAR ALL")
	expectClientLine(t, client, "240 Article received")

	// A reply stall is released by RESET, then the article is accepted.
	control(t, controlClient, "FAULT ADD reply action=stall delay=1h")
	writeClientLine(t, client, "POST")
	expectClientLine(t, client, "340 Send article, end with .")
	sendArticle(t, client, []string{"Message-ID: <stalled-3@example.test>", "", "one"})
	<-clock.waiting
	control(t, controlClient, "RESET")
	expectClientLine(t, client, "240 Article received")

	// A reply stall with a reply code stalls, then answers it.
	control(t, controlClient, "FAULT ADD reply action=stall delay=1m reply=441 text=Late refusal")
	writeClientLine(t, client, "POST")
	expectClientLine(t, client, "340 Send article, end with .")
	sendArticle(t, client, []string{"Message-ID: <stalled-4@example.test>", "", "one"})
	<-clock.waiting
	clock.Advance(time.Minute)
	expectClientLine(t, client, "441 Late refusal")
	writeClientLine(t, client, "STAT <stalled-4@example.test>")
	expectClientLine(t, client, "430 No such article")
}

func TestArticleFaults(t *testing.T) {
	server := startPostingServer(t, PostingConfig{}, newFakeClock(false))
	client := dialFixtureClient(t, server.PlaintextAddr())
	authenticateFixtureClient(t, client)

	control(t, client, "FAULT ADD article action=drop bytes=30")
	writeClientLine(t, client, "POST")
	expectClientLine(t, client, "340 Send article, end with .")
	sendArticle(t, client, []string{"Message-ID: <dropped@example.test>", "", "one", "two"})
	expectClosed(t, client)

	client = dialFixtureClient(t, server.PlaintextAddr())
	authenticateFixtureClient(t, client)
	writeClientLine(t, client, "STAT <dropped@example.test>")
	expectClientLine(t, client, "430 No such article")

	control(t, client, "FAULT ADD article action=interject reply=441 then=close text=Stop sending")
	writeClientLine(t, client, "POST")
	expectClientLine(t, client, "340 Send article, end with .")
	expectClientLine(t, client, "441 Stop sending")
	expectClosed(t, client)

	// An id selector on a POST fires once the headers name the article.
	client = dialFixtureClient(t, server.PlaintextAddr())
	authenticateFixtureClient(t, client)
	control(t, client, "FAULT ADD article action=interject reply=400 then=read msgid=chosen@example.test")
	if reply := compatPost(t, client, "other@example.test"); reply != "240 Article received" {
		t.Fatalf("unselected post = %q", reply)
	}
	writeClientLine(t, client, "POST")
	expectClientLine(t, client, "340 Send article, end with .")
	sendArticle(t, client, []string{"Message-ID: <chosen@example.test>", "", "one"})
	expectClientLine(t, client, "400 Service temporarily unavailable")
	expectClientLine(t, client, "240 Article received")
}

func TestReplyFaultsStoredOrNot(t *testing.T) {
	cases := []struct {
		options string
		reply   string
		stored  bool
	}{
		{"family=duplicate", "441 Posting failed - duplicate message-id", false},
		{"family=duplicate store=yes", "441 Posting failed - duplicate message-id", true},
		{"family=rejected", "441 437 Article rejected", false},
		{"family=toomany store=yes", "441 Too many connections", true},
		{"family=failed", "441 Posting failed", false},
		{"reply=436", "436 Transfer not possible; try again later", false},
		{"reply=400 store=yes", "400 Service temporarily unavailable", true},
		{"reply=500", "500 Unknown command", false},
		{"reply=502", "502 Service unavailable", false},
		{"reply=503 store=yes", "503 Program fault", true},
		{"reply=240 text=Article accepted later", "240 Article accepted later", false},
	}
	for _, testCase := range cases {
		t.Run(testCase.options, func(t *testing.T) {
			server := startPostingServer(t, PostingConfig{}, newFakeClock(false))
			client := dialFixtureClient(t, server.PlaintextAddr())
			authenticateFixtureClient(t, client)
			control(t, client, "FAULT ADD reply "+testCase.options)
			if reply := compatPost(t, client, "faulted@example.test"); reply != testCase.reply {
				t.Fatalf("reply = %q, want %q", reply, testCase.reply)
			}
			writeClientLine(t, client, "STAT <faulted@example.test>")
			if testCase.stored {
				expectClientLine(t, client, "223 0 <faulted@example.test>")
			} else {
				expectClientLine(t, client, "430 No such article")
			}
			// The last two events are the faulted reply, then the STAT check.
			events, _, _ := server.PostingEvents(2)
			if len(events) != 2 || events[0].Stored != testCase.stored || events[0].Fault != 1 || events[0].Reply != testCase.reply || events[1].Stage != "check" {
				t.Fatalf("event = %+v", events)
			}
		})
	}
}

func TestReplyFaultFamiliesInStrictMode(t *testing.T) {
	server, client := strictServer(t, PostingConfig{})
	control(t, client, "FAULT ADD reply family=duplicate store=yes")
	if reply := strictPost(t, client, strictArticle("strict-faulted@example.test")); reply != "441 Posting failed - duplicate message-id" {
		t.Fatalf("reply = %q", reply)
	}
	if reply := strictPost(t, client, strictArticle("strict-faulted@example.test")); reply != "441 Duplicate Message-ID" {
		t.Fatalf("retry after a stored refusal = %q", reply)
	}
	// Reply faults fire only for articles that pass validation.
	control(t, client, "FAULT ADD reply family=failed")
	if reply := strictPost(t, client, replaceLine(strictArticle("invalid@example.test"), "From:", "")); reply != "441 Missing From header" {
		t.Fatalf("invalid article = %q", reply)
	}
	faults, _ := server.Faults()
	if len(faults) != 1 {
		t.Fatalf("reply fault spent on an invalid article: %+v", faults)
	}
}

func TestBrokenReplies(t *testing.T) {
	server := startPostingServer(t, PostingConfig{}, newFakeClock(false))
	client := dialFixtureClient(t, server.PlaintextAddr())
	authenticateFixtureClient(t, client)

	control(t, client, "FAULT ADD reply action=malformed store=yes")
	if reply := compatPost(t, client, "malformed@example.test"); reply != "2X0 article posted" {
		t.Fatalf("malformed reply = %q", reply)
	}
	control(t, client, "FAULT ADD reply action=overlong")
	if reply := compatPost(t, client, "overlong@example.test"); reply != "441 "+strings.Repeat("x", 16*1024) {
		t.Fatalf("overlong reply has %d octets", len(reply))
	}
	control(t, client, "FAULT ADD reply action=garbage")
	if reply := compatPost(t, client, "garbage@example.test"); reply != "299 garbage follows" {
		t.Fatalf("garbage reply = %q", reply)
	}
	expectClientLine(t, client, "%%% not a reply")
	expectClientLine(t, client, "\x01\x02 binary noise")
	expectClientLine(t, client, ".")
	writeClientLine(t, client, "STAT <malformed@example.test>")
	expectClientLine(t, client, "223 0 <malformed@example.test>")
	writeClientLine(t, client, "STAT <overlong@example.test>")
	expectClientLine(t, client, "430 No such article")

	// The lost reply: stored, then the connection drops before the 240.
	control(t, client, "FAULT ADD reply action=drop store=yes")
	writeClientLine(t, client, "POST")
	expectClientLine(t, client, "340 Send article, end with .")
	sendArticle(t, client, []string{"Message-ID: <lost-reply@example.test>", "", "one"})
	expectClosed(t, client)
	client = dialFixtureClient(t, server.PlaintextAddr())
	authenticateFixtureClient(t, client)
	writeClientLine(t, client, "STAT <lost-reply@example.test>")
	expectClientLine(t, client, "223 0 <lost-reply@example.test>")
}

func TestPropagationHolds(t *testing.T) {
	clock := newFakeClock(false)
	server := startPostingServer(t, PostingConfig{}, clock)
	client := dialFixtureClient(t, server.PlaintextAddr())
	authenticateFixtureClient(t, client)

	control(t, client, "FAULT ADD propagation action=hide for=30s")
	compatPost(t, client, "slow@example.test")
	writeClientLine(t, client, "STAT <slow@example.test>")
	expectClientLine(t, client, "430 No such article")
	clock.Advance(30 * time.Second)
	writeClientLine(t, client, "STAT <slow@example.test>")
	expectClientLine(t, client, "223 0 <slow@example.test>")

	control(t, client, "FAULT ADD propagation action=hide checks=2")
	compatPost(t, client, "counted@example.test")
	writeClientLine(t, client, "STAT <counted@example.test>")
	expectClientLine(t, client, "430 No such article")
	writeClientLine(t, client, "BODY <counted@example.test>")
	expectClientLine(t, client, "430 No such article")
	writeClientLine(t, client, "HEAD <counted@example.test>")
	expectClientLine(t, client, "221 0 <counted@example.test>")
	readClientBody(t, client)

	control(t, client, "FAULT ADD propagation action=hide never msgid=gone@example.test")
	compatPost(t, client, "gone@example.test")
	clock.Advance(24 * time.Hour)
	for range 3 {
		writeClientLine(t, client, "ARTICLE <gone@example.test>")
		expectClientLine(t, client, "430 No such article")
	}
	control(t, client, "RESET")
	writeClientLine(t, client, "STAT <gone@example.test>")
	expectClientLine(t, client, "223 0 <gone@example.test>")
}

func TestCheckFaults(t *testing.T) {
	server := startPostingServer(t, PostingConfig{}, newFakeClock(false))
	client := dialFixtureClient(t, server.PlaintextAddr())
	authenticateFixtureClient(t, client)
	compatPost(t, client, "checked@example.test")
	cases := []struct {
		fault, command, reply string
	}{
		{"check action=statid statid=other", "STAT", "223 0 <substituted.checked@example.test>"},
		{"check action=statid statid=none", "STAT", "223 0"},
		{"check reply=412 cmd=STAT", "STAT", "412 No newsgroup selected"},
		{"check reply=500 cmd=HEAD", "HEAD", "500 Unknown command"},
		{"check reply=501 cmd=BODY", "BODY", "501 Syntax error"},
		{"check reply=480 cmd=ARTICLE", "ARTICLE", "480 Authentication required"},
		{"check reply=430 count=2", "STAT", "430 No such article"},
	}
	for _, testCase := range cases {
		control(t, client, "FAULT ADD "+testCase.fault)
		writeClientLine(t, client, testCase.command+" <checked@example.test>")
		expectClientLine(t, client, testCase.reply)
	}
	writeClientLine(t, client, "STAT <checked@example.test>")
	expectClientLine(t, client, "430 No such article")
	writeClientLine(t, client, "STAT <checked@example.test>")
	expectClientLine(t, client, "223 0 <checked@example.test>")
	// A command selector leaves other commands alone.
	control(t, client, "FAULT ADD check reply=480 cmd=BODY")
	writeClientLine(t, client, "STAT <checked@example.test>")
	expectClientLine(t, client, "223 0 <checked@example.test>")
}

func TestAuthFaults(t *testing.T) {
	server := startPostingServer(t, PostingConfig{}, newFakeClock(false))
	controlClient := dialFixtureClient(t, server.PlaintextAddr())
	authenticateFixtureClient(t, controlClient)
	control(t, controlClient, "FAULT ADD auth reply=482 user="+secondUsername+" text=Out of sequence")
	control(t, controlClient, "FAULT ADD auth reply=502 count=2 text=Login service down")

	client := dialFixtureClient(t, server.PlaintextAddr())
	if line := login(t, client, secondUsername, secondPassword); line != "482 Out of sequence" {
		t.Fatalf("second user = %q", line)
	}
	for range 2 {
		if line := login(t, client, fixtureUsername, fixturePassword); line != "502 Login service down" {
			t.Fatalf("next logins = %q", line)
		}
	}
	if line := login(t, client, fixtureUsername, fixturePassword); line != "281 Authentication accepted" {
		t.Fatalf("login after the faults = %q", line)
	}
	control(t, controlClient, "FAULT ADD auth reply=481 close")
	other := dialFixtureClient(t, server.PlaintextAddr())
	if line := login(t, other, fixtureUsername, fixturePassword); line != "481 Authentication failed" {
		t.Fatalf("closing fault = %q", line)
	}
	expectClosed(t, other)
}

func TestGreetingFaultsAndLimits(t *testing.T) {
	server := startPostingServer(t, PostingConfig{}, newFakeClock(false))
	controlClient := dialFixtureClient(t, server.PlaintextAddr())
	authenticateFixtureClient(t, controlClient)

	control(t, controlClient, "FAULT ADD greeting reply=400 text=Server busy")
	client, greeting := dialGreeting(t, server.PlaintextAddr())
	if greeting != "400 Server busy" {
		t.Fatalf("greeting = %q", greeting)
	}
	// A refused greeting closes once the first line is not MODE CONTROL.
	writeClientLine(t, client, "QUIT")
	expectClosed(t, client)
	control(t, controlClient, "FAULT ADD greeting reply=502")
	client, greeting = dialGreeting(t, server.PlaintextAddr())
	if greeting != "502 Service unavailable" {
		t.Fatalf("greeting = %q", greeting)
	}
	writeClientLine(t, client, "QUIT")
	expectClosed(t, client)
	control(t, controlClient, "FAULT ADD greeting action=drop")
	connection, err := net.DialTimeout("tcp", server.PlaintextAddr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connection.Close() })
	dropped := &fixtureConnection{Conn: connection, reader: bufio.NewReader(connection)}
	writeClientLine(t, dropped, "QUIT")
	expectClosed(t, dropped)

	// The greeting limit counts every open session that is not a control
	// channel; controlClient here is an ordinary session.
	control(t, controlClient, "LIMIT GREETING n=2 reply=502 text=Too many connections")
	first := dialFixtureClient(t, server.PlaintextAddr())
	keepOpen(t, controlClient, first)
	refused, greeting := dialGreeting(t, server.PlaintextAddr())
	if greeting != "502 Too many connections" {
		t.Fatalf("over the limit = %q", greeting)
	}
	writeClientLine(t, refused, "QUIT")
	expectClosed(t, refused)
	writeClientLine(t, controlClient, "LIMIT")
	expectClientLine(t, controlClient, "290 2 limits follow")
	expectClientLine(t, controlClient, "GREETING n=2 reply=502 text=Too many connections")
	expectClientLine(t, controlClient, "USER off")
	expectClientLine(t, controlClient, ".")
	control(t, controlClient, "LIMIT OFF")
	closeFixtureClient(t, first)
	dialFixtureClient(t, server.PlaintextAddr())
}

func TestUserLimitIsReleasedWhenConnectionsClose(t *testing.T) {
	server := startPostingServer(t, PostingConfig{}, newFakeClock(false))
	controlClient := dialFixtureClient(t, server.PlaintextAddr())
	authenticateFixtureClient(t, controlClient)
	control(t, controlClient, "LIMIT USER n=1 user="+secondUsername+" reply=481 text=Too many connections for this user")

	first := dialFixtureClient(t, server.PlaintextAddr())
	if line := login(t, first, secondUsername, secondPassword); line != "281 Authentication accepted" {
		t.Fatalf("first login = %q", line)
	}
	second := dialFixtureClient(t, server.PlaintextAddr())
	if line := login(t, second, secondUsername, secondPassword); line != "481 Too many connections for this user" {
		t.Fatalf("second login = %q", line)
	}
	expectAlive(t, second)
	// Another user is not limited.
	other := dialFixtureClient(t, server.PlaintextAddr())
	authenticateFixtureClient(t, other)
	keepOpen(t, controlClient, second, other)

	_, changed, _ := server.PostingEvents(1)
	closeFixtureClient(t, first)
	for {
		<-changed
		var events []PostingEvent
		events, changed, _ = server.PostingEvents(1)
		if len(events) == 1 && events[0].Stage == "release" && events[0].User == secondUsername {
			break
		}
	}
	if line := login(t, second, secondUsername, secondPassword); line != "281 Authentication accepted" {
		t.Fatalf("login after release = %q", line)
	}

	control(t, controlClient, "LIMIT USER n=1 reply=502 close")
	third := dialFixtureClient(t, server.PlaintextAddr())
	if line := login(t, third, secondUsername, secondPassword); line != "502 Too many connections for this user" {
		t.Fatalf("closing limit = %q", line)
	}
	expectClosed(t, third)
}

// keepOpen holds idle client connections open until the test ends. An
// unreferenced connection is closed by the garbage collector, which would
// release the server's seat for it mid-test.
func keepOpen(t *testing.T, connections ...net.Conn) {
	t.Cleanup(func() {
		for _, connection := range connections {
			_ = connection.Close()
		}
	})
}

func TestRateLimits(t *testing.T) {
	clock := newFakeClock(false)
	server := startPostingServer(t, PostingConfig{RateBytesPerSecond: 1000}, clock)
	client := dialFixtureClient(t, server.PlaintextAddr())
	authenticateFixtureClient(t, client)
	body := strings.Repeat("r", 998)
	writeClientLine(t, client, "POST")
	expectClientLine(t, client, "340 Send article, end with .")
	sendArticle(t, client, []string{"Message-ID: <paced@example.test>", "", body, body, body})
	expectClientLine(t, client, "240 Article received")
	// The article's lines are 3,036 octets, the terminator 3 more.
	if elapsed := clock.elapsed(); elapsed < 3*time.Second || elapsed > 3100*time.Millisecond {
		t.Fatalf("per-connection rate took %v of server time", elapsed)
	}

	clock = newFakeClock(false)
	server = startPostingServer(t, PostingConfig{UserRateBytesPerSecond: 500}, clock)
	for index := range 2 {
		client := dialFixtureClient(t, server.PlaintextAddr())
		authenticateFixtureClient(t, client)
		writeClientLine(t, client, "POST")
		expectClientLine(t, client, "340 Send article, end with .")
		sendArticle(t, client, []string{fmt.Sprintf("Message-ID: <user-paced-%d@example.test>", index), "", body})
		expectClientLine(t, client, "240 Article received")
	}
	// Two articles of about 1,040 octets share one 500 octet/s budget.
	if elapsed := clock.elapsed(); elapsed < 4*time.Second || elapsed > 4300*time.Millisecond {
		t.Fatalf("per-user rate took %v of server time", elapsed)
	}
}
