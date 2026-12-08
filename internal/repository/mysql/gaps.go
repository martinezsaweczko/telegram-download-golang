package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// AddPendingGap merges r into the channel's pending range in one short
// transaction that locks the channel row: the result is the smallest range
// covering both, so a range is never lost and never stored twice. Raising
// it keeps the channel's updated_at.
func (s *JobStore) AddPendingGap(ctx context.Context, channelID int64, r service.GapRange) (merged service.GapRange, err error) {
	if r.From <= 0 || r.To < r.From {
		return service.GapRange{}, fmt.Errorf("adding a pending gap to channel %d: %w: message range", channelID, service.ErrInvalidArgument)
	}
	err = retryTransient(ctx, func() error {
		merged, err = s.addPendingGap(ctx, channelID, r)
		return err
	})
	return merged, err
}

func (s *JobStore) addPendingGap(ctx context.Context, channelID int64, r service.GapRange) (merged service.GapRange, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return merged, fmt.Errorf("adding a pending gap to channel %d: begin: %w", channelID, err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	cur, _, err := lockPendingGap(ctx, tx, channelID)
	if err != nil {
		return merged, fmt.Errorf("adding a pending gap: %w", err)
	}
	merged = r
	if !cur.IsZero() {
		merged = service.GapRange{From: min(cur.From, r.From), To: max(cur.To, r.To)}
	}
	if merged != cur {
		if err = setPendingGap(ctx, tx, channelID, merged); err != nil {
			return merged, fmt.Errorf("adding a pending gap to channel %d: %w", channelID, err)
		}
	}
	if err = tx.Commit(); err != nil {
		return merged, fmt.Errorf("adding a pending gap to channel %d: commit: %w", channelID, err)
	}
	return merged, nil
}

// QueuePendingGap creates a gap job for the newest maxMessages of the
// channel's pending range and stores the rest as pending, in one
// transaction that locks the channel row first, as CheckpointJob does.
// The range stays pending when the channel is disabled or has an active
// job (the unique key on active_channel_id).
func (s *JobStore) QueuePendingGap(ctx context.Context, channelID, maxMessages int64) (service.QueuedGap, error) {
	if maxMessages <= 0 {
		return service.QueuedGap{}, fmt.Errorf("queueing a gap job: %w: max messages", service.ErrInvalidArgument)
	}
	var (
		id  int64
		res service.QueuedGap
	)
	err := retryTransient(ctx, func() (err error) {
		id, res, err = s.queuePendingGap(ctx, channelID, maxMessages)
		return err
	})
	if errors.Is(err, errDuplicateActiveJob) {
		return service.QueuedGap{}, s.activeJobError(ctx, channelID)
	}
	if err != nil || id == 0 {
		return service.QueuedGap{}, err
	}
	job, err := s.GetJob(ctx, id)
	if err != nil {
		return service.QueuedGap{}, err
	}
	res.Job = &job
	return res, nil
}

// errDuplicateActiveJob is the active job key collision inside the
// transaction; the active job is looked up after the rollback.
var errDuplicateActiveJob = errors.New("the channel has an active job")

func (s *JobStore) queuePendingGap(ctx context.Context, channelID, maxMessages int64) (id int64, res service.QueuedGap, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, res, fmt.Errorf("queueing a gap job for channel %d: begin: %w", channelID, err)
	}
	defer func() {
		if err != nil || id == 0 {
			_ = tx.Rollback()
		}
	}()
	pending, enabled, err := lockPendingGap(ctx, tx, channelID)
	switch {
	case err != nil:
		return 0, res, fmt.Errorf("queueing a gap job: %w", err)
	case pending.IsZero():
		return 0, res, nil
	case !enabled:
		return 0, res, fmt.Errorf("queueing a gap job for channel %d: %w", channelID, service.ErrChannelDisabled)
	}
	chunk := pending
	if pending.Len() > maxMessages {
		chunk.From = pending.To - maxMessages + 1
		res.Remaining = service.GapRange{From: pending.From, To: chunk.From - 1}
	}
	r, err := tx.ExecContext(ctx,
		"INSERT INTO jobs (kind, origin, channel_id, from_message_id, to_message_id) VALUES ('backfill', 'gap', ?, ?, ?)",
		channelID, chunk.From, chunk.To)
	if myErr, ok := errors.AsType[*gomysql.MySQLError](err); ok && myErr.Number == mysqlErrDupEntry {
		return 0, res, errDuplicateActiveJob
	}
	if err != nil {
		return 0, res, fmt.Errorf("queueing a gap job for channel %d: %w", channelID, err)
	}
	if id, err = r.LastInsertId(); err != nil {
		return 0, res, fmt.Errorf("queueing a gap job for channel %d: %w", channelID, err)
	}
	if err = setPendingGap(ctx, tx, channelID, res.Remaining); err != nil {
		return 0, res, fmt.Errorf("queueing a gap job for channel %d: %w", channelID, err)
	}
	if err = tx.Commit(); err != nil {
		return 0, res, fmt.Errorf("queueing a gap job for channel %d: commit: %w", channelID, err)
	}
	return id, res, nil
}

