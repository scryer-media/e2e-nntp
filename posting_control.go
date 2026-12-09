package nntp

import (
	"bufio"

	"fmt"
	"strconv"
	"strings"
)

// SetPosting replaces the live posting settings.
func (server *Server) SetPosting(config PostingConfig) error {
	if err := server.requireTestControl(); err != nil {
		return err
	}
	if err := config.Validate(); err != nil {
		return err
	}
	server.postingMu.Lock()
	server.posting = config
	server.postingMu.Unlock()
	return nil
}

// PostingSettings returns the live posting settings.
func (server *Server) PostingSettings() (PostingConfig, error) {
	if err := server.requireTestControl(); err != nil {
		return PostingConfig{}, err
	}
	return server.postingSettings(), nil
}

// PostingMetrics returns a copy of the posting counters.
func (server *Server) PostingMetrics() (PostingMetrics, error) {
	if err := server.requireTestControl(); err != nil {
		return PostingMetrics{}, err
	}
	return server.postingCounters.snapshot(), nil
}

// PostingEvents returns up to limit of the latest posting events, oldest
// first, and a channel the next event closes. A limit of zero returns every
// event held.
func (server *Server) PostingEvents(limit int) ([]PostingEvent, <-chan struct{}, error) {
	if err := server.requireTestControl(); err != nil {
		return nil, nil, err
	}
	events, changed := server.events.last(limit)
	return events, changed, nil
}

// SetGreetingLimit refuses a greeting while more than n connections are
// open; n of zero turns it off.
func (server *Server) SetGreetingLimit(n, code int, text string) error {
	return server.setLimit("GREETING", n, "", code, text, false)
}

// SetUserLimit refuses a login past n open logged-in connections for user,
// or for every user when user is empty; n of zero turns it off.
func (server *Server) SetUserLimit(n int, user string, code int, text string, closeAfter bool) error {
	return server.setLimit("USER", n, user, code, text, closeAfter)
}

func (server *Server) setLimit(kind string, n int, user string, code int, text string, closeAfter bool) error {
	if err := server.requireTestControl(); err != nil {
		return err
	}
	limit := connectionLimit{}
	if n != 0 {
		arguments := fmt.Sprintf("n=%d reply=%d", n, code)
		if user != "" {
			arguments += " user=" + user
		}
		if closeAfter {
			arguments += " close"
		}
		var err error
		if limit, err = parseLimit(kind, arguments+" text="+text); err != nil {
			return err
		}
	}
	server.faults.mu.Lock()
	defer server.faults.mu.Unlock()
	if kind == "GREETING" {
		server.faults.limits.greeting = limit
	} else {
		server.faults.limits.user = limit
	}
	return nil
}

const (
	postingUsage = "501 Usage: POSTING [default | key=value,...]"
	faultUsage   = "501 Usage: FAULT ADD <stage> <options> | FAULT LIST | FAULT CLEAR <id>|ALL"
	limitUsage   = "501 Usage: LIMIT [GREETING n=<n> [reply=<code>] text=<text> | USER n=<n> [user=<name>] [reply=<code>] [close] text=<text> | OFF]"
	eventsUsage  = "501 Usage: EVENTS [count]"
)

func (server *Server) handlePostingControl(writer *bufio.Writer, command, argument string) {
	switch command {
	case "POSTING":
		server.handlePostingSettings(writer, argument)
	case "FAULT":
		server.handleFault(writer, argument)
	case "LIMIT":
		server.handleLimit(writer, argument)
	case "EVENTS":
		limit := 50
		if trimmed := strings.TrimSpace(argument); trimmed != "" {
			parsed, err := strconv.Atoi(trimmed)
			if err != nil || parsed < 1 || parsed > postingEventLimit {
				writeLine(writer, eventsUsage)
				return
			}
			limit = parsed
		}
		events, _, _ := server.PostingEvents(limit)
		writeLine(writer, fmt.Sprintf("290 %d posting events follow", len(events)))
		for _, event := range events {
			writeLine(writer, dotStuff(event.Line()))
		}
		writeLine(writer, ".")
	case "RESET":
		if strings.TrimSpace(argument) != "" {
			writeLine(writer, "501 Usage: RESET")
			return
		}
		_ = server.ResetPosting()
		writeLine(writer, "290 Faults, limits, posting and chaos settings reset")
	}
}

func (server *Server) handlePostingSettings(writer *bufio.Writer, argument string) {
	argument = strings.TrimSpace(argument)
	switch {
	case argument == "":
	case strings.EqualFold(argument, "default"):
		_ = server.SetPosting(server.config.Posting)
	default:
		updated, err := applyPostingSettings(server.postingSettings(), argument)
		if err == nil {
			err = server.SetPosting(updated)
		}
		if err != nil {
			writeLine(writer, "501 Invalid posting configuration: "+err.Error())
			return
		}
	}
	writeLine(writer, "290 "+server.postingSettings().String())
}

func (server *Server) handleFault(writer *bufio.Writer, argument string) {
	verb, rest, _ := strings.Cut(strings.TrimSpace(argument), " ")
	switch strings.ToUpper(verb) {
	case "ADD":
		fault, err := ParseFault(rest)
		var id int
		if err == nil {
			id, err = server.AddFault(fault)
		}
		if err != nil {
			writeLine(writer, "501 Invalid fault: "+err.Error())
			return
		}
		writeLine(writer, fmt.Sprintf("290 Fault %d armed", id))
	case "LIST":
		faults, _ := server.Faults()
		writeLine(writer, fmt.Sprintf("290 %d faults follow", len(faults)))
		for _, fault := range faults {
			writeLine(writer, dotStuff(fault.Line()))
		}
		writeLine(writer, ".")
	case "CLEAR":
		target := strings.TrimSpace(rest)
		if strings.EqualFold(target, "ALL") {
			count, _ := server.ClearFaults()
			writeLine(writer, fmt.Sprintf("290 %d faults cleared", count))
			return
		}
		id, err := strconv.Atoi(target)
		if err != nil {
			writeLine(writer, faultUsage)
			return
		}
		found, _ := server.ClearFault(id)
		if !found {
			writeLine(writer, fmt.Sprintf("290 Fault %d already absent", id))
			return
		}
		writeLine(writer, fmt.Sprintf("290 Fault %d cleared", id))
	default:
		writeLine(writer, faultUsage)
	}
}

func (server *Server) handleLimit(writer *bufio.Writer, argument string) {
	kind, rest, _ := strings.Cut(strings.TrimSpace(argument), " ")
	kind = strings.ToUpper(kind)
	state := server.faults
	switch kind {
	case "":
		state.mu.Lock()
		greeting, user := state.limits.greeting, state.limits.user
		state.mu.Unlock()
		writeLine(writer, "290 2 limits follow")
		writeLine(writer, greeting.line("GREETING"))
		writeLine(writer, user.line("USER"))
		writeLine(writer, ".")
	case "OFF":
		state.mu.Lock()
		state.limits = limitState{}
		state.mu.Unlock()
		writeLine(writer, "290 Limits off")
	case "GREETING", "USER":
		limit, err := parseLimit(kind, rest)
		if err != nil {
			writeLine(writer, "501 Invalid limit: "+err.Error())
			return
		}
		state.mu.Lock()
		if kind == "GREETING" {
			state.limits.greeting = limit
		} else {
			state.limits.user = limit
		}
		state.mu.Unlock()
		writeLine(writer, "290 Limit set")
	default:
		writeLine(writer, limitUsage)
	}
}
