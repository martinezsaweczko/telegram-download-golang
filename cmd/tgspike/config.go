package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

// Defaults and limits of the flags.
const (
	defaultLimit   = 20
	maxLimit       = 500
	defaultMIME    = "application/pdf"
	defaultOut     = "downloads"
	defaultSession = "session/tgspike.session"
	defaultThreads = 1
	maxThreads     = 4
	// defaultMaxBytes is the largest document downloaded: 2 GiB.
	defaultMaxBytes int64 = 2 << 30
)

// Environment variables holding the credentials.
const (
	envAPIID   = "TG_API_ID"
	envAPIHash = "TG_API_HASH"
	envPhone   = "TG_PHONE"
)

// errUsage marks configuration errors, which exit with code 2.
var errUsage = errors.New("usage error")

// secret holds a credential. Its String and GoString methods redact the
// value, so printing a config by accident leaks nothing.
type secret string

func (secret) String() string   { return "[redacted]" }
func (secret) GoString() string { return "[redacted]" }

// config is the validated configuration of one run.
type config struct {
	APIID    int
	APIHash  secret
	Phone    secret
	Channel  string // username without @
	Limit    int
	MIME     string // lower case, empty means all
	Download int    // message ID, 0 lists only
	Out      string
	Session  string
	Threads  int
	MaxBytes int64
}

