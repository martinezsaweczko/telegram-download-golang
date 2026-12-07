package mysql

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// Lock defaults.
const (
	// DefaultLockCheckInterval is how often the lock is re-confirmed.
	DefaultLockCheckInterval = 2 * time.Second
	// DefaultLockCheckTimeout bounds one confirmation query.
	DefaultLockCheckTimeout = 2 * time.Second

	// maxLockNameLen is MySQL's limit for GET_LOCK names.
	maxLockNameLen = 64
)

var (
	// ErrLockHeld reports that another MySQL session holds the lock: another
	// instance of the service is running against this account and database.
	ErrLockHeld = errors.New("instance lock is held by another session")

	// errLockNotHeld reports that a check found the lock free or held by
	// another session, or that RELEASE_LOCK found it not held.
	errLockNotHeld = errors.New("instance lock is no longer held by this session")
)

// LockName derives a GET_LOCK name from the application name, the database
// name and the account key. GET_LOCK names are server-wide, so the database
// keeps two deployments on one server (staging and production) from
// blocking each other. Names longer than MySQL's 64-character limit are
// replaced by the hex SHA-256 of the full name, which is 64 characters.
func LockName(app, database, accountKey string) string {
	name := app + ":" + database + ":" + accountKey
	if len(name) <= maxLockNameLen {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:])
}

// Ticker delivers the periodic lock checks. TimeTicker adapts *time.Ticker.
type Ticker interface {
	C() <-chan time.Time
	Stop()
}

// TimeTicker adapts *time.Ticker to Ticker.
type TimeTicker struct{ *time.Ticker }

// C returns the ticker's channel.
func (t TimeTicker) C() <-chan time.Time { return t.Ticker.C }

// LockConfig configures AcquireLock.
type LockConfig struct {
	DB *sql.DB
	// Name is the GET_LOCK name, at most 64 characters (see LockName).
	Name string
	// CheckInterval is how often the lock is re-confirmed; zero means
	// DefaultLockCheckInterval.
	CheckInterval time.Duration
	// CheckTimeout bounds one confirmation; zero means DefaultLockCheckTimeout.
	CheckTimeout time.Duration
	// NewTicker creates the check ticker; nil uses time.NewTicker.
	NewTicker func(time.Duration) Ticker
	// Log receives lock events; nil discards them.
	Log *slog.Logger
}

// Lock is a MySQL named lock that keeps a single instance of the service
// running per account and database. It lives in the session of one
// dedicated connection: if that session ends, MySQL releases the lock and
// another instance may take it.
//
// A monitor re-confirms the lock every CheckInterval, each check bounded by
// CheckTimeout, so a loss is detected within about CheckInterval +
// CheckTimeout (4s by default). When Lost is closed the caller must stop
// the Telegram client immediately: from then on another instance may be
// using the same session, and Telegram invalidates a session used from two
// connections at once (AUTH_KEY_DUPLICATED).
type Lock struct {
	name    string
	session lockSession
	monitor *lockMonitor
	ticker  Ticker

	mu       sync.Mutex
	released bool
}

// lockSession is the database side of a held lock.
type lockSession interface {
	// checkLock confirms that the session still holds the lock.
	checkLock(ctx context.Context) error
	// release releases the lock and ends the session.
	release(ctx context.Context) error
}

// AcquireLock takes the named lock with GET_LOCK(name, 0) on a dedicated
// connection, without waiting. It returns ErrLockHeld when another session
// holds it. On success a monitor re-confirms the lock and closes Lost when
// it cannot.
func AcquireLock(ctx context.Context, cfg LockConfig) (*Lock, error) {
	switch {
	case cfg.DB == nil:
		return nil, errors.New("instance lock: DB is required")
	case cfg.Name == "":
		return nil, errors.New("instance lock: name is required")
	case len(cfg.Name) > maxLockNameLen:
		return nil, fmt.Errorf("instance lock: name must be at most %d characters", maxLockNameLen)
	case cfg.CheckInterval < 0 || cfg.CheckTimeout < 0:
		return nil, errors.New("instance lock: check interval and timeout cannot be negative")
	}
	if cfg.CheckInterval == 0 {
		cfg.CheckInterval = DefaultLockCheckInterval
	}
	if cfg.CheckTimeout == 0 {
		cfg.CheckTimeout = DefaultLockCheckTimeout
	}
	if cfg.NewTicker == nil {
		cfg.NewTicker = func(d time.Duration) Ticker { return TimeTicker{time.NewTicker(d)} }
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}

	conn, err := cfg.DB.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("instance lock: getting a dedicated connection: %w", err)
	}
	var got sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 0)", cfg.Name).Scan(&got); err != nil {
		discardConn(conn)
		return nil, fmt.Errorf("instance lock: GET_LOCK: %w", err)
	}
	if !got.Valid || got.Int64 != 1 {
		// GET_LOCK returns 0 when another session holds the lock, NULL on
		// an error. Neither leaves this session holding it.
		_ = conn.Close()
		if !got.Valid {
			return nil, errors.New("instance lock: GET_LOCK returned NULL")
		}
		return nil, ErrLockHeld
	}
	session := &sqlLockSession{conn: conn, name: cfg.Name}
	return newLock(ctx, cfg.Name, session, cfg.NewTicker(cfg.CheckInterval), cfg.CheckTimeout, cfg.Log.With("lock", cfg.Name)), nil
}

