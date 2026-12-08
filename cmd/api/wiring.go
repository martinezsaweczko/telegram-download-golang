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
	"github.com/martinezsaweczko/telegram-download-golang/internal/repository/filestore"
	mysqlrepo "github.com/martinezsaweczko/telegram-download-golang/internal/repository/mysql"
	"github.com/martinezsaweczko/telegram-download-golang/internal/secretbox"
	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
	tgclient "github.com/martinezsaweczko/telegram-download-golang/internal/telegram"
	"github.com/martinezsaweczko/telegram-download-golang/internal/worker"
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
	// newDownloads builds the download worker on the storage root and the
	// document queue.
	newDownloads func(db *sql.DB, cfg *config.Config, log *slog.Logger, lock app.InstanceLock, client app.TelegramClient, login *service.LoginService) (app.DownloadWorker, error)
	// newCatalog builds the channel, job and document services and the
	// backfill runner.
	newCatalog func(db *sql.DB, cfg *config.Config, log *slog.Logger, lock app.InstanceLock, client app.TelegramClient, login *service.LoginService, downloads app.DownloadWorker) (*app.Catalog, error)
	// started, when set, is called once the application serves. Tests use
	// it to wait without polling.
	started func()
}

func productionDeps() deps {
	return deps{
		openMySQL:    openMySQL,
		acquireLock:  acquireInstanceLock,
		newTelegram:  newTelegramClient,
		newDownloads: newDownloadWorker,
		newCatalog:   newCatalog,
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
		APIID:           cfg.Telegram.APIID,
		APIHash:         cfg.Telegram.APIHash.Reveal(),
		Phone:           cfg.Telegram.Phone.Reveal(),
		Session:         sessionStore{store: store, lost: lock.Lost()},
		AppVersion:      version,
		MeterProvider:   meter,
		Log:             log,
		DownloadThreads: cfg.Download.Threads,
		AccessHashes:    fencedAccessHashes{store: mysqlrepo.NewUpdateStateStore(db), lost: lock.Lost()},
	})
	if err != nil {
		return nil, err
	}
	return client, nil
}

// newDownloadWorker opens the storage root, refusing a root without its
// marker or not writable, and builds the download worker with retention
// on it. Starting it first checks the marker's root ID against MySQL. The
// worker and retention write and delete nothing once the instance lock is
// lost.
func newDownloadWorker(db *sql.DB, cfg *config.Config, log *slog.Logger, lock app.InstanceLock, client app.TelegramClient, login *service.LoginService) (app.DownloadWorker, error) {
	store, err := filestore.Open(filestore.Config{
		Root:         cfg.Storage.Root,
		InitRoot:     cfg.Storage.InitRoot,
		MaxFileBytes: cfg.Storage.MaxFileBytes,
		MinFreeBytes: cfg.Storage.MinFreeBytes,
		Log:          log,
	})
	if err != nil {
		return nil, err
	}
	docs := mysqlrepo.NewDocumentStore(db)
	retention, err := service.NewRetention(service.RetentionConfig{
		Store:                      store,
		Documents:                  docs,
		ThresholdPercent:           cfg.Storage.EvictThresholdPercent,
		MinFreeBytes:               cfg.Storage.MinFreeBytes,
		MaxFileBytes:               cfg.Storage.MaxFileBytes,
		CapacityBytes:              cfg.Storage.CapacityBytes,
		MaxEvictBytesPerRun:        cfg.Storage.EvictMaxBytesPerRun,
		MaxEvictFilesPerRun:        cfg.Storage.EvictMaxFilesPerRun,
		ReconcileMaxMissingPercent: cfg.Storage.ReconcileMaxMissingPercent,
		ReconcileMinMissing:        cfg.Storage.ReconcileMinMissing,
		AllowMassReconcile:         cfg.Storage.AllowMassReconcile,
		Fence:                      lock.Lost(),
		Log:                        log,
	})
	if err != nil {
		return nil, errors.Join(err, store.Close())
	}
	w, err := worker.New(worker.Config{
		Documents:       docs,
		Files:           store,
		Telegram:        client,
		AccessHashes:    mysqlrepo.NewUpdateStateStore(db),
		Login:           login,
		Retention:       retention,
		MaxAttempts:     cfg.Download.MaxAttempts,
		BreakerFailures: cfg.Download.BreakerFailures,
		Fence:           lock.Lost(),
		Log:             log,
	})
	if err != nil {
		return nil, errors.Join(err, store.Close())
	}
	return &downloads{worker: w, store: store, roots: mysqlrepo.NewStorageRootStore(db), initRoot: cfg.Storage.InitRoot}, nil
}

