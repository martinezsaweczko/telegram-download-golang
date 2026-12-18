//go:build integration

package mysql

import (
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

const testChannel = 1001

// seedDocuments creates the test channel and n queued documents due now,
// with message IDs 1..n, and returns their IDs in order.
func seedDocuments(t *testing.T, db *sql.DB, n int) []int64 {
	t.Helper()
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, "INSERT IGNORE INTO channels (channel_id, title) VALUES (?, 'test')", testChannel); err != nil {
		t.Fatalf("insert channel: %v", err)
	}
	ids := make([]int64, 0, n)
	for i := 1; i <= n; i++ {
		res, err := db.ExecContext(ctx,
			`INSERT INTO documents (channel_id, message_id, document_id, original_file_name, mime_type, size_bytes, next_attempt_at)
			VALUES (?, ?, ?, ?, 'application/pdf', ?, UTC_TIMESTAMP(6) - INTERVAL 1 SECOND)`,
			testChannel, i, 5000+i, "../name "+strings.Repeat("x", i)+".pdf", 100*i)
		if err != nil {
			t.Fatalf("insert document: %v", err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatalf("last insert id: %v", err)
		}
		ids = append(ids, id)
	}
	return ids
}

type docRow struct {
	Status       string
	Attempts     int
	SkipReason   sql.NullString
	LastError    sql.NullString
	StoredPath   sql.NullString
	SHA          []byte
	DownloadedAt sql.NullTime
	NextAttempt  time.Time
}

func readDoc(t *testing.T, db *sql.DB, id int64) docRow {
	t.Helper()
	var r docRow
	if err := db.QueryRowContext(t.Context(),
		`SELECT status, attempts, skip_reason, last_error, stored_path, content_sha256, downloaded_at, next_attempt_at
		FROM documents WHERE id = ?`, id,
	).Scan(&r.Status, &r.Attempts, &r.SkipReason, &r.LastError, &r.StoredPath, &r.SHA, &r.DownloadedAt, &r.NextAttempt); err != nil {
		t.Fatalf("read document %d: %v", id, err)
	}
	return r
}

func mustClaim(t *testing.T, s *DocumentStore) service.Document {
	t.Helper()
	doc, found, err := s.ClaimNext(t.Context())
	if err != nil || !found {
		t.Fatalf("ClaimNext() = found %v, %v", found, err)
	}
	return doc
}

func TestMigrateAddsEvictionSchema(t *testing.T) {
	db := migratedDB(t)
	var columnType, nullable string
	if err := db.QueryRowContext(t.Context(),
		`SELECT column_type, is_nullable FROM information_schema.columns
		WHERE table_schema = DATABASE() AND table_name = 'documents' AND column_name = 'status'`,
	).Scan(&columnType, &nullable); err != nil {
		t.Fatalf("read status column: %v", err)
	}
	if want := "enum('queued','downloading','done','skipped','failed','evicted')"; columnType != want || nullable != "NO" {
		t.Errorf("status column = %s nullable %s, want %s NOT NULL", columnType, nullable, want)
	}
	if err := db.QueryRowContext(t.Context(),
		`SELECT column_type, is_nullable FROM information_schema.columns
		WHERE table_schema = DATABASE() AND table_name = 'documents' AND column_name = 'downloaded_at'`,
	).Scan(&columnType, &nullable); err != nil {
		t.Fatalf("read downloaded_at column: %v", err)
	}
	if columnType != "datetime(6)" || nullable != "YES" {
		t.Errorf("downloaded_at = %s nullable %s, want datetime(6) NULL", columnType, nullable)
	}
	rows, err := db.QueryContext(t.Context(),
		`SELECT column_name FROM information_schema.statistics
		WHERE table_schema = DATABASE() AND table_name = 'documents' AND index_name = 'ix_documents_status_downloaded'
		ORDER BY seq_in_index`)
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var cols []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatalf("scan: %v", err)
		}
		cols = append(cols, c)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if want := []string{"status", "downloaded_at", "id"}; !reflect.DeepEqual(cols, want) {
		t.Errorf("index columns = %v, want %v", cols, want)
	}
}

