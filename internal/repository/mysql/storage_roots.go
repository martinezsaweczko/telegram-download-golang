package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// mysqlErrDupEntry is ER_DUP_ENTRY.
const mysqlErrDupEntry = 1062

// StorageRootStore records the storage root ID in the single-row
// storage_roots table. It implements service.StorageRoots.
type StorageRootStore struct {
	db *sql.DB
}

var _ service.StorageRoots = (*StorageRootStore)(nil)

// NewStorageRootStore returns a store over db.
func NewStorageRootStore(db *sql.DB) *StorageRootStore {
	return &StorageRootStore{db: db}
}

// RecordedRootID returns the recorded root ID, if any.
func (s *StorageRootStore) RecordedRootID(ctx context.Context) (string, bool, error) {
	var id string
	err := s.db.QueryRowContext(ctx, "SELECT root_key FROM storage_roots WHERE id = 1").Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("reading the storage root: %w", err)
	}
	return id, true, nil
}

// RecordRootID inserts the root ID when none is recorded. A recorded one is
// never replaced: inserting over it returns service.ErrStorageRootConflict,
// unless it is the same ID.
func (s *StorageRootStore) RecordRootID(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, "INSERT INTO storage_roots (id, root_key) VALUES (1, ?)", id)
	if myErr, ok := errors.AsType[*gomysql.MySQLError](err); ok && myErr.Number == mysqlErrDupEntry {
		recorded, found, getErr := s.RecordedRootID(ctx)
		if getErr != nil {
			return getErr
		}
		if found && recorded == id {
			return nil
		}
		return service.ErrStorageRootConflict
	}
	if err != nil {
		return fmt.Errorf("recording the storage root: %w", err)
	}
	return nil
}
