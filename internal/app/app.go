// Package app wires the configuration, logger, observability providers,
// the single-instance lock, the Telegram client and the HTTP handlers
// together, and runs them with an ordered graceful shutdown.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/martinezsaweczko/telegram-download-golang/internal/config"
	"github.com/martinezsaweczko/telegram-download-golang/internal/model"
	"github.com/martinezsaweczko/telegram-download-golang/internal/observability"
	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
	"github.com/martinezsaweczko/telegram-download-golang/internal/transport/http/handlers"
	"github.com/martinezsaweczko/telegram-download-golang/internal/transport/http/middleware"
)

// Server defines the interface for any HTTP server implementation
// This interface is defined in the consumer (app) package
type Server interface {
	// Start binds the listener synchronously, returning any listen error, and serves in the background.
	Start() error
	// Errors reports a fatal error from the background serve loop.
	Errors() <-chan error
	Stop(ctx context.Context) error
	// Use appends middlewares to the global chain wrapping every route.
	Use(middlewares ...middleware.Middleware)
	Handle(pattern string, handler http.Handler)
	HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request))
	HandleWithMiddleware(pattern string, handler http.Handler, middlewares ...middleware.Middleware)
	HandleFuncWithMiddleware(pattern string, handler func(http.ResponseWriter, *http.Request), middlewares ...middleware.Middleware)
}

// ErrInstanceLockLost is returned by Run when the single-instance lock is
// lost. The Telegram client has been stopped: another instance may now use
// the session, and Telegram invalidates a session used from two places.
var ErrInstanceLockLost = errors.New("instance lock lost")

// lockLostShutdownTimeout bounds the client's shutdown after the lock is
// lost, which runs before every other shutdown step.
const lockLostShutdownTimeout = 5 * time.Second

// InstanceLock is a held single-instance lock.
type InstanceLock interface {
	// Lost is closed when the lock can no longer be confirmed.
	Lost() <-chan struct{}
	// Err returns why the lock was lost.
	Err() error
	// Release releases the lock.
	Release(ctx context.Context) error
}

// LockAcquirer takes the single-instance lock without waiting, or fails
// (for example because another instance holds it).
type LockAcquirer func(ctx context.Context) (InstanceLock, error)

// TelegramClient is the Telegram client: the login operations, its status,
// file access and its lifecycle.
type TelegramClient interface {
	service.TelegramAuth
	service.TelegramConnection
	service.TelegramFiles
	service.TelegramChannels
	service.TelegramUpdates
	// Start connects; ctx bounds the startup only.
	Start(ctx context.Context) error
	// Stop stops the client without waiting.
	Stop()
	// Shutdown stops the client and waits until ctx ends.
	Shutdown(ctx context.Context) error
	// Done is closed when the started client stops.
	Done() <-chan struct{}
	// Err returns why the client stopped.
	Err() error
}

// TelegramFactory builds the Telegram client. It is called only once the
// instance lock is held, so a second instance never creates one. The
// client must stop persisting its session once lock.Lost is closed.
type TelegramFactory func(lock InstanceLock) (TelegramClient, error)

// DownloadWorker processes the download queue.
type DownloadWorker interface {
	// Start recovers from a previous run and starts processing in the
	// background under ctx.
	Start(ctx context.Context) error
	// Shutdown stops claiming, requeues the download in progress and waits
	// until ctx ends.
	Shutdown(ctx context.Context) error
	// Wake makes an idle worker look at the queue now.
	Wake()
}

// DownloadsFactory builds the download worker once the instance lock is
// held and the client and login service run. The worker must stop writing
// once lock.Lost is closed.
type DownloadsFactory func(lock InstanceLock, client TelegramClient, login *service.LoginService) (DownloadWorker, error)

// BackfillRunner runs backfill jobs.
type BackfillRunner interface {
	// Start requeues the jobs a previous run left running and starts
	// running jobs in the background under ctx.
	Start(ctx context.Context) error
	// Shutdown stops the runner at a page boundary, leaving its job queued
	// with its cursor, and waits until ctx ends.
	Shutdown(ctx context.Context) error
}

