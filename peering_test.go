package nntp

import (
	"net"
	"strings"
	"testing"
	"time"
)

// awaitEvent waits for the first posting event that matches.
func awaitEvent(t *testing.T, server *Server, match func(PostingEvent) bool) PostingEvent {
	t.Helper()
	for {
		events, changed, err := server.PostingEvents(0)
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range events {
			if match(event) {
				return event
			}
		}
		<-changed
	}
}

func storedByIHave(messageID string) func(PostingEvent) bool {
	return func(event PostingEvent) bool {
		return event.Command == "IHAVE" && event.Stage == "reply" && event.MessageID == messageID
	}
}

func peerOffer(messageID string) func(PostingEvent) bool {
	return func(event PostingEvent) bool {
		return event.Stage == "peer" && event.MessageID == messageID
	}
}

func setPeers(t *testing.T, server *Server, delay time.Duration, peers ...*Server) {
	t.Helper()
	settings, _ := server.PostingSettings()
	settings.Peers = nil
	for _, peer := range peers {
		settings.Peers = append(settings.Peers, peer.PlaintextAddr())
	}
	settings.PeerDelay = delay
	if err := server.SetPosting(settings); err != nil {
		t.Fatal(err)
	}
}

func TestInstancesShareNothingWithoutPeers(t *testing.T) {
	first := startPostingServer(t, PostingConfig{IHave: true}, newFakeClock(false))
	second := startPostingServer(t, PostingConfig{IHave: true}, newFakeClock(false))
	client := dialFixtureClient(t, first.PlaintextAddr())
	authenticateFixtureClient(t, client)
	compatPost(t, client, "alone@example.test")
	other := dialFixtureClient(t, second.PlaintextAddr())
	authenticateFixtureClient(t, other)
	writeClientLine(t, other, "STAT <alone@example.test>")
	expectClientLine(t, other, "430 No such article")
}

func TestPeerReceivesAcceptedArticles(t *testing.T) {
	first := startPostingServer(t, PostingConfig{}, newFakeClock(false))
	second := startPostingServer(t, PostingConfig{IHave: true}, newFakeClock(false))
	setPeers(t, first, 0, second)
	client := dialFixtureClient(t, first.PlaintextAddr())
	authenticateFixtureClient(t, client)
	if reply := compatPost(t, client, "shared@example.test"); reply != "240 Article received" {
		t.Fatalf("post = %q", reply)
	}
	received := awaitEvent(t, second, storedByIHave("shared@example.test"))
	if !received.Stored || received.Reply != "235 Article transferred OK" {
		t.Fatalf("peer event = %+v", received)
	}
	offered := awaitEvent(t, first, peerOffer("shared@example.test"))
	if offered.Reply != second.PlaintextAddr()+" 235 Article transferred OK" {
		t.Fatalf("offer event = %+v", offered)
	}
	other := dialFixtureClient(t, second.PlaintextAddr())
	authenticateFixtureClient(t, other)
	writeClientLine(t, other, "BODY <shared@example.test>")
	expectClientLine(t, other, "222 0 <shared@example.test>")
	expectClientLine(t, other, "one")
	expectClientLine(t, other, ".")

	// A peer that already holds the article answers 435, which ends it.
	compatPost(t, other, "held@example.test")
	compatPost(t, client, "held@example.test")
	duplicate := awaitEvent(t, first, peerOffer("held@example.test"))
	if duplicate.Reply != second.PlaintextAddr()+" 435 Duplicate" {
		t.Fatalf("duplicate offer = %+v", duplicate)
	}
}

func TestPeeringDoesNotOfferBackToTheSender(t *testing.T) {
	first := startPostingServer(t, PostingConfig{IHave: true}, newFakeClock(false))
	second := startPostingServer(t, PostingConfig{IHave: true}, newFakeClock(false))
	setPeers(t, first, 0, second)
	setPeers(t, second, 0, first)
	client := dialFixtureClient(t, first.PlaintextAddr())
	authenticateFixtureClient(t, client)
	compatPost(t, client, "loop@example.test")
	skipped := awaitEvent(t, second, peerOffer("loop@example.test"))
	if skipped.Reply != first.PlaintextAddr()+" skipped: sender" {
		t.Fatalf("second offered back: %+v", skipped)
	}
	awaitEvent(t, first, peerOffer("loop@example.test"))
	events, _, _ := first.PostingEvents(0)
	for _, event := range events {
		if event.Command == "IHAVE" && event.Stage == "reply" {
			t.Fatalf("first received its own article back: %+v", event)
		}
	}
}

