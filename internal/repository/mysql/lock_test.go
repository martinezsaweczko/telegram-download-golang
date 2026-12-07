package mysql

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLockName(t *testing.T) {
	tests := []struct {
		name, app, database, account, want string
	}{
		{name: "short", app: "telegram-download-golang", database: "telegram", account: "default", want: "telegram-download-golang:telegram:default"},
		{name: "exactly 64", app: strings.Repeat("a", 20), database: strings.Repeat("d", 20), account: strings.Repeat("b", 22), want: strings.Repeat("a", 20) + ":" + strings.Repeat("d", 20) + ":" + strings.Repeat("b", 22)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := LockName(tt.app, tt.database, tt.account); got != tt.want {
				t.Errorf("LockName() = %q, want %q", got, tt.want)
			}
		})
	}

	if LockName("app", "staging", "default") == LockName("app", "prod", "default") {
		t.Error("LockName() is the same for two databases: they would block each other on a shared server")
	}
	long := func(db, account string) string { return LockName(strings.Repeat("a", 40), db, account) }
	l := long("prod", strings.Repeat("b", 40))
	if len(l) > maxLockNameLen {
		t.Errorf("LockName(long) has %d characters, want at most %d", len(l), maxLockNameLen)
	}
	if l != long("prod", strings.Repeat("b", 40)) {
		t.Error("LockName(long) is not deterministic")
	}
	if l == long("prod", strings.Repeat("b", 39)+"c") || l == long("staging", strings.Repeat("b", 40)) {
		t.Error("LockName(long) collides for different accounts or databases")
	}
}

// fakeCheck is a scripted lock check. Each call reports itself on calls,
// returns the next result from results, and records whether its context
// was already done when the result arrived.
type fakeCheck struct {
	calls   chan struct{}
	results chan error

	mu      sync.Mutex
	ctxErrs []error
}

func newFakeCheck() *fakeCheck {
	return &fakeCheck{calls: make(chan struct{}, 16), results: make(chan error, 16)}
}

func (f *fakeCheck) check(ctx context.Context) error {
	f.calls <- struct{}{}
	select {
	case err := <-f.results:
		f.mu.Lock()
		f.ctxErrs = append(f.ctxErrs, ctx.Err())
		f.mu.Unlock()
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *fakeCheck) contextErrors() []error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]error(nil), f.ctxErrs...)
}

type monitorHarness struct {
	t     *testing.T
	ticks chan time.Time
	check *fakeCheck
	m     *lockMonitor
}

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func startMonitor(t *testing.T, timeout time.Duration) *monitorHarness {
	t.Helper()
	h := &monitorHarness{t: t, ticks: make(chan time.Time), check: newFakeCheck()}
	h.m = newLockMonitor(h.ticks, h.check.check, timeout, discardLogger())
	go h.m.run(context.Background())
	t.Cleanup(func() {
		h.m.halt()
		// Unblock a check still waiting for a scripted result.
		h.check.results <- nil
		<-h.m.done
	})
	return h
}

// tick delivers one tick and waits until the monitor runs its check.
func (h *monitorHarness) tick(result error) {
	h.t.Helper()
	h.check.results <- result
	h.ticks <- time.Now()
	<-h.check.calls
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s was not closed", what)
	}
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestLockMonitorStaysHeldWhileChecksPass(t *testing.T) {
	h := startMonitor(t, time.Minute)
	for range 3 {
		h.tick(nil)
	}
	// The next tick is accepted only once the previous check finished.
	h.tick(nil)
	if isClosed(h.m.lost) {
		t.Fatal("Lost() closed while every check passed")
	}
	if err := h.m.err(); err != nil {
		t.Errorf("err() = %v, want nil", err)
	}
}

func TestLockMonitorDetectsLoss(t *testing.T) {
	connGone := errors.New("invalid connection")
	tests := []struct {
		name   string
		result error
		wantIs error
	}{
		{name: "lock held by another session", result: errLockNotHeld, wantIs: errLockNotHeld},
		{name: "connection error", result: connGone, wantIs: connGone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := startMonitor(t, time.Minute)
			h.tick(nil)
			h.tick(tt.result)
			waitClosed(t, h.m.lost, "Lost()")
			waitClosed(t, h.m.done, "monitor")
			if err := h.m.err(); !errors.Is(err, tt.wantIs) {
				t.Errorf("err() = %v, want %v", err, tt.wantIs)
			}
		})
	}
}

func TestLockMonitorTreatsCheckTimeoutAsLoss(t *testing.T) {
	// No scripted result: the check blocks until its timeout expires.
	h := startMonitor(t, time.Millisecond)
	h.ticks <- time.Now()
	<-h.check.calls
	waitClosed(t, h.m.lost, "Lost()")
	if err := h.m.err(); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err() = %v, want context.DeadlineExceeded", err)
	}
}

