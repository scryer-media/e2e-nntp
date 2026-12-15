package nntp

import (
	"net/mail"
	"strings"
	"time"
)

// refusal is one reason a strict server refuses an article. The reason is the
// metrics key; the text follows the reply code.
type refusal struct {
	reason string
	text   string
}

var (
	refuseHeaderLineTooLong  = refusal{"header_line_too_long", "Header line too long"}
	refuseBodyLineTooLong    = refusal{"body_line_too_long", "Body line too long"}
	refuseMalformedHeader    = refusal{"malformed_header", "Malformed header line"}
	refuseOrphanContinuation = refusal{"orphan_continuation", "Continuation line with no header"}
	refuseHeaderCharacter    = refusal{"invalid_header_character", "Invalid character in header"}
	refuseBareLineBreak      = refusal{"bare_cr_lf_in_header", "Bare CR or LF in header"}
	refuseNoSeparator        = refusal{"no_header_separator", "No blank line after headers"}
	refuseHeaderBlockTooLong = refusal{"header_block_too_large", "Header block too large"}
	refuseEmptyBody          = refusal{"empty_body", "Empty article body"}
	refuseTooLarge           = refusal{"article_too_large", "Article too large"}
	refuseMissingFrom        = refusal{"missing_from", "Missing From header"}
	refuseMissingNewsgroups  = refusal{"missing_newsgroups", "Missing Newsgroups header"}
	refuseMissingSubject     = refusal{"missing_subject", "Missing Subject header"}
	refuseMalformedFrom      = refusal{"malformed_from", "Malformed From header"}
	refuseInvalidNewsgroup   = refusal{"invalid_newsgroup", "Invalid newsgroup name"}
	refuseUnknownNewsgroup   = refusal{"unknown_newsgroup", "Unknown newsgroup"}
	refuseTooManyNewsgroups  = refusal{"too_many_newsgroups", "Too many newsgroups"}
	refuseMalformedMessageID = refusal{"malformed_message_id", "Malformed Message-ID"}
	refuseDuplicateMessageID = refusal{"duplicate_message_id", "Duplicate Message-ID"}
	refuseMalformedDate      = refusal{"malformed_date", "Malformed Date header"}
	refuseDateOutOfRange     = refusal{"date_out_of_range", "Date header out of range"}
	refuseMissingMessageID   = refusal{"missing_message_id", "Missing Message-ID header"}
	refuseMessageIDMismatch  = refusal{"message_id_mismatch", "Message-ID does not match IHAVE"}
	refuseIncomplete         = refusal{"incomplete", "Posting failed"}
	refuseStorage            = refusal{"storage_error", "Storage error"}
)

func refuseDuplicateHeader(name string) refusal {
	return refusal{"duplicate_header", "Duplicate " + name + " header"}
}

const (
	maxArticleLineOctets = 998
	maxCommandLineOctets = 512
	maxMessageIDOctets   = 250
	// maxStrictHeaderBlock bounds the header bytes a strict server buffers.
	maxStrictHeaderBlock = 1 << 20
)

// singleHeaders may appear at most once (RFC 5322 section 3.6, RFC 5536
// section 3).
var singleHeaders = map[string]string{
	"date": "Date", "from": "From", "sender": "Sender", "reply-to": "Reply-To",
	"to": "To", "cc": "Cc", "bcc": "Bcc", "message-id": "Message-ID",
	"in-reply-to": "In-Reply-To", "references": "References", "subject": "Subject",
	"newsgroups": "Newsgroups", "path": "Path", "followup-to": "Followup-To",
	"expires": "Expires", "control": "Control", "supersedes": "Supersedes",
	"distribution": "Distribution", "summary": "Summary", "approved": "Approved",
	"lines": "Lines", "xref": "Xref", "archive": "Archive", "organization": "Organization",
	"injection-date": "Injection-Date", "injection-info": "Injection-Info",
}

// headerField is one unfolded header field.
type headerField struct {
	name  string
	value string
	// lines are the field's raw lines, continuation lines included.
	lines []string
}

