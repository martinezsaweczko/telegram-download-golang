package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// mysqlErrCheckViolated is ER_CHECK_CONSTRAINT_VIOLATED.
const mysqlErrCheckViolated = 3819

// Column limits of documents, in characters (VARCHAR) or bytes (TEXT).
const (
	documentMimeTypeLen   = 255
	documentSkipReasonLen = 64
)

// JobStore stores backfill jobs. It implements service.JobRepository for
// the API and service.BackfillQueue for the runner. Every transition of
// the runner is guarded by status = 'running' in its WHERE clause, so a
// cancel wins over a late checkpoint.
type JobStore struct {
	db *sql.DB
}

var (
	_ service.JobRepository    = (*JobStore)(nil)
	_ service.BackfillQueue    = (*JobStore)(nil)
	_ service.GapJobRepository = (*JobStore)(nil)
)

// NewJobStore returns a store over db.
func NewJobStore(db *sql.DB) *JobStore {
	return &JobStore{db: db}
}

const jobColumns = `id, kind, origin, channel_id, status, from_message_id, to_message_id, cursor_message_id,
	messages_scanned, documents_queued, documents_skipped, last_error, created_at, updated_at, started_at, finished_at`

// CreateBackfill queues a backfill job. The insert selects the channel row
// FOR SHARE and only when it is enabled, so a concurrent disable either
// waits for it or makes it insert nothing (service.ErrChannelNotFound or
// service.ErrChannelDisabled). The unique key on active_channel_id refuses
// a second queued or running job for the channel (*service.ActiveJobError).
// Zero bounds are stored as NULL. Deadlocks and lock wait timeouts are
// retried. The job's origin is manual.
func (s *JobStore) CreateBackfill(ctx context.Context, channelID, fromMessageID, toMessageID int64) (service.Job, error) {
	return s.createBackfill(ctx, service.JobOriginManual, channelID, fromMessageID, toMessageID)
}

func (s *JobStore) createBackfill(ctx context.Context, origin service.JobOrigin, channelID, fromMessageID, toMessageID int64) (job service.Job, err error) {
	var id int64
	err = retryTransient(ctx, func() error {
		id, err = s.insertBackfill(ctx, origin, channelID, fromMessageID, toMessageID)
		return err
	})
	if err != nil {
		return service.Job{}, err
	}
	return s.GetJob(ctx, id)
}

