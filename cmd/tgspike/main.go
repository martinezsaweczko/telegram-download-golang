// Command tgspike is a throwaway spike that checks, with the owner's real
// Telegram user account, the facts the service design depends on: login and
// session reuse, listing a channel's documents, one verified download,
// throughput and the behavior of content-protected channels.
//
// It is run by hand once; see README.md. It is not part of the service.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// After the first signal, restore the default handling so a second
	// Ctrl-C kills the process even if cleanup hangs.
	go func() {
		<-ctx.Done()
		stop()
	}()
	code := run(ctx, os.Args[1:], os.LookupEnv, os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run executes the spike and returns the process exit code: 0 on success
// (including a protected channel), 1 on a runtime error and 2 on a usage
// error. Errors never contain credentials, codes, passwords or session bytes.
func run(ctx context.Context, args []string, lookupEnv func(string) (string, bool), stdin io.Reader, stdout, stderr io.Writer) int {
	cfg, err := parseConfig(args, lookupEnv, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Configuration error: %v\n", err)
		return 2
	}

	// Every stderr line passes through the redactor. The code and password
	// join the set once read and are forgotten when run returns.
	red := &redactor{}
	red.add(string(cfg.APIHash), string(cfg.Phone))
	defer red.clear()
	stderr = &redactWriter{r: red, w: stderr}

	sum := &summary{}
	err = spike(ctx, cfg, stdin, stdout, stderr, red, sum)
	sum.print(stdout)
	switch {
	case errors.Is(err, context.Canceled):
		_, _ = fmt.Fprintln(stderr, "Interrupted.")
		return 1
	case err != nil:
		_, _ = fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	return 0
}

// summary collects the facts printed at the end of every run.
type summary struct {
	LoginMethod      string
	SessionReused    string
	ChannelProtected string
	Listed           int
	Download         string
	Throughput       string
	Limits           string
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func (s *summary) print(w io.Writer) {
	_, _ = fmt.Fprintf(w, `
==== tgspike summary ====
Login method:      %s
Session reused:    %s
Channel protected: %s
Documents listed:  %d
Download:          %s
Throughput:        %s
Limits:            %s
=========================
`, orDash(s.LoginMethod), orDash(s.SessionReused), orDash(s.ChannelProtected),
		s.Listed, orDash(s.Download), orDash(s.Throughput), orDash(s.Limits))
}

// redactor holds the secrets to hide from output.
type redactor struct {
	mu      sync.Mutex
	secrets []string
}

// add registers secrets; empty strings are ignored.
func (r *redactor) add(secrets ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range secrets {
		if s != "" {
			r.secrets = append(r.secrets, s)
		}
	}
}

// clear forgets every secret.
func (r *redactor) clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	clear(r.secrets)
	r.secrets = nil
}

// apply redacts every registered secret in msg.
func (r *redactor) apply(msg string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return redact(msg, r.secrets...)
}

// redactWriter redacts each Write before passing it on. Every caller writes
// whole lines, so a secret is never split across writes.
type redactWriter struct {
	r *redactor
	w io.Writer
}

func (w *redactWriter) Write(p []byte) (int, error) {
	if _, err := io.WriteString(w.w, w.r.apply(string(p))); err != nil {
		return 0, err
	}
	return len(p), nil
}

// redact replaces every occurrence of the given secrets in msg. Longer
// secrets go first so a secret contained in another is fully hidden.
func redact(msg string, secrets ...string) string {
	sorted := slices.Clone(secrets)
	slices.SortFunc(sorted, func(a, b string) int { return len(b) - len(a) })
	for _, s := range sorted {
		if s == "" {
			continue
		}
		msg = strings.ReplaceAll(msg, s, "[redacted]")
		// A phone may also appear without its leading +.
		if t := strings.TrimPrefix(s, "+"); t != s && t != "" {
			msg = strings.ReplaceAll(msg, t, "[redacted]")
		}
	}
	return msg
}
