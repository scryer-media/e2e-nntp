package nntp

import (
	"errors"
	"fmt"
	"math/rand"
	"strconv"
	"strings"
	"sync"
	"time"
)

// FaultStage is where a posting fault fires.
type FaultStage string

const (
	// FaultGreeting fires when a connection is greeted.
	FaultGreeting FaultStage = "greeting"
	// FaultAuth fires at AUTHINFO PASS.
	FaultAuth FaultStage = "auth"
	// FaultCommand fires at POST or IHAVE, before the 340 or 335.
	FaultCommand FaultStage = "command"
	// FaultArticle fires while the article is read.
	FaultArticle FaultStage = "article"
	// FaultReply fires after the terminator, instead of the normal reply.
	FaultReply FaultStage = "reply"
	// FaultPropagation fires on an accepted article and delays when STAT,
	// HEAD, BODY and ARTICLE find it.
	FaultPropagation FaultStage = "propagation"
	// FaultCheck fires at STAT, HEAD, BODY or ARTICLE.
	FaultCheck FaultStage = "check"
)

// FaultAction is what a fault does when it fires.
type FaultAction string

const (
	ActionReply     FaultAction = "reply"
	ActionStall     FaultAction = "stall"
	ActionDrop      FaultAction = "drop"
	ActionInterject FaultAction = "interject"
	ActionMalformed FaultAction = "malformed"
	ActionOverlong  FaultAction = "overlong"
	ActionGarbage   FaultAction = "garbage"
	ActionHide      FaultAction = "hide"
	ActionStatID    FaultAction = "statid"
)

// Fault is one armed synthetic posting fault. Selectors narrow which events
// it matches; it fires on matches until Count is spent, or for ever when
// Sticky.
type Fault struct {
	ID    int
	Stage FaultStage
	// Selectors. Empty or zero means any.
	Count     int
	Sticky    bool
	MessageID string
	User      string
	Command   string
	Kth       int
	Every     int
	Chance    int
	Seed      int64
	// Action and its options.
	Action  FaultAction
	Code    int
	Text    string
	Close   bool
	Store   bool
	Delay   time.Duration
	Bytes   int64
	Then    string
	Checks  int
	Never   bool
	StatID  string
	Fired   int
	matched int
	random  *rand.Rand
}

// replyFamilies are the 441 texts real servers send after an article.
var replyFamilies = map[string]string{
	"duplicate": "Posting failed - duplicate message-id",
	"rejected":  "437 Article rejected",
	"toomany":   "Too many connections",
	"failed":    "Posting failed",
}

var stageActions = map[FaultStage][]FaultAction{
	FaultGreeting:    {ActionReply, ActionDrop},
	FaultAuth:        {ActionReply, ActionDrop},
	FaultCommand:     {ActionReply, ActionStall, ActionDrop, ActionMalformed, ActionOverlong, ActionGarbage},
	FaultArticle:     {ActionStall, ActionDrop, ActionInterject},
	FaultReply:       {ActionReply, ActionStall, ActionDrop, ActionMalformed, ActionOverlong, ActionGarbage},
	FaultPropagation: {ActionHide},
	FaultCheck:       {ActionReply, ActionStatID},
}

// Validate rejects a fault that cannot fire as armed.
func (fault Fault) Validate() error {
	actions, known := stageActions[fault.Stage]
	if !known {
		return fmt.Errorf("unknown fault stage %q", fault.Stage)
	}
	allowed := false
	for _, action := range actions {
		allowed = allowed || action == fault.Action
	}
	if !allowed {
		return fmt.Errorf("stage %s does not take action %q", fault.Stage, fault.Action)
	}
	if fault.Count < 0 || fault.Kth < 0 || fault.Every < 0 || fault.Bytes < 0 || fault.Checks < 0 || fault.Delay < 0 {
		return errors.New("fault counts and durations must not be negative")
	}
	if fault.Chance < 0 || fault.Chance > 100 {
		return errors.New("chance must be between 0 and 100")
	}
	if fault.Chance > 0 && fault.Seed == 0 {
		return errors.New("chance needs a seed")
	}
	needsCode := fault.Action == ActionReply || fault.Action == ActionInterject
	if needsCode && (fault.Code < 100 || fault.Code > 599) {
		return errors.New("a reply fault needs reply=<code> between 100 and 599")
	}
	if fault.Action == ActionStall && fault.Delay == 0 {
		return errors.New("a stall needs delay=<duration>")
	}
	if fault.Action == ActionInterject && fault.Then != "read" && fault.Then != "close" {
		return errors.New("interject needs then=read or then=close")
	}
	if fault.Action == ActionHide && fault.Delay == 0 && fault.Checks == 0 && !fault.Never {
		return errors.New("hide needs for=<duration>, checks=<n> or never")
	}
	if fault.Action == ActionStatID && (fault.StatID != "other" && fault.StatID != "none" || fault.Command != "STAT") {
		return errors.New("statid needs statid=other or statid=none, on STAT")
	}
	if fault.MessageID != "" && (fault.Stage == FaultGreeting || fault.Stage == FaultAuth) {
		return errors.New("id selects posts and checks only")
	}
	if fault.User != "" && fault.Stage == FaultGreeting {
		return errors.New("the greeting has no user")
	}
	return nil
}