func (s *JobStore) insertBackfill(ctx context.Context, origin service.JobOrigin, channelID, fromMessageID, toMessageID int64) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO jobs (kind, origin, channel_id, from_message_id, to_message_id)
		SELECT 'backfill', ?, channel_id, ?, ? FROM channels WHERE channel_id = ? AND enabled FOR SHARE`,
		string(origin), nullID(fromMessageID), nullID(toMessageID), channelID)
	if myErr, ok := errors.AsType[*gomysql.MySQLError](err); ok {
		switch myErr.Number {
		case mysqlErrDupEntry:
			return 0, s.activeJobError(ctx, channelID)
		case mysqlErrCheckViolated:
			return 0, fmt.Errorf("creating a job for channel %d: %w: message range", channelID, service.ErrInvalidArgument)
		}
	}
	if err != nil {
		return 0, fmt.Errorf("creating a job for channel %d: %w", channelID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("creating a job for channel %d: %w", channelID, err)
	}
	if n == 0 {
		// No enabled channel row: look again to say which.
		ch, err := getChannel(ctx, s.db, channelID, "")
		if err != nil {
			return 0, fmt.Errorf("creating a job: %w", err)
		}
		if !ch.Enabled {
			return 0, fmt.Errorf("creating a job for channel %d: %w", channelID, service.ErrChannelDisabled)
		}
		return 0, fmt.Errorf("creating a job for channel %d: the channel changed during the insert: %w", channelID, service.ErrJobStateConflict)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("creating a job for channel %d: %w", channelID, err)
	}
	return id, nil
}

// LastBackfillActivity returns when the channel's manual backfills last
// talked to Telegram: the latest finished_at of a done job or started_at
// of a cancelled one that had started. Gap jobs do not count. Zero when
// there is none.
func (s *JobStore) LastBackfillActivity(ctx context.Context, channelID int64) (time.Time, error) {
	var t sql.NullTime
	err := s.db.QueryRowContext(ctx,
		`SELECT MAX(CASE status WHEN 'done' THEN finished_at WHEN 'cancelled' THEN started_at END)
		FROM jobs WHERE channel_id = ? AND origin = 'manual'`, channelID).Scan(&t)
	if err != nil {
		return time.Time{}, fmt.Errorf("reading the last backfill of channel %d: %w", channelID, err)
	}
	return t.Time, nil
}

// activeJobError reports the channel's active job, found after the insert
// collided with it.
func (s *JobStore) activeJobError(ctx context.Context, channelID int64) error {
	var id int64
	err := s.db.QueryRowContext(ctx, "SELECT id FROM jobs WHERE active_channel_id = ?", channelID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		// It ended between the insert and this read.
		return fmt.Errorf("creating a job for channel %d: %w", channelID, service.ErrJobActive)
	}
	if err != nil {
		return fmt.Errorf("finding the active job of channel %d: %w", channelID, err)
	}
	return &service.ActiveJobError{JobID: id}
}

// GetJob returns a job or service.ErrJobNotFound.
func (s *JobStore) GetJob(ctx context.Context, id int64) (service.Job, error) {
	job, err := scanJob(s.db.QueryRowContext(ctx, "SELECT "+jobColumns+" FROM jobs WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return service.Job{}, fmt.Errorf("job %d: %w", id, service.ErrJobNotFound)
	}
	if err != nil {
		return service.Job{}, fmt.Errorf("reading job %d: %w", id, err)
	}
	return job, nil
}

// jobListQueries are the job list statements by filter, newest first:
// [channel set][status set]. Each filtered shape names its index: an
// equality prefix followed by id reads at most the limit in id order,
// whatever share of the rows the filter matches, while the optimizer would
// otherwise pick a shorter prefix index and a filesort.
var jobListQueries = [2][2]string{
	{
		"SELECT " + jobColumns + " FROM jobs WHERE id < ? ORDER BY id DESC LIMIT ?",
		"SELECT " + jobColumns + " FROM jobs FORCE INDEX (ix_jobs_status_id) WHERE status = ? AND id < ? ORDER BY id DESC LIMIT ?",
	},
	{
		"SELECT " + jobColumns + " FROM jobs FORCE INDEX (ix_jobs_channel_id) WHERE channel_id = ? AND id < ? ORDER BY id DESC LIMIT ?",
		"SELECT " + jobColumns + " FROM jobs FORCE INDEX (ix_jobs_channel_id) WHERE channel_id = ? AND status = ? AND id < ? ORDER BY id DESC LIMIT ?",
	},
}

// listArgs returns the index into a list query table and its arguments. A
// zero cursor starts from the newest row.
func listArgs(channelID int64, status string, before int64, limit int) (hasChannel, hasStatus int, args []any) {
	if channelID != 0 {
		hasChannel = 1
		args = append(args, channelID)
	}
	if status != "" {
		hasStatus = 1
		args = append(args, status)
	}
	if before == 0 {
		before = math.MaxInt64
	}
	return hasChannel, hasStatus, append(args, before, limit)
}

// ListJobs returns up to f.Limit jobs, newest first.
func (s *JobStore) ListJobs(ctx context.Context, f service.JobFilter) (_ []service.Job, err error) {
	c, st, args := listArgs(f.ChannelID, string(f.Status), f.Before, f.Limit)
	rows, err := s.db.QueryContext(ctx, jobListQueries[c][st], args...)
	if err != nil {
		return nil, fmt.Errorf("listing jobs: %w", err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	var out []service.Job
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			return nil, fmt.Errorf("listing jobs: %w", err)
		}
		out = append(out, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing jobs: %w", err)
	}
	return out, nil
}

// CancelJob cancels a queued or running job.
func (s *JobStore) CancelJob(ctx context.Context, id int64) (service.Job, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE jobs SET status = 'cancelled', finished_at = UTC_TIMESTAMP(6)
		WHERE id = ? AND status IN ('queued', 'running')`, id)
	if err != nil {
		return service.Job{}, fmt.Errorf("cancelling job %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return service.Job{}, fmt.Errorf("cancelling job %d: %w", id, err)
	}
	job, err := s.GetJob(ctx, id)
	if err != nil {
		return service.Job{}, err
	}
	if n == 0 {
		return service.Job{}, fmt.Errorf("cancelling job %d (%s): %w", id, job.Status, service.ErrJobStateConflict)
	}
	return job, nil
}

// ClaimNextJob claims the oldest queued job in a short transaction: it
// locks the row with FOR UPDATE SKIP LOCKED, marks it running with
// started_at and commits. The channel's MIME filter is read with it.
func (s *JobStore) ClaimNextJob(ctx context.Context) (job service.ClaimedJob, found bool, err error) {
	err = retryTransient(ctx, func() error {
		job, found, err = s.claimNextJob(ctx)
		return err
	})
	return job, found, err
}