func TestPeerDelayWaitsOnTheClockAndDoesNotHoldThePoster(t *testing.T) {
	clock := newFakeClock(true)
	first := startPostingServer(t, PostingConfig{}, clock)
	second := startPostingServer(t, PostingConfig{IHave: true}, newFakeClock(false))
	setPeers(t, first, 5*time.Minute, second)
	client := dialFixtureClient(t, first.PlaintextAddr())
	authenticateFixtureClient(t, client)
	if reply := compatPost(t, client, "later@example.test"); reply != "240 Article received" {
		t.Fatalf("post = %q", reply)
	}
	if waited := <-clock.waiting; waited != 5*time.Minute {
		t.Fatalf("peer delay waited %v", waited)
	}
	other := dialFixtureClient(t, second.PlaintextAddr())
	authenticateFixtureClient(t, other)
	writeClientLine(t, other, "STAT <later@example.test>")
	expectClientLine(t, other, "430 No such article")
	clock.Advance(5 * time.Minute)
	awaitEvent(t, second, storedByIHave("later@example.test"))
	writeClientLine(t, other, "STAT <later@example.test>")
	expectClientLine(t, other, "223 0 <later@example.test>")
}

func TestPropagationFaultHidesOnThePeer(t *testing.T) {
	first := startPostingServer(t, PostingConfig{}, newFakeClock(false))
	second := startPostingServer(t, PostingConfig{IHave: true}, newFakeClock(false))
	setPeers(t, first, 0, second)
	other := dialFixtureClient(t, second.PlaintextAddr())
	authenticateFixtureClient(t, other)
	control(t, other, "FAULT ADD propagation action=hide checks=1")
	client := dialFixtureClient(t, first.PlaintextAddr())
	authenticateFixtureClient(t, client)
	compatPost(t, client, "slow-peer@example.test")
	awaitEvent(t, second, storedByIHave("slow-peer@example.test"))
	writeClientLine(t, other, "STAT <slow-peer@example.test>")
	expectClientLine(t, other, "430 No such article")
	writeClientLine(t, other, "STAT <slow-peer@example.test>")
	expectClientLine(t, other, "223 0 <slow-peer@example.test>")
}

func TestPeerWithoutIHaveIsRecorded(t *testing.T) {
	first := startPostingServer(t, PostingConfig{}, newFakeClock(false))
	second := startPostingServer(t, PostingConfig{}, newFakeClock(false))
	setPeers(t, first, 0, second)
	client := dialFixtureClient(t, first.PlaintextAddr())
	authenticateFixtureClient(t, client)
	compatPost(t, client, "refused-peer@example.test")
	offered := awaitEvent(t, first, peerOffer("refused-peer@example.test"))
	if !strings.HasSuffix(offered.Reply, " 500 Unknown command") {
		t.Fatalf("offer = %+v", offered)
	}
}

func TestResetCancelsDelayedPeerOffers(t *testing.T) {
	clock := newFakeClock(true)
	first := startPostingServer(t, PostingConfig{}, clock)
	second := startPostingServer(t, PostingConfig{IHave: true}, newFakeClock(false))
	setPeers(t, first, 20*time.Second, second)
	client := dialFixtureClient(t, first.PlaintextAddr())
	authenticateFixtureClient(t, client)
	compatPost(t, client, "before-reset@example.test")
	<-clock.waiting
	control(t, client, "RESET")
	// RESET has already ended the offer it cancelled.
	events, _, _ := first.PostingEvents(0)
	cancelled := false
	for _, event := range events {
		if event.Stage == "peer" && event.MessageID == "before-reset@example.test" {
			cancelled = event.Reply == second.PlaintextAddr()+" cancelled: reset"
		}
	}
	if !cancelled {
		t.Fatalf("no cancelled offer in %+v", events)
	}
	clock.Advance(20 * time.Second)

	// Offers scheduled after RESET are delivered as usual.
	setPeers(t, first, 20*time.Second, second)
	compatPost(t, client, "after-reset@example.test")
	<-clock.waiting
	clock.Advance(20 * time.Second)
	awaitEvent(t, second, storedByIHave("after-reset@example.test"))
	other := dialFixtureClient(t, second.PlaintextAddr())
	authenticateFixtureClient(t, other)
	writeClientLine(t, other, "STAT <before-reset@example.test>")
	expectClientLine(t, other, "430 No such article")
	for _, event := range func() []PostingEvent { events, _, _ := second.PostingEvents(0); return events }() {
		if event.MessageID == "before-reset@example.test" && event.Command == "IHAVE" {
			t.Fatalf("peer saw the cancelled offer: %+v", event)
		}
	}
}

