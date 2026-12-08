package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// MySQL error numbers.
const (
	// mysqlErrNoReferencedRow is ER_NO_REFERENCED_ROW_2: an insert whose
	// foreign key has no parent row.
	mysqlErrNoReferencedRow = 1452
	// mysqlErrLockWaitTimeout is ER_LOCK_WAIT_TIMEOUT.
	mysqlErrLockWaitTimeout = 1205
	// mysqlErrDeadlock is ER_LOCK_DEADLOCK; InnoDB rolled back the
	// transaction, which can simply run again.
	mysqlErrDeadlock = 1213
)

// maxTxAttempts bounds retries of a transaction that hit a deadlock or a
// lock wait timeout.
const maxTxAttempts = 3

// retryTransient runs fn up to maxTxAttempts times while it fails with a
// deadlock or lock wait timeout. fn must run a whole transaction, so each
// attempt starts afresh. Retries are immediate: InnoDB has already rolled
// the victim back.
func retryTransient(ctx context.Context, fn func() error) error {
	var err error
	for range maxTxAttempts {
		if err = fn(); !isTransient(err) {
			return err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("%w (last error: %w)", ctxErr, err)
		}
	}
	return err
}

func isTransient(err error) bool {
	myErr, ok := errors.AsType[*gomysql.MySQLError](err)
	return ok && (myErr.Number == mysqlErrDeadlock || myErr.Number == mysqlErrLockWaitTimeout)
}

// ErrStateNotFound reports an update to the state of a user that has no
// common state yet. gotd requires the Set* methods to fail in that case.
var ErrStateNotFound = errors.New("update state not found")

// UpdateState is a user's common update state, as in gotd's updates.State.
type UpdateState = service.UpdateState

var (
	_ service.UpdateStateStore       = (*UpdateStateStore)(nil)
	_ service.UserAccessHashStore    = (*UpdateStateStore)(nil)
	_ service.ChannelAccessHashStore = (*UpdateStateStore)(nil)
)

// UpdateStateStore persists gotd's update state and channel access hashes.
// It mirrors updates.StateStorage, updates.ChannelAccessHasher and
// updates.UserAccessHasher from
// github.com/gotd/td/telegram/updates with plain Go types; the Telegram
// adapter wraps it. Semantics follow gotd's in-memory implementation:
//
//   - GetState and GetChannelPts report found=false instead of an error;
//   - SetPts, SetQts, SetDate, SetSeq, SetDateSeq and SetChannelPts return
//     ErrStateNotFound when the user has no common state;
//   - SetState creates or replaces the state and forgets the user's channel
//     pts, but keeps the access hashes;
//   - ForEachChannels returns ErrStateNotFound when the user has no state;
//   - user and channel access hashes are kept apart and need no state.
type UpdateStateStore struct {
	db *sql.DB
}

// NewUpdateStateStore returns a store over db.
func NewUpdateStateStore(db *sql.DB) *UpdateStateStore {
	return &UpdateStateStore{db: db}
}

// GetState returns the user's common state.
func (s *UpdateStateStore) GetState(ctx context.Context, userID int64) (state UpdateState, found bool, err error) {
	err = s.db.QueryRowContext(ctx,
		"SELECT pts, qts, date_unix, seq FROM telegram_update_state WHERE user_id = ?", userID,
	).Scan(&state.Pts, &state.Qts, &state.Date, &state.Seq)
	if errors.Is(err, sql.ErrNoRows) {
		return UpdateState{}, false, nil
	}
	if err != nil {
		return UpdateState{}, false, fmt.Errorf("getting update state: %w", err)
	}
	return state, true, nil
}

// SetState creates or replaces the user's common state and forgets the pts
// of the user's channels, in one transaction, retried on a deadlock or lock
// wait timeout.
func (s *UpdateStateStore) SetState(ctx context.Context, userID int64, state UpdateState) error {
	return retryTransient(ctx, func() error { return s.setState(ctx, userID, state) })
}

