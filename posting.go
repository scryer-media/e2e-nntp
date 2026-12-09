package nntp

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// PostingMode selects how POST and IHAVE treat an article.
type PostingMode string

const (
	// PostingCompat accepts any article that carries a Message-ID, and stores
	// the posted bytes. It is the default, so existing seeders keep working.
	PostingCompat PostingMode = "compat"
	// PostingStrict validates articles as an injecting news server does.
	PostingStrict PostingMode = "strict"
)

const (
	defaultPathIdentity = "e2e-nntp"
	defaultDateFuture   = 24 * time.Hour
	defaultDatePast     = 30 * 365 * 24 * time.Hour
)

// PostingConfig controls posting acceptance. The zero value is compat mode
// with posting allowed, which is the server's historical behaviour.
type PostingConfig struct {
	Mode PostingMode
	// Inject makes the stored article what an injecting server returns: Path
	// prepended, Injection-Date and Xref added, client Xref, Injection-* and
	// NNTP-Posting-* removed. Strict mode only.
	Inject bool
	// PathIdentity names this server in Path and Xref, and in generated
	// Message-IDs. Empty means "e2e-nntp".
	PathIdentity string
	// Groups, when set, is the list of groups an article may name. Empty
	// accepts any syntactically valid group. Strict mode only.
	Groups []string
	// MaxArticleBytes refuses a larger article. Zero means no limit. Strict
	// mode only.
	MaxArticleBytes int64
	// MaxGroups refuses an article naming more groups. Zero means no limit.
	// Strict mode only.
	MaxGroups int
	// DateFuture and DatePast bound a Date header around the server clock.
	// Zero means the default (24 hours ahead, 30 years back); negative means
	// unbounded. Strict mode only.
	DateFuture time.Duration
	DatePast   time.Duration
	// PostingDisabled greets with 201 and answers POST with 440.
	PostingDisabled bool
	// NoPostUsers may log in but not post.
	NoPostUsers []string
	// RequireTLS answers AUTHINFO, POST and IHAVE on the plaintext listener
	// with 483.
	RequireTLS bool
	// IHave enables the IHAVE command.
	IHave bool
	// RateBytesPerSecond caps how fast one connection's posted articles are
	// read. UserRateBytesPerSecond caps all of one user's connections
	// together. Zero means no cap.
	RateBytesPerSecond     int64
	UserRateBytesPerSecond int64
	// Peers are loopback host:port addresses of other instances. An article
	// this server stores is offered to each with IHAVE, PeerDelay after it is
	// stored. Empty means the server shares nothing.
	Peers     []string
	PeerDelay time.Duration
}

func (config PostingConfig) strict() bool { return config.Mode == PostingStrict }

func (config PostingConfig) pathIdentity() string {
	if config.PathIdentity == "" {
		return defaultPathIdentity
	}
	return config.PathIdentity
}

func (config PostingConfig) dateFuture() time.Duration {
	if config.DateFuture == 0 {
		return defaultDateFuture
	}
	return config.DateFuture
}

func (config PostingConfig) datePast() time.Duration {
	if config.DatePast == 0 {
		return defaultDatePast
	}
	return config.DatePast
}

func (config PostingConfig) userMayPost(user string) bool {
	if config.PostingDisabled {
		return false
	}
	for _, name := range config.NoPostUsers {
		if name == user {
			return false
		}
	}
	return true
}

// Validate rejects impossible posting settings.
func (config PostingConfig) Validate() error {
	switch config.Mode {
	case "", PostingCompat, PostingStrict:
	default:
		return fmt.Errorf("unknown posting mode %q", config.Mode)
	}
	if config.PathIdentity != "" && !isDotAtom(config.PathIdentity) {
		return errors.New("path must be a dot-atom such as news.example.test")
	}
	for _, group := range config.Groups {
		if !validNewsgroupName(group) {
			return fmt.Errorf("invalid group %q", group)
		}
	}
	for _, peer := range config.Peers {
		if !loopbackAddress(peer) {
			return fmt.Errorf("peer %q must be a loopback host:port", peer)
		}
	}
	if config.PeerDelay < 0 {
		return errors.New("peer_delay must not be negative")
	}
	if config.MaxArticleBytes < 0 || config.MaxGroups < 0 || config.RateBytesPerSecond < 0 || config.UserRateBytesPerSecond < 0 {
		return errors.New("posting limits must not be negative")
	}
	return nil
}