// Line renders the fault in the FAULT LIST format.
func (fault Fault) Line() string {
	parts := []string{"id=" + strconv.Itoa(fault.ID), "stage=" + string(fault.Stage), "action=" + string(fault.Action)}
	if fault.Sticky {
		parts = append(parts, "sticky")
	} else {
		parts = append(parts, "count="+strconv.Itoa(fault.Count))
	}
	add := func(name, value string, set bool) {
		if set {
			parts = append(parts, name+"="+value)
		}
	}
	add("msgid", fault.MessageID, fault.MessageID != "")
	add("user", fault.User, fault.User != "")
	add("cmd", fault.Command, fault.Command != "")
	add("kth", strconv.Itoa(fault.Kth), fault.Kth > 0)
	add("every", strconv.Itoa(fault.Every), fault.Every > 0)
	add("chance", strconv.Itoa(fault.Chance), fault.Chance > 0)
	add("seed", strconv.FormatInt(fault.Seed, 10), fault.Chance > 0)
	add("reply", strconv.Itoa(fault.Code), fault.Code > 0)
	add("delay", fault.Delay.String(), fault.Delay > 0 && fault.Action != ActionHide)
	add("for", fault.Delay.String(), fault.Delay > 0 && fault.Action == ActionHide)
	add("bytes", strconv.FormatInt(fault.Bytes, 10), fault.Bytes > 0)
	add("then", fault.Then, fault.Then != "")
	add("checks", strconv.Itoa(fault.Checks), fault.Checks > 0)
	add("statid", fault.StatID, fault.StatID != "")
	if fault.Never {
		parts = append(parts, "never")
	}
	if fault.Close {
		parts = append(parts, "close")
	}
	if fault.Stage == FaultReply {
		parts = append(parts, "store="+yesNo(fault.Store))
	}
	parts = append(parts, "fired="+strconv.Itoa(fault.Fired))
	if fault.Text != "" {
		parts = append(parts, "text="+fault.Text)
	}
	return strings.Join(parts, " ")
}

func yesNo(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}

// ParseFault parses the arguments of FAULT ADD: the stage, then key=value
// options and flags separated by spaces. text= takes the rest of the line.
func ParseFault(value string) (Fault, error) {
	value = strings.TrimSpace(value)
	text := ""
	if index := strings.Index(value, "text="); index >= 0 && (index == 0 || value[index-1] == ' ') {
		text = value[index+len("text="):]
		value = strings.TrimSpace(value[:index])
	}
	fields := strings.Fields(value)
	if len(fields) == 0 {
		return Fault{}, errors.New("fault needs a stage")
	}
	fault := Fault{Stage: FaultStage(strings.ToLower(fields[0])), Count: 1, Text: text}
	for _, field := range fields[1:] {
		name, raw, hasValue := strings.Cut(field, "=")
		name = strings.ToLower(name)
		var err error
		switch {
		case !hasValue && name == "sticky":
			fault.Sticky = true
		case !hasValue && name == "once":
			fault.Count = 1
		case !hasValue && name == "close":
			fault.Close = true
		case !hasValue && name == "never":
			fault.Never = true
		case !hasValue:
			return Fault{}, fmt.Errorf("unknown fault flag %q", name)
		case name == "action":
			fault.Action = FaultAction(strings.ToLower(raw))
		case name == "count", name == "next":
			fault.Count, err = strconv.Atoi(raw)
			if err == nil && fault.Count < 1 {
				err = errors.New("must be at least 1")
			}
		case name == "msgid":
			fault.MessageID = stripBrackets(raw)
		case name == "user":
			fault.User = raw
		case name == "cmd":
			fault.Command = strings.ToUpper(raw)
		case name == "kth":
			fault.Kth, err = strconv.Atoi(raw)
		case name == "every":
			fault.Every, err = strconv.Atoi(raw)
		case name == "chance":
			fault.Chance, err = strconv.Atoi(raw)
		case name == "seed":
			fault.Seed, err = strconv.ParseInt(raw, 10, 64)
		case name == "reply":
			fault.Code, err = strconv.Atoi(raw)
			if fault.Action == "" {
				fault.Action = ActionReply
			}
		case name == "family":
			familyText, known := replyFamilies[strings.ToLower(raw)]
			if !known {
				return Fault{}, fmt.Errorf("unknown reply family %q", raw)
			}
			if fault.Code == 0 {
				fault.Code = 441
			}
			if fault.Text == "" {
				fault.Text = familyText
			}
			if fault.Action == "" {
				fault.Action = ActionReply
			}
		case name == "store":
			fault.Store, err = parseOnOff(raw)
		case name == "delay", name == "for":
			fault.Delay, err = time.ParseDuration(raw)
		case name == "bytes":
			fault.Bytes, err = strconv.ParseInt(raw, 10, 64)
		case name == "then":
			fault.Then = strings.ToLower(raw)
		case name == "checks":
			fault.Checks, err = strconv.Atoi(raw)
		case name == "statid":
			fault.StatID = strings.ToLower(raw)
		default:
			return Fault{}, fmt.Errorf("unknown fault option %q", name)
		}
		if err != nil {
			return Fault{}, fmt.Errorf("parse fault option %s: %w", name, err)
		}
	}
	if fault.Action == "" {
		return Fault{}, errors.New("fault needs action=<action> or reply=<code>")
	}
	if fault.Action == ActionStatID && fault.Command == "" {
		fault.Command = "STAT"
	}
	if err := fault.Validate(); err != nil {
		return Fault{}, err
	}
	return fault, nil
}