var (
	apiHashRe  = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)
	usernameRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{3,31}$`)
)

// parseConfig parses flags and reads the credentials from lookupEnv. Errors
// never contain credential values.
func parseConfig(args []string, lookupEnv func(string) (string, bool), output io.Writer) (config, error) {
	var (
		cfg     config
		channel string
	)
	fs := flag.NewFlagSet("tgspike", flag.ContinueOnError)
	fs.SetOutput(output)
	fs.StringVar(&channel, "channel", "", "public channel: @username, username or https://t.me/username link")
	fs.IntVar(&cfg.Limit, "limit", defaultLimit, fmt.Sprintf("documents to list (1-%d)", maxLimit))
	fs.StringVar(&cfg.MIME, "mime", defaultMIME, "MIME type to list; empty lists every document")
	fs.IntVar(&cfg.Download, "download", 0, "message ID to download; 0 only lists")
	fs.StringVar(&cfg.Out, "out", defaultOut, "download directory")
	fs.StringVar(&cfg.Session, "session", defaultSession, "session file (created with mode 0600)")
	fs.IntVar(&cfg.Threads, "threads", defaultThreads, fmt.Sprintf("download threads (1-%d)", maxThreads))
	fs.Int64Var(&cfg.MaxBytes, "max-bytes", defaultMaxBytes, "largest document to download, in bytes")
	fs.Usage = func() {
		_, _ = fmt.Fprintf(output, "Usage: tgspike -channel @name [flags]\n\nCredentials come from %s, %s and %s.\n\n", envAPIID, envAPIHash, envPhone)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return config{}, err
		}
		return config{}, fmt.Errorf("%w: %w", errUsage, err)
	}
	if fs.NArg() > 0 {
		return config{}, fmt.Errorf("%w: unexpected arguments %q", errUsage, fs.Args())
	}

	var errs []error
	name, err := parseChannel(channel)
	if err != nil {
		errs = append(errs, err)
	}
	cfg.Channel = name
	if cfg.Limit < 1 || cfg.Limit > maxLimit {
		errs = append(errs, fmt.Errorf("-limit must be between 1 and %d", maxLimit))
	}
	if cfg.Download < 0 {
		errs = append(errs, errors.New("-download must be a message ID or 0"))
	}
	if cfg.Threads < 1 || cfg.Threads > maxThreads {
		errs = append(errs, fmt.Errorf("-threads must be between 1 and %d", maxThreads))
	}
	if cfg.MaxBytes <= 0 {
		errs = append(errs, errors.New("-max-bytes must be positive"))
	}
	if strings.TrimSpace(cfg.Out) == "" {
		errs = append(errs, errors.New("-out must not be empty"))
	}
	if strings.TrimSpace(cfg.Session) == "" {
		errs = append(errs, errors.New("-session must not be empty"))
	}
	cfg.MIME = strings.ToLower(strings.TrimSpace(cfg.MIME))

	cfg.APIID, cfg.APIHash, cfg.Phone, err = readCredentials(lookupEnv)
	if err != nil {
		errs = append(errs, err)
	}
	if len(errs) > 0 {
		return config{}, fmt.Errorf("%w: %w", errUsage, errors.Join(errs...))
	}
	return cfg, nil
}

// readCredentials reads and validates the credentials. Its errors name the
// variable, never the value.
func readCredentials(lookupEnv func(string) (string, bool)) (apiID int, apiHash, phone secret, err error) {
	var errs []error
	get := func(key string) string {
		v, ok := lookupEnv(key)
		v = strings.TrimSpace(v)
		if !ok || v == "" {
			errs = append(errs, fmt.Errorf("%s is not set", key))
			return ""
		}
		return v
	}

	if v := get(envAPIID); v != "" {
		id, convErr := strconv.Atoi(v)
		if convErr != nil || id <= 0 {
			errs = append(errs, fmt.Errorf("%s must be a positive integer", envAPIID))
		}
		apiID = id
	}
	if v := get(envAPIHash); v != "" {
		if !apiHashRe.MatchString(v) {
			errs = append(errs, fmt.Errorf("%s must be 32 hexadecimal characters", envAPIHash))
		}
		apiHash = secret(v)
	}
	if v := get(envPhone); v != "" {
		p, ok := normalizePhone(v)
		if !ok {
			errs = append(errs, fmt.Errorf("%s must be in international format, e.g. +34600000000", envPhone))
		}
		phone = secret(p)
	}
	if len(errs) > 0 {
		return 0, "", "", errors.Join(errs...)
	}
	return apiID, apiHash, phone, nil
}

// normalizePhone strips spaces, dashes and parentheses and checks for a
// leading + followed by 7 to 15 digits (E.164).
func normalizePhone(s string) (string, bool) {
	var b strings.Builder
	for i, r := range strings.TrimSpace(s) {
		switch {
		case r == '+' && i == 0:
			b.WriteRune(r)
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == ' ' || r == '-' || r == '(' || r == ')':
		default:
			return "", false
		}
	}
	p := b.String()
	if !strings.HasPrefix(p, "+") {
		return "", false
	}
	if n := len(p) - 1; n < 7 || n > 15 {
		return "", false
	}
	return p, true
}

// maskPhone keeps the + with the first two and the last two digits, e.g.
// +34******12. Short or malformed input is masked entirely.
func maskPhone(phone string) string {
	p, ok := normalizePhone(phone)
	if !ok {
		return "[redacted]"
	}
	digits := p[1:]
	return "+" + digits[:2] + strings.Repeat("*", len(digits)-4) + digits[len(digits)-2:]
}

// parseChannel accepts @username, username, t.me/username and
// https://t.me/username[/postID] and returns the bare username. Invite links
// and private /c/ links are rejected: the spike only reads public channels.
func parseChannel(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", errors.New("-channel is required")
	}
	name := s
	lower := strings.ToLower(s)
	for _, prefix := range []string{"https://", "http://"} {
		if strings.HasPrefix(lower, prefix) {
			name, lower = name[len(prefix):], lower[len(prefix):]
			break
		}
	}
	isLink := false
	for _, host := range []string{"t.me/", "telegram.me/", "www.t.me/"} {
		if strings.HasPrefix(lower, host) {
			name, isLink = name[len(host):], true
			break
		}
	}
	if isLink {
		name = strings.SplitN(name, "?", 2)[0]
		parts := strings.Split(strings.TrimSuffix(name, "/"), "/")
		switch {
		case len(parts) == 2 && isDigits(parts[1]):
		case len(parts) == 1:
		default:
			return "", errors.New("-channel link must be https://t.me/<username> of a public channel")
		}
		name = parts[0]
		if strings.HasPrefix(name, "+") || strings.EqualFold(name, "joinchat") || name == "c" || name == "s" {
			return "", errors.New("-channel: invite and private links are not supported; use a public username")
		}
	} else {
		name = strings.TrimPrefix(name, "@")
	}
	if !usernameRe.MatchString(name) {
		return "", errors.New("-channel must be a valid public username (4-32 letters, digits or _, starting with a letter)")
	}
	return name, nil
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