// checkHeaderLine validates one raw header line in strict mode. rawEnding is
// the line terminator as read: "\r\n" or "\n".
func checkHeaderLine(line, rawEnding string, haveField bool) *refusal {
	if rawEnding != "\r\n" {
		return &refuseBareLineBreak
	}
	if len(line) > maxArticleLineOctets {
		return &refuseHeaderLineTooLong
	}
	for index := 0; index < len(line); index++ {
		character := line[index]
		switch {
		case character == '\r' || character == '\n':
			return &refuseBareLineBreak
		case character == '\t':
		case character < 0x20 || character == 0x7f:
			return &refuseHeaderCharacter
		}
	}
	if line[0] == ' ' || line[0] == '\t' {
		if !haveField {
			return &refuseOrphanContinuation
		}
		return nil
	}
	name, rest, found := strings.Cut(line, ":")
	if !found || name == "" || !validFieldName(name) {
		return &refuseMalformedHeader
	}
	if rest != "" && rest[0] != ' ' && rest[0] != '\t' {
		return &refuseMalformedHeader
	}
	return nil
}

func validFieldName(name string) bool {
	for index := 0; index < len(name); index++ {
		if name[index] < 33 || name[index] > 126 {
			return false
		}
	}
	return true
}

// parseHeaderFields unfolds header lines into fields. Lines that are not a
// field are skipped; strict mode has refused them already.
func parseHeaderFields(lines []string) []headerField {
	var fields []headerField
	for _, line := range lines {
		if line == "" {
			continue
		}
		if (line[0] == ' ' || line[0] == '\t') && len(fields) > 0 {
			last := &fields[len(fields)-1]
			last.value += line
			last.lines = append(last.lines, line)
			continue
		}
		name, value, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		fields = append(fields, headerField{name: name, value: value, lines: []string{line}})
	}
	for index := range fields {
		fields[index].value = strings.TrimSpace(fields[index].value)
	}
	return fields
}

func findField(fields []headerField, name string) (headerField, bool) {
	for _, field := range fields {
		if strings.EqualFold(field.name, name) {
			return field, true
		}
	}
	return headerField{}, false
}

// checkFields applies the header rules of RFC 5536 and RFC 5537 that need the
// whole header block.
func checkFields(fields []headerField, config PostingConfig, now time.Time) *refusal {
	seen := make(map[string]bool, len(fields))
	for _, field := range fields {
		lower := strings.ToLower(field.name)
		if canonical, single := singleHeaders[lower]; single {
			if seen[lower] {
				refused := refuseDuplicateHeader(canonical)
				return &refused
			}
			seen[lower] = true
		}
	}
	from, found := findField(fields, "From")
	if !found || from.value == "" {
		return &refuseMissingFrom
	}
	newsgroups, found := findField(fields, "Newsgroups")
	if !found || newsgroups.value == "" {
		return &refuseMissingNewsgroups
	}
	subject, found := findField(fields, "Subject")
	if !found || subject.value == "" {
		return &refuseMissingSubject
	}
	if addresses, err := mail.ParseAddressList(from.value); err != nil || len(addresses) == 0 {
		return &refuseMalformedFrom
	}
	groups, ok := parseNewsgroups(newsgroups.value)
	if !ok {
		return &refuseInvalidNewsgroup
	}
	if len(config.Groups) > 0 {
		for _, group := range groups {
			if !containsFold(config.Groups, group) {
				return &refuseUnknownNewsgroup
			}
		}
	}
	if config.MaxGroups > 0 && len(groups) > config.MaxGroups {
		return &refuseTooManyNewsgroups
	}
	if messageID, found := findField(fields, "Message-ID"); found {
		if _, ok := parseMessageID(messageID.value); !ok {
			return &refuseMalformedMessageID
		}
	}
	if date, found := findField(fields, "Date"); found {
		parsed, err := mail.ParseDate(date.value)
		if err != nil {
			return &refuseMalformedDate
		}
		if future := config.dateFuture(); future > 0 && parsed.After(now.Add(future)) {
			return &refuseDateOutOfRange
		}
		if past := config.datePast(); past > 0 && parsed.Before(now.Add(-past)) {
			return &refuseDateOutOfRange
		}
	}
	return nil
}

