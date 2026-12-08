package worker

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// fakeUpdates is a service.TelegramUpdates whose runs block until their
// context ends or fail() is called.
type fakeUpdates struct {
	mu      sync.Mutex
	active  int
	runs    int
	failure chan error
	// started receives the user ID of each run; stopped the error each
	// run returned.
	started chan int64
	stopped chan error
	// gate, when set, holds a run before it reports its start; reported
	// receives the user ID once it has.
	gate     chan struct{}
	reported chan int64
}

func newFakeUpdates() *fakeUpdates {
	return &fakeUpdates{failure: make(chan error), started: make(chan int64, 10), stopped: make(chan error, 10)}
}

func (f *fakeUpdates) WatchUpdates(ctx context.Context, userID int64, _ service.LiveSink, started func()) error {
	f.mu.Lock()
	f.active++
	f.runs++
	f.mu.Unlock()
	if f.gate == nil {
		started()
		f.started <- userID
	} else {
		f.started <- userID
		select {
		case <-f.gate:
			started()
			f.reported <- userID
		case <-ctx.Done():
		}
	}
	var err error
	select {
	case <-ctx.Done():
		err = ctx.Err()
	case err = <-f.failure:
	}
	f.mu.Lock()
	f.active--
	f.mu.Unlock()
	f.stopped <- err
	return err
}

func (f *fakeUpdates) runCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runs
}

func (f *fakeUpdates) activeRuns() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.active
}

// fakeWatchSink records SetRunning and the sweeps.
type fakeWatchSink struct {
	mu      sync.Mutex
	running bool
	sweeps  chan struct{}
}

func (s *fakeWatchSink) QueuePendingGaps(context.Context) error {
	if s.sweeps != nil {
		s.sweeps <- struct{}{}
	}
	return nil
}

func (s *fakeWatchSink) HandleMessage(context.Context, service.LiveMessage) error { return nil }
func (s *fakeWatchSink) HandleGap(context.Context, service.LiveGap) error         { return nil }

func (s *fakeWatchSink) SetRunning(running bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running = running
}

func (s *fakeWatchSink) isRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

type watchHarness struct {
	watch   *Watch
	updates *fakeUpdates
	sink    *fakeWatchSink
	login   *fakeLogin
	clock   *clock
	// sweepClock times the pending gap sweeps.
	sweepClock *clock
	fence      chan struct{}
}

func newWatchHarness(t *testing.T, state service.LoginState, opts ...func(*watchHarness)) *watchHarness {
	t.Helper()
	h := &watchHarness{updates: newFakeUpdates(), sink: &fakeWatchSink{}, login: newFakeLogin(state), clock: newClock(), sweepClock: newClock(), fence: make(chan struct{})}
	for _, o := range opts {
		o(h)
	}
	w, err := NewWatch(WatchConfig{Updates: h.updates, Sink: h.sink, Login: h.login, Fence: h.fence, Now: h.clock.Now, After: h.clock.After, SweepAfter: h.sweepClock.After})
	if err != nil {
		t.Fatal(err)
	}
	h.watch = w
	if err := w.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := w.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
		if n := h.updates.activeRuns(); n != 0 {
			t.Errorf("%d update manager runs still active after Shutdown", n)
		}
	})
	return h
}

func (h *watchHarness) shutdown(t *testing.T) {
	t.Helper()
	if err := h.watch.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	<-h.watch.Done()
	if n := h.updates.activeRuns(); n != 0 {
		t.Fatalf("%d update manager runs still active after Shutdown", n)
	}
	if h.sink.isRunning() {
		t.Error("status still running after Shutdown")
	}
}

func TestWatchStartsAndStops(t *testing.T) {
	h := newWatchHarness(t, service.StateAuthorized)
	if id := <-h.updates.started; id != testUserID {
		t.Fatalf("manager started for user %d, want %d", id, testUserID)
	}
	if !h.sink.isRunning() {
		t.Error("status not running while the manager runs")
	}
	h.shutdown(t)
	if err := <-h.updates.stopped; !errors.Is(err, context.Canceled) {
		t.Errorf("manager stopped with %v, want context.Canceled", err)
	}
}

func TestWatchStartsAfterALogin(t *testing.T) {
	h := newWatchHarness(t, service.StateUnauthorized)
	// Unauthorized: the watch waits on the login, without polling.
	select {
	case <-h.updates.started:
		t.Fatal("manager started while unauthorized")
	case d := <-h.clock.waits:
		t.Fatalf("the watch waited %s on the clock while unauthorized", d)
	default:
	}
	h.login.set(service.StateCodeSent)
	h.login.set(service.StateAuthorized)
	if id := <-h.updates.started; id != testUserID {
		t.Fatalf("manager started for user %d", id)
	}
	h.shutdown(t)
}

func TestWatchStopsWhenTheAuthorizationIsLost(t *testing.T) {
	h := newWatchHarness(t, service.StateAuthorized)
	<-h.updates.started
	h.login.set(service.StateFailed) // failed(auth_lost)
	if err := <-h.updates.stopped; !errors.Is(err, context.Canceled) {
		t.Fatalf("manager stopped with %v, want context.Canceled", err)
	}
	// A new login starts it again.
	h.login.set(service.StateAuthorized)
	<-h.updates.started
	h.shutdown(t)
	if h.updates.runCount() != 2 {
		t.Errorf("%d runs, want 2", h.updates.runCount())
	}
}

