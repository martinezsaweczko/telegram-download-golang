//go:build integration

package mysql

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io/fs"
	"reflect"
	"slices"
	"testing"
	"testing/fstest"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/martinezsaweczko/telegram-download-golang/internal/secretbox"
)

func TestMigrateTwiceIsNoOp(t *testing.T) {
	db := openDB(t, newDatabase(t))

	first, err := Migrate(t.Context(), db)
	if err != nil {
		t.Fatalf("first Migrate() error = %v", err)
	}
	if want := []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25}; !reflect.DeepEqual(first.Applied, want) || first.Version != 25 {
		t.Errorf("first Migrate() = %+v, want applied %v at version 25", first, want)
	}
	second, err := Migrate(t.Context(), db)
	if err != nil {
		t.Fatalf("second Migrate() error = %v", err)
	}
	if len(second.Applied) != 0 || second.Version != 25 {
		t.Errorf("second Migrate() = %+v, want nothing applied at version 25", second)
	}

	// Every table is InnoDB with a utf8mb4 collation.
	rows, err := db.QueryContext(t.Context(),
		`SELECT table_name, engine, table_collation FROM information_schema.tables
		WHERE table_schema = DATABASE() AND table_name <> 'goose_db_version'`)
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var tables []string
	for rows.Next() {
		var name, engine, collation string
		if err := rows.Scan(&name, &engine, &collation); err != nil {
			t.Fatalf("scan: %v", err)
		}
		tables = append(tables, name)
		if engine != "InnoDB" || len(collation) < 8 || collation[:8] != "utf8mb4_" {
			t.Errorf("table %s: engine %s collation %s, want InnoDB utf8mb4", name, engine, collation)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	slices.Sort(tables)
	want := []string{"channels", "documents", "jobs", "storage_roots", "telegram_channel_access_hashes", "telegram_channel_state", "telegram_sessions", "telegram_update_state", "telegram_user_access_hashes"}
	if !reflect.DeepEqual(tables, want) {
		t.Errorf("tables = %v, want %v", tables, want)
	}
}

// TestFailedMigrationKeepsEarlierOnesRecorded appends a broken migration to
// the real ones: the run fails, every earlier migration stays applied and
// recorded, and a later run with the fixed set resumes cleanly.
func TestFailedMigrationKeepsEarlierOnesRecorded(t *testing.T) {
	db := openDB(t, newDatabase(t))
	broken := fstest.MapFS{}
	entries, err := fs.ReadDir(migrationsFS, migrationsDir)
	if err != nil {
		t.Fatalf("read migrations: %v", err)
	}
	for _, e := range entries {
		b, err := fs.ReadFile(migrationsFS, migrationsDir+"/"+e.Name())
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		broken[e.Name()] = &fstest.MapFile{Data: b}
	}
	broken["00026_broken.sql"] = &fstest.MapFile{Data: []byte(
		"-- +goose NO TRANSACTION\n-- +goose Up\nCREATE TABLE broken (id BIGINT NOT NULL, PRIMARY KEY (missing_column)) ENGINE = InnoDB;\n")}

	if _, err := migrate(t.Context(), db, broken); err == nil {
		t.Fatal("migrate() with a broken migration succeeded")
	}
	var applied []int64
	rows, err := db.QueryContext(t.Context(), "SELECT version_id FROM goose_db_version WHERE version_id > 0 AND is_applied ORDER BY version_id")
	if err != nil {
		t.Fatalf("read goose versions: %v", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			t.Fatalf("scan: %v", err)
		}
		applied = append(applied, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if want := []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25}; !reflect.DeepEqual(applied, want) {
		t.Errorf("recorded versions = %v, want %v", applied, want)
	}
	var tables int
	if err := db.QueryRowContext(t.Context(),
		"SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = 'jobs'").Scan(&tables); err != nil || tables != 1 {
		t.Errorf("jobs table count = %d (%v), want 1", tables, err)
	}

	report, err := Migrate(t.Context(), db)
	if err != nil {
		t.Fatalf("Migrate() after the failure error = %v", err)
	}
	if len(report.Applied) != 0 || report.Version != 25 {
		t.Errorf("Migrate() after the failure = %+v, want nothing applied at version 25", report)
	}
}

func TestConnectionSettingsAreEnforced(t *testing.T) {
	unsafe, err := gomysql.ParseDSN(newDatabase(t))
	if err != nil {
		t.Fatalf("parse DSN: %v", err)
	}
	unsafe.MultiStatements = true
	unsafe.ParseTime = false
	unsafe.Loc = time.Local
	db := openDB(t, unsafe.FormatDSN())
	var tz, charset, sqlMode string
	if err := db.QueryRowContext(t.Context(),
		"SELECT @@session.time_zone, @@session.character_set_connection, @@session.sql_mode").Scan(&tz, &charset, &sqlMode); err != nil {
		t.Fatalf("query session settings: %v", err)
	}
	if tz != "+00:00" || charset != "utf8mb4" {
		t.Errorf("time_zone %q charset %q, want +00:00 utf8mb4", tz, charset)
	}
	var now time.Time
	if err := db.QueryRowContext(t.Context(), "SELECT NOW(6)").Scan(&now); err != nil {
		t.Fatalf("NOW() did not scan into time.Time (parseTime not enforced?): %v", err)
	}
	if now.Location() != time.UTC {
		t.Errorf("NOW() location = %v, want UTC", now.Location())
	}
	if _, err := db.ExecContext(t.Context(), "SELECT 1; SELECT 2"); err == nil {
		t.Error("multi-statement query succeeded; multiStatements must be off")
	}
}

func newTestBox(t *testing.T, version byte) *secretbox.Box {
	t.Helper()
	key := make([]byte, secretbox.KeySize)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand: %v", err)
	}
	box, err := secretbox.New(key, version)
	if err != nil {
		t.Fatalf("secretbox.New: %v", err)
	}
	return box
}

func newSessionStore(t *testing.T, cfg SessionStoreConfig) *SessionStore {
	t.Helper()
	s, err := NewSessionStore(cfg)
	if err != nil {
		t.Fatalf("NewSessionStore() error = %v", err)
	}
	return s
}

func TestSessionStore(t *testing.T) {
	db := migratedDB(t)
	box := newTestBox(t, 1)
	store := newSessionStore(t, SessionStoreConfig{DB: db, Box: box, AccountKey: "primary"})
	ctx := t.Context()

	if _, err := store.Load(ctx); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("Load() on empty store error = %v, want ErrSessionNotFound", err)
	}

	first := []byte(`{"Version":1,"Data":{"AuthKey":"secret-auth-key-material"}}`)
	second := []byte(`{"Version":1,"Data":{"AuthKey":"rotated-auth-key-material"}}`)
	for _, data := range [][]byte{first, second} {
		if err := store.Store(ctx, data); err != nil {
			t.Fatalf("Store() error = %v", err)
		}
		got, err := store.Load(ctx)
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if !bytes.Equal(got, data) {
			t.Errorf("Load() = %s, want %s", got, data)
		}
	}

	var sealed []byte
	var keyVersion int
	if err := db.QueryRowContext(ctx, "SELECT ciphertext, key_version FROM telegram_sessions WHERE account_key = 'primary'").Scan(&sealed, &keyVersion); err != nil {
		t.Fatalf("read row: %v", err)
	}
	if bytes.Contains(sealed, []byte("auth-key-material")) {
		t.Error("stored row contains the plaintext session")
	}
	if keyVersion != 1 {
		t.Errorf("key_version = %d, want 1", keyVersion)
	}

	t.Run("wrong key fails", func(t *testing.T) {
		other := newSessionStore(t, SessionStoreConfig{DB: db, Box: newTestBox(t, 1), AccountKey: "primary"})
		if _, err := other.Load(ctx); !errors.Is(err, secretbox.ErrAuthentication) {
			t.Errorf("Load() with wrong key error = %v, want ErrAuthentication", err)
		}
	})

	t.Run("row copied to another account fails", func(t *testing.T) {
		if _, err := db.ExecContext(ctx,
			"INSERT INTO telegram_sessions (account_key, ciphertext, key_version) SELECT 'copy', ciphertext, key_version FROM telegram_sessions WHERE account_key = 'primary'"); err != nil {
			t.Fatalf("copy row: %v", err)
		}
		copied := newSessionStore(t, SessionStoreConfig{DB: db, Box: box, AccountKey: "copy"})
		if _, err := copied.Load(ctx); !errors.Is(err, secretbox.ErrAuthentication) {
			t.Errorf("Load() of copied row error = %v, want ErrAuthentication", err)
		}
	})

	t.Run("tampered row fails", func(t *testing.T) {
		tampered := bytes.Clone(sealed)
		tampered[len(tampered)-1] ^= 0x01
		if _, err := db.ExecContext(ctx, "UPDATE telegram_sessions SET ciphertext = ? WHERE account_key = 'primary'", tampered); err != nil {
			t.Fatalf("tamper: %v", err)
		}
		if _, err := store.Load(ctx); !errors.Is(err, secretbox.ErrAuthentication) {
			t.Errorf("Load() of tampered row error = %v, want ErrAuthentication", err)
		}
	})
}