func TestDocumentClaimOrderAndAttempts(t *testing.T) {
	db := migratedDB(t)
	ids := seedDocuments(t, db, 3)
	ctx := t.Context()
	// The third is due first; the second is not due yet.
	if _, err := db.ExecContext(ctx, "UPDATE documents SET next_attempt_at = UTC_TIMESTAMP(6) - INTERVAL 1 HOUR WHERE id = ?", ids[2]); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE documents SET next_attempt_at = UTC_TIMESTAMP(6) + INTERVAL 1 HOUR WHERE id = ?", ids[1]); err != nil {
		t.Fatal(err)
	}
	s := NewDocumentStore(db)

	first := mustClaim(t, s)
	if first.ID != ids[2] || first.Attempts != 1 || first.MessageID != 3 || first.DocumentID != 5003 ||
		first.SizeBytes != 300 || first.MimeType != "application/pdf" || first.OriginalFileName != "../name xxx.pdf" {
		t.Errorf("first claim = %+v", first)
	}
	second := mustClaim(t, s)
	if second.ID != ids[0] {
		t.Errorf("second claim = %d, want %d", second.ID, ids[0])
	}
	if _, found, err := s.ClaimNext(ctx); err != nil || found {
		t.Errorf("third ClaimNext() = found %v, %v; want nothing due", found, err)
	}
	if r := readDoc(t, db, ids[2]); r.Status != "downloading" || r.Attempts != 1 {
		t.Errorf("claimed row = %+v", r)
	}
}

