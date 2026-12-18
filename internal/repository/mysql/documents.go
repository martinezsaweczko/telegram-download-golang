package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// maxTextBytes is the size of a TEXT column (documents.last_error).
const maxTextBytes = 65535

// DocumentStore is the document queue in the documents table. It
// implements service.DocumentRepository; see it for the transitions. Every
// outcome checks the current status in its WHERE clause, so a transition
// from the wrong state changes nothing and returns an error matching
// service.ErrDocumentStateConflict.
type DocumentStore struct {
	db *sql.DB
}

var _ service.DocumentRepository = (*DocumentStore)(nil)

// NewDocumentStore returns a store over db.
func NewDocumentStore(db *sql.DB) *DocumentStore {
	return &DocumentStore{db: db}
}

// ClaimNext claims the next due queued document in a short transaction:
// it locks the row with FOR UPDATE SKIP LOCKED, so concurrent claimers
// never get the same one, marks it downloading, counts the attempt and
// commits. No transaction is held during the download. Retried on a
// deadlock or lock wait timeout.
func (s *DocumentStore) ClaimNext(ctx context.Context) (doc service.Document, found bool, err error) {
	err = retryTransient(ctx, func() error {
		doc, found, err = s.claimNext(ctx)
		return err
	})
	return doc, found, err
}

func (s *DocumentStore) claimNext(ctx context.Context) (doc service.Document, found bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return doc, false, fmt.Errorf("claiming a document: begin: %w", err)
	}
	defer func() {
		if err != nil || !found {
			_ = tx.Rollback()
		}
	}()
	var name sql.NullString
	err = tx.QueryRowContext(ctx,
		`SELECT id, channel_id, message_id, document_id, original_file_name, mime_type, size_bytes, attempts
		FROM documents
		WHERE status = 'queued' AND next_attempt_at <= UTC_TIMESTAMP(6)
		ORDER BY next_attempt_at, id
		LIMIT 1
		FOR UPDATE SKIP LOCKED`,
	).Scan(&doc.ID, &doc.ChannelID, &doc.MessageID, &doc.DocumentID, &name, &doc.MimeType, &doc.SizeBytes, &doc.Attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return service.Document{}, false, nil
	}
	if err != nil {
		return service.Document{}, false, fmt.Errorf("claiming a document: %w", err)
	}
	if _, err = tx.ExecContext(ctx,
		"UPDATE documents SET status = 'downloading', attempts = attempts + 1 WHERE id = ?", doc.ID,
	); err != nil {
		return service.Document{}, false, fmt.Errorf("claiming document %d: %w", doc.ID, err)
	}
	if err = tx.Commit(); err != nil {
		return service.Document{}, false, fmt.Errorf("claiming document %d: commit: %w", doc.ID, err)
	}
	doc.OriginalFileName = name.String
	doc.Attempts++
	return doc, true, nil
}

// MarkDone records the stored file of a downloading document.
func (s *DocumentStore) MarkDone(ctx context.Context, id int64, storedPath string, sha256 [32]byte, downloadedAt time.Time) error {
	return s.transition(ctx, id, "marking document done",
		`UPDATE documents
		SET status = 'done', stored_path = ?, content_sha256 = ?, downloaded_at = ?, last_error = NULL
		WHERE id = ? AND status = 'downloading'`,
		storedPath, sha256[:], downloadedAt.UTC(), id)
}

// MarkSkipped records why a downloading document is not downloaded.
func (s *DocumentStore) MarkSkipped(ctx context.Context, id int64, reason service.SkipReason) error {
	if reason == "" {
		return errors.New("marking document skipped: empty reason")
	}
	return s.transition(ctx, id, "marking document skipped",
		"UPDATE documents SET status = 'skipped', skip_reason = ? WHERE id = ? AND status = 'downloading'",
		truncateRunes(string(reason), 64), id)
}

// MarkFailed gives up on a downloading document. last_error starts with
// the reason.
func (s *DocumentStore) MarkFailed(ctx context.Context, id int64, reason service.FailReason, detail string) error {
	msg := string(reason)
	if detail != "" {
		msg += ": " + detail
	}
	return s.transition(ctx, id, "marking document failed",
		"UPDATE documents SET status = 'failed', last_error = ? WHERE id = ? AND status = 'downloading'",
		truncateBytes(msg, maxTextBytes), id)
}

// Requeue returns a downloading document to the queue.
func (s *DocumentStore) Requeue(ctx context.Context, id int64, p service.RequeueParams) error {
	refund := 0
	if p.RefundAttempt {
		refund = 1
	}
	var lastErr any
	if p.LastError != "" {
		lastErr = truncateBytes(p.LastError, maxTextBytes)
	}
	return s.transition(ctx, id, "requeueing document",
		`UPDATE documents
		SET status = 'queued', next_attempt_at = ?, last_error = ?,
			attempts = IF(attempts >= ?, attempts - ?, 0)
		WHERE id = ? AND status = 'downloading'`,
		p.NextAttemptAt.UTC(), lastErr, refund, refund, id)
}