func TestUpdateStateStore(t *testing.T) {
	db := migratedDB(t)
	s := NewUpdateStateStore(db)
	ctx := t.Context()
	const user, otherUser int64 = 1 << 40, 7

	// Before any state exists.
	if _, found, err := s.GetState(ctx, user); err != nil || found {
		t.Fatalf("GetState() = found %v err %v, want not found", found, err)
	}
	if _, found, err := s.GetChannelPts(ctx, user, 100); err != nil || found {
		t.Fatalf("GetChannelPts() = found %v err %v, want not found", found, err)
	}
	setters := map[string]func() error{
		"SetPts":        func() error { return s.SetPts(ctx, user, 1) },
		"SetQts":        func() error { return s.SetQts(ctx, user, 1) },
		"SetDate":       func() error { return s.SetDate(ctx, user, 1) },
		"SetSeq":        func() error { return s.SetSeq(ctx, user, 1) },
		"SetDateSeq":    func() error { return s.SetDateSeq(ctx, user, 1, 1) },
		"SetChannelPts": func() error { return s.SetChannelPts(ctx, user, 100, 1) },
		"ForEachChannels": func() error {
			return s.ForEachChannels(ctx, user, func(context.Context, int64, int) error { return nil })
		},
	}
	for name, set := range setters {
		if err := set(); !errors.Is(err, ErrStateNotFound) {
			t.Errorf("%s() without state error = %v, want ErrStateNotFound", name, err)
		}
	}

	// Create and update the state.
	if err := s.SetState(ctx, user, UpdateState{Pts: 10, Qts: 20, Date: 30, Seq: 40}); err != nil {
		t.Fatalf("SetState() error = %v", err)
	}
	steps := []struct {
		name string
		do   func() error
	}{
		{"SetPts", func() error { return s.SetPts(ctx, user, 11) }},
		{"SetQts", func() error { return s.SetQts(ctx, user, 21) }},
		{"SetDate", func() error { return s.SetDate(ctx, user, 31) }},
		{"SetSeq", func() error { return s.SetSeq(ctx, user, 41) }},
		{"SetDateSeq", func() error { return s.SetDateSeq(ctx, user, 32, 42) }},
		// Writing the current value changes no row: must still succeed.
		{"SetPts unchanged", func() error { return s.SetPts(ctx, user, 11) }},
	}
	for _, step := range steps {
		if err := step.do(); err != nil {
			t.Fatalf("%s() error = %v", step.name, err)
		}
	}
	got, found, err := s.GetState(ctx, user)
	if err != nil || !found {
		t.Fatalf("GetState() = found %v err %v", found, err)
	}
	if want := (UpdateState{Pts: 11, Qts: 21, Date: 32, Seq: 42}); got != want {
		t.Errorf("GetState() = %+v, want %+v", got, want)
	}

	// Channel pts.
	for ch, pts := range map[int64]int{300: 3, 100: 1, 200: 2} {
		if err := s.SetChannelPts(ctx, user, ch, pts); err != nil {
			t.Fatalf("SetChannelPts(%d) error = %v", ch, err)
		}
	}
	if err := s.SetChannelPts(ctx, user, 100, 5); err != nil {
		t.Fatalf("SetChannelPts(update) error = %v", err)
	}
	if pts, found, err := s.GetChannelPts(ctx, user, 100); err != nil || !found || pts != 5 {
		t.Errorf("GetChannelPts(100) = %d %v %v, want 5 true nil", pts, found, err)
	}
	if _, found, err := s.GetChannelPts(ctx, user, 999); err != nil || found {
		t.Errorf("GetChannelPts(999) = found %v err %v, want not found", found, err)
	}

	type visit struct {
		ch  int64
		pts int
	}
	var visits []visit
	err = s.ForEachChannels(ctx, user, func(ctx context.Context, ch int64, pts int) error {
		visits = append(visits, visit{ch, pts})
		// The callback may call the store.
		_, _, err := s.GetChannelAccessHash(ctx, user, ch)
		return err
	})
	if err != nil {
		t.Fatalf("ForEachChannels() error = %v", err)
	}
	if want := []visit{{100, 5}, {200, 2}, {300, 3}}; !reflect.DeepEqual(visits, want) {
		t.Errorf("ForEachChannels() visited %v, want %v", visits, want)
	}

	stop := errors.New("stop")
	calls := 0
	err = s.ForEachChannels(ctx, user, func(context.Context, int64, int) error { calls++; return stop })
	if !errors.Is(err, stop) || calls != 1 {
		t.Errorf("ForEachChannels() with failing callback = %v after %d calls, want stop after 1", err, calls)
	}

	// Another user's state is independent.
	if err := s.SetState(ctx, otherUser, UpdateState{Pts: 1}); err != nil {
		t.Fatalf("SetState(other) error = %v", err)
	}
	if err := s.SetChannelPts(ctx, otherUser, 100, 9); err != nil {
		t.Fatalf("SetChannelPts(other) error = %v", err)
	}

	// SetState forgets channel pts but keeps access hashes.
	if err := s.SetChannelAccessHash(ctx, user, 100, -42); err != nil {
		t.Fatalf("SetChannelAccessHash() error = %v", err)
	}
	if err := s.SetState(ctx, user, UpdateState{Pts: 50}); err != nil {
		t.Fatalf("SetState(reset) error = %v", err)
	}
	visits = nil
	if err := s.ForEachChannels(ctx, user, func(_ context.Context, ch int64, pts int) error {
		visits = append(visits, visit{ch, pts})
		return nil
	}); err != nil {
		t.Fatalf("ForEachChannels() after reset error = %v", err)
	}
	if len(visits) != 0 {
		t.Errorf("SetState() kept channel pts %v, want them forgotten", visits)
	}
	if pts, found, _ := s.GetChannelPts(ctx, otherUser, 100); !found || pts != 9 {
		t.Errorf("SetState(user) touched another user's channel pts: %d %v", pts, found)
	}
	if hash, found, err := s.GetChannelAccessHash(ctx, user, 100); err != nil || !found || hash != -42 {
		t.Errorf("SetState() dropped access hash: %d %v %v, want -42 true nil", hash, found, err)
	}
}

