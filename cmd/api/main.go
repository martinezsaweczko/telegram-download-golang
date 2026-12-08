// Command api runs the HTTP API server. Run it with -h to list every flag
// and its APP_ environment variable.
package main

// @title           Telegram Download Golang
// @version         1.0
// @description     Downloads PDFs and other files from Telegram channels.

// @license.name  MIT
// @license.url   https://opensource.org/licenses/MIT

// @BasePath  /api/v1

// @securityDefinitions.apiKey Bearer
// @in header
// @name Authorization

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/martinezsaweczko/telegram-download-golang/docs"
	"github.com/martinezsaweczko/telegram-download-golang/internal/app"
	"github.com/martinezsaweczko/telegram-download-golang/internal/config"
	"github.com/martinezsaweczko/telegram-download-golang/internal/model"
	"github.com/martinezsaweczko/telegram-download-golang/internal/observability"
	mysqlrepo "github.com/martinezsaweczko/telegram-download-golang/internal/repository/mysql"
	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
	"github.com/martinezsaweczko/telegram-download-golang/internal/transport/http/server"
)

// Buildinfo variables set via LDFlags in the Makefile
var (
	version   string
	buildTime string
	appName   string
)

const basePath = "/api/v1"

func main() {
	os.Exit(run(os.Args[1:], os.LookupEnv, os.Stdout, os.Stderr))
}

// run wires and runs the application with the given arguments and
// environment and returns the process exit code, so deferred cleanups run
// before main exits.
func run(args []string, lookupEnv func(string) (string, bool), stdout, stderr io.Writer) int {
	return runWith(context.Background(), args, lookupEnv, stdout, stderr, productionDeps())
}