// lockPendingGap reads the channel's pending range and enabled flag FOR
// UPDATE.
func lockPendingGap(ctx context.Context, tx *sql.Tx, channelID int64) (service.GapRange, bool, error) {
	var (
		from, to sql.NullInt64
		enabled  bool
	)
	err := tx.QueryRowContext(ctx,
		"SELECT pending_gap_from_message_id, pending_gap_to_message_id, enabled FROM channels WHERE channel_id = ? FOR UPDATE",
		channelID).Scan(&from, &to, &enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return service.GapRange{}, false, fmt.Errorf("channel %d: %w", channelID, service.ErrChannelNotFound)
	}
	if err != nil {
		return service.GapRange{}, false, fmt.Errorf("reading the pending gap of channel %d: %w", channelID, err)
	}
	return service.GapRange{From: from.Int64, To: to.Int64}, enabled, nil
}

// setPendingGap stores r, or clears the range when r is zero.
func setPendingGap(ctx context.Context, tx *sql.Tx, channelID int64, r service.GapRange) error {
	var from, to any
	if !r.IsZero() {
		from, to = r.From, r.To
	}
	_, err := tx.ExecContext(ctx,
		`UPDATE channels SET pending_gap_from_message_id = ?, pending_gap_to_message_id = ?, updated_at = updated_at
		WHERE channel_id = ?`, from, to, channelID)
	return err
}

// PendingGapChannels lists the enabled channels with a pending range.
func (s *JobStore) PendingGapChannels(ctx context.Context) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT channel_id FROM channels WHERE enabled AND pending_gap_to_message_id IS NOT NULL ORDER BY channel_id")
	if err != nil {
		return nil, fmt.Errorf("listing pending gaps: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("listing pending gaps: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing pending gaps: %w", err)
	}
	return ids, nil
}

// LastGapJobCreated returns when the channel's newest gap job was created;
// zero when there is none.
func (s *JobStore) LastGapJobCreated(ctx context.Context, channelID int64) (time.Time, error) {
	var t sql.NullTime
	err := s.db.QueryRowContext(ctx,
		"SELECT MAX(created_at) FROM jobs WHERE channel_id = ? AND origin = 'gap'", channelID).Scan(&t)
	if err != nil {
		return time.Time{}, fmt.Errorf("reading the last gap job of channel %d: %w", channelID, err)
	}
	return t.Time, nil
}

// LastAnyGapJobCreated returns when the newest gap job of any channel was
// created, from idx_jobs_origin_created; zero when there is none.
func (s *JobStore) LastAnyGapJobCreated(ctx context.Context) (time.Time, error) {
	var t sql.NullTime
	err := s.db.QueryRowContext(ctx, "SELECT MAX(created_at) FROM jobs WHERE origin = 'gap'").Scan(&t)
	if err != nil {
		return time.Time{}, fmt.Errorf("reading the last gap job: %w", err)
	}
	return t.Time, nil
}