func (s *UpdateStateStore) setState(ctx context.Context, userID int64, state UpdateState) (err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("setting update state: begin: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	if _, err = tx.ExecContext(ctx,
		`INSERT INTO telegram_update_state (user_id, pts, qts, date_unix, seq)
		VALUES (?, ?, ?, ?, ?) AS new
		ON DUPLICATE KEY UPDATE pts = new.pts, qts = new.qts, date_unix = new.date_unix, seq = new.seq`,
		userID, state.Pts, state.Qts, state.Date, state.Seq,
	); err != nil {
		return fmt.Errorf("setting update state: %w", err)
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM telegram_channel_state WHERE user_id = ?", userID); err != nil {
		return fmt.Errorf("setting update state: forgetting channel pts: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("setting update state: commit: %w", err)
	}
	return nil
}

// SetPts sets the user's pts.
func (s *UpdateStateStore) SetPts(ctx context.Context, userID int64, pts int) error {
	return s.update(ctx, userID, "UPDATE telegram_update_state SET pts = ? WHERE user_id = ?", pts, userID)
}

// SetQts sets the user's qts.
func (s *UpdateStateStore) SetQts(ctx context.Context, userID int64, qts int) error {
	return s.update(ctx, userID, "UPDATE telegram_update_state SET qts = ? WHERE user_id = ?", qts, userID)
}

// SetDate sets the user's date.
func (s *UpdateStateStore) SetDate(ctx context.Context, userID int64, date int) error {
	return s.update(ctx, userID, "UPDATE telegram_update_state SET date_unix = ? WHERE user_id = ?", date, userID)
}

// SetSeq sets the user's seq.
func (s *UpdateStateStore) SetSeq(ctx context.Context, userID int64, seq int) error {
	return s.update(ctx, userID, "UPDATE telegram_update_state SET seq = ? WHERE user_id = ?", seq, userID)
}

// SetDateSeq sets the user's date and seq together.
func (s *UpdateStateStore) SetDateSeq(ctx context.Context, userID int64, date, seq int) error {
	return s.update(ctx, userID, "UPDATE telegram_update_state SET date_unix = ?, seq = ? WHERE user_id = ?", date, seq, userID)
}

// update runs an UPDATE of one user's state and returns ErrStateNotFound
// when the user has no state. MySQL reports changed rows, not matched rows,
// so zero affected rows is ambiguous: an existence check resolves it.
func (s *UpdateStateStore) update(ctx context.Context, userID int64, query string, args ...any) error {
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("updating update state: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("updating update state: %w", err)
	}
	if n > 0 {
		return nil
	}
	exists, err := s.stateExists(ctx, userID)
	if err != nil {
		return err
	}
	if !exists {
		return ErrStateNotFound
	}
	return nil
}

func (s *UpdateStateStore) stateExists(ctx context.Context, userID int64) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, "SELECT 1 FROM telegram_update_state WHERE user_id = ?", userID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("checking update state: %w", err)
	}
	return true, nil
}

// GetChannelPts returns the pts of one of the user's channels.
func (s *UpdateStateStore) GetChannelPts(ctx context.Context, userID, channelID int64) (pts int, found bool, err error) {
	err = s.db.QueryRowContext(ctx,
		"SELECT pts FROM telegram_channel_state WHERE user_id = ? AND channel_id = ?", userID, channelID,
	).Scan(&pts)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("getting channel pts: %w", err)
	}
	return pts, true, nil
}

