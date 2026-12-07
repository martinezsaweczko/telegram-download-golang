package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func TestShutdownDeadlineIsFixedOnce(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	d := newShutdownDeadline(30*time.Second, clock.Now)
	want := clock.Now().Add(30 * time.Second)

	if got := d.start(); !got.Equal(want) {
		t.Fatalf("start() = %v, want %v", got, want)
	}
	clock.advance(20 * time.Second)
	if got := d.start(); !got.Equal(want) {
		t.Errorf("second start() = %v, want the first deadline %v", got, want)
	}
}

func TestShutdownDeadlineStartsWhenContextEnds(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	d := newShutdownDeadline(30*time.Second, clock.Now)
	ctx, cancel := context.WithCancel(context.Background())
	d.watch(ctx)

	signalTime := clock.Now()
	cancel() // the signal arrives
	<-d.started
	clock.advance(10 * time.Second) // the HTTP shutdown takes 10s
	if got, want := d.start(), signalTime.Add(30*time.Second); !got.Equal(want) {
		t.Errorf("deadline = %v, want signal time + timeout %v", got, want)
	}
}

func TestShutdownSequenceRunsLastInFirstOutUnderOneDeadline(t *testing.T) {
	deadline := time.Now().Add(time.Hour)
	var order []string
	var deadlines []time.Time
	step := func(name string, err error) func(context.Context) error {
		return func(ctx context.Context) error {
			order = append(order, name)
			dl, _ := ctx.Deadline()
			deadlines = append(deadlines, dl)
			return err
		}
	}
	var seq shutdownSequence
	seq.add("telemetry", step("telemetry", nil))
	seq.add("mysql", step("mysql", errors.New("close failed")))
	seq.add("lock", step("lock", nil))

	seq.run(deadline, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if want := []string{"lock", "mysql", "telemetry"}; !reflect.DeepEqual(order, want) {
		t.Errorf("order = %v, want %v (a failing step does not stop the rest)", order, want)
	}
	for i, dl := range deadlines {
		if !dl.Equal(deadline) {
			t.Errorf("step %s deadline = %v, want the shared %v", order[i], dl, deadline)
		}
	}
}

func TestShutdownSequenceGivesLaterStepsOnlyTheRemainingTime(t *testing.T) {
	// The deadline has passed by the time the second step runs.
	deadline := time.Now().Add(-time.Second)
	var errs []error
	var seq shutdownSequence
	seq.add("second", func(ctx context.Context) error { errs = append(errs, ctx.Err()); return nil })
	seq.add("first", func(ctx context.Context) error { errs = append(errs, ctx.Err()); return nil })
	seq.run(deadline, slog.New(slog.NewTextHandler(io.Discard, nil)))
	for _, err := range errs {
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("step context error = %v, want DeadlineExceeded", err)
		}
	}
}

// blockingConnector hands out connections whose Close blocks until release.
type blockingConnector struct{ release chan struct{} }

func (c blockingConnector) Connect(context.Context) (driver.Conn, error) {
	return blockingConn(c), nil
}
func (c blockingConnector) Driver() driver.Driver { return nil }

type blockingConn struct{ release chan struct{} }

func (blockingConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unsupported") }
func (c blockingConn) Close() error                      { <-c.release; return nil }
func (blockingConn) Begin() (driver.Tx, error)           { return nil, errors.New("unsupported") }

func TestCloseMySQLRespectsTheDeadline(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	db := sql.OpenDB(blockingConnector{release: release})
	// Open one connection so Close has something to wait for.
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	_ = conn.Close() // back to the idle pool

	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if err := closeMySQL(ctx, db); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("closeMySQL() past the deadline = %v, want DeadlineExceeded", err)
	}
}

func TestCloseMySQLReturnsWhenClosed(t *testing.T) {
	release := make(chan struct{})
	close(release)
	db := sql.OpenDB(blockingConnector{release: release})
	if err := closeMySQL(context.Background(), db); err != nil {
		t.Errorf("closeMySQL() = %v, want nil", err)
	}
}
