package nntp

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// serverClock is the time source for posting faults, date checks and rate
// limits. Tests replace it to advance time without waiting.
type serverClock interface {
	Now() time.Time
	After(time.Duration) <-chan time.Time
}

type realClock struct{}

func (realClock) Now() time.Time                                { return time.Now() }
func (realClock) After(duration time.Duration) <-chan time.Time { return time.After(duration) }

func (server *Server) now() time.Time {
	server.clockMu.RLock()
	defer server.clockMu.RUnlock()
	return server.clock.Now()
}

func (server *Server) setClock(clock serverClock) {
	server.clockMu.Lock()
	server.clock = clock
	server.clockMu.Unlock()
}

// wait blocks for the duration on the server clock. It returns early, with
// true, when a fault clear or reset releases stalls, and with false when the
// server closes.
func (server *Server) wait(duration time.Duration) bool {
	if duration <= 0 {
		return true
	}
	release := server.stallRelease()
	server.clockMu.RLock()
	timer := server.clock.After(duration)
	server.clockMu.RUnlock()
	select {
	case <-timer:
		return true
	case <-release:
		return true
	case <-server.closed:
		return false
	}
}

// postingEventLimit bounds the posting event log.
const postingEventLimit = 1024

// PostingEvent is one posting outcome or fault firing.
type PostingEvent struct {
	Sequence   uint64
	Time       time.Time
	Connection uint64
	User       string
	Command    string
	MessageID  string
	Stage      string
	Reply      string
	Stored     bool
	Fault      int
}

// Line renders the event in the EVENTS control format.
func (event PostingEvent) Line() string {
	command := event.Command
	if command == "" {
		command = "-"
	}
	return fmt.Sprintf("seq=%d time=%s conn=%d user=%s cmd=%s id=%s stage=%s stored=%t fault=%d reply=%s",
		event.Sequence,
		event.Time.UTC().Format(time.RFC3339Nano),
		event.Connection,
		strconv.Quote(event.User),
		command,
		strconv.Quote(event.MessageID),
		event.Stage,
		event.Stored,
		event.Fault,
		strconv.Quote(event.Reply),
	)
}

type eventLog struct {
	mu      sync.Mutex
	ring    []PostingEvent
	next    int
	seq     uint64
	changed chan struct{}
}

func newEventLog() *eventLog {
	return &eventLog{ring: make([]PostingEvent, 0, postingEventLimit), changed: make(chan struct{})}
}

func (log *eventLog) add(event PostingEvent) {
	log.mu.Lock()
	log.seq++
	event.Sequence = log.seq
	if len(log.ring) < postingEventLimit {
		log.ring = append(log.ring, event)
	} else {
		log.ring[log.next] = event
		log.next = (log.next + 1) % postingEventLimit
	}
	close(log.changed)
	log.changed = make(chan struct{})
	log.mu.Unlock()
}

// last returns up to limit events, oldest first, and the channel the next
// append closes.
func (log *eventLog) last(limit int) ([]PostingEvent, <-chan struct{}) {
	log.mu.Lock()
	defer log.mu.Unlock()
	ordered := make([]PostingEvent, 0, len(log.ring))
	ordered = append(ordered, log.ring[log.next:]...)
	ordered = append(ordered, log.ring[:log.next]...)
	if limit > 0 && limit < len(ordered) {
		ordered = ordered[len(ordered)-limit:]
	}
	return ordered, log.changed
}

func (log *eventLog) reset() {
	log.mu.Lock()
	log.ring = log.ring[:0]
	log.next = 0
	close(log.changed)
	log.changed = make(chan struct{})
	log.mu.Unlock()
}

// PostingMetrics counts posting outcomes.
type PostingMetrics struct {
	PostCommands  int64            `json:"post_commands"`
	IHaveCommands int64            `json:"ihave_commands"`
	Sent340       int64            `json:"sent_340"`
	Sent335       int64            `json:"sent_335"`
	Accepted      int64            `json:"accepted"`
	Stored        int64            `json:"stored"`
	Refused       map[string]int64 `json:"refused"`
	FaultsFired   map[string]int64 `json:"faults_fired"`
	BytesReceived int64            `json:"bytes_received"`
	Duplicates    int64            `json:"duplicates"`
}

type postingCounters struct {
	mu      sync.Mutex
	metrics PostingMetrics
}

func (counters *postingCounters) reset() {
	counters.mu.Lock()
	counters.metrics = PostingMetrics{Refused: map[string]int64{}, FaultsFired: map[string]int64{}}
	counters.mu.Unlock()
}

func (counters *postingCounters) update(apply func(*PostingMetrics)) {
	counters.mu.Lock()
	apply(&counters.metrics)
	counters.mu.Unlock()
}

func (counters *postingCounters) snapshot() PostingMetrics {
	counters.mu.Lock()
	defer counters.mu.Unlock()
	snapshot := counters.metrics
	snapshot.Refused = make(map[string]int64, len(counters.metrics.Refused))
	for reason, count := range counters.metrics.Refused {
		snapshot.Refused[reason] = count
	}
	snapshot.FaultsFired = make(map[string]int64, len(counters.metrics.FaultsFired))
	for kind, count := range counters.metrics.FaultsFired {
		snapshot.FaultsFired[kind] = count
	}
	return snapshot
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func quoteIfNeeded(value string) string {
	if value == "" || strings.ContainsAny(value, " \t\"") {
		return strconv.Quote(value)
	}
	return value
}