// WatchRunner runs the live update stream.
type WatchRunner interface {
	// Start runs the watch in the background under ctx: the update
	// manager runs while the login is authorized.
	Start(ctx context.Context) error
	// Shutdown stops the update manager and waits until ctx ends.
	Shutdown(ctx context.Context) error
}

// Catalog is the registered channels, the backfill jobs and the documents:
// the services behind their endpoints, the backfill runner and the live
// watch.
type Catalog struct {
	Channels  handlers.ChannelService
	Jobs      handlers.JobService
	Documents handlers.DocumentService
	Backfill  BackfillRunner
	// Watch, when set, records new posts; it starts after the backfill
	// runner and stops before it.
	Watch WatchRunner
	// WatchStatus, when set, serves GET /watch/status.
	WatchStatus handlers.WatchService
}

// CatalogFactory builds the catalog once the instance lock is held and the
// client, the login service and the download worker run. downloads is nil
// without a download worker. The runner must stop writing once lock.Lost
// is closed.
type CatalogFactory func(lock InstanceLock, client TelegramClient, login *service.LoginService, downloads DownloadWorker) (*Catalog, error)

// Handlers groups the HTTP handlers registered by the application.
type Handlers struct {
	metricsHandler            *handlers.MetricsHandler
	versionHandler            *handlers.VersionHandler
	swaggerHandler            *handlers.SwaggerHandler
	tokenHandler              *handlers.TokenHandler
	healthHandler             *handlers.HealthHandler
	dummyBusinessLogicHandler *handlers.DummyBusinessLogicHandler
	telegramHandler           *handlers.TelegramHandler
	channelsHandler           *handlers.ChannelsHandler
	jobsHandler               *handlers.JobsHandler
	documentsHandler          *handlers.DocumentsHandler
	watchHandler              *handlers.WatchHandler
}

// App wires configuration, logging, observability and HTTP handlers onto a
// Server and runs it until shutdown.
type App struct {
	config *config.Config
	server Server
	// metricsServer, when set, serves the metrics path instead of server.
	metricsServer Server
	log           *slog.Logger
	observability *observability.ObservabilityInst
	handlers      *Handlers
	// jwtService is nil when authentication is disabled.
	jwtService  *service.JWTService
	buildInfo   model.BuildInfo
	basePath    string
	acquireLock LockAcquirer
	newTelegram TelegramFactory
	newWorker   DownloadsFactory
	newCatalog  CatalogFactory
	catalog     *Catalog
	login       *service.LoginService
	now         func() time.Time
	deadline    func() time.Time
	ready       atomic.Bool
	readyCh     chan struct{}
	readyOnce   sync.Once
}

// NewApp creates an App for cfg. Inject its dependencies with the With*
// methods before calling Run.
func NewApp(cfg *config.Config) *App {
	return &App{config: cfg, readyCh: make(chan struct{})}
}

// WithServer sets the HTTP server and returns the app instance for chaining
func (app *App) WithServer(server Server) *App {
	app.server = server
	return app
}

// WithMetricsServer serves the metrics path on its own listener, which
// serves nothing else, instead of on the API server. It starts right
// before the API server and stops right after it.
func (app *App) WithMetricsServer(server Server) *App {
	app.metricsServer = server
	return app
}

// WithLog sets the logger and returns the app instance for chaining.
func (app *App) WithLog(log *slog.Logger) *App {
	app.log = log
	return app
}

// WithObservability allows setting up observability providers (tracing, metrics) and returns the app instance for chaining
func (app *App) WithObservability(inst *observability.ObservabilityInst) *App {
	app.observability = inst
	return app
}

// WithBuildInfo sets the build information and returns the app instance for chaining
func (app *App) WithBuildInfo(buildInfo model.BuildInfo) *App {
	app.buildInfo = buildInfo
	return app
}

// WithBasePath sets the base path for all routes and returns the app instance for chaining
func (app *App) WithBasePath(basePath string) *App {
	app.basePath = basePath
	return app
}