// runWith is run with replaceable database, lock and Telegram wiring.
// Cancelling parent, like SIGINT or SIGTERM, starts a graceful shutdown.
func runWith(parent context.Context, args []string, lookupEnv func(string) (string, bool), stdout, stderr io.Writer, d deps) int {
	cfg, err := config.Load(args, lookupEnv)
	if errors.Is(err, flag.ErrHelp) {
		config.Usage(stdout)
		return 0
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Configuration error: %v\n", err)
		return 1
	}

	out, closeLog, err := config.OpenLogOutput(cfg.Log.FilePath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Error opening log file: %v\n", err)
		return 1
	}
	defer func() { _ = closeLog() }()

	// Records logged with a request context carry trace_id and span_id.
	log := slog.New(observability.NewTraceHandler(
		slog.NewJSONHandler(out, &slog.HandlerOptions{Level: config.ParseLogLevel(cfg.Log.Level)}),
	))

	// Only the DSN's host, port and database are ever logged.
	dsn, err := mysqlrepo.SummarizeDSN(cfg.MySQL.DSN.Reveal())
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Configuration error: %v\n", err)
		return 1
	}

	log.Info("Build info", "version", version, "build_time", buildTime, "app_name", appName)
	// The phone number and api_hash are never logged.
	log.Info("Configuration loaded",
		"mysql_host", dsn.Host,
		"mysql_port", dsn.Port,
		"mysql_database", dsn.Database,
		"mysql_migrate", cfg.MySQL.Migrate,
		"mysql_max_open_conns", cfg.MySQL.MaxOpenConns,
		"mysql_allow_insecure_transport", cfg.MySQL.AllowInsecureTransport,
		"mysql_lock_check_interval", cfg.MySQL.LockCheckInterval,
		"mysql_lock_check_timeout", cfg.MySQL.LockCheckTimeout,
		"telegram_api_id", cfg.Telegram.APIID,
		// A prefix only: a key derived from the phone number can be
		// brute-forced back to it.
		"telegram_account_key_prefix", accountKeyPrefix(cfg.Telegram.AccountKey),
		"telegram_start_timeout", cfg.Telegram.StartTimeout,
		"telegram_login_code_expiry", cfg.Telegram.LoginCodeExpiry,
		"telegram_login_code_interval", cfg.Telegram.LoginCodeInterval,
		"telegram_login_max_attempts", cfg.Telegram.LoginMaxAttempts,
		"storage_root", cfg.Storage.Root,
		"storage_init_root", cfg.Storage.InitRoot,
		"storage_max_file_bytes", cfg.Storage.MaxFileBytes,
		"storage_min_free_bytes", cfg.Storage.MinFreeBytes,
		"storage_evict_threshold_percent", cfg.Storage.EvictThresholdPercent,
		"storage_capacity_bytes", cfg.Storage.CapacityBytes,
		"storage_evict_max_bytes_per_run", cfg.Storage.EvictMaxBytesPerRun,
		"storage_evict_max_files_per_run", cfg.Storage.EvictMaxFilesPerRun,
		"storage_reconcile_max_missing_percent", cfg.Storage.ReconcileMaxMissingPercent,
		"storage_reconcile_min_missing", cfg.Storage.ReconcileMinMissing,
		"storage_allow_mass_reconcile", cfg.Storage.AllowMassReconcile,
		"download_threads", cfg.Download.Threads,
		"download_max_attempts", cfg.Download.MaxAttempts,
		"download_breaker_failures", cfg.Download.BreakerFailures,
		"backfill_page_size", cfg.Backfill.PageSize,
		"backfill_page_delay", cfg.Backfill.PageDelay,
		"backfill_breaker_failures", cfg.Backfill.BreakerFailures,
		"backfill_max_job_failures", cfg.Backfill.MaxJobFailures,
		"backfill_cooldown", cfg.Backfill.Cooldown,
		"dialogs_cache_ttl", cfg.Channels.DialogsCacheTTL,
		"channel_resolves_per_hour", cfg.Channels.ResolvesPerHour,
		"max_channels", cfg.Channels.MaxChannels,
		"address", cfg.Server.Address,
		"port", cfg.Server.Port,
		"shutdown_timeout", cfg.Server.ShutdownTimeout,
		"max_body_bytes", cfg.Server.MaxBodyBytes,
		"cors_allowed_origins", cfg.Server.CORSAllowedOrigins,
		"log_level", cfg.Log.Level,
		"log_file_path", cfg.Log.FilePath,
		"service_name", cfg.Observability.ServiceName,
		"metrics_path", cfg.Observability.MetricsPath,
		"otel_endpoint", cfg.Observability.OTLPEndpoint,
	)

	for _, w := range cfg.Warnings {
		log.Warn("Configuration warning", "warning", w)
	}

	// SIGINT and SIGTERM cancel ctx, which starts a graceful shutdown.
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()

	// One deadline for the whole shutdown, fixed when the signal arrives
	// (or when Run returns on its own). App.Run stops HTTP, the backfill runner, the download
	// worker, the Telegram client and the instance lock under it; then the steps below (MySQL,
	// telemetry) run newest first, each with only the time that remains.
	deadline := newShutdownDeadline(cfg.Server.ShutdownTimeout, time.Now)
	deadline.watch(ctx)
	var shutdown shutdownSequence
	defer func() { shutdown.run(deadline.start(), log) }()

	otelShutdown, observabilityInst, err := observability.SetupOTelSDK(ctx, &cfg.Observability, version)
	if err != nil {
		log.Error("OpenTelemetry setup error", "error", err)
		return 1
	}
	shutdown.add("telemetry", otelShutdown)

	db, err := d.openMySQL(ctx, cfg, log)
	if err != nil {
		log.Error("MySQL startup error", "error", err)
		return 1
	}
	// App.Run releases the instance lock before this step closes the pool.
	shutdown.add("mysql", func(ctx context.Context) error { return closeMySQL(ctx, db) })

	// Leave Host empty so Swagger UI targets the host serving the page,
	// instead of the bind address (0.0.0.0 is not reachable from a browser).
	docs.SwaggerInfo.Host = ""
	docs.SwaggerInfo.BasePath = basePath

	httpServer := (&server.HTTPServerConfig{
		Address:           cfg.Server.Address,
		Port:              cfg.Server.Port,
		ReadHeaderTimeout: cfg.Server.ReadHeaderTimeout,
		ReadTimeout:       cfg.Server.ReadTimeout,
		WriteTimeout:      cfg.Server.WriteTimeout,
		IdleTimeout:       cfg.Server.IdleTimeout,
		Log:               log,
	}).New()

	application := app.NewApp(cfg).
		WithServer(httpServer)
	if cfg.Observability.SeparateMetricsListener() {
		// Metrics on their own port, so the API port need not be opened
		// to the monitoring system, nor the metrics port to API clients.
		application = application.WithMetricsServer(newMetricsServer(cfg, log))
	}
	application = application.
		WithLog(log).
		WithObservability(&observabilityInst).
		WithBuildInfo(model.BuildInfo{
			Version:   version,
			BuildTime: buildTime,
			AppName:   appName,
		}).
		WithBasePath(basePath).
		WithShutdownDeadline(deadline.start).
		WithInstanceLock(func(ctx context.Context) (app.InstanceLock, error) {
			return d.acquireLock(ctx, db, cfg, dsn.Database, log)
		}).
		WithTelegram(func(lock app.InstanceLock) (app.TelegramClient, error) {
			return d.newTelegram(db, cfg, log, observabilityInst.MeterProvider, observabilityInst.Metrics, lock)
		}).
		WithDownloads(func(lock app.InstanceLock, client app.TelegramClient, login *service.LoginService) (app.DownloadWorker, error) {
			return d.newDownloads(db, cfg, log, observabilityInst.Metrics, lock, client, login)
		}).
		WithCatalog(func(lock app.InstanceLock, client app.TelegramClient, login *service.LoginService, downloads app.DownloadWorker) (*app.Catalog, error) {
			return d.newCatalog(db, cfg, log, observabilityInst.Metrics, lock, client, login, downloads)
		})

	if d.started != nil {
		go func() {
			select {
			case <-application.Started():
				d.started()
			case <-ctx.Done():
			}
		}()
	}
	if err := application.Run(ctx); err != nil {
		log.Error("Application error", "error", err)
		return 1
	}

	log.Info("Application terminated")
	return 0
}

