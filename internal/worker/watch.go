package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// Watch defaults.
const (
	// DefaultWatchRetryBase is the first pause before the update manager
	// restarts after it failed; it doubles up to DefaultWatchRetryMax.
	DefaultWatchRetryBase = 5 * time.Second
	// DefaultWatchRetryMax caps that pause.
	DefaultWatchRetryMax = 5 * time.Minute
	// DefaultWatchSweepInterval is how often pending gaps are queued.
	DefaultWatchSweepInterval = time.Minute
)

// WatchSink is the watch service: it receives the updates, records
// whether they flow, and queues pending gaps.
type WatchSink interface {
	service.LiveSink
	SetRunning(running bool)
	// QueuePendingGaps queues the channels' pending missed ranges that the
	// cooldowns now allow.
	QueuePendingGaps(ctx context.Context) error
}

// WatchConfig configures NewWatch.
type WatchConfig struct {
	Updates service.TelegramUpdates
	Sink    WatchSink
	Login   LoginStatus
	// Fence is closed when the instance lock is lost: the update manager
	// stops at once and the watch never restarts it.
	Fence <-chan struct{}
	// RetryBase and RetryMax override the restart backoff when positive.
	RetryBase time.Duration
	RetryMax  time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// After waits on the clock, like time.After; nil means time.After.
	After func(time.Duration) <-chan time.Time
	// SweepInterval is the pause between two sweeps of the pending gaps;
	// zero means DefaultWatchSweepInterval.
	SweepInterval time.Duration
	// SweepAfter times the sweeps, like time.After; nil means time.After.
	SweepAfter func(time.Duration) <-chan time.Time
	// Log receives lifecycle events and error classes only.
	Log *slog.Logger
}

// Watch runs the account's update stream while the login is authorized:
// it starts the update manager when the account becomes authorized (at
// startup or after a login), stops it when the authorization ends (a
// logout or auth_lost) or the instance lock is lost, and restarts it with
// backoff when it fails. The manager resumes from the stored update
// state, so a restart fetches what it missed. Meanwhile it sweeps the
// pending gaps every SweepInterval, logged in or not: they only need
// MySQL.
type Watch struct {
	updates   service.TelegramUpdates
	sink      WatchSink
	login     LoginStatus
	fence     <-chan struct{}
	retryBase time.Duration
	retryMax  time.Duration
	now       func() time.Time
	after     func(time.Duration) <-chan time.Time
	sweep     time.Duration
	sweepWait func(time.Duration) <-chan time.Time
	log       *slog.Logger

	mu      sync.Mutex
	started bool
	cancel  context.CancelFunc
	done    chan struct{}
}