// SetChannelPts sets the pts of one of the user's channels. It returns
// ErrStateNotFound when the user has no common state (enforced by the
// foreign key).
func (s *UpdateStateStore) SetChannelPts(ctx context.Context, userID, channelID int64, pts int) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO telegram_channel_state (user_id, channel_id, pts)
		VALUES (?, ?, ?) AS new
		ON DUPLICATE KEY UPDATE pts = new.pts`,
		userID, channelID, pts,
	)
	if myErr, ok := errors.AsType[*gomysql.MySQLError](err); ok && myErr.Number == mysqlErrNoReferencedRow {
		return ErrStateNotFound
	}
	if err != nil {
		return fmt.Errorf("setting channel pts: %w", err)
	}
	return nil
}

// ForEachChannels calls f for each of the user's channels, in channel ID
// order. The rows are read before f runs, so f may call the store. It
// returns ErrStateNotFound when the user has no common state, and stops at
// the first error from f.
func (s *UpdateStateStore) ForEachChannels(ctx context.Context, userID int64, f func(ctx context.Context, channelID int64, pts int) error) error {
	type channel struct {
		id  int64
		pts int
	}
	var channels []channel
	// One read-only transaction: the existence check and the list see the
	// same snapshot.
	err := func() (err error) {
		tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return fmt.Errorf("listing channel pts: begin: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
		var one int
		err = tx.QueryRowContext(ctx, "SELECT 1 FROM telegram_update_state WHERE user_id = ?", userID).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrStateNotFound
		}
		if err != nil {
			return fmt.Errorf("checking update state: %w", err)
		}
		rows, err := tx.QueryContext(ctx,
			"SELECT channel_id, pts FROM telegram_channel_state WHERE user_id = ? ORDER BY channel_id", userID)
		if err != nil {
			return fmt.Errorf("listing channel pts: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var c channel
			if err := rows.Scan(&c.id, &c.pts); err != nil {
				return fmt.Errorf("listing channel pts: %w", err)
			}
			channels = append(channels, c)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("listing channel pts: %w", err)
		}
		return nil
	}()
	if err != nil {
		return err
	}
	for _, c := range channels {
		if err := f(ctx, c.id, c.pts); err != nil {
			return err
		}
	}
	return nil
}

// GetChannelAccessHash returns the access hash the user has for a channel.
func (s *UpdateStateStore) GetChannelAccessHash(ctx context.Context, userID, channelID int64) (accessHash int64, found bool, err error) {
	err = s.db.QueryRowContext(ctx,
		"SELECT access_hash FROM telegram_channel_access_hashes WHERE user_id = ? AND channel_id = ?", userID, channelID,
	).Scan(&accessHash)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("getting channel access hash: %w", err)
	}
	return accessHash, true, nil
}

// SetChannelAccessHash stores the access hash the user has for a channel.
// It does not require a common state.
func (s *UpdateStateStore) SetChannelAccessHash(ctx context.Context, userID, channelID, accessHash int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO telegram_channel_access_hashes (user_id, channel_id, access_hash)
		VALUES (?, ?, ?) AS new
		ON DUPLICATE KEY UPDATE access_hash = new.access_hash`,
		userID, channelID, accessHash,
	)
	if err != nil {
		return fmt.Errorf("setting channel access hash: %w", err)
	}
	return nil
}

// GetUserAccessHash returns the access hash the user has for another user
// (gotd updates.UserAccessHasher).
func (s *UpdateStateStore) GetUserAccessHash(ctx context.Context, userID, targetUserID int64) (accessHash int64, found bool, err error) {
	err = s.db.QueryRowContext(ctx,
		"SELECT access_hash FROM telegram_user_access_hashes WHERE user_id = ? AND target_user_id = ?", userID, targetUserID,
	).Scan(&accessHash)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("getting user access hash: %w", err)
	}
	return accessHash, true, nil
}

// SetUserAccessHash stores the access hash the user has for another user.
// It does not require a common state.
func (s *UpdateStateStore) SetUserAccessHash(ctx context.Context, userID, targetUserID, accessHash int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO telegram_user_access_hashes (user_id, target_user_id, access_hash)
		VALUES (?, ?, ?) AS new
		ON DUPLICATE KEY UPDATE access_hash = new.access_hash`,
		userID, targetUserID, accessHash,
	)
	if err != nil {
		return fmt.Errorf("setting user access hash: %w", err)
	}
	return nil
}