func TestChannelAccessHashes(t *testing.T) {
	s := NewUpdateStateStore(migratedDB(t))
	ctx := t.Context()
	const user int64 = 42

	if _, found, err := s.GetChannelAccessHash(ctx, user, 1); err != nil || found {
		t.Fatalf("GetChannelAccessHash() = found %v err %v, want not found", found, err)
	}
	// Access hashes need no common state.
	tests := []struct {
		channel, hash int64
	}{
		{channel: 1, hash: 1<<62 + 3},
		{channel: 2, hash: -1 << 63},
		{channel: 1, hash: 77}, // overwrite
	}
	for _, tt := range tests {
		if err := s.SetChannelAccessHash(ctx, user, tt.channel, tt.hash); err != nil {
			t.Fatalf("SetChannelAccessHash(%d) error = %v", tt.channel, err)
		}
		got, found, err := s.GetChannelAccessHash(ctx, user, tt.channel)
		if err != nil || !found || got != tt.hash {
			t.Errorf("GetChannelAccessHash(%d) = %d %v %v, want %d", tt.channel, got, found, err, tt.hash)
		}
	}
	if _, found, _ := s.GetChannelAccessHash(ctx, user+1, 1); found {
		t.Error("access hash leaked to another user")
	}
}

func TestUserAccessHashes(t *testing.T) {
	s := NewUpdateStateStore(migratedDB(t))
	ctx := t.Context()
	const user int64 = 42

	if _, found, err := s.GetUserAccessHash(ctx, user, 1); err != nil || found {
		t.Fatalf("GetUserAccessHash() = found %v err %v, want not found", found, err)
	}
	tests := []struct {
		target, hash int64
	}{
		{target: 1 << 41, hash: 1<<62 + 3},
		{target: 2, hash: -1 << 63},
		{target: 1 << 41, hash: 77}, // overwrite
	}
	for _, tt := range tests {
		if err := s.SetUserAccessHash(ctx, user, tt.target, tt.hash); err != nil {
			t.Fatalf("SetUserAccessHash(%d) error = %v", tt.target, err)
		}
		got, found, err := s.GetUserAccessHash(ctx, user, tt.target)
		if err != nil || !found || got != tt.hash {
			t.Errorf("GetUserAccessHash(%d) = %d %v %v, want %d", tt.target, got, found, err, tt.hash)
		}
	}
	if _, found, _ := s.GetUserAccessHash(ctx, user+1, 2); found {
		t.Error("user access hash leaked to another user")
	}
	// User and channel hashes are separate namespaces.
	if _, found, _ := s.GetChannelAccessHash(ctx, user, 2); found {
		t.Error("user access hash visible as a channel access hash")
	}
}