func TestLockMonitorHaltDoesNotReportLoss(t *testing.T) {
	h := startMonitor(t, time.Minute)
	h.tick(nil)
	h.m.halt()
	h.m.halt() // idempotent
	waitClosed(t, h.m.done, "monitor")
	if isClosed(h.m.lost) {
		t.Error("Lost() closed by a deliberate halt")
	}
}

func TestLockMonitorHaltLetsInFlightCheckFinish(t *testing.T) {
	h := startMonitor(t, time.Minute)
	h.ticks <- time.Now()
	<-h.check.calls // the check now waits for its scripted result

	h.m.halt()
	if isClosed(h.m.done) {
		t.Fatal("monitor stopped before its in-flight check returned")
	}
	// Even a failing in-flight check is not reported once halted.
	h.check.results <- errLockNotHeld
	waitClosed(t, h.m.done, "monitor")
	if isClosed(h.m.lost) {
		t.Error("Lost() closed by a check that finished after halt")
	}
	for _, err := range h.check.contextErrors() {
		if err != nil {
			t.Errorf("halt cancelled the in-flight check's context: %v", err)
		}
	}
}

// fakeSession records the order of lock operations.
type fakeSession struct {
	check *fakeCheck

	mu         sync.Mutex
	events     []string
	releaseErr error
}

func (s *fakeSession) checkLock(ctx context.Context) error {
	err := s.check.check(ctx)
	s.record("check done")
	return err
}

func (s *fakeSession) release(context.Context) error {
	s.record("release")
	return s.releaseErr
}

func (s *fakeSession) record(e string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, e)
}

func (s *fakeSession) log() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.events...)
}

type fakeTicker struct{ ch chan time.Time }

func (f fakeTicker) C() <-chan time.Time { return f.ch }
func (fakeTicker) Stop()                 {}

func TestReleaseDuringCheckWaitsAndSucceeds(t *testing.T) {
	session := &fakeSession{check: newFakeCheck()}
	ticker := fakeTicker{ch: make(chan time.Time)}
	l := newLock(context.Background(), "name", session, ticker, time.Minute, discardLogger())

	ticker.ch <- time.Now()
	<-session.check.calls // a check is in flight

	released := make(chan error, 1)
	go func() { released <- l.Release(context.Background()) }()

	// Release has asked the monitor to stop; only then does the check
	// finish. A Release that cancelled the check would make it fail here.
	waitClosed(t, l.monitor.stop, "monitor stop signal")
	session.check.results <- nil

	select {
	case err := <-released:
		if err != nil {
			t.Fatalf("Release() during a check = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Release() did not return")
	}
	if got, want := session.log(), []string{"check done", "release"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("events = %v, want %v (release only after the check)", got, want)
	}
	for _, err := range session.check.contextErrors() {
		if err != nil {
			t.Errorf("in-flight check saw a cancelled context: %v", err)
		}
	}
	if isClosed(l.Lost()) {
		t.Error("Release() closed Lost()")
	}
	if err := l.Release(context.Background()); err != nil {
		t.Errorf("second Release() = %v, want nil", err)
	}
	if n := len(session.log()); n != 2 {
		t.Errorf("second Release() released again: %v", session.log())
	}
}

func TestReleaseReportsReleaseError(t *testing.T) {
	session := &fakeSession{check: newFakeCheck(), releaseErr: errLockNotHeld}
	l := newLock(context.Background(), "name", session, fakeTicker{ch: make(chan time.Time)}, time.Minute, discardLogger())
	if err := l.Release(context.Background()); !errors.Is(err, errLockNotHeld) {
		t.Errorf("Release() = %v, want errLockNotHeld", err)
	}
}

func TestAcquireLockValidatesConfig(t *testing.T) {
	tests := []struct {
		name    string
		cfg     LockConfig
		wantErr string
	}{
		{name: "no db", cfg: LockConfig{Name: "x"}, wantErr: "DB"},
		{name: "empty name", cfg: LockConfig{DB: dbForTest(t)}, wantErr: "name"},
		{name: "long name", cfg: LockConfig{DB: dbForTest(t), Name: strings.Repeat("x", 65)}, wantErr: "64"},
		{name: "negative interval", cfg: LockConfig{DB: dbForTest(t), Name: "x", CheckInterval: -time.Second}, wantErr: "interval"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := AcquireLock(context.Background(), tt.cfg)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("AcquireLock() error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestLockDefaults(t *testing.T) {
	if DefaultLockCheckInterval != 2*time.Second || DefaultLockCheckTimeout != 2*time.Second {
		t.Errorf("defaults = %v / %v, want 2s / 2s", DefaultLockCheckInterval, DefaultLockCheckTimeout)
	}
}

// dbForTest returns a pool that never reaches a server.
func dbForTest(t *testing.T) *sql.DB {
	t.Helper()
	db := sql.OpenDB(unreachableConnector{})
	t.Cleanup(func() { _ = db.Close() })
	return db
}