// RequeueDownloading returns every downloading document to the queue, as
// after a crash. Their attempts stay counted, so a document that keeps
// crashing the process ends as failed.
func (s *DocumentStore) RequeueDownloading(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, "UPDATE documents SET status = 'queued' WHERE status = 'downloading'")
	if err != nil {
		return 0, fmt.Errorf("requeueing interrupted downloads: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("requeueing interrupted downloads: %w", err)
	}
	return n, nil
}

// RequeueStaleDownloading returns to the queue the documents left
// downloading for longer than olderThan, measured by updated_at, which the
// claim sets. With a single worker under the instance lock, a downloading
// row that old is one whose outcome could not be recorded. Attempts stay
// counted.
func (s *DocumentStore) RequeueStaleDownloading(ctx context.Context, olderThan time.Duration) (int64, error) {
	if olderThan < 0 {
		return 0, errors.New("requeueing stale downloads: negative age")
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE documents SET status = 'queued'
		WHERE status = 'downloading' AND updated_at < UTC_TIMESTAMP(6) - INTERVAL ? MICROSECOND`,
		olderThan.Microseconds())
	if err != nil {
		return 0, fmt.Errorf("requeueing stale downloads: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("requeueing stale downloads: %w", err)
	}
	return n, nil
}

// FailDone gives up on a done document whose stored path is unusable. The
// path is cleared; last_error holds the reason only.
func (s *DocumentStore) FailDone(ctx context.Context, id int64, reason service.FailReason) error {
	if reason == "" {
		return errors.New("marking done document failed: empty reason")
	}
	return s.transition(ctx, id, "marking done document failed",
		"UPDATE documents SET status = 'failed', stored_path = NULL, last_error = ? WHERE id = ? AND status = 'done'",
		string(reason), id)
}

// SumDoneBytes returns the total size of the done documents.
func (s *DocumentStore) SumDoneBytes(ctx context.Context) (int64, error) {
	var sum sql.NullInt64
	// SUM of BIGINT is DECIMAL; CAST keeps it an integer for the driver.
	if err := s.db.QueryRowContext(ctx,
		"SELECT CAST(COALESCE(SUM(size_bytes), 0) AS SIGNED) FROM documents WHERE status = 'done'",
	).Scan(&sum); err != nil {
		return 0, fmt.Errorf("summing done documents: %w", err)
	}
	return sum.Int64, nil
}

// ListOldestDone returns up to limit done documents, oldest download
// first, without exclude. A NULL stored path is returned as "".
func (s *DocumentStore) ListOldestDone(ctx context.Context, limit int, exclude int64) ([]service.StoredDocument, error) {
	return s.listStored(ctx,
		`SELECT id, stored_path, size_bytes, original_file_name FROM documents
		WHERE status = 'done' AND id <> ?
		ORDER BY downloaded_at, id
		LIMIT ?`,
		exclude, limit)
}

// ListDoneAfter returns up to limit done documents with an ID above
// afterID, in ID order.
func (s *DocumentStore) ListDoneAfter(ctx context.Context, afterID int64, limit int) ([]service.StoredDocument, error) {
	return s.listStored(ctx,
		`SELECT id, stored_path, size_bytes, original_file_name FROM documents
		WHERE status = 'done' AND id > ?
		ORDER BY id
		LIMIT ?`,
		afterID, limit)
}

func (s *DocumentStore) listStored(ctx context.Context, query string, args ...any) (_ []service.StoredDocument, err error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing done documents: %w", err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	var out []service.StoredDocument
	for rows.Next() {
		var (
			d    service.StoredDocument
			path sql.NullString
			name sql.NullString
		)
		// stored_path is NULL only in a row the CHECK constraint should
		// have refused; scan it safely and let retention mark it failed.
		if err := rows.Scan(&d.ID, &path, &d.SizeBytes, &name); err != nil {
			return nil, fmt.Errorf("listing done documents: %w", err)
		}
		d.StoredPath = path.String
		d.OriginalFileName = name.String
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing done documents: %w", err)
	}
	return out, nil
}

// MarkEvicted records that a done document's file was deleted and clears
// its stored path. The hash and download time stay.
func (s *DocumentStore) MarkEvicted(ctx context.Context, id int64) error {
	return s.transition(ctx, id, "marking document evicted",
		"UPDATE documents SET status = 'evicted', stored_path = NULL WHERE id = ? AND status = 'done'", id)
}

// transition runs an UPDATE guarded by the expected status and fails with
// service.ErrDocumentStateConflict when it changed no row.
func (s *DocumentStore) transition(ctx context.Context, id int64, action, query string, args ...any) error {
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("%s %d: %w", action, id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s %d: %w", action, id, err)
	}
	if n == 0 {
		return fmt.Errorf("%s %d: %w", action, id, service.ErrDocumentStateConflict)
	}
	return nil
}

// truncateRunes keeps at most n characters, for VARCHAR(n) columns.
func truncateRunes(s string, n int) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	i := 0
	for pos := range s {
		if i == n {
			return s[:pos]
		}
		i++
	}
	return s
}

// truncateBytes keeps at most n bytes without splitting a character, for
// TEXT columns, whose limit is in bytes. Invalid UTF-8 is replaced first,
// since strict mode rejects it.
func truncateBytes(s string, n int) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