func (s *JobStore) claimNextJob(ctx context.Context) (job service.ClaimedJob, found bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return job, false, fmt.Errorf("claiming a job: begin: %w", err)
	}
	defer func() {
		if err != nil || !found {
			_ = tx.Rollback()
		}
	}()
	// Only jobs of enabled channels; the channel row is not locked.
	var id int64
	err = tx.QueryRowContext(ctx,
		`SELECT j.id FROM jobs j JOIN channels c ON c.channel_id = j.channel_id
		WHERE j.status = 'queued' AND c.enabled
		ORDER BY j.id LIMIT 1 FOR UPDATE OF j SKIP LOCKED`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return job, false, nil
	}
	if err != nil {
		return job, false, fmt.Errorf("claiming a job: %w", err)
	}
	if _, err = tx.ExecContext(ctx,
		"UPDATE jobs SET status = 'running', started_at = UTC_TIMESTAMP(6) WHERE id = ?", id); err != nil {
		return job, false, fmt.Errorf("claiming job %d: %w", id, err)
	}
	if job.Job, err = scanJob(tx.QueryRowContext(ctx, "SELECT "+jobColumns+" FROM jobs WHERE id = ?", id)); err != nil {
		return job, false, fmt.Errorf("claiming job %d: %w", id, err)
	}
	var filter string
	if err = tx.QueryRowContext(ctx, "SELECT mime_filter FROM channels WHERE channel_id = ?", job.ChannelID).Scan(&filter); err != nil {
		return job, false, fmt.Errorf("claiming job %d: reading the channel: %w", id, err)
	}
	if err = tx.Commit(); err != nil {
		return job, false, fmt.Errorf("claiming job %d: commit: %w", id, err)
	}
	job.MimeTypes = splitMimeFilter(filter)
	return job, true, nil
}

// CheckpointJob records one page in a short transaction: the documents
// (INSERT ... ON DUPLICATE KEY UPDATE id = id, so a document already known
// from another job or a live update is left as it is), the job's cursor
// and counters, and the channel's backfill cursor. It locks the channel
// row, then the job row, as UpdateChannel does. A job that is no longer
// running (cancelled) changes nothing and returns
// service.ErrJobStateConflict.
func (s *JobStore) CheckpointJob(ctx context.Context, id int64, page service.BackfillPage) (res service.PageResult, err error) {
	if page.Cursor <= 0 || page.Scanned < 0 {
		return res, fmt.Errorf("checkpointing job %d: invalid page", id)
	}
	err = retryTransient(ctx, func() error {
		res, err = s.checkpointJob(ctx, id, page)
		return err
	})
	return res, err
}

func (s *JobStore) checkpointJob(ctx context.Context, id int64, page service.BackfillPage) (res service.PageResult, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return res, fmt.Errorf("checkpointing job %d: begin: %w", id, err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	var channelID int64
	if err = tx.QueryRowContext(ctx, "SELECT channel_id FROM jobs WHERE id = ?", id).Scan(&channelID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return res, fmt.Errorf("checkpointing job %d: %w", id, service.ErrJobNotFound)
		}
		return res, fmt.Errorf("checkpointing job %d: %w", id, err)
	}
	if _, err = getChannel(ctx, tx, channelID, " FOR UPDATE"); err != nil {
		return res, fmt.Errorf("checkpointing job %d: %w", id, err)
	}
	var status string
	if err = tx.QueryRowContext(ctx, "SELECT status FROM jobs WHERE id = ? FOR UPDATE", id).Scan(&status); err != nil {
		return res, fmt.Errorf("checkpointing job %d: %w", id, err)
	}
	if status != string(service.JobRunning) {
		return res, fmt.Errorf("checkpointing job %d (%s): %w", id, status, service.ErrJobStateConflict)
	}
	for _, d := range page.Documents {
		inserted, err := insertDocument(ctx, tx, channelID, d)
		if err != nil {
			return service.PageResult{}, fmt.Errorf("checkpointing job %d: %w", id, err)
		}
		switch {
		case !inserted:
		case d.SkipReason != "":
			res.Skipped++
		default:
			res.Queued++
		}
	}
	if _, err = tx.ExecContext(ctx,
		`UPDATE jobs SET cursor_message_id = ?, messages_scanned = messages_scanned + ?,
			documents_queued = documents_queued + ?, documents_skipped = documents_skipped + ?
		WHERE id = ? AND status = 'running'`,
		page.Cursor, page.Scanned, res.Queued, res.Skipped, id); err != nil {
		return service.PageResult{}, fmt.Errorf("checkpointing job %d: %w", id, err)
	}
	if _, err = tx.ExecContext(ctx,
		`UPDATE channels SET backfill_cursor_message_id = LEAST(COALESCE(backfill_cursor_message_id, ?), ?)
		WHERE channel_id = ?`,
		page.Cursor, page.Cursor, channelID); err != nil {
		return service.PageResult{}, fmt.Errorf("checkpointing job %d: %w", id, err)
	}
	if err = tx.Commit(); err != nil {
		return service.PageResult{}, fmt.Errorf("checkpointing job %d: commit: %w", id, err)
	}
	return res, nil
}

