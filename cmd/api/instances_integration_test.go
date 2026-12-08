//go:build integration

package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"strings"
	"testing"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
	"github.com/testcontainers/testcontainers-go"
	tcmysql "github.com/testcontainers/testcontainers-go/modules/mysql"
	"go.opentelemetry.io/otel/metric"

	"github.com/martinezsaweczko/telegram-download-golang/internal/app"
	"github.com/martinezsaweczko/telegram-download-golang/internal/config"
	"github.com/martinezsaweczko/telegram-download-golang/internal/observability"
	mysqlrepo "github.com/martinezsaweczko/telegram-download-golang/internal/repository/mysql"
)

// mysqlImage is fully qualified: Podman's short-name resolution can prompt
// or fail.
const mysqlImage = "docker.io/library/mysql:8.4"

// containerLabel marks containers started by these tests:
//
//	podman ps -a --filter label=telegram-download-golang.integration
const containerLabel = "telegram-download-golang.integration"

// adminDSN connects as root to the container.
var adminDSN string

// TestMain starts one MySQL 8.4 container and terminates it on every exit
// path it controls. Only SIGINT is handled: TestRunServesUntilSIGTERM sends
// SIGTERM to this process. After a crash, remove the container by label.
func TestMain(m *testing.M) {
	os.Exit(runMain(m))
}

func runMain(m *testing.M) int {
	ctx := context.Background()
	ctr, err := tcmysql.Run(ctx, mysqlImage,
		tcmysql.WithUsername("root"),
		tcmysql.WithPassword("integration-root-pw"),
		tcmysql.WithDatabase("instances"),
		testcontainers.WithLabels(map[string]string{containerLabel: "cmd-api"}),
	)
	terminate := func() {
		if ctr == nil {
			return
		}
		stopCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := testcontainers.TerminateContainer(ctr, testcontainers.StopContext(stopCtx)); err != nil {
			fmt.Fprintf(os.Stderr, "terminating MySQL container: %v\n", err)
		}
	}
	defer terminate()
	if err != nil {
		fmt.Fprintf(os.Stderr, "starting MySQL container (is the Docker or Podman socket reachable through DOCKER_HOST?): %v\n", err)
		return 1
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt)
	defer signal.Stop(signals)
	go func() {
		if _, ok := <-signals; ok {
			terminate()
			os.Exit(1)
		}
	}()

	if adminDSN, err = ctr.ConnectionString(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "MySQL connection string: %v\n", err)
		return 1
	}
	return m.Run()
}

// telegramRecorder is a Telegram factory that records whether it was used.
// It never contacts Telegram.
type telegramRecorder struct {
	ev *eventLog
}

func (r *telegramRecorder) factory(*sql.DB, *config.Config, *slog.Logger, metric.MeterProvider, *observability.Metrics, app.InstanceLock) (app.TelegramClient, error) {
	r.ev.add("telegram.new")
	return newFakeClient(r.ev), nil
}

// TestSecondInstanceCannotStart runs two instances against one database.
// The first takes the instance lock and starts its (fake) Telegram client.
// The second fails to take the lock, exits 1 and never creates a client.
// Once the first stops, its lock is free again.
func TestSecondInstanceCannotStart(t *testing.T) {
	dsnCfg, err := gomysql.ParseDSN(adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	dsnCfg.DBName = "instances"
	dsn := dsnCfg.FormatDSN()

	newEnv := func() map[string]string {
		env := baseEnv(t, t.TempDir())
		env["APP_MYSQL_DSN"] = dsn
		// The container may sit behind a remote DOCKER_HOST.
		env["APP_MYSQL_ALLOW_INSECURE_TRANSPORT"] = "true"
		env["APP_MYSQL_CONNECT_TIMEOUT"] = "30s"
		env["APP_MYSQL_LOCK_CHECK_INTERVAL"] = "200ms"
		// A fresh storage root per instance, initialized on start.
		env["APP_STORAGE_ROOT"] = t.TempDir()
		env["APP_STORAGE_INIT_ROOT"] = "true"
		return env
	}
	envA, envB := newEnv(), newEnv()
	recA, recB := &telegramRecorder{ev: &eventLog{}}, &telegramRecorder{ev: &eventLog{}}
	startedA := make(chan struct{})
	depsFor := func(r *telegramRecorder, started func()) deps {
		d := productionDeps()
		d.newTelegram = r.factory
		d.started = started
		return d
	}

	// Instance A runs until cancelled.
	ctxA, stopA := context.WithCancel(t.Context())
	defer stopA()
	doneA := make(chan int, 1)
	var stderrA strings.Builder
	go func() {
		doneA <- runWith(ctxA, nil, lookupFrom(envA), io.Discard, &stderrA, depsFor(recA, func() { close(startedA) }))
	}()
	select {
	case <-startedA:
	case code := <-doneA:
		logA, _ := os.ReadFile(envA["APP_LOG_FILE_PATH"])
		t.Fatalf("first instance exited with %d before serving:\n%s", code, logA)
	case <-time.After(2 * time.Minute):
		t.Fatal("first instance did not start")
	}

	// Instance B fails on the lock before any Telegram client exists.
	var stderrB strings.Builder
	if code := runWith(t.Context(), nil, lookupFrom(envB), io.Discard, &stderrB, depsFor(recB, nil)); code != 1 {
		t.Fatalf("second instance exit code = %d, want 1 (stderr %q)", code, stderrB.String())
	}
	if got := recB.ev.get(); len(got) != 0 {
		t.Errorf("second instance used Telegram: %v", got)
	}
	logB, _ := os.ReadFile(envB["APP_LOG_FILE_PATH"])
	if !strings.Contains(string(logB), "another instance is running") || strings.Contains(string(logB), "HTTP server started") {
		t.Errorf("second instance log:\n%s", logB)
	}

	// A is unaffected, then stops cleanly and releases the lock.
	select {
	case code := <-doneA:
		t.Fatalf("first instance exited early with %d: %s", code, stderrA.String())
	default:
	}
	stopA()
	select {
	case code := <-doneA:
		if code != 0 {
			t.Fatalf("first instance exit code = %d, want 0 (stderr %q)", code, stderrA.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatal("first instance did not stop")
	}
	if got, want := recA.ev.get(), []string{"telegram.new", "telegram.start", "telegram.shutdown"}; !slices.Equal(got, want) {
		t.Errorf("first instance Telegram lifecycle = %v, want %v", got, want)
	}

	cfg, err := config.Load(nil, lookupFrom(envA))
	if err != nil {
		t.Fatal(err)
	}
	db, err := mysqlrepo.Open(t.Context(), mysqlrepo.OpenConfig{
		DSN: dsn, MaxOpenConns: 2, ConnectTimeout: 30 * time.Second, AllowInsecureTransport: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	lock, err := acquireInstanceLock(t.Context(), db, cfg, "instances", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("lock not released by the first instance: %v", err)
	}
	if err := lock.Release(t.Context()); err != nil {
		t.Errorf("Release() error = %v", err)
	}
}
