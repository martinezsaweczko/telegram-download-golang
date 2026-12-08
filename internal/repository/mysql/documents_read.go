package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

var _ service.DocumentReader = (*DocumentStore)(nil)

const documentInfoColumns = `id, channel_id, message_id, document_id, original_file_name, mime_type, size_bytes,
	status, skip_reason, last_error, attempts, stored_path, content_sha256, next_attempt_at, downloaded_at, created_at, updated_at`

// documentListQueries are the document list statements by filter, newest
// first: [channel set][status set]. Each filtered shape names its index:
// an equality prefix followed by id reads at most the limit in id order,
// whatever share of the rows the filter matches, while the optimizer
// would otherwise pick a shorter prefix index and a filesort.
var documentListQueries = [2][2]string{
	{
		"SELECT " + documentInfoColumns + " FROM documents WHERE id < ? ORDER BY id DESC LIMIT ?",
		"SELECT " + documentInfoColumns + " FROM documents FORCE INDEX (ix_documents_status_id) WHERE status = ? AND id < ? ORDER BY id DESC LIMIT ?",
	},
	{
		"SELECT " + documentInfoColumns + " FROM documents FORCE INDEX (ix_documents_channel_id) WHERE channel_id = ? AND id < ? ORDER BY id DESC LIMIT ?",
		"SELECT " + documentInfoColumns + " FROM documents FORCE INDEX (ix_documents_channel_status_id) WHERE channel_id = ? AND status = ? AND id < ? ORDER BY id DESC LIMIT ?",
	},
}

// ListDocuments returns up to f.Limit documents, newest first.
func (s *DocumentStore) ListDocuments(ctx context.Context, f service.DocumentFilter) (_ []service.DocumentInfo, err error) {
	c, st, args := listArgs(f.ChannelID, f.Status, f.Before, f.Limit)
	rows, err := s.db.QueryContext(ctx, documentListQueries[c][st], args...)
	if err != nil {
		return nil, fmt.Errorf("listing documents: %w", err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	var out []service.DocumentInfo
	for rows.Next() {
		d, err := scanDocumentInfo(rows)
		if err != nil {
			return nil, fmt.Errorf("listing documents: %w", err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing documents: %w", err)
	}
	return out, nil
}

// GetDocument returns a document or service.ErrDocumentNotFound.
func (s *DocumentStore) GetDocument(ctx context.Context, id int64) (service.DocumentInfo, error) {
	d, err := scanDocumentInfo(s.db.QueryRowContext(ctx, "SELECT "+documentInfoColumns+" FROM documents WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return service.DocumentInfo{}, fmt.Errorf("document %d: %w", id, service.ErrDocumentNotFound)
	}
	if err != nil {
		return service.DocumentInfo{}, fmt.Errorf("reading document %d: %w", id, err)
	}
	return d, nil
}

func scanDocumentInfo(r scanner) (service.DocumentInfo, error) {
	var (
		d                         service.DocumentInfo
		name, skip, lastErr, path sql.NullString
		downloaded                sql.NullTime
	)
	if err := r.Scan(&d.ID, &d.ChannelID, &d.MessageID, &d.DocumentID, &name, &d.MimeType, &d.SizeBytes,
		&d.Status, &skip, &lastErr, &d.Attempts, &path, &d.SHA256, &d.NextAttemptAt, &downloaded, &d.CreatedAt, &d.UpdatedAt); err != nil {
		return service.DocumentInfo{}, err
	}
	d.OriginalFileName, d.SkipReason, d.LastError, d.StoredPath = name.String, skip.String, lastErr.String, path.String
	d.DownloadedAt = downloaded.Time
	return d, nil
}
