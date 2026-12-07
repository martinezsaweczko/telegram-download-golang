package mysql

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"

	"github.com/pressly/goose/v3"
)

const migrationsDir = "migrations"

// migrationsFS holds the versioned, forward-only schema migrations.
//
//go:embed migrations/*.sql
var migrationsFS embed.FS

// MigrationReport summarizes a Migrate run.
type MigrationReport struct {
	// Applied lists the versions applied by this run, in order.
	Applied []int64
	// Version is the schema version after the run.
	Version int64
}

// Migrate applies every pending migration. It is idempotent: with nothing
// pending it applies nothing. Migrations never run down.
//
// Each migration holds one statement and runs outside a transaction (MySQL
// commits DDL implicitly anyway), so a failure leaves every earlier
// migration applied and recorded, and the failed one not applied: fixing it
// and restarting resumes where it stopped.
func Migrate(ctx context.Context, db *sql.DB) (MigrationReport, error) {
	sub, err := fs.Sub(migrationsFS, migrationsDir)
	if err != nil {
		return MigrationReport{}, fmt.Errorf("opening embedded migrations: %w", err)
	}
	return migrate(ctx, db, sub)
}

// migrate applies the migrations in fsys.
func migrate(ctx context.Context, db *sql.DB, fsys fs.FS) (MigrationReport, error) {
	p, err := newProviderFS(db, fsys)
	if err != nil {
		return MigrationReport{}, err
	}
	results, err := p.Up(ctx)
	if err != nil {
		return MigrationReport{}, fmt.Errorf("applying migrations: %w", err)
	}
	report := MigrationReport{Applied: make([]int64, 0, len(results))}
	for _, r := range results {
		report.Applied = append(report.Applied, r.Source.Version)
	}
	if report.Version, err = p.GetDBVersion(ctx); err != nil {
		return MigrationReport{}, fmt.Errorf("reading schema version: %w", err)
	}
	return report, nil
}

// newProvider returns a goose provider over the embedded migrations. It does
// not touch the database.
func newProvider(db *sql.DB) (*goose.Provider, error) {
	sub, err := fs.Sub(migrationsFS, migrationsDir)
	if err != nil {
		return nil, fmt.Errorf("opening embedded migrations: %w", err)
	}
	return newProviderFS(db, sub)
}

// newProviderFS returns a goose provider over the migrations in fsys.
func newProviderFS(db *sql.DB, fsys fs.FS) (*goose.Provider, error) {
	// The global registry holds Go migrations registered by init functions;
	// this service has none, and must not pick any up from a dependency.
	p, err := goose.NewProvider(goose.DialectMySQL, db, fsys, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		return nil, fmt.Errorf("creating migration provider: %w", err)
	}
	return p, nil
}
