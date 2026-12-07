package main

import (
	"context"
	"database/sql"
	"log/slog"
	"sync"
	"time"
)

// shutdownDeadline fixes one deadline for the whole shutdown: timeout after
// the moment shutdown starts (the signal, or Run returning on its own). The
// HTTP server shuts down first inside App.Run, measured from the same
// moment; every later step only gets what remains.
type shutdownDeadline struct {
	timeout time.Duration
	now     func() time.Time

	once    sync.Once
	at      time.Time
	started chan struct{}
}

func newShutdownDeadline(timeout time.Duration, now func() time.Time) *shutdownDeadline {
	return &shutdownDeadline{timeout: timeout, now: now, started: make(chan struct{})}
}

// start fixes the deadline on its first call and returns it.
func (d *shutdownDeadline) start() time.Time {
	d.once.Do(func() {
		d.at = d.now().Add(d.timeout)
		close(d.started)
	})
	return d.at
}

// watch starts the deadline as soon as ctx ends (the shutdown signal).
func (d *shutdownDeadline) watch(ctx context.Context) {
	go func() {
		<-ctx.Done()
		d.start()
	}()
}

// shutdownSequence runs cleanup steps after the HTTP server has stopped.
// Steps run last-in-first-out, like defers: register each resource's step
// right after creating it, and dependents are torn down before what they
// depend on (the instance lock before the MySQL pool, the pool before
// telemetry).
type shutdownSequence struct {
	steps []shutdownStep
}

type shutdownStep struct {
	name string
	run  func(ctx context.Context) error
}

func (s *shutdownSequence) add(name string, run func(ctx context.Context) error) {
	s.steps = append(s.steps, shutdownStep{name: name, run: run})
}

// run executes every step, newest first, each under the shared deadline, so
// a slow step leaves less time to the next instead of extending shutdown.
// A failing step is logged and does not stop the others.
func (s *shutdownSequence) run(deadline time.Time, log *slog.Logger) {
	for i := len(s.steps) - 1; i >= 0; i-- {
		step := s.steps[i]
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		if err := step.run(ctx); err != nil {
			log.Error("Shutdown step failed", "step", step.name, "error", err)
		}
		cancel()
	}
}

// closeMySQL closes the pool, giving up when ctx ends: sql.DB.Close waits
// for queries in progress and takes no context.
func closeMySQL(ctx context.Context, db *sql.DB) error {
	done := make(chan error, 1)
	go func() { done <- db.Close() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