// WithInstanceLock sets how the single-instance lock is acquired and
// returns the app instance for chaining.
func (app *App) WithInstanceLock(acquire LockAcquirer) *App {
	app.acquireLock = acquire
	return app
}

// WithTelegram sets the Telegram client factory and returns the app
// instance for chaining.
func (app *App) WithTelegram(factory TelegramFactory) *App {
	app.newTelegram = factory
	return app
}

// WithDownloads sets the download worker factory and returns the app
// instance for chaining. Without it no downloads run.
func (app *App) WithDownloads(factory DownloadsFactory) *App {
	app.newWorker = factory
	return app
}

// WithCatalog sets the catalog factory and returns the app instance for
// chaining. Without it the channel, job and document endpoints are not
// served and no backfill runs.
func (app *App) WithCatalog(factory CatalogFactory) *App {
	app.newCatalog = factory
	return app
}

// WithClock sets the clock of the login state machine and returns the app
// instance for chaining. The default is time.Now.
func (app *App) WithClock(now func() time.Time) *App {
	app.now = now
	return app
}

// WithShutdownDeadline sets the function fixing the shutdown deadline and
// returns the app instance for chaining. It is called once shutdown begins,
// so the caller can share one deadline between Run and its own cleanup.
// The default is the configured shutdown timeout from that moment.
func (app *App) WithShutdownDeadline(deadline func() time.Time) *App {
	app.deadline = deadline
	return app
}

// Ready reports whether the app is serving and ready for traffic. It becomes
// true once the server has started and false as soon as shutdown begins.
func (app *App) Ready() bool {
	return app.ready.Load()
}

// Started is closed once the server has started, the first time the app
// becomes ready. It stays closed after shutdown.
func (app *App) Started() <-chan struct{} {
	return app.readyCh
}

func (app *App) setReady() {
	app.ready.Store(true)
	app.readyOnce.Do(func() { close(app.readyCh) })
}