// insertDocument inserts a document unless (channel, message, document) is
// already known, and reports whether it changed a row. A known document is
// left as it is, except that a skip for protected content turns a queued or
// failed row into skipped with that reason, in the same statement; a row
// being downloaded, done, skipped or evicted is never changed. Strings from
// Telegram are truncated to their columns.
func insertDocument(ctx context.Context, tx *sql.Tx, channelID int64, d service.NewDocument) (bool, error) {
	if d.MessageID <= 0 || d.Size < 0 {
		return false, fmt.Errorf("inserting document %d of message %d: invalid message ID or size", d.DocumentID, d.MessageID)
	}
	status, skip := "queued", any(nil)
	if d.SkipReason != "" {
		status, skip = "skipped", truncateRunes(string(d.SkipReason), documentSkipReasonLen)
	}
	var name any
	if d.FileName != "" {
		name = truncateBytes(d.FileName, maxTextBytes)
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO documents (channel_id, message_id, document_id, original_file_name, mime_type, size_bytes, status, skip_reason)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?) AS new
		ON DUPLICATE KEY UPDATE
			skip_reason = IF(new.status = 'skipped' AND documents.status IN ('queued', 'failed'), new.skip_reason, documents.skip_reason),
			status = IF(new.status = 'skipped' AND documents.status IN ('queued', 'failed'), 'skipped', documents.status)`,
		channelID, d.MessageID, d.DocumentID, name, truncateRunes(d.MimeType, documentMimeTypeLen), d.Size, status, skip)
	if err != nil {
		return false, fmt.Errorf("inserting document %d of message %d: %w", d.DocumentID, d.MessageID, err)
	}
	// 1 for a new row, 2 for a duplicate turned skipped, 0 for a duplicate
	// left unchanged (the driver does not set CLIENT_FOUND_ROWS). The
	// assignments run left to right: skip_reason is set while status still
	// holds the old value.
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("inserting document %d of message %d: %w", d.DocumentID, d.MessageID, err)
	}
	return n > 0, nil
}

// FinishJob ends a running job as done or failed.
func (s *JobStore) FinishJob(ctx context.Context, id int64, status service.JobStatus, lastError string) error {
	if status != service.JobDone && status != service.JobFailed {
		return fmt.Errorf("finishing job %d: invalid status %q", id, status)
	}
	var lastErr any
	if lastError != "" {
		lastErr = truncateBytes(lastError, maxTextBytes)
	}
	return s.transition(ctx, id, "finishing job",
		`UPDATE jobs SET status = ?, finished_at = UTC_TIMESTAMP(6), last_error = ?
		WHERE id = ? AND status = 'running'`,
		string(status), lastErr, id)
}

// RequeueJob returns a running job to the queue; its cursor stays, so it
// resumes where it stopped.
func (s *JobStore) RequeueJob(ctx context.Context, id int64) error {
	return s.transition(ctx, id, "requeueing job",
		"UPDATE jobs SET status = 'queued', started_at = NULL WHERE id = ? AND status = 'running'", id)
}

// RequeueRunningJobs returns every running job to the queue, after a
// crash.
func (s *JobStore) RequeueRunningJobs(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, "UPDATE jobs SET status = 'queued', started_at = NULL WHERE status = 'running'")
	if err != nil {
		return 0, fmt.Errorf("requeueing interrupted jobs: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("requeueing interrupted jobs: %w", err)
	}
	return n, nil
}

func (s *JobStore) transition(ctx context.Context, id int64, action, query string, args ...any) error {
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("%s %d: %w", action, id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s %d: %w", action, id, err)
	}
	if n == 0 {
		return fmt.Errorf("%s %d: %w", action, id, service.ErrJobStateConflict)
	}
	return nil
}

func scanJob(r scanner) (service.Job, error) {
	var (
		j                 service.Job
		status, origin    string
		from, to, cursor  sql.NullInt64
		lastError         sql.NullString
		started, finished sql.NullTime
	)
	if err := r.Scan(&j.ID, &j.Kind, &origin, &j.ChannelID, &status, &from, &to, &cursor,
		&j.MessagesScanned, &j.DocumentsQueued, &j.DocumentsSkipped, &lastError,
		&j.CreatedAt, &j.UpdatedAt, &started, &finished); err != nil {
		return service.Job{}, err
	}
	j.Status, j.Origin = service.JobStatus(status), service.JobOrigin(origin)
	j.FromMessageID, j.ToMessageID, j.CursorMessageID = from.Int64, to.Int64, cursor.Int64
	j.LastError = lastError.String
	j.StartedAt, j.FinishedAt = started.Time, finished.Time
	return j, nil
}

// nullID stores a zero ID as NULL.
func nullID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}
