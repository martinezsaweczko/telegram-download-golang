package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// LiveStore records what the live watch sees: each channel's live mark and
// the documents of live messages. It implements service.LiveRepository.
type LiveStore struct {
	db *sql.DB
}

var _ service.LiveRepository = (*LiveStore)(nil)

// NewLiveStore returns a store over db.
func NewLiveStore(db *sql.DB) *LiveStore {
	return &LiveStore{db: db}
}

// RecordLive raises the channel's live mark and inserts the document in
// one short transaction, retried on a deadlock or lock wait timeout. It
// locks the channel row first, as CheckpointJob does. The document insert
// is the one backfill checkpoints use: a known (channel, message,
// document) is left as it is, except that a protected one turns a queued
// or failed row skipped. Raising the mark keeps the channel's updated_at.
// An unregistered channel is service.ErrChannelNotFound.
func (s *LiveStore) RecordLive(ctx context.Context, r service.LiveRecord) (res service.LiveResult, err error) {
	err = retryTransient(ctx, func() error {
		res, err = s.recordLive(ctx, r)
		return err
	})
	return res, err
}

func (s *LiveStore) recordLive(ctx context.Context, r service.LiveRecord) (res service.LiveResult, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return res, fmt.Errorf("recording a live message of channel %d: begin: %w", r.ChannelID, err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	var mark sql.NullInt64
	err = tx.QueryRowContext(ctx, "SELECT live_message_id FROM channels WHERE channel_id = ? FOR UPDATE", r.ChannelID).Scan(&mark)
	if errors.Is(err, sql.ErrNoRows) {
		return res, fmt.Errorf("recording a live message of channel %d: %w", r.ChannelID, service.ErrChannelNotFound)
	}
	if err != nil {
		return res, fmt.Errorf("recording a live message of channel %d: %w", r.ChannelID, err)
	}
	res.PreviousMark = mark.Int64
	if r.MarkMessageID > mark.Int64 {
		if _, err = tx.ExecContext(ctx,
			"UPDATE channels SET live_message_id = ?, updated_at = updated_at WHERE channel_id = ?",
			r.MarkMessageID, r.ChannelID); err != nil {
			return res, fmt.Errorf("recording a live message of channel %d: %w", r.ChannelID, err)
		}
	}
	if r.Document != nil {
		if res.Inserted, err = insertDocument(ctx, tx, r.ChannelID, *r.Document); err != nil {
			return res, fmt.Errorf("recording a live message of channel %d: %w", r.ChannelID, err)
		}
	}
	if err = tx.Commit(); err != nil {
		return res, fmt.Errorf("recording a live message of channel %d: commit: %w", r.ChannelID, err)
	}
	return res, nil
}

// LastKnownMessageID returns the greatest of the channel's live mark, its
// backfill cursor and its documents' message IDs; zero when none is set or
// the channel is not registered. The documents' maximum is read from the
// unique key's (channel_id, message_id) prefix.
func (s *LiveStore) LastKnownMessageID(ctx context.Context, channelID int64) (int64, error) {
	var known int64
	err := s.db.QueryRowContext(ctx,
		`SELECT GREATEST(COALESCE(c.live_message_id, 0), COALESCE(c.backfill_cursor_message_id, 0),
			COALESCE((SELECT MAX(d.message_id) FROM documents d WHERE d.channel_id = c.channel_id), 0))
		FROM channels c WHERE c.channel_id = ?`, channelID).Scan(&known)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("reading the newest known message of channel %d: %w", channelID, err)
	}
	return known, nil
}