// downloads checks the storage root's identity before the worker starts,
// and closes the root after the worker stops.
type downloads struct {
	worker   downloadWorker
	store    *filestore.Store
	roots    service.StorageRoots
	initRoot bool
}

// downloadWorker is the part of *worker.Worker downloads uses.
type downloadWorker interface {
	Start(ctx context.Context) error
	Shutdown(ctx context.Context) error
	Wake()
}

var _ downloadWorker = (*worker.Worker)(nil)

func (d *downloads) Start(ctx context.Context) error {
	// Before recovery, which marks missing files evicted: a different
	// storage mounted in place must be refused, not reconciled.
	if err := service.VerifyStorageRoot(ctx, d.roots, d.store.RootID(), d.initRoot); err != nil {
		return errors.Join(err, d.store.Close())
	}
	if err := d.worker.Start(ctx); err != nil {
		return errors.Join(err, d.store.Close())
	}
	return nil
}

func (d *downloads) Wake() { d.worker.Wake() }

func (d *downloads) Shutdown(ctx context.Context) error {
	err := d.worker.Shutdown(ctx)
	if err != nil {
		// The worker may still use the root; leave it open.
		return err
	}
	return d.store.Close()
}

// newCatalog builds the services behind the channel, job and document
// endpoints and the backfill runner. The runner wakes the download worker
// after queueing documents; a new job wakes the runner. Neither writes once
// the instance lock is lost.
func newCatalog(db *sql.DB, cfg *config.Config, log *slog.Logger, lock app.InstanceLock, client app.TelegramClient, login *service.LoginService, downloads app.DownloadWorker) (*app.Catalog, error) {
	channels := mysqlrepo.NewChannelStore(db)
	jobs := mysqlrepo.NewJobStore(db)
	var waker worker.Waker
	if downloads != nil {
		waker = downloads
	}
	runner, err := worker.NewBackfill(worker.BackfillConfig{
		Jobs:            jobs,
		Telegram:        client,
		AccessHashes:    mysqlrepo.NewUpdateStateStore(db),
		Login:           login,
		Downloads:       waker,
		Fence:           lock.Lost(),
		PageSize:        cfg.Backfill.PageSize,
		PageDelay:       cfg.Backfill.PageDelay,
		BreakerFailures: cfg.Backfill.BreakerFailures,
		MaxJobFailures:  cfg.Backfill.MaxJobFailures,
		Log:             log,
	})
	if err != nil {
		return nil, err
	}
	channelService, err := service.NewChannelService(service.ChannelServiceConfig{
		Channels: channels, Telegram: client, Login: login,
		DialogsCacheTTL: cfg.Channels.DialogsCacheTTL, ResolvesPerHour: cfg.Channels.ResolvesPerHour, MaxChannels: cfg.Channels.MaxChannels,
	})
	if err != nil {
		return nil, err
	}
	jobService, err := service.NewJobService(service.JobServiceConfig{Jobs: jobs, Channels: channels, Wake: runner.Wake, Cooldown: cfg.Backfill.Cooldown})
	if err != nil {
		return nil, err
	}
	documentService, err := service.NewDocumentService(mysqlrepo.NewDocumentStore(db))
	if err != nil {
		return nil, err
	}
	return &app.Catalog{Channels: channelService, Jobs: jobService, Documents: documentService, Backfill: runner}, nil
}

// errAccessHashWriteRefused is returned for an access hash write after the
// instance lock was lost.
var errAccessHashWriteRefused = errors.New("refusing to store a channel access hash: the instance lock was lost")

// fencedAccessHashes stores the channel access hashes the client sees, and
// refuses writes once lost is closed.
type fencedAccessHashes struct {
	store service.ChannelAccessHashStore
	lost  <-chan struct{}
}

func (f fencedAccessHashes) GetChannelAccessHash(ctx context.Context, userID, channelID int64) (int64, bool, error) {
	return f.store.GetChannelAccessHash(ctx, userID, channelID)
}

func (f fencedAccessHashes) SetChannelAccessHash(ctx context.Context, userID, channelID, accessHash int64) error {
	select {
	case <-f.lost:
		return errAccessHashWriteRefused
	default:
	}
	return f.store.SetChannelAccessHash(ctx, userID, channelID, accessHash)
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