// Run starts everything in order and blocks until ctx is cancelled (for
// example by SIGINT or SIGTERM through signal.NotifyContext), the server
// fails, the Telegram client stops, or the instance lock is lost.
//
// Start order: acquire the instance lock, start the Telegram client, check
// its authorization, start the download worker, start the backfill runner,
// start the live watch, then start HTTP. When the lock is held elsewhere
// Run fails before any Telegram client exists. Shutdown runs in reverse
// under one deadline: clear readiness, stop intake (HTTP, then the live
// watch's update manager), stop the backfill runner (which leaves its job
// queued at its last checkpoint), stop the download worker (which requeues
// the download in progress), cancel login steps, stop the client, release
// the lock. MySQL and telemetry are closed by the caller after Run returns.
//
// The lock is watched from the moment it is acquired until Run returns.
// When it is lost, at any point, the client is stopped at once, then shut
// down (bounded by a few seconds) before any other shutdown step, and Run
// returns an error matching ErrInstanceLockLost.
func (app *App) Run(ctx context.Context) error {
	if err := app.validate(); err != nil {
		return err
	}

	lock, err := app.acquireLock(ctx)
	if err != nil {
		return fmt.Errorf("acquiring the instance lock: %w", err)
	}
	app.log.InfoContext(ctx, "Instance lock acquired")
	metrics := app.metrics()
	metrics.ObserveLock(lock.Lost())

	runCtx, cancelRun := context.WithCancelCause(ctx)
	defer cancelRun(nil)
	guard := &lockGuard{lock: lock, log: app.log}
	watchDone := make(chan struct{})
	defer close(watchDone)
	go guard.watch(runCtx, cancelRun, watchDone)

	st := &stopper{app: app, lock: lock, guard: guard}

	client, err := app.newTelegram(lock)
	if err != nil {
		return st.stop(ctx, fmt.Errorf("creating the Telegram client: %w", err))
	}
	// From here a loss stops the client, even while it starts.
	guard.setClient(client)
	st.client = client

	startCtx, cancel := context.WithTimeout(runCtx, app.config.Telegram.StartTimeout)
	err = client.Start(startCtx)
	cancel()
	if err != nil {
		return st.stop(ctx, err)
	}
	if guard.isLost() {
		return st.stop(ctx, nil)
	}

	app.login, err = service.NewLoginService(service.LoginServiceConfig{
		Telegram:            client,
		Connection:          client,
		CodeExpiry:          app.config.Telegram.LoginCodeExpiry,
		CodeInterval:        app.config.Telegram.LoginCodeInterval,
		MaxAttempts:         app.config.Telegram.LoginMaxAttempts,
		CodeRequestsPerHour: app.config.Telegram.LoginCodeRequestsPerHour,
		CodeRequestsPerDay:  app.config.Telegram.LoginCodeRequestsPerDay,
		WrongGuessesPerDay:  app.config.Telegram.LoginWrongGuessesPerDay,
		AuthCheckInterval:   app.config.Telegram.AuthCheckInterval,
		Now:                 app.now,
		Log:                 app.log,
		Metrics:             loginMetrics(metrics),
	})
	if err != nil {
		return st.stop(ctx, err)
	}
	metrics.ObserveLogin(app.login)
	if err := app.login.Start(runCtx); err != nil {
		return st.stop(ctx, err)
	}
	st.login = app.login
	if guard.isLost() {
		return st.stop(ctx, nil)
	}

	var downloads DownloadWorker
	if app.newWorker != nil {
		worker, err := app.newWorker(lock, client, app.login)
		if err != nil {
			return st.stop(ctx, fmt.Errorf("creating the download worker: %w", err))
		}
		if err := worker.Start(runCtx); err != nil {
			return st.stop(ctx, fmt.Errorf("starting the download worker: %w", err))
		}
		st.worker = worker
		downloads = worker
		if guard.isLost() {
			return st.stop(ctx, nil)
		}
	}

	if app.newCatalog != nil {
		catalog, err := app.newCatalog(lock, client, app.login, downloads)
		if err != nil {
			return st.stop(ctx, fmt.Errorf("creating the channel catalog: %w", err))
		}
		if err := catalog.Backfill.Start(runCtx); err != nil {
			return st.stop(ctx, fmt.Errorf("starting the backfill runner: %w", err))
		}
		st.backfill = catalog.Backfill
		app.catalog = catalog
		if guard.isLost() {
			return st.stop(ctx, nil)
		}
		if catalog.Watch != nil {
			if err := catalog.Watch.Start(runCtx); err != nil {
				return st.stop(ctx, fmt.Errorf("starting the live watch: %w", err))
			}
			st.watch = catalog.Watch
			if guard.isLost() {
				return st.stop(ctx, nil)
			}
		}
	}

	// Initialize handlers and register routes before starting the server
	if err := app.initHandlers(); err != nil {
		return st.stop(ctx, fmt.Errorf("failed to initialize handlers: %w", err))
	}
	if err := app.registerRoutes(); err != nil {
		return st.stop(ctx, err)
	}

	// The refresher reads the MySQL and storage gauges in the background
	// from now until shutdown; scrapes only read its last values.
	metrics.Start(runCtx, app.log)
	st.metrics = metrics

	if guard.isLost() {
		return st.stop(ctx, nil)
	}
	var metricsErrs <-chan error
	if app.metricsServer != nil {
		if err := app.metricsServer.Start(); err != nil {
			return st.stop(ctx, fmt.Errorf("failed to start the metrics server: %w", err))
		}
		st.metricsStarted = true
		metricsErrs = app.metricsServer.Errors()
	}
	if err := app.server.Start(); err != nil {
		return st.stop(ctx, fmt.Errorf("failed to start server: %w", err))
	}
	st.httpStarted = true
	app.setReady()

	var cause error
	select {
	case err := <-metricsErrs:
		cause = fmt.Errorf("metrics server error: %w", err)
	case <-runCtx.Done():
		if !guard.isLost() {
			app.log.Info("Shutdown requested", "cause", context.Cause(ctx))
		}
	case err := <-app.server.Errors():
		cause = fmt.Errorf("server error: %w", err)
	case <-client.Done():
		if !guard.isLost() {
			cause = fmt.Errorf("telegram client stopped: %w", errors.Join(errors.New("unexpected stop"), client.Err()))
		}
	}
	return st.stop(ctx, cause)
}