// String renders every setting in the POSTING control format.
func (config PostingConfig) String() string {
	mode := config.Mode
	if mode == "" {
		mode = PostingCompat
	}
	parts := []string{
		"mode=" + string(mode),
		"inject=" + onOff(config.Inject),
		"path=" + config.pathIdentity(),
		"groups=" + strings.Join(config.Groups, ";"),
		"max_bytes=" + strconv.FormatInt(config.MaxArticleBytes, 10),
		"max_groups=" + strconv.Itoa(config.MaxGroups),
		"date_future=" + formatWindow(config.dateFuture()),
		"date_past=" + formatWindow(config.datePast()),
		"posting=" + onOff(!config.PostingDisabled),
		"no_post_users=" + strings.Join(config.NoPostUsers, ";"),
		"require_tls=" + onOff(config.RequireTLS),
		"ihave=" + onOff(config.IHave),
		"rate=" + strconv.FormatInt(config.RateBytesPerSecond, 10),
		"user_rate=" + strconv.FormatInt(config.UserRateBytesPerSecond, 10),
		"peers=" + strings.Join(config.Peers, ";"),
		"peer_delay=" + config.PeerDelay.String(),
	}
	return strings.Join(parts, ",")
}

func onOff(value bool) string {
	if value {
		return "on"
	}
	return "off"
}

func formatWindow(duration time.Duration) string {
	if duration < 0 {
		return "off"
	}
	return duration.String()
}

// ParsePosting parses posting settings over the zero configuration.
func ParsePosting(value string) (PostingConfig, error) {
	return applyPostingSettings(PostingConfig{}, value)
}

// applyPostingSettings changes only the named settings of base. Options are
// comma separated; list values are separated by semicolons.
func applyPostingSettings(base PostingConfig, value string) (PostingConfig, error) {
	config := base
	config.Groups = append([]string(nil), base.Groups...)
	config.NoPostUsers = append([]string(nil), base.NoPostUsers...)
	config.Peers = append([]string(nil), base.Peers...)
	value = strings.TrimSpace(value)
	if value == "" {
		return config, config.Validate()
	}
	for _, part := range strings.Split(value, ",") {
		name, raw, found := strings.Cut(strings.TrimSpace(part), "=")
		name = strings.TrimSpace(name)
		raw = strings.TrimSpace(raw)
		if !found || name == "" {
			return PostingConfig{}, fmt.Errorf("invalid posting option %q", part)
		}
		var err error
		switch name {
		case "mode":
			config.Mode = PostingMode(strings.ToLower(raw))
		case "inject":
			config.Inject, err = parseOnOff(raw)
		case "path":
			config.PathIdentity = raw
		case "groups":
			config.Groups = splitList(raw)
		case "max_bytes":
			config.MaxArticleBytes, err = strconv.ParseInt(raw, 10, 64)
		case "max_groups":
			config.MaxGroups, err = strconv.Atoi(raw)
		case "date_future":
			config.DateFuture, err = parseWindow(raw)
		case "date_past":
			config.DatePast, err = parseWindow(raw)
		case "posting":
			var allowed bool
			allowed, err = parseOnOff(raw)
			config.PostingDisabled = !allowed
		case "no_post_users":
			config.NoPostUsers = splitList(raw)
		case "require_tls":
			config.RequireTLS, err = parseOnOff(raw)
		case "ihave":
			config.IHave, err = parseOnOff(raw)
		case "rate":
			config.RateBytesPerSecond, err = strconv.ParseInt(raw, 10, 64)
		case "user_rate":
			config.UserRateBytesPerSecond, err = strconv.ParseInt(raw, 10, 64)
		case "peers":
			config.Peers = splitList(raw)
		case "peer_delay":
			config.PeerDelay, err = time.ParseDuration(raw)
		default:
			return PostingConfig{}, fmt.Errorf("unknown posting option %q", name)
		}
		if err != nil {
			return PostingConfig{}, fmt.Errorf("parse posting option %s: %w", name, err)
		}
	}
	if err := config.Validate(); err != nil {
		return PostingConfig{}, err
	}
	return config, nil
}

func splitList(raw string) []string {
	var values []string
	for _, item := range strings.Split(raw, ";") {
		if item = strings.TrimSpace(item); item != "" {
			values = append(values, item)
		}
	}
	return values
}

func parseOnOff(raw string) (bool, error) {
	switch strings.ToLower(raw) {
	case "on", "true", "yes", "1":
		return true, nil
	case "off", "false", "no", "0":
		return false, nil
	}
	return false, fmt.Errorf("want on or off, got %q", raw)
}

func parseWindow(raw string) (time.Duration, error) {
	if strings.EqualFold(raw, "off") {
		return -1, nil
	}
	duration, err := time.ParseDuration(raw)
	if err != nil {
		return 0, err
	}
	if duration <= 0 {
		return 0, errors.New("a date window must be positive, or off")
	}
	return duration, nil
}
