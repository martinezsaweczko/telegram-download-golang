//go:build integration

package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
	"github.com/testcontainers/testcontainers-go"
	tcmysql "github.com/testcontainers/testcontainers-go/modules/mysql"
)

// mysqlImage is fully qualified: Podman's short-name resolution can prompt
// or fail.
const mysqlImage = "docker.io/library/mysql:8.4"

// containerLabel marks containers started by these tests, so a run that
// crashed before cleanup can be found:
//
//	podman ps -a --filter label=telegram-download-golang.integration=mysql
const containerLabel = "telegram-download-golang.integration"

var (
	// adminDSN connects as root to the shared container.
	adminDSN string
	// adminDB creates a fresh database per test.
	adminDB *sql.DB
	dbSeq   atomic.Int64
)

// TestMain starts one MySQL 8.4 container for the package and terminates it
// on every exit path it controls: success, failure, setup errors and
// SIGINT/SIGTERM. Ryuk is disabled on rootless Podman, so nothing else would
// remove it. A test panic or a -timeout kills the process without running
// deferred code; remove the container by its label in that case.
//
// The tests fail, rather than skip, when no container runtime is available,
// so CI cannot pass by skipping them.
func TestMain(m *testing.M) {
	os.Exit(runMain(m))
}

func runMain(m *testing.M) int {
	ctx := context.Background()
	ctr, err := tcmysql.Run(ctx, mysqlImage,
		tcmysql.WithUsername("root"),
		tcmysql.WithPassword("integration-root-pw"),
		tcmysql.WithDatabase("admin"),
		testcontainers.WithLabels(map[string]string{containerLabel: "mysql"}),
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
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	go func() {
		if _, ok := <-signals; ok {
			terminate()
			os.Exit(1)
		}
	}()

	adminDSN, err = ctr.ConnectionString(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "MySQL connection string: %v\n", err)
		return 1
	}
	adminDB, err = Open(ctx, testOpenConfig(adminDSN))
	if err != nil {
		fmt.Fprintf(os.Stderr, "opening admin pool: %v\n", err)
		return 1
	}
	defer func() { _ = adminDB.Close() }()

	return m.Run()
}

func testOpenConfig(dsn string) OpenConfig {
	return OpenConfig{
		DSN:             dsn,
		MaxOpenConns:    5,
		MaxIdleConns:    2,
		ConnMaxLifetime: time.Minute,
		ConnMaxIdleTime: time.Minute,
		ConnectTimeout:  30 * time.Second,
		// The throwaway container may sit behind a remote DOCKER_HOST.
		AllowInsecureTransport: true,
	}
}

// newDatabase creates an empty database for one test and returns its DSN.
func newDatabase(t *testing.T) string {
	t.Helper()
	name := fmt.Sprintf("it_%d", dbSeq.Add(1))
	// The name is generated above, never user input; identifiers cannot be
	// placeholders.
	if _, err := adminDB.ExecContext(t.Context(), "CREATE DATABASE "+name+" CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci"); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		if _, err := adminDB.ExecContext(context.Background(), "DROP DATABASE "+name); err != nil {
			t.Errorf("drop database: %v", err)
		}
	})
	cfg, err := gomysql.ParseDSN(adminDSN)
	if err != nil {
		t.Fatalf("parse admin DSN: %v", err)
	}
	cfg.DBName = name
	return cfg.FormatDSN()
}

// openDB opens a pool on dsn, closed at the end of the test.
func openDB(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	db, err := Open(t.Context(), testOpenConfig(dsn))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// migratedDB returns a pool on a fresh, migrated database.
func migratedDB(t *testing.T) *sql.DB {
	t.Helper()
	db := openDB(t, newDatabase(t))
	if _, err := Migrate(t.Context(), db); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	return db
}