func TestJobsConstraints(t *testing.T) {
	db := migratedDB(t)
	ctx := t.Context()
	// One active job per channel (uq_jobs_active_channel): the accepted
	// active jobs use channels 1 and 2, the rejected rows channel 3, so
	// each is refused for its own CHECK.
	if _, err := db.ExecContext(ctx, "INSERT INTO channels (channel_id, title) VALUES (1, 'c'), (2, 'c'), (3, 'c')"); err != nil {
		t.Fatalf("insert channel: %v", err)
	}
	tests := []struct {
		name  string
		query string
		ok    bool
	}{
		{"queued job", "INSERT INTO jobs (kind, channel_id, from_message_id, to_message_id) VALUES ('backfill', 1, 1, 10)", true},
		{"running with started_at", "INSERT INTO jobs (kind, channel_id, status, started_at, cursor_message_id) VALUES ('backfill', 2, 'running', NOW(6), 5)", true},
		{"cancelled while queued", "INSERT INTO jobs (kind, channel_id, status, finished_at) VALUES ('backfill', 1, 'cancelled', NOW(6))", true},
		{"queued with started_at", "INSERT INTO jobs (kind, channel_id, started_at) VALUES ('backfill', 3, NOW(6))", false},
		{"running without started_at", "INSERT INTO jobs (kind, channel_id, status) VALUES ('backfill', 3, 'running')", false},
		{"zero to_message_id", "INSERT INTO jobs (kind, channel_id, to_message_id) VALUES ('backfill', 3, 0)", false},
		{"zero cursor", "INSERT INTO jobs (kind, channel_id, cursor_message_id) VALUES ('backfill', 3, 0)", false},
		{"inverted range", "INSERT INTO jobs (kind, channel_id, from_message_id, to_message_id) VALUES ('backfill', 3, 10, 1)", false},
		{"done without finished_at", "INSERT INTO jobs (kind, channel_id, status, started_at) VALUES ('backfill', 3, 'done', NOW(6))", false},
		{"second active job for a channel", "INSERT INTO jobs (kind, channel_id) VALUES ('backfill', 1)", false},
		{"ended jobs do not count", "INSERT INTO jobs (kind, channel_id, status, finished_at) VALUES ('backfill', 2, 'done', NOW(6))", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := db.ExecContext(ctx, tt.query)
			if (err == nil) != tt.ok {
				t.Errorf("error = %v, want accepted %v", err, tt.ok)
			}
		})
	}
}