// faultEvent is what a stage knows when it asks for a fault.
type faultEvent struct {
	stage     FaultStage
	command   string
	messageID string
	user      string
	// ordinal is the 1-based count of this kind of event on the connection:
	// posts for command, article, reply and propagation; checks for check;
	// logins for auth.
	ordinal int
	// requireID matches only faults that select a Message-ID. A POST learns
	// its id at the end of the headers, after the other article faults have
	// had their chance.
	requireID bool
}

func (fault *Fault) matches(event faultEvent) bool {
	if fault.Stage != event.stage {
		return false
	}
	if fault.Command != "" && fault.Command != event.command {
		return false
	}
	if fault.MessageID != "" && fault.MessageID != stripBrackets(event.messageID) {
		return false
	}
	if event.requireID && fault.MessageID == "" {
		return false
	}
	if fault.User != "" && fault.User != event.user {
		return false
	}
	if fault.Kth > 0 && fault.Kth != event.ordinal {
		return false
	}
	return true
}

type faultState struct {
	mu      sync.Mutex
	nextID  int
	faults  []*Fault
	release chan struct{}
	limits  limitState
	hidden  map[string]*hiddenArticle
	users   map[string]int
	buckets map[string]*rateBucket
}

func newFaultState() *faultState {
	return &faultState{
		release: make(chan struct{}),
		hidden:  make(map[string]*hiddenArticle),
		users:   make(map[string]int),
		buckets: make(map[string]*rateBucket),
	}
}

// AddFault arms a posting fault and returns its id.
func (server *Server) AddFault(fault Fault) (int, error) {
	if err := server.requireTestControl(); err != nil {
		return 0, err
	}
	if fault.Count == 0 && !fault.Sticky {
		fault.Count = 1
	}
	if err := fault.Validate(); err != nil {
		return 0, err
	}
	state := server.faults
	state.mu.Lock()
	defer state.mu.Unlock()
	state.nextID++
	fault.ID = state.nextID
	fault.Fired, fault.matched = 0, 0
	if fault.Chance > 0 {
		fault.random = rand.New(rand.NewSource(fault.Seed))
	}
	armed := fault
	state.faults = append(state.faults, &armed)
	return armed.ID, nil
}

// Faults lists the armed faults in arming order.
func (server *Server) Faults() ([]Fault, error) {
	if err := server.requireTestControl(); err != nil {
		return nil, err
	}
	state := server.faults
	state.mu.Lock()
	defer state.mu.Unlock()
	listed := make([]Fault, 0, len(state.faults))
	for _, fault := range state.faults {
		copied := *fault
		copied.random = nil
		listed = append(listed, copied)
	}
	return listed, nil
}