func TestDocumentConcurrentClaimersNeverShareARow(t *testing.T) {
	db := migratedDB(t)
	const n = 20
	seedDocuments(t, db, n)
	s := NewDocumentStore(db)

	var (
		mu  sync.Mutex
		got = map[int64]int{}
		wg  sync.WaitGroup
	)
	for range 4 {
		wg.Go(func() {
			for {
				doc, found, err := s.ClaimNext(t.Context())
				if err != nil {
					t.Errorf("ClaimNext() error = %v", err)
					return
				}
				if !found {
					return
				}
				mu.Lock()
				got[doc.ID]++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(got) != n {
		t.Errorf("claimed %d distinct documents, want %d", len(got), n)
	}
	for id, c := range got {
		if c != 1 {
			t.Errorf("document %d claimed %d times", id, c)
		}
	}
}

func TestDocumentOutcomes(t *testing.T) {
	db := migratedDB(t)
	ids := seedDocuments(t, db, 5)
	s := NewDocumentStore(db)
	ctx := t.Context()
	for range ids {
		mustClaim(t, s)
	}
	sha := [32]byte{1, 2, 3}
	at := time.Date(2026, 12, 8, 10, 0, 0, 123456000, time.UTC)

	if err := s.MarkDone(ctx, ids[0], "1001/1-5001.pdf", sha, at); err != nil {
		t.Fatalf("MarkDone() error = %v", err)
	}
	r := readDoc(t, db, ids[0])
	if r.Status != "done" || r.StoredPath.String != "1001/1-5001.pdf" || !reflect.DeepEqual(r.SHA, sha[:]) ||
		!r.DownloadedAt.Valid || !r.DownloadedAt.Time.Equal(at) {
		t.Errorf("done row = %+v", r)
	}

	if err := s.MarkSkipped(ctx, ids[1], service.SkipNoforwardsChannel); err != nil {
		t.Fatalf("MarkSkipped() error = %v", err)
	}
	if r := readDoc(t, db, ids[1]); r.Status != "skipped" || r.SkipReason.String != "noforwards_channel" {
		t.Errorf("skipped row = %+v", r)
	}

	if err := s.MarkFailed(ctx, ids[2], service.FailTooLarge, "3 GB"); err != nil {
		t.Fatalf("MarkFailed() error = %v", err)
	}
	if r := readDoc(t, db, ids[2]); r.Status != "failed" || r.LastError.String != "too_large: 3 GB" {
		t.Errorf("failed row = %+v", r)
	}

	next := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	long := strings.Repeat("é", maxTextBytes)
	if err := s.Requeue(ctx, ids[3], service.RequeueParams{NextAttemptAt: next, LastError: long}); err != nil {
		t.Fatalf("Requeue() error = %v", err)
	}
	r = readDoc(t, db, ids[3])
	if r.Status != "queued" || r.Attempts != 1 || !r.NextAttempt.Equal(next) || len(r.LastError.String) > maxTextBytes {
		t.Errorf("requeued row = status %s attempts %d next %v (want %v) last_error %d bytes", r.Status, r.Attempts, r.NextAttempt, next, len(r.LastError.String))
	}

	if err := s.Requeue(ctx, ids[4], service.RequeueParams{NextAttemptAt: next, RefundAttempt: true}); err != nil {
		t.Fatalf("Requeue(refund) error = %v", err)
	}
	if r := readDoc(t, db, ids[4]); r.Status != "queued" || r.Attempts != 0 {
		t.Errorf("refunded row = %+v", r)
	}

	if err := s.MarkEvicted(ctx, ids[0]); err != nil {
		t.Fatalf("MarkEvicted() error = %v", err)
	}
	r = readDoc(t, db, ids[0])
	if r.Status != "evicted" || r.StoredPath.Valid || !r.DownloadedAt.Valid || len(r.SHA) != 32 {
		t.Errorf("evicted row = %+v", r)
	}
}

func TestDocumentTransitionsFromTheWrongStateConflict(t *testing.T) {
	db := migratedDB(t)
	ids := seedDocuments(t, db, 2)
	s := NewDocumentStore(db)
	ctx := t.Context()
	queued := ids[0]
	checks := map[string]error{
		"MarkDone":    s.MarkDone(ctx, queued, "p", [32]byte{}, time.Now()),
		"MarkSkipped": s.MarkSkipped(ctx, queued, service.SkipNoDocument),
		"MarkFailed":  s.MarkFailed(ctx, queued, service.FailMaxAttempts, ""),
		"Requeue":     s.Requeue(ctx, queued, service.RequeueParams{NextAttemptAt: time.Now()}),
		"MarkEvicted": s.MarkEvicted(ctx, queued),
	}
	for name, err := range checks {
		if !errors.Is(err, service.ErrDocumentStateConflict) {
			t.Errorf("%s on a queued document = %v, want ErrDocumentStateConflict", name, err)
		}
	}
	// An evicted document is never requeued.
	mustClaim(t, s)
	if err := s.MarkDone(ctx, queued, "1001/1-5001.pdf", [32]byte{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkEvicted(ctx, queued); err != nil {
		t.Fatal(err)
	}
	if n, err := s.RequeueDownloading(ctx); err != nil || n != 0 {
		t.Errorf("RequeueDownloading() = %d, %v", n, err)
	}
	if r := readDoc(t, db, queued); r.Status != "evicted" {
		t.Errorf("evicted document became %s", r.Status)
	}
}

func TestDocumentRequeueDownloadingAfterACrash(t *testing.T) {
	db := migratedDB(t)
	ids := seedDocuments(t, db, 3)
	s := NewDocumentStore(db)
	mustClaim(t, s)
	mustClaim(t, s)
	n, err := s.RequeueDownloading(t.Context())
	if err != nil || n != 2 {
		t.Fatalf("RequeueDownloading() = %d, %v; want 2", n, err)
	}
	for _, id := range ids[:2] {
		if r := readDoc(t, db, id); r.Status != "queued" || r.Attempts != 1 {
			t.Errorf("document %d after recovery = %+v", id, r)
		}
	}
}

func TestDocumentEvictionQueries(t *testing.T) {
	db := migratedDB(t)
	ids := seedDocuments(t, db, 4)
	s := NewDocumentStore(db)
	ctx := t.Context()
	for range ids {
		mustClaim(t, s)
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	// Downloaded in the order 3, 1, 4 (ties broken by id), 2 stays
	// downloading.
	times := map[int64]time.Time{ids[2]: base, ids[0]: base.Add(time.Hour), ids[3]: base.Add(time.Hour)}
	for _, id := range []int64{ids[0], ids[2], ids[3]} {
		if err := s.MarkDone(ctx, id, "path", [32]byte{}, times[id]); err != nil {
			t.Fatal(err)
		}
	}

	got, err := s.ListOldestDone(ctx, 10, 0)
	if err != nil {
		t.Fatalf("ListOldestDone() error = %v", err)
	}
	if want := []int64{ids[2], ids[0], ids[3]}; !reflect.DeepEqual(docIDs(got), want) {
		t.Errorf("ListOldestDone() = %v, want %v", docIDs(got), want)
	}
	if got[0].SizeBytes != 300 || got[0].StoredPath != "path" || got[0].OriginalFileName != "../name xxx.pdf" {
		t.Errorf("first = %+v", got[0])
	}
	got, err = s.ListOldestDone(ctx, 2, ids[2])
	if err != nil {
		t.Fatal(err)
	}
	if want := []int64{ids[0], ids[3]}; !reflect.DeepEqual(docIDs(got), want) {
		t.Errorf("ListOldestDone(exclude) = %v, want %v", docIDs(got), want)
	}

	got, err = s.ListDoneAfter(ctx, ids[0], 10)
	if err != nil {
		t.Fatal(err)
	}
	if want := []int64{ids[2], ids[3]}; !reflect.DeepEqual(docIDs(got), want) {
		t.Errorf("ListDoneAfter() = %v, want %v", docIDs(got), want)
	}
}

func docIDs(docs []service.StoredDocument) []int64 {
	out := make([]int64, 0, len(docs))
	for _, d := range docs {
		out = append(out, d.ID)
	}
	return out
}

func TestDocumentRequeueStaleDownloading(t *testing.T) {
	db := migratedDB(t)
	ids := seedDocuments(t, db, 3)
	s := NewDocumentStore(db)
	ctx := t.Context()
	mustClaim(t, s)
	mustClaim(t, s)
	// The first claim's outcome was never recorded an hour ago.
	if _, err := db.ExecContext(ctx, "UPDATE documents SET updated_at = UTC_TIMESTAMP(6) - INTERVAL 1 HOUR WHERE id = ?", ids[0]); err != nil {
		t.Fatal(err)
	}
	n, err := s.RequeueStaleDownloading(ctx, 10*time.Minute)
	if err != nil || n != 1 {
		t.Fatalf("RequeueStaleDownloading() = %d, %v; want 1", n, err)
	}
	if r := readDoc(t, db, ids[0]); r.Status != "queued" || r.Attempts != 1 {
		t.Errorf("stale document = %+v, want queued with its attempt counted", r)
	}
	if r := readDoc(t, db, ids[1]); r.Status != "downloading" {
		t.Errorf("recent document = %s, want still downloading", r.Status)
	}
	if _, err := s.RequeueStaleDownloading(ctx, -time.Second); err == nil {
		t.Error("RequeueStaleDownloading(negative) error = nil")
	}
}

func TestDocumentFailDoneAndSumDoneBytes(t *testing.T) {
	db := migratedDB(t)
	ids := seedDocuments(t, db, 3) // 100, 200, 300 bytes
	s := NewDocumentStore(db)
	ctx := t.Context()
	if sum, err := s.SumDoneBytes(ctx); err != nil || sum != 0 {
		t.Fatalf("SumDoneBytes() on no done rows = %d, %v", sum, err)
	}
	for range ids {
		mustClaim(t, s)
	}
	for _, id := range ids[:2] {
		if err := s.MarkDone(ctx, id, "1001/1-1.pdf", [32]byte{}, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if sum, err := s.SumDoneBytes(ctx); err != nil || sum != 300 {
		t.Fatalf("SumDoneBytes() = %d, %v; want 300", sum, err)
	}
	if err := s.FailDone(ctx, ids[0], service.FailBadPath); err != nil {
		t.Fatalf("FailDone() error = %v", err)
	}
	r := readDoc(t, db, ids[0])
	if r.Status != "failed" || r.StoredPath.Valid || r.LastError.String != "bad_path" {
		t.Errorf("failed done row = %+v", r)
	}
	if err := s.FailDone(ctx, ids[2], service.FailBadPath); !errors.Is(err, service.ErrDocumentStateConflict) {
		t.Errorf("FailDone(downloading) error = %v, want a conflict", err)
	}
	if sum, err := s.SumDoneBytes(ctx); err != nil || sum != 200 {
		t.Errorf("SumDoneBytes() = %d, %v; want 200", sum, err)
	}
}

// A done row with a NULL stored path (only possible without the CHECK
// constraint) is listed with an empty path instead of failing the scan.
func TestDocumentListScansANullStoredPath(t *testing.T) {
	db := migratedDB(t)
	ids := seedDocuments(t, db, 1)
	s := NewDocumentStore(db)
	ctx := t.Context()
	mustClaim(t, s)
	if err := s.MarkDone(ctx, ids[0], "1001/1-1.pdf", [32]byte{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"ALTER TABLE documents DROP CHECK chk_documents_done",
		"UPDATE documents SET stored_path = NULL",
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for name, list := range map[string]func() ([]service.StoredDocument, error){
		"ListOldestDone": func() ([]service.StoredDocument, error) { return s.ListOldestDone(ctx, 10, 0) },
		"ListDoneAfter":  func() ([]service.StoredDocument, error) { return s.ListDoneAfter(ctx, 0, 10) },
	} {
		got, err := list()
		if err != nil || len(got) != 1 || got[0].StoredPath != "" {
			t.Errorf("%s() = %+v, %v; want one row with an empty path", name, got, err)
		}
	}
}

func TestStorageRootStore(t *testing.T) {
	db := migratedDB(t)
	s := NewStorageRootStore(db)
	ctx := t.Context()
	const a, b = "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	if _, found, err := s.RecordedRootID(ctx); err != nil || found {
		t.Fatalf("RecordedRootID() on an empty table = found %v, %v", found, err)
	}
	if err := s.RecordRootID(ctx, a); err != nil {
		t.Fatalf("RecordRootID() error = %v", err)
	}
	if err := s.RecordRootID(ctx, a); err != nil {
		t.Errorf("RecordRootID(same) error = %v", err)
	}
	if err := s.RecordRootID(ctx, b); !errors.Is(err, service.ErrStorageRootConflict) {
		t.Errorf("RecordRootID(other) error = %v, want ErrStorageRootConflict", err)
	}
	if id, found, err := s.RecordedRootID(ctx); err != nil || !found || id != a {
		t.Errorf("RecordedRootID() = %q, %v, %v; want %q", id, found, err, a)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO storage_roots (id, root_key) VALUES (2, ?)", b); err == nil {
		t.Error("a second row was accepted")
	}
	if _, err := db.ExecContext(ctx, "UPDATE storage_roots SET root_key = 'NOT-HEX'"); err == nil {
		t.Error("an invalid root key was accepted")
	}
}
