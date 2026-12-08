package mysql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var (
	migrationName = regexp.MustCompile(`^(\d{5})_[a-z0-9_]+\.sql$`)
	createTable   = regexp.MustCompile(`(?is)CREATE TABLE (\w+) \((.*?)\n\)([^;]*);`)
	idColumn      = regexp.MustCompile(`(?m)^\s+(\w+_id|access_hash)\s+(\w+)`)
)

func readMigrations(t *testing.T) map[string]string {
	t.Helper()
	entries, err := fs.ReadDir(migrationsFS, migrationsDir)
	if err != nil {
		t.Fatalf("read embedded migrations: %v", err)
	}
	out := make(map[string]string, len(entries))
	for _, e := range entries {
		b, err := fs.ReadFile(migrationsFS, migrationsDir+"/"+e.Name())
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		out[e.Name()] = string(b)
	}
	if len(out) == 0 {
		t.Fatal("no migrations embedded")
	}
	return out
}

func TestMigrationsAreVersionedAndForwardOnly(t *testing.T) {
	files := readMigrations(t)
	for want := 1; want <= len(files); want++ {
		found := false
		for name := range files {
			if m := migrationName.FindStringSubmatch(name); m != nil && m[1] == fmt.Sprintf("%05d", want) {
				found = true
			}
		}
		if !found {
			t.Errorf("no migration with version %05d: versions must be contiguous", want)
		}
	}
	for name, body := range files {
		if !migrationName.MatchString(name) {
			t.Errorf("%s: name must be NNNNN_description.sql", name)
		}
		if !strings.Contains(body, "-- +goose Up") {
			t.Errorf("%s: missing -- +goose Up", name)
		}
		if strings.Contains(body, "+goose Down") {
			t.Errorf("%s: migrations are forward-only; remove the Down section", name)
		}
		// MySQL commits DDL implicitly, so goose's transaction protects
		// nothing; one statement per file keeps a failure from leaving
		// applied but unrecorded tables.
		if !strings.Contains(body, "-- +goose NO TRANSACTION") {
			t.Errorf("%s: missing -- +goose NO TRANSACTION", name)
		}
		if n := statementCount(body); n != 1 {
			t.Errorf("%s: has %d statements, want exactly 1", name, n)
		}
	}
}

// statementCount counts the statements of a migration: semicolons outside
// "--" comment lines. Migrations contain no semicolons in strings.
func statementCount(body string) int {
	n := 0
	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		n += strings.Count(line, ";")
	}
	return n
}

func TestMigrationsCreateEveryTableInForeignKeyOrder(t *testing.T) {
	files := readMigrations(t)
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	created := map[string]bool{}
	references := regexp.MustCompile(`REFERENCES (\w+)`)
	for _, name := range names {
		body := files[name]
		for _, ref := range references.FindAllStringSubmatch(body, -1) {
			if !created[ref[1]] {
				t.Errorf("%s references %s before it is created", name, ref[1])
			}
		}
		for _, m := range createTable.FindAllStringSubmatch(body, -1) {
			created[m[1]] = true
		}
	}
	want := []string{
		"channels", "documents", "jobs", "storage_roots", "telegram_channel_access_hashes", "telegram_channel_state",
		"telegram_sessions", "telegram_update_state", "telegram_user_access_hashes",
	}
	for _, table := range want {
		if !created[table] {
			t.Errorf("no migration creates %s", table)
		}
	}
	if len(created) != len(want) {
		t.Errorf("migrations create %d tables, want %d", len(created), len(want))
	}
}

func TestMigrationTablesFollowConventions(t *testing.T) {
	for name, body := range readMigrations(t) {
		tables := createTable.FindAllStringSubmatch(body, -1)
		if strings.Count(body, "CREATE TABLE") != len(tables) {
			t.Fatalf("%s: could not parse every CREATE TABLE", name)
		}
		for _, m := range tables {
			table, columns, options := m[1], m[2], m[3]
			if !strings.Contains(options, "ENGINE = InnoDB") {
				t.Errorf("%s: table %s must use ENGINE = InnoDB", name, table)
			}
			if !strings.Contains(options, "CHARSET = utf8mb4") {
				t.Errorf("%s: table %s must use CHARSET = utf8mb4", name, table)
			}
			for _, col := range idColumn.FindAllStringSubmatch(columns, -1) {
				if col[2] != "BIGINT" {
					t.Errorf("%s: %s.%s is %s; Telegram IDs must be BIGINT", name, table, col[1], col[2])
				}
			}
			if strings.Contains(columns, "TIMESTAMP ") || strings.Contains(columns, " DATETIME ") {
				t.Errorf("%s: table %s must use DATETIME(6) for timestamps", name, table)
			}
		}
	}
}

func TestNewProviderListsEmbeddedMigrations(t *testing.T) {
	// The provider does not connect until it migrates, so a DB that cannot
	// reach a server is enough to check that goose accepts the files.
	db := sql.OpenDB(unreachableConnector{})
	t.Cleanup(func() { _ = db.Close() })
	p, err := newProvider(db)
	if err != nil {
		t.Fatalf("newProvider() error = %v", err)
	}
	if got, want := len(p.ListSources()), len(readMigrations(t)); got != want {
		t.Errorf("provider lists %d migrations, want %d", got, want)
	}
}

// unreachableConnector is a database/sql connector that never connects.
type unreachableConnector struct{}

func (unreachableConnector) Connect(context.Context) (driver.Conn, error) {
	return nil, errors.New("unreachable")
}

func (unreachableConnector) Driver() driver.Driver { return unreachableDriver{} }

type unreachableDriver struct{}

func (unreachableDriver) Open(string) (driver.Conn, error) { return nil, errors.New("unreachable") }
