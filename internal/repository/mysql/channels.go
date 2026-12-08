package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// Column limits of channels, in characters.
const (
	channelUsernameLen = 64
	channelTitleLen    = 255
	mimeFilterLen      = 1024
)

// ChannelStore stores registered channels. It implements
// service.ChannelRepository. Rows are never deleted: documents and jobs
// reference them.
type ChannelStore struct {
	db *sql.DB
}

var _ service.ChannelRepository = (*ChannelStore)(nil)

// NewChannelStore returns a store over db.
func NewChannelStore(db *sql.DB) *ChannelStore {
	return &ChannelStore{db: db}
}

const channelColumns = "channel_id, username, title, mime_filter, enabled, backfill_cursor_message_id, created_at, updated_at"

// CreateChannel inserts a channel, enabled. The username and title come
// from Telegram and are truncated to their columns.
func (s *ChannelStore) CreateChannel(ctx context.Context, ch service.Channel) error {
	filter, err := joinMimeFilter(ch.MimeTypes)
	if err != nil {
		return err
	}
	var username any
	if ch.Username != "" {
		username = truncateRunes(ch.Username, channelUsernameLen)
	}
	_, err = s.db.ExecContext(ctx,
		"INSERT INTO channels (channel_id, username, title, mime_filter, enabled) VALUES (?, ?, ?, ?, ?)",
		ch.ID, username, truncateRunes(ch.Title, channelTitleLen), filter, ch.Enabled)
	if myErr, ok := errors.AsType[*gomysql.MySQLError](err); ok && myErr.Number == mysqlErrDupEntry {
		return fmt.Errorf("creating channel %d: %w", ch.ID, service.ErrChannelExists)
	}
	if err != nil {
		return fmt.Errorf("creating channel %d: %w", ch.ID, err)
	}
	return nil
}

// GetChannel returns a channel or service.ErrChannelNotFound.
func (s *ChannelStore) GetChannel(ctx context.Context, id int64) (service.Channel, error) {
	return getChannel(ctx, s.db, id, "")
}

// CountEnabledChannels returns the number of enabled channels.
func (s *ChannelStore) CountEnabledChannels(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM channels WHERE enabled").Scan(&n); err != nil {
		return 0, fmt.Errorf("counting channels: %w", err)
	}
	return n, nil
}

// ListChannels returns every channel by ID.
func (s *ChannelStore) ListChannels(ctx context.Context) (_ []service.Channel, err error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+channelColumns+" FROM channels ORDER BY channel_id")
	if err != nil {
		return nil, fmt.Errorf("listing channels: %w", err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	var out []service.Channel
	for rows.Next() {
		ch, err := scanChannel(rows)
		if err != nil {
			return nil, fmt.Errorf("listing channels: %w", err)
		}
		out = append(out, ch)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing channels: %w", err)
	}
	return out, nil
}

// UpdateChannel applies u in one transaction. Disabling the channel also
// cancels its queued and running jobs; a running job stops at its next
// checkpoint. The channel row is locked first, as in CheckpointJob, so the
// two never deadlock.
func (s *ChannelStore) UpdateChannel(ctx context.Context, id int64, u service.ChannelUpdate) (ch service.Channel, err error) {
	var filter string
	if u.MimeTypes != nil {
		if filter, err = joinMimeFilter(u.MimeTypes); err != nil {
			return service.Channel{}, err
		}
	}
	err = retryTransient(ctx, func() error {
		ch, err = s.updateChannel(ctx, id, u, filter)
		return err
	})
	return ch, err
}

func (s *ChannelStore) updateChannel(ctx context.Context, id int64, u service.ChannelUpdate, filter string) (_ service.Channel, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return service.Channel{}, fmt.Errorf("updating channel %d: begin: %w", id, err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	if _, err = getChannel(ctx, tx, id, " FOR UPDATE"); err != nil {
		return service.Channel{}, err
	}
	if u.Enabled != nil {
		if _, err = tx.ExecContext(ctx, "UPDATE channels SET enabled = ? WHERE channel_id = ?", *u.Enabled, id); err != nil {
			return service.Channel{}, fmt.Errorf("updating channel %d: %w", id, err)
		}
		if !*u.Enabled {
			if _, err = tx.ExecContext(ctx,
				`UPDATE jobs SET status = 'cancelled', finished_at = UTC_TIMESTAMP(6)
				WHERE active_channel_id = ?`, id); err != nil {
				return service.Channel{}, fmt.Errorf("cancelling the jobs of channel %d: %w", id, err)
			}
		}
	}
	if u.MimeTypes != nil {
		if _, err = tx.ExecContext(ctx, "UPDATE channels SET mime_filter = ? WHERE channel_id = ?", filter, id); err != nil {
			return service.Channel{}, fmt.Errorf("updating channel %d: %w", id, err)
		}
	}
	ch, err := getChannel(ctx, tx, id, "")
	if err != nil {
		return service.Channel{}, err
	}
	if err = tx.Commit(); err != nil {
		return service.Channel{}, fmt.Errorf("updating channel %d: commit: %w", id, err)
	}
	return ch, nil
}

// queryRower is *sql.DB or *sql.Tx.
type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func getChannel(ctx context.Context, q queryRower, id int64, suffix string) (service.Channel, error) {
	ch, err := scanChannel(q.QueryRowContext(ctx, "SELECT "+channelColumns+" FROM channels WHERE channel_id = ?"+suffix, id))
	if errors.Is(err, sql.ErrNoRows) {
		return service.Channel{}, fmt.Errorf("channel %d: %w", id, service.ErrChannelNotFound)
	}
	if err != nil {
		return service.Channel{}, fmt.Errorf("reading channel %d: %w", id, err)
	}
	return ch, nil
}

type scanner interface {
	Scan(dest ...any) error
}

func scanChannel(r scanner) (service.Channel, error) {
	var (
		ch       service.Channel
		username sql.NullString
		filter   string
		cursor   sql.NullInt64
	)
	if err := r.Scan(&ch.ID, &username, &ch.Title, &filter, &ch.Enabled, &cursor, &ch.CreatedAt, &ch.UpdatedAt); err != nil {
		return service.Channel{}, err
	}
	ch.Username = username.String
	ch.MimeTypes = splitMimeFilter(filter)
	ch.BackfillCursor = cursor.Int64
	return ch, nil
}

// joinMimeFilter stores a validated filter comma-joined.
func joinMimeFilter(mimes []string) (string, error) {
	if len(mimes) == 0 {
		return "", errors.New("storing a channel: empty MIME filter")
	}
	filter := strings.Join(mimes, ",")
	if len(filter) > mimeFilterLen {
		return "", fmt.Errorf("storing a channel: MIME filter longer than %d characters", mimeFilterLen)
	}
	return filter, nil
}

func splitMimeFilter(filter string) []string {
	var out []string
	for m := range strings.SplitSeq(filter, ",") {
		if m = strings.TrimSpace(m); m != "" {
			out = append(out, m)
		}
	}
	return out
}
