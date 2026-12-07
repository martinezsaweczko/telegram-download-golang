//go:build integration

package mysql

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// manualTicker is a Ticker driven by the test.
type manualTicker struct{ ch chan time.Time }

func newManualTicker() *manualTicker { return &manualTicker{ch: make(chan time.Time)} }

func (m *manualTicker) C() <-chan time.Time { return m.ch }
func (*manualTicker) Stop()                 {}

func acquire(t *testing.T, cfg LockConfig) *Lock {
	t.Helper()
	l, err := AcquireLock(t.Context(), cfg)
	if err != nil {
		t.Fatalf("AcquireLock() error = %v", err)
	}
	t.Cleanup(func() { _ = l.Release(context.Background()) })
	return l
}

func TestLockIsExclusiveAcrossPools(t *testing.T) {
	dsn := newDatabase(t)
	poolA, poolB := openDB(t, dsn), openDB(t, dsn)
	name := LockName("tdg-it", "it", t.Name())

	a := acquire(t, LockConfig{DB: poolA, Name: name, NewTicker: func(time.Duration) Ticker { return newManualTicker() }})

	if _, err := AcquireLock(t.Context(), LockConfig{DB: poolB, Name: name}); !errors.Is(err, ErrLockHeld) {
		t.Fatalf("second AcquireLock() error = %v, want ErrLockHeld", err)
	}
	// Another connection of the same pool is another session too.
	if _, err := AcquireLock(t.Context(), LockConfig{DB: poolA, Name: name}); !errors.Is(err, ErrLockHeld) {
		t.Fatalf("AcquireLock() from the holder's pool error = %v, want ErrLockHeld", err)
	}

	// Release, then re-acquire from the other pool, then from the first.
	if err := a.Release(t.Context()); err != nil {
		t.Fatalf("Release() error = %v", err)
	}
	if err := a.Release(t.Context()); err != nil {
		t.Errorf("second Release() error = %v, want nil", err)
	}
	select {
	case <-a.Lost():
		t.Error("Release() closed Lost()")
	default:
	}
	b := acquire(t, LockConfig{DB: poolB, Name: name})
	if err := b.Release(t.Context()); err != nil {
		t.Fatalf("Release(b) error = %v", err)
	}
	acquire(t, LockConfig{DB: poolA, Name: name})
}

func TestLockLossDetectedAfterKill(t *testing.T) {
	dsn := newDatabase(t)
	holderPool, otherPool := openDB(t, dsn), openDB(t, dsn)
	name := LockName("tdg-it", "it", t.Name())
	ticker := newManualTicker()
	l := acquire(t, LockConfig{DB: holderPool, Name: name, NewTicker: func(time.Duration) Ticker { return ticker }})

	// A passing check keeps the lock.
	ticker.ch <- time.Now()
	ticker.ch <- time.Now() // accepted only once the first check finished
	if l.Err() != nil {
		t.Fatalf("Err() = %v while held", l.Err())
	}

	var holder int64
	if err := otherPool.QueryRowContext(t.Context(), "SELECT IS_USED_LOCK(?)", name).Scan(&holder); err != nil {
		t.Fatalf("IS_USED_LOCK: %v", err)
	}
	// KILL takes no placeholder; holder is an integer read from MySQL.
	if _, err := otherPool.ExecContext(t.Context(), fmt.Sprintf("KILL %d", holder)); err != nil {
		t.Fatalf("KILL %d: %v", holder, err)
	}

	// Tick until the monitor notices; it stops receiving once it has.
	deadline := time.After(30 * time.Second)
	for lost := false; !lost; {
		select {
		case ticker.ch <- time.Now():
		case <-l.Lost():
			lost = true
		case <-deadline:
			t.Fatal("lock loss not detected after KILL")
		}
	}
	if l.Err() == nil {
		t.Error("Err() = nil after loss")
	}
	// Release still cleans up, and reports that the lock was not released.
	if err := l.Release(t.Context()); err == nil {
		t.Error("Release() after loss = nil, want an error")
	}
	// The killed session released the lock server-side.
	acquire(t, LockConfig{DB: otherPool, Name: name})
}