// newLock starts the monitor of a held lock. ctx only supplies values: the
// monitor outlives it and stops on Release.
func newLock(ctx context.Context, name string, session lockSession, ticker Ticker, checkTimeout time.Duration, log *slog.Logger) *Lock {
	l := &Lock{name: name, session: session, ticker: ticker}
	l.monitor = newLockMonitor(ticker.C(), session.checkLock, checkTimeout, log)
	go l.monitor.run(context.WithoutCancel(ctx))
	return l
}

// Name returns the lock name.
func (l *Lock) Name() string { return l.name }

// Lost is closed when the lock can no longer be confirmed: the connection
// failed or was killed, a check timed out, or another session holds the
// lock. It is not closed by Release.
func (l *Lock) Lost() <-chan struct{} { return l.monitor.lost }

// Err returns why the lock was lost, or nil while it is held.
func (l *Lock) Err() error { return l.monitor.err() }

// Release stops the monitor, releases the lock and closes its connection.
// A check in progress finishes first, under its own timeout, so Release
// never interrupts a query on the lock's connection. The connection is
// discarded rather than returned to the pool, so a session that might still
// hold the lock is never reused. Calling Release again does nothing.
func (l *Lock) Release(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released {
		return nil
	}
	l.released = true

	l.monitor.halt()
	<-l.monitor.done
	l.ticker.Stop()
	return l.session.release(ctx)
}

// sqlLockSession is a lock held by a dedicated MySQL connection.
type sqlLockSession struct {
	conn *sql.Conn
	name string
}

func (s *sqlLockSession) checkLock(ctx context.Context) error {
	var held sql.NullBool
	if err := s.conn.QueryRowContext(ctx, "SELECT IS_USED_LOCK(?) = CONNECTION_ID()", s.name).Scan(&held); err != nil {
		return fmt.Errorf("confirming lock: %w", err)
	}
	if !held.Valid || !held.Bool {
		return errLockNotHeld
	}
	return nil
}

func (s *sqlLockSession) release(ctx context.Context) error {
	defer discardConn(s.conn)
	var released sql.NullInt64
	if err := s.conn.QueryRowContext(ctx, "SELECT RELEASE_LOCK(?)", s.name).Scan(&released); err != nil {
		return fmt.Errorf("instance lock: RELEASE_LOCK: %w", err)
	}
	if !released.Valid || released.Int64 != 1 {
		return errLockNotHeld
	}
	return nil
}

// discardConn closes conn without returning it to the pool. Closing the
// session releases any lock it holds.
func discardConn(conn *sql.Conn) {
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	_ = conn.Close()
}

// lockMonitor runs check on every tick and closes lost on the first failure.
type lockMonitor struct {
	ticks   <-chan time.Time
	check   func(context.Context) error
	timeout time.Duration
	log     *slog.Logger

	lost     chan struct{}
	done     chan struct{}
	stop     chan struct{}
	stopOnce sync.Once

	mu    sync.Mutex
	cause error
}

func newLockMonitor(ticks <-chan time.Time, check func(context.Context) error, timeout time.Duration, log *slog.Logger) *lockMonitor {
	return &lockMonitor{
		ticks:   ticks,
		check:   check,
		timeout: timeout,
		log:     log,
		lost:    make(chan struct{}),
		done:    make(chan struct{}),
		stop:    make(chan struct{}),
	}
}

// halt asks the monitor to stop. A check in progress is not cancelled: it
// finishes under its own timeout, and its result is ignored.
func (m *lockMonitor) halt() {
	m.stopOnce.Do(func() { close(m.stop) })
}

// run checks the lock until halted (a deliberate stop, never a loss) or a
// check fails. ctx bounds the checks; it is not cancelled by halt.
func (m *lockMonitor) run(ctx context.Context) {
	defer close(m.done)
	for {
		select {
		case <-m.stop:
			return
		case <-m.ticks:
		}
		checkCtx, cancel := context.WithTimeout(ctx, m.timeout)
		err := m.check(checkCtx)
		cancel()
		select {
		case <-m.stop:
			// Halted during the check: Release takes over.
			return
		default:
		}
		if err != nil {
			m.mu.Lock()
			m.cause = err
			m.mu.Unlock()
			m.log.ErrorContext(ctx, "Instance lock lost", "error", err)
			close(m.lost)
			return
		}
	}
}

func (m *lockMonitor) err() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cause
}