// NewWatch validates cfg.
func NewWatch(cfg WatchConfig) (*Watch, error) {
	if cfg.Updates == nil || cfg.Sink == nil || cfg.Login == nil {
		return nil, errors.New("watch: updates, sink and login are required")
	}
	cfg.RetryBase = orDefault(cfg.RetryBase, DefaultWatchRetryBase)
	cfg.RetryMax = max(orDefault(cfg.RetryMax, DefaultWatchRetryMax), cfg.RetryBase)
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.After == nil {
		cfg.After = time.After
	}
	if cfg.SweepAfter == nil {
		cfg.SweepAfter = time.After
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	return &Watch{
		updates: cfg.Updates, sink: cfg.Sink, login: cfg.Login, fence: cfg.Fence,
		retryBase: cfg.RetryBase, retryMax: cfg.RetryMax, now: cfg.Now, after: cfg.After,
		sweep: orDefault(cfg.SweepInterval, DefaultWatchSweepInterval), sweepWait: cfg.SweepAfter, log: cfg.Log,
		done: make(chan struct{}),
	}, nil
}

// Start runs the watch in the background until ctx ends or Shutdown is
// called. Call it once.
func (w *Watch) Start(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.started {
		return errors.New("watch already started")
	}
	w.started = true
	runCtx, cancel := context.WithCancel(ctx)
	w.cancel = cancel
	go w.run(runCtx)
	return nil
}

// Shutdown stops the update manager and waits until it has stopped or ctx
// ends. On a watch never started it closes Done, and Start then fails.
func (w *Watch) Shutdown(ctx context.Context) error {
	w.mu.Lock()
	cancel := w.cancel
	if !w.started {
		w.started = true
		close(w.done)
	}
	w.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	select {
	case <-w.done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("waiting for the live watch: %w", ctx.Err())
	}
}

// Done is closed when the started watch has stopped, or by Shutdown when
// it never started.
func (w *Watch) Done() <-chan struct{} { return w.done }

// errLoginChanged ends a run when the authorization ended or changed.
var errLoginChanged = errors.New("the login is no longer authorized")

func (w *Watch) run(ctx context.Context) {
	var sweeper sync.WaitGroup
	defer close(w.done)
	sweepCtx, stopSweeps := context.WithCancel(ctx)
	defer sweeper.Wait()
	defer stopSweeps()
	sweeper.Go(func() { w.sweepLoop(sweepCtx) })
	w.log.InfoContext(ctx, "Live watch started")
	defer w.log.Info("Live watch stopped")
	backoff := w.retryBase
	for ctx.Err() == nil && !w.fenced() {
		changed := w.login.Changed()
		st := w.login.Status(ctx)
		if st.State != service.StateAuthorized || st.User == nil {
			select {
			case <-ctx.Done():
			case <-w.fence:
			case <-changed:
			}
			continue
		}
		began := w.now()
		err := w.watch(ctx, st.User.ID, changed)
		switch {
		case ctx.Err() != nil, w.fenced():
			return
		case errors.Is(err, errLoginChanged):
			w.log.InfoContext(ctx, "Live watch paused: the account is no longer authorized")
			backoff = w.retryBase
			continue
		}
		if w.now().Sub(began) >= w.retryMax {
			// It ran for a while: a new failure starts the backoff over.
			backoff = w.retryBase
		}
		w.log.WarnContext(ctx, "Telegram update manager stopped; restarting", service.LogError(err), "retry_in", backoff)
		select {
		case <-ctx.Done():
		case <-w.fence:
		case <-w.after(backoff):
		}
		backoff = min(2*backoff, w.retryMax)
	}
}

// sweepLoop queues the pending gaps every sweep interval until ctx ends or
// the lock is lost.
func (w *Watch) sweepLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.fence:
			return
		case <-w.sweepWait(w.sweep):
		}
		if w.fenced() {
			return
		}
		if err := w.sink.QueuePendingGaps(ctx); err != nil && ctx.Err() == nil && !errors.Is(err, service.ErrFenced) {
			w.log.WarnContext(ctx, "Sweeping the pending gaps failed", "error_class", service.ErrorClass(err))
		}
	}
}

// watch runs the update manager for userID until it fails, ctx ends, the
// lock is lost or the login changes, and waits until it has stopped. The
// status reads running from the manager's start until it stops.
func (w *Watch) watch(ctx context.Context, userID int64, changed <-chan struct{}) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	errc := make(chan error, 1)
	started := func() {
		w.sink.SetRunning(true)
		w.log.InfoContext(ctx, "Telegram update manager running")
	}
	go func() { errc <- w.updates.WatchUpdates(runCtx, userID, w.sink, started) }()
	// After the goroutine has returned: errc is read before this runs.
	defer w.sink.SetRunning(false)
	stop := func(reason error) error {
		cancel()
		if err := <-errc; err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, service.ErrFenced) {
			w.log.WarnContext(ctx, "Telegram update manager stopped with an error", service.LogError(err))
		}
		return reason
	}
	for {
		select {
		case err := <-errc:
			return err
		case <-w.fence:
			w.log.WarnContext(ctx, "Instance lock lost; stopping the update manager")
			return stop(service.ErrFenced)
		case <-ctx.Done():
			return stop(ctx.Err())
		case <-changed:
			changed = w.login.Changed()
			st := w.login.Status(ctx)
			if st.State != service.StateAuthorized || st.User == nil || st.User.ID != userID {
				return stop(errLoginChanged)
			}
		}
	}
}

func (w *Watch) fenced() bool {
	select {
	case <-w.fence:
		return true
	default:
		return false
	}
}