func TestWatchStopsAtOnceWhenTheLockIsLost(t *testing.T) {
	h := newWatchHarness(t, service.StateAuthorized)
	<-h.updates.started
	close(h.fence)
	if err := <-h.updates.stopped; !errors.Is(err, context.Canceled) {
		t.Fatalf("manager stopped with %v, want context.Canceled", err)
	}
	// The watch ends by itself and never restarts the manager.
	<-h.watch.Done()
	if h.updates.runCount() != 1 || h.updates.activeRuns() != 0 || h.sink.isRunning() {
		t.Errorf("runs %d, active %d, running %v after the lock loss", h.updates.runCount(), h.updates.activeRuns(), h.sink.isRunning())
	}
}

func TestWatchRestartsAFailedManagerWithBackoff(t *testing.T) {
	h := newWatchHarness(t, service.StateAuthorized)
	for _, want := range []time.Duration{DefaultWatchRetryBase, 2 * DefaultWatchRetryBase} {
		<-h.updates.started
		h.updates.failure <- errors.New("apply error")
		if err := <-h.updates.stopped; err == nil {
			t.Fatal("manager stopped without its error")
		}
		if got := <-h.clock.waits; got != want {
			t.Fatalf("restart after %s, want %s", got, want)
		}
		if h.updates.activeRuns() != 0 || h.sink.isRunning() {
			t.Fatal("manager counted as running during the backoff")
		}
		h.clock.advance(want)
	}
	<-h.updates.started
	h.shutdown(t)
}

func TestWatchShutdownDuringTheBackoff(t *testing.T) {
	h := newWatchHarness(t, service.StateAuthorized)
	<-h.updates.started
	h.updates.failure <- errors.New("apply error")
	<-h.clock.waits
	h.shutdown(t)
	if n := h.updates.runCount(); n != 1 {
		t.Errorf("%d runs, want 1", n)
	}
}

func TestNewWatchValidates(t *testing.T) {
	for _, cfg := range []WatchConfig{
		{Sink: &fakeWatchSink{}, Login: newFakeLogin(service.StateAuthorized)},
		{Updates: newFakeUpdates(), Login: newFakeLogin(service.StateAuthorized)},
		{Updates: newFakeUpdates(), Sink: &fakeWatchSink{}},
	} {
		if _, err := NewWatch(cfg); err == nil {
			t.Errorf("NewWatch(%+v) succeeded", cfg)
		}
	}
	w, err := NewWatch(WatchConfig{Updates: newFakeUpdates(), Sink: &fakeWatchSink{}, Login: newFakeLogin(service.StateAuthorized)})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Shutdown(context.Background()); err != nil {
		t.Errorf("Shutdown() before Start = %v", err)
	}
}

// The status reads running only once the manager has loaded its state.
func TestWatchRunningOnlyOnceTheManagerStarted(t *testing.T) {
	h := newWatchHarness(t, service.StateAuthorized, func(h *watchHarness) {
		h.updates.gate, h.updates.reported = make(chan struct{}), make(chan int64, 1)
	})
	<-h.updates.started
	if h.sink.isRunning() {
		t.Fatal("running before the manager started")
	}
	close(h.updates.gate)
	<-h.updates.reported
	if !h.sink.isRunning() {
		t.Fatal("not running after the manager started")
	}
	h.shutdown(t)
}

// Pending gaps are swept periodically, logged in or not, until shutdown.
func TestWatchSweepsPendingGaps(t *testing.T) {
	h := newWatchHarness(t, service.StateUnauthorized, func(h *watchHarness) { h.sink.sweeps = make(chan struct{}, 4) })
	for range 2 {
		if d := <-h.sweepClock.waits; d != DefaultWatchSweepInterval {
			t.Fatalf("sweep after %s, want %s", d, DefaultWatchSweepInterval)
		}
		h.sweepClock.advance(DefaultWatchSweepInterval)
		<-h.sink.sweeps
	}
	h.shutdown(t)
	if n := h.updates.runCount(); n != 0 {
		t.Errorf("%d manager runs while logged out", n)
	}
}

func TestWatchStopsSweepingOnLockLoss(t *testing.T) {
	h := newWatchHarness(t, service.StateUnauthorized, func(h *watchHarness) { h.sink.sweeps = make(chan struct{}, 4) })
	<-h.sweepClock.waits
	close(h.fence)
	<-h.watch.Done()
	h.sweepClock.advance(DefaultWatchSweepInterval)
	if n := len(h.sink.sweeps); n != 0 {
		t.Errorf("%d sweeps after the lock loss", n)
	}
}

// Done and Shutdown are safe on a watch that never started.
func TestWatchNeverStarted(t *testing.T) {
	w, err := NewWatch(WatchConfig{Updates: newFakeUpdates(), Sink: &fakeWatchSink{}, Login: newFakeLogin(service.StateAuthorized)})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-w.Done():
	default:
		t.Fatal("Done() not closed after Shutdown of a watch never started")
	}
	if err := w.Start(t.Context()); err == nil {
		t.Error("Start() after Shutdown succeeded")
	}
}