// ClearFault disarms one fault and releases every stall in progress.
func (server *Server) ClearFault(id int) (bool, error) {
	if err := server.requireTestControl(); err != nil {
		return false, err
	}
	state := server.faults
	state.mu.Lock()
	defer state.mu.Unlock()
	found := false
	kept := state.faults[:0]
	for _, fault := range state.faults {
		if fault.ID == id {
			found = true
			continue
		}
		kept = append(kept, fault)
	}
	state.faults = kept
	state.releaseLocked()
	return found, nil
}

// ClearFaults disarms every fault and releases every stall in progress.
func (server *Server) ClearFaults() (int, error) {
	if err := server.requireTestControl(); err != nil {
		return 0, err
	}
	state := server.faults
	state.mu.Lock()
	defer state.mu.Unlock()
	count := len(state.faults)
	state.faults = nil
	state.releaseLocked()
	return count, nil
}

// ResetPosting disarms every fault, limit and propagation hold, releases
// every stall, and restores the posting and chaos settings the server started
// with.
func (server *Server) ResetPosting() error {
	if err := server.requireTestControl(); err != nil {
		return err
	}
	server.cancelPeerOffers()
	state := server.faults
	state.mu.Lock()
	state.faults = nil
	state.limits = limitState{}
	state.hidden = make(map[string]*hiddenArticle)
	state.buckets = make(map[string]*rateBucket)
	state.releaseLocked()
	state.mu.Unlock()
	server.postingMu.Lock()
	server.posting = server.config.Posting
	server.postingMu.Unlock()
	server.chaosMu.Lock()
	server.setChaosLocked(server.config.Chaos)
	server.chaosMu.Unlock()
	return nil
}

func (state *faultState) releaseLocked() {
	close(state.release)
	state.release = make(chan struct{})
}

func (server *Server) stallRelease() <-chan struct{} {
	server.faults.mu.Lock()
	defer server.faults.mu.Unlock()
	return server.faults.release
}

// fire returns a copy of the first armed fault that fires on the event, or
// nil. A fault fires on a match unless every= or chance= skips it; a fault
// whose count is spent is disarmed.
func (server *Server) fire(event faultEvent) *Fault {
	state := server.faults
	state.mu.Lock()
	defer state.mu.Unlock()
	for index, fault := range state.faults {
		if !fault.matches(event) {
			continue
		}
		fault.matched++
		if fault.Every > 1 && fault.matched%fault.Every != 0 {
			continue
		}
		if fault.Chance > 0 && fault.random.Intn(100) >= fault.Chance {
			continue
		}
		fault.Fired++
		fired := *fault
		fired.random = nil
		if !fault.Sticky {
			fault.Count--
			if fault.Count <= 0 {
				state.faults = append(state.faults[:index], state.faults[index+1:]...)
			}
		}
		server.postingCounters.update(func(metrics *PostingMetrics) {
			metrics.FaultsFired[string(fired.Stage)+"_"+string(fired.Action)]++
		})
		return &fired
	}
	return nil
}

// replyLine is the reply line a reply-carrying fault sends.
func (fault *Fault) replyLine() string {
	text := fault.Text
	if text == "" {
		text = defaultFaultText(fault.Code)
	}
	return strconv.Itoa(fault.Code) + " " + text
}

func defaultFaultText(code int) string {
	switch code {
	case 240:
		return "Article posted"
	case 400:
		return "Service temporarily unavailable"
	case 412:
		return "No newsgroup selected"
	case 430:
		return "No such article"
	case 435:
		return "Duplicate"
	case 436:
		return "Transfer not possible; try again later"
	case 437:
		return "Transfer rejected; do not retry"
	case 440:
		return "Posting not permitted"
	case 441:
		return "Posting failed"
	case 480:
		return "Authentication required"
	case 481:
		return "Authentication failed"
	case 482:
		return "Authentication commands issued out of sequence"
	case 483:
		return "Encryption required"
	case 500:
		return "Unknown command"
	case 501:
		return "Syntax error"
	case 502:
		return "Service unavailable"
	case 503:
		return "Program fault"
	}
	return "Synthetic reply"
}

// limitState holds the connection limits armed with LIMIT.
type limitState struct {
	greeting connectionLimit
	user     connectionLimit
}

type connectionLimit struct {
	limit int
	user  string
	code  int
	text  string
	close bool
}

func (limit connectionLimit) line(kind string) string {
	if limit.limit == 0 {
		return kind + " off"
	}
	parts := []string{kind, "n=" + strconv.Itoa(limit.limit)}
	if limit.user != "" {
		parts = append(parts, "user="+limit.user)
	}
	parts = append(parts, "reply="+strconv.Itoa(limit.code))
	if limit.close {
		parts = append(parts, "close")
	}
	return strings.Join(append(parts, "text="+limit.text), " ")
}