// openMySQL opens and pings the pool, then applies pending migrations when
// enabled. Its errors never contain the DSN's password.
func openMySQL(ctx context.Context, cfg *config.Config, log *slog.Logger) (*sql.DB, error) {
	db, err := mysqlrepo.Open(ctx, mysqlrepo.OpenConfig{
		DSN:                    cfg.MySQL.DSN.Reveal(),
		MaxOpenConns:           cfg.MySQL.MaxOpenConns,
		MaxIdleConns:           cfg.MySQL.MaxIdleConns,
		ConnMaxLifetime:        cfg.MySQL.ConnMaxLifetime,
		ConnMaxIdleTime:        cfg.MySQL.ConnMaxIdleTime,
		ConnectTimeout:         cfg.MySQL.ConnectTimeout,
		AllowInsecureTransport: cfg.MySQL.AllowInsecureTransport,
		Log:                    log,
	})
	if err != nil {
		return nil, err
	}
	log.Info("MySQL connected")
	if !cfg.MySQL.Migrate {
		return db, nil
	}
	report, err := mysqlrepo.Migrate(ctx, db)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	log.Info("MySQL migrations applied", "applied", report.Applied, "schema_version", report.Version)
	return db, nil
}

// newMetricsServer builds the listener serving only the metrics path, on
// -metrics-address (default: -address) and -metrics-port.
func newMetricsServer(cfg *config.Config, log *slog.Logger) *server.HTTPServer {
	address := cfg.Observability.MetricsAddress
	if address == "" {
		address = cfg.Server.Address
	}
	return (&server.HTTPServerConfig{
		Address:           address,
		Port:              cfg.Observability.MetricsPort,
		ReadHeaderTimeout: cfg.Server.ReadHeaderTimeout,
		ReadTimeout:       cfg.Server.ReadTimeout,
		WriteTimeout:      cfg.Server.WriteTimeout,
		IdleTimeout:       cfg.Server.IdleTimeout,
		Log:               log.With("listener", "metrics"),
	}).New()
}