func containsFold(values []string, value string) bool {
	for _, candidate := range values {
		if strings.EqualFold(candidate, value) {
			return true
		}
	}
	return false
}

// parseNewsgroups splits a Newsgroups value (RFC 5536 section 3.1.4).
func parseNewsgroups(value string) ([]string, bool) {
	var groups []string
	for _, item := range strings.Split(value, ",") {
		item = strings.TrimSpace(item)
		if !validNewsgroupName(item) {
			return nil, false
		}
		groups = append(groups, item)
	}
	return groups, len(groups) > 0
}

// validNewsgroupName follows RFC 5536 section 3.1.4: components of ALPHA,
// DIGIT, "+", "-" and "_", separated by dots.
func validNewsgroupName(name string) bool {
	if name == "" {
		return false
	}
	for _, component := range strings.Split(name, ".") {
		if component == "" {
			return false
		}
		for index := 0; index < len(component); index++ {
			character := component[index]
			switch {
			case character >= 'a' && character <= 'z', character >= 'A' && character <= 'Z', character >= '0' && character <= '9':
			case character == '+' || character == '-' || character == '_':
			default:
				return false
			}
		}
	}
	return true
}

// parseMessageID checks RFC 5536 section 3.1.3 syntax and returns the id
// without its angle brackets.
func parseMessageID(value string) (string, bool) {
	value = strings.TrimSpace(value)
	if len(value) > maxMessageIDOctets || len(value) < 5 || value[0] != '<' || value[len(value)-1] != '>' {
		return "", false
	}
	core := value[1 : len(value)-1]
	var right string
	if strings.HasPrefix(core, "\"") {
		end := quotedEnd(core, '"', isQuoteText)
		if end < 0 || end+1 >= len(core) || core[end+1] != '@' {
			return "", false
		}
		right = core[end+2:]
	} else {
		at := strings.IndexByte(core, '@')
		if at < 0 || !isDotAtom(core[:at]) {
			return "", false
		}
		right = core[at+1:]
	}
	if strings.HasPrefix(right, "[") {
		end := quotedEnd(right, ']', isLiteralText)
		if end != len(right)-1 {
			return "", false
		}
	} else if !isDotAtom(right) {
		return "", false
	}
	return core, true
}

// quotedEnd returns the index of the closing delimiter of a quoted string or
// domain literal that starts at value[0], or -1.
func quotedEnd(value string, closing byte, allowed func(byte) bool) int {
	for index := 1; index < len(value); index++ {
		character := value[index]
		switch {
		case character == closing:
			return index
		case character == '\\':
			if index+1 >= len(value) || value[index+1] < 33 || value[index+1] > 126 || value[index+1] == '>' {
				return -1
			}
			index++
		case !allowed(character):
			return -1
		}
	}
	return -1
}

func isQuoteText(character byte) bool {
	return character >= 33 && character <= 126 && character != '"' && character != '\\' && character != '>'
}

func isLiteralText(character byte) bool {
	return character >= 33 && character <= 126 && character != '[' && character != ']' && character != '\\' && character != '>'
}

func isDotAtom(value string) bool {
	if value == "" || value[0] == '.' || value[len(value)-1] == '.' || strings.Contains(value, "..") {
		return false
	}
	for index := 0; index < len(value); index++ {
		if value[index] != '.' && !isAtext(value[index]) {
			return false
		}
	}
	return true
}

func isAtext(character byte) bool {
	switch {
	case character >= 'a' && character <= 'z', character >= 'A' && character <= 'Z', character >= '0' && character <= '9':
		return true
	}
	return strings.IndexByte("!#$%&'*+-/=?^_`{|}~", character) >= 0
}