func TestDocumentsUniqueKeyRejectsDuplicates(t *testing.T) {
	db := migratedDB(t)
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, "INSERT INTO channels (channel_id, title) VALUES (?, ?)", int64(1)<<40, "Channel"); err != nil {
		t.Fatalf("insert channel: %v", err)
	}
	insert := func(messageID, documentID int64) error {
		_, err := db.ExecContext(ctx,
			"INSERT INTO documents (channel_id, message_id, document_id, mime_type, size_bytes) VALUES (?, ?, ?, 'application/pdf', 10)",
			int64(1)<<40, messageID, documentID)
		return err
	}
	if err := insert(5, 1<<50); err != nil {
		t.Fatalf("first insert: %v", err)
	}
	err := insert(5, 1<<50)
	if myErr, ok := errors.AsType[*gomysql.MySQLError](err); !ok || myErr.Number != 1062 {
		t.Errorf("duplicate insert error = %v, want MySQL error 1062 (duplicate key)", err)
	}
	if err := insert(5, 1<<50+1); err != nil {
		t.Errorf("another document of the same message: %v", err)
	}
	if err := insert(6, 1<<50); err != nil {
		t.Errorf("same document in another message: %v", err)
	}

	// Schema constraints reject inconsistent rows.
	bad := []struct {
		name, query string
	}{
		{"skipped without reason", "UPDATE documents SET status = 'skipped' WHERE message_id = 6"},
		{"done without path", "UPDATE documents SET status = 'done' WHERE message_id = 6"},
		{"unknown status", "UPDATE documents SET status = 'bogus' WHERE message_id = 6"},
		{"unknown channel", "INSERT INTO documents (channel_id, message_id, document_id, mime_type, size_bytes) VALUES (999, 1, 1, 'x', 1)"},
	}
	for _, b := range bad {
		if _, err := db.ExecContext(ctx, b.query); err == nil {
			t.Errorf("%s: accepted, want rejected", b.name)
		}
	}
}