// metrics returns the application metrics, or nil, which records nothing.
func (app *App) metrics() *observability.Metrics {
	if app.observability == nil {
		return nil
	}
	return app.observability.Metrics
}

// loginMetrics returns m as the login service's recorder, or nil (no
// recorder) for a nil m.
func loginMetrics(m *observability.Metrics) service.LoginMetrics {
	if m == nil {
		return nil
	}
	return m
}

// lockGuard stops the Telegram client as soon as the instance lock is lost.
type lockGuard struct {
	lock InstanceLock
	log  *slog.Logger

	mu     sync.Mutex
	client TelegramClient
	lost   bool
}

// watch waits for the loss of the lock until done is closed. On a loss it
// stops the client first, then cancels the run.
func (g *lockGuard) watch(ctx context.Context, cancelRun context.CancelCauseFunc, done <-chan struct{}) {
	select {
	case <-g.lock.Lost():
	case <-done:
		return
	}
	g.mu.Lock()
	g.lost = true
	client := g.client
	g.mu.Unlock()
	if client != nil {
		// Stop Telegram traffic first: another instance may already hold
		// the lock and use the session.
		client.Stop()
	}
	g.log.ErrorContext(ctx, "Instance lock lost; Telegram client stopped", "error", g.lock.Err())
	cancelRun(g.lostError())
}

// setClient registers the client to stop, stopping it now if the lock is
// already lost.
func (g *lockGuard) setClient(client TelegramClient) {
	g.mu.Lock()
	g.client = client
	lost := g.lost
	g.mu.Unlock()
	if lost {
		client.Stop()
	}
}