func TestResetDropsAnOfferInFlight(t *testing.T) {
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = silent.Close() })
	accepted := make(chan net.Conn, 1)
	go func() {
		connection, err := silent.Accept()
		if err == nil {
			accepted <- connection
		}
	}()
	first := startPostingServer(t, PostingConfig{}, newFakeClock(false))
	settings, _ := first.PostingSettings()
	settings.Peers = []string{silent.Addr().String()}
	if err := first.SetPosting(settings); err != nil {
		t.Fatal(err)
	}
	client := dialFixtureClient(t, first.PlaintextAddr())
	authenticateFixtureClient(t, client)
	compatPost(t, client, "in-flight@example.test")
	held := <-accepted
	t.Cleanup(func() { _ = held.Close() })
	control(t, client, "RESET")
	offered := awaitEvent(t, first, peerOffer("in-flight@example.test"))
	if offered.Reply != silent.Addr().String()+" cancelled: reset" {
		t.Fatalf("offer = %+v", offered)
	}
}

func TestPeerFeedIsExemptFromClientFaultsAndLimits(t *testing.T) {
	first := startPostingServer(t, PostingConfig{}, newFakeClock(false))
	second := startPostingServer(t, PostingConfig{IHave: true}, newFakeClock(false))
	setPeers(t, first, 0, second)
	controlClient := dialControl(t, second.PlaintextAddr(), "200 e2e-nntp ready (posting ok)")
	seat := dialFixtureClient(t, second.PlaintextAddr())
	authenticateFixtureClient(t, seat)
	keepOpen(t, seat)
	control(t, controlClient, "LIMIT USER n=1 reply=481 text=One at a time")
	control(t, controlClient, "LIMIT GREETING n=1 reply=502 text=Full")
	control(t, controlClient, "FAULT ADD greeting reply=502 sticky text=Closed")
	control(t, controlClient, "FAULT ADD auth reply=481 sticky text=Locked out")
	control(t, controlClient, "FAULT ADD command reply=436 sticky text=Try later")

	client := dialFixtureClient(t, first.PlaintextAddr())
	authenticateFixtureClient(t, client)
	compatPost(t, client, "fed@example.test")
	received := awaitEvent(t, second, storedByIHave("fed@example.test"))
	if !received.Stored {
		t.Fatalf("peer event = %+v", received)
	}
	offered := awaitEvent(t, first, peerOffer("fed@example.test"))
	if offered.Reply != second.PlaintextAddr()+" 235 Article transferred OK" {
		t.Fatalf("offer = %+v", offered)
	}
	// The same limits still refuse an ordinary client.
	refused, greeting := dialGreeting(t, second.PlaintextAddr())
	if greeting != "502 Full" {
		t.Fatalf("ordinary greeting = %q", greeting)
	}
	writeClientLine(t, refused, "QUIT")
	expectClosed(t, refused)

	// With the limits off, the greeting fault is what the feed passes.
	control(t, controlClient, "LIMIT OFF")
	compatPost(t, client, "fed-again@example.test")
	if received := awaitEvent(t, second, storedByIHave("fed-again@example.test")); !received.Stored {
		t.Fatalf("peer event = %+v", received)
	}
	refused, greeting = dialGreeting(t, second.PlaintextAddr())
	if greeting != "502 Closed" {
		t.Fatalf("ordinary greeting = %q", greeting)
	}
	writeClientLine(t, refused, "QUIT")
	expectClosed(t, refused)
}

// A propagation fault on the peer still applies: TestPropagationFaultHidesOnThePeer.
func TestPeerFeedIsStillRefusedBySize(t *testing.T) {
	first := startPostingServer(t, PostingConfig{}, newFakeClock(false))
	second := startPostingServer(t, PostingConfig{IHave: true, Mode: PostingStrict, MaxArticleBytes: 64}, newFakeClock(false))
	setPeers(t, first, 0, second)
	client := dialFixtureClient(t, first.PlaintextAddr())
	authenticateFixtureClient(t, client)
	compatPost(t, client, "too-big@example.test")
	offered := awaitEvent(t, first, peerOffer("too-big@example.test"))
	if !strings.HasPrefix(offered.Reply, second.PlaintextAddr()+" 437 ") {
		t.Fatalf("offer = %+v", offered)
	}
}
