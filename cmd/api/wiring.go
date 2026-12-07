package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"

	"go.opentelemetry.io/otel/metric"

	"github.com/martinezsaweczko/telegram-download-golang/internal/app"
	"github.com/martinezsaweczko/telegram-download-golang/internal/config"
	mysqlrepo "github.com/martinezsaweczko/telegram-download-golang/internal/repository/mysql"
	"github.com/martinezsaweczko/telegram-download-golang/internal/secretbox"
	tgclient "github.com/martinezsaweczko/telegram-download-golang/internal/telegram"
)

// lockApp names the application in the instance lock.
const lockApp = "telegram-download-golang"

// sessionKeyVersion labels values sealed with the configured session key.
const sessionKeyVersion = 1

// deps are the parts of the wiring that tests replace: the database, the
// instance lock and the Telegram client.
type deps struct {
	// openMySQL opens and pings the pool, then applies migrations.
	openMySQL func(ctx context.Context, cfg *config.Config, log *slog.Logger) (*sql.DB, error)
	// acquireLock takes the single-instance lock on db.
	acquireLock func(ctx context.Context, db *sql.DB, cfg *config.Config, database string, log *slog.Logger) (app.InstanceLock, error)
	// newTelegram builds the Telegram client; it does not connect. The
	// client stops persisting its session once lock is lost.
	newTelegram func(db *sql.DB, cfg *config.Config, log *slog.Logger, meter metric.MeterProvider, lock app.InstanceLock) (app.TelegramClient, error)
	// started, when set, is called once the application serves. Tests use
	// it to wait without polling.
	started func()
}

func productionDeps() deps {
	return deps{
		openMySQL:   openMySQL,
		acquireLock: acquireInstanceLock,
		newTelegram: newTelegramClient,
	}
}

// acquireInstanceLock takes the MySQL lock named after the database and the
// account, so a second instance for the same account fails at startup
// instead of sharing the session.
func acquireInstanceLock(ctx context.Context, db *sql.DB, cfg *config.Config, database string, log *slog.Logger) (app.InstanceLock, error) {
	lock, err := mysqlrepo.AcquireLock(ctx, mysqlrepo.LockConfig{
		DB:            db,
		Name:          mysqlrepo.LockName(lockApp, database, cfg.Telegram.AccountKey),
		CheckInterval: cfg.MySQL.LockCheckInterval,
		CheckTimeout:  cfg.MySQL.LockCheckTimeout,
		Log:           log,
	})
	if errors.Is(err, mysqlrepo.ErrLockHeld) {
		return nil, fmt.Errorf("%w: another instance is running for this Telegram account and database; stop it before starting this one (on Kubernetes use strategy Recreate)", err)
	}
	if err != nil {
		return nil, err
	}
	return lock, nil
}

// newTelegramClient builds the Telegram client on the encrypted MySQL
// session store.
func newTelegramClient(db *sql.DB, cfg *config.Config, log *slog.Logger, meter metric.MeterProvider, lock app.InstanceLock) (app.TelegramClient, error) {
	box, err := secretbox.New(cfg.Session.Key.Bytes(), sessionKeyVersion)
	if err != nil {
		return nil, fmt.Errorf("session encryption: %w", err)
	}
	store, err := mysqlrepo.NewSessionStore(mysqlrepo.SessionStoreConfig{DB: db, Box: box, AccountKey: cfg.Telegram.AccountKey})
	if err != nil {
		return nil, err
	}
	client, err := tgclient.New(tgclient.Config{
		APIID:         cfg.Telegram.APIID,
		APIHash:       cfg.Telegram.APIHash.Reveal(),
		Phone:         cfg.Telegram.Phone.Reveal(),
		Session:       sessionStore{store: store, lost: lock.Lost()},
		AppVersion:    version,
		MeterProvider: meter,
		Log:           log,
	})
	if err != nil {
		return nil, err
	}
	return client, nil
}

// mysqlSessionStore is the part of *mysqlrepo.SessionStore the client uses.
type mysqlSessionStore interface {
	Load(ctx context.Context) ([]byte, error)
	Store(ctx context.Context, data []byte) error
}

// errSessionWriteRefused is returned for a session write after the instance
// lock was lost.
var errSessionWriteRefused = errors.New("refusing to store the Telegram session: the instance lock was lost")

// sessionStore maps the MySQL store's not-found error to the Telegram
// adapter's, so neither package imports the other. Once lost is closed it
// refuses writes: a late write from a stopping client must not overwrite
// the session of the instance that now holds the lock.
type sessionStore struct {
	store mysqlSessionStore
	lost  <-chan struct{}
}

func (s sessionStore) Load(ctx context.Context) ([]byte, error) {
	data, err := s.store.Load(ctx)
	if errors.Is(err, mysqlrepo.ErrSessionNotFound) {
		return nil, tgclient.ErrSessionNotFound
	}
	return data, err
}

func (s sessionStore) Store(ctx context.Context, data []byte) error {
	select {
	case <-s.lost:
		return errSessionWriteRefused
	default:
	}
	return s.store.Store(ctx, data)
}

// accountKeyPrefix returns the start of the account key, enough to tell
// accounts apart in logs.
func accountKeyPrefix(key string) string {
	const n = 9 // "acct-" and 4 hex digits
	if len(key) <= n {
		return key
	}
	return key[:n] + "..."
}