// isLost reports whether the lock is lost. It checks the lock itself too,
// so it is true even before the watcher has run.
func (g *lockGuard) isLost() bool {
	select {
	case <-g.lock.Lost():
		return true
	default:
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.lost
}

func (g *lockGuard) lostError() error {
	return fmt.Errorf("%w: %w", ErrInstanceLockLost, g.lock.Err())
}

func (app *App) validate() error {
	switch {
	case app.server == nil:
		return fmt.Errorf("server dependency is required: use WithServer() to inject it")
	case app.log == nil:
		return fmt.Errorf("logger dependency is required: use WithLog() to inject it")
	case app.observability == nil:
		return fmt.Errorf("observability dependency is required: use WithObservability() to inject it")
	case app.acquireLock == nil:
		return fmt.Errorf("instance lock dependency is required: use WithInstanceLock() to inject it")
	case app.newTelegram == nil:
		return fmt.Errorf("telegram dependency is required: use WithTelegram() to inject it")
	case app.config.Auth.Disabled && app.config.JWT.DevTokenEndpoint:
		return config.ErrAuthDisabledWithDevToken
	}
	if app.now == nil {
		app.now = time.Now
	}
	return nil
}

// stopper tears down what Run started, in reverse order, under one
// deadline. Each step only gets the time left by the previous ones.
type stopper struct {
	app      *App
	lock     InstanceLock
	guard    *lockGuard
	client   TelegramClient
	login    *service.LoginService
	worker   DownloadWorker
	backfill BackfillRunner
	watch    WatchRunner
	// metrics is the refresher of the application metrics, once started.
	metrics        *observability.Metrics
	httpStarted    bool
	metricsStarted bool
}

// stop runs the shutdown and returns cause joined with the step errors.
func (s *stopper) stop(ctx context.Context, cause error) error {
	app := s.app
	app.ready.Store(false)
	deadline := time.Now().Add(app.config.Server.ShutdownTimeout)
	if app.deadline != nil {
		deadline = app.deadline()
	}
	// ctx may already be cancelled: the shutdown needs a fresh context.
	sctx, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	defer cancel()

	errs := []error{cause}
	clientDown := false
	if s.client != nil && s.guard.isLost() {
		// The lock is gone: finish the client before anything else, within
		// a short bound.
		lctx, lcancel := context.WithTimeout(sctx, lockLostShutdownTimeout)
		if err := s.client.Shutdown(lctx); err != nil {
			app.log.Error("Error stopping the Telegram client after losing the lock", service.LogError(err))
			errs = append(errs, fmt.Errorf("stopping the Telegram client: %w", err))
		}
		lcancel()
		clientDown = true
	}
	if s.httpStarted {
		app.log.Info("Starting graceful server shutdown", "deadline", deadline)
		if err := app.server.Stop(sctx); err != nil {
			app.log.Error("Error during server shutdown", "error", err)
			errs = append(errs, fmt.Errorf("stopping the HTTP server: %w", err))
		} else {
			app.log.Info("Server shut down gracefully")
		}
	}
	if s.metricsStarted {
		// Scrapes stay possible until the API stops; then the listener
		// goes, then the refresher, before the sources it reads stop.
		if err := app.metricsServer.Stop(sctx); err != nil {
			app.log.Error("Error stopping the metrics server", "error", err)
			errs = append(errs, fmt.Errorf("stopping the metrics server: %w", err))
		}
	}
	if s.metrics != nil {
		if err := s.metrics.Shutdown(sctx); err != nil {
			app.log.Error("Error stopping the metrics refresher", "error", err)
			errs = append(errs, err)
		}
	}
	if s.watch != nil {
		// Intake: the update manager stops before anything it records into
		// and before the client it calls through. After a lock loss it has
		// already stopped on the fence and written nothing.
		if err := s.watch.Shutdown(sctx); err != nil {
			app.log.Error("Error stopping the live watch", "error", err)
			errs = append(errs, fmt.Errorf("stopping the live watch: %w", err))
		} else {
			app.log.Info("Live watch stopped")
		}
	}
	if s.backfill != nil {
		// Checkpoint jobs: the runner stops at a page boundary and leaves
		// its job queued, before the download worker and the client stop.
		if err := s.backfill.Shutdown(sctx); err != nil {
			app.log.Error("Error stopping the backfill runner", "error", err)
			errs = append(errs, fmt.Errorf("stopping the backfill runner: %w", err))
		} else {
			app.log.Info("Backfill runner stopped")
		}
	}
	if s.worker != nil {
		if err := s.worker.Shutdown(sctx); err != nil {
			app.log.Error("Error stopping the download worker", "error", err)
			errs = append(errs, fmt.Errorf("stopping the download worker: %w", err))
		} else {
			app.log.Info("Download worker stopped")
		}
	}
	if s.login != nil {
		if err := s.login.Shutdown(sctx); err != nil {
			app.log.Error("Error cancelling login steps", "error", err)
			errs = append(errs, err)
		}
	}
	if s.client != nil && !clientDown {
		if err := s.client.Shutdown(sctx); err != nil {
			app.log.Error("Error stopping the Telegram client", service.LogError(err))
			errs = append(errs, fmt.Errorf("stopping the Telegram client: %w", err))
		} else {
			app.log.Info("Telegram client stopped")
		}
	}
	if err := s.lock.Release(sctx); err != nil {
		select {
		case <-s.lock.Lost():
			// Expected: the lock was already gone.
			app.log.Warn("Instance lock was not released: it was already lost", "error", err)
		default:
			app.log.Error("Error releasing the instance lock", "error", err)
			errs = append(errs, fmt.Errorf("releasing the instance lock: %w", err))
		}
	} else {
		app.log.Info("Instance lock released")
	}
	// A loss at any point, even during this shutdown, is reported.
	if s.guard.isLost() && !errors.Is(errors.Join(errs...), ErrInstanceLockLost) {
		errs = append(errs, s.guard.lostError())
	}
	return errors.Join(errs...)
}