// parseLimit parses the arguments of LIMIT GREETING and LIMIT USER.
func parseLimit(kind, value string) (connectionLimit, error) {
	limit := connectionLimit{code: 502, text: "Too many connections"}
	if kind == "USER" {
		limit = connectionLimit{code: 481, text: "Too many connections for this user"}
	}
	value = strings.TrimSpace(value)
	if index := strings.Index(value, "text="); index >= 0 && (index == 0 || value[index-1] == ' ') {
		limit.text = value[index+len("text="):]
		value = strings.TrimSpace(value[:index])
	}
	for _, field := range strings.Fields(value) {
		name, raw, hasValue := strings.Cut(field, "=")
		var err error
		switch {
		case !hasValue && name == "close":
			limit.close = true
		case name == "n":
			limit.limit, err = strconv.Atoi(raw)
		case name == "user" && kind == "USER":
			limit.user = raw
		case name == "reply":
			limit.code, err = strconv.Atoi(raw)
		default:
			return connectionLimit{}, fmt.Errorf("unknown limit option %q", field)
		}
		if err != nil {
			return connectionLimit{}, err
		}
	}
	if limit.limit < 1 {
		return connectionLimit{}, errors.New("a limit needs n=<count> of at least 1")
	}
	if limit.code < 400 || limit.code > 599 {
		return connectionLimit{}, errors.New("a limit reply must be a 4xx or 5xx code")
	}
	if strings.TrimSpace(limit.text) == "" {
		return connectionLimit{}, errors.New("a limit needs reply text")
	}
	return limit, nil
}

func (server *Server) greetingLimit() connectionLimit {
	server.faults.mu.Lock()
	defer server.faults.mu.Unlock()
	return server.faults.limits.greeting
}

// claimUser counts a login against the per-user limit. It reports the limit
// that refused it, or nil when the login holds a seat until releaseUser.
func (server *Server) claimUser(user string) *connectionLimit {
	state := server.faults
	state.mu.Lock()
	defer state.mu.Unlock()
	limit := state.limits.user
	if limit.limit > 0 && (limit.user == "" || limit.user == user) && state.users[user] >= limit.limit {
		refused := limit
		return &refused
	}
	state.users[user]++
	return nil
}

func (server *Server) releaseUser(user string) {
	state := server.faults
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.users[user] <= 1 {
		delete(state.users, user)
		return
	}
	state.users[user]--
}

// hiddenArticle is an accepted article that STAT, HEAD, BODY and ARTICLE do
// not find yet.
type hiddenArticle struct {
	until  time.Time
	checks int
	never  bool
}

func (server *Server) hide(messageID string, fault *Fault) {
	state := server.faults
	state.mu.Lock()
	defer state.mu.Unlock()
	hidden := &hiddenArticle{checks: fault.Checks, never: fault.Never}
	if fault.Delay > 0 {
		hidden.until = server.now().Add(fault.Delay)
	}
	state.hidden[messageID] = hidden
}

// hiddenNow reports whether a check must answer 430 for the article, and
// spends one check of a checks= hold.
func (server *Server) hiddenNow(messageID string) bool {
	state := server.faults
	state.mu.Lock()
	defer state.mu.Unlock()
	hidden, found := state.hidden[messageID]
	if !found {
		return false
	}
	if hidden.never {
		return true
	}
	if hidden.checks > 0 {
		hidden.checks--
		if hidden.checks == 0 && hidden.until.IsZero() {
			delete(state.hidden, messageID)
		}
		return true
	}
	if !hidden.until.IsZero() && server.now().Before(hidden.until) {
		return true
	}
	delete(state.hidden, messageID)
	return false
}

// rateBucket paces reads to a byte rate. Each read reserves its bytes after
// the last reservation and waits until its slot has passed.
type rateBucket struct {
	mu   sync.Mutex
	next time.Time
}

func (bucket *rateBucket) reserve(now time.Time, bytes int, rate int64) time.Duration {
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	if bucket.next.Before(now) {
		bucket.next = now
	}
	bucket.next = bucket.next.Add(time.Duration(float64(bytes) / float64(rate) * float64(time.Second)))
	return bucket.next.Sub(now)
}

func (server *Server) userBucket(user string) *rateBucket {
	state := server.faults
	state.mu.Lock()
	defer state.mu.Unlock()
	bucket, found := state.buckets[user]
	if !found {
		bucket = &rateBucket{}
		state.buckets[user] = bucket
	}
	return bucket
}
