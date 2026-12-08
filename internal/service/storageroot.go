package service

import (
	"context"
	"errors"
	"fmt"
)

// ErrStorageRootMismatch means the storage root's marker does not carry the
// root ID recorded in MySQL: the mount is another storage, or this database
// never used it.
var ErrStorageRootMismatch = errors.New("storage root does not match the one recorded in MySQL")

// ErrStorageRootConflict is returned by StorageRoots.RecordRootID when
// another root ID is already recorded.
var ErrStorageRootConflict = errors.New("another storage root ID is already recorded")

// StorageRoots records which storage root this database uses.
type StorageRoots interface {
	// RecordedRootID returns the recorded root ID; found is false when none
	// is recorded yet.
	RecordedRootID(ctx context.Context) (id string, found bool, err error)
	// RecordRootID records id when no root ID is recorded yet. It returns
	// an error matching ErrStorageRootConflict when another one is.
	RecordRootID(ctx context.Context, id string) error
}

// VerifyStorageRoot checks that the marker's root ID is the one recorded
// in MySQL, so a different mount, or a database pointed at another
// storage, is refused before anything is reconciled or evicted. With init
// set (-storage-init-root), it records markerID when MySQL has none yet;
// it never replaces a recorded ID.
func VerifyStorageRoot(ctx context.Context, roots StorageRoots, markerID string, init bool) error {
	if markerID == "" {
		return fmt.Errorf("%w: the marker file has no root ID", ErrStorageRootMismatch)
	}
	recorded, found, err := roots.RecordedRootID(ctx)
	if err != nil {
		return fmt.Errorf("reading the recorded storage root: %w", err)
	}
	switch {
	case found && recorded == markerID:
		return nil
	case found:
		return fmt.Errorf("%w: the marker holds root ID %s but MySQL records %s; mount the storage this database uses, or use a database for this storage",
			ErrStorageRootMismatch, markerID, recorded)
	case !init:
		return fmt.Errorf("%w: MySQL records no storage root yet; start once with -storage-init-root on a new, empty storage",
			ErrStorageRootMismatch)
	}
	err = roots.RecordRootID(ctx, markerID)
	if errors.Is(err, ErrStorageRootConflict) {
		return fmt.Errorf("%w: another root ID was recorded meanwhile", ErrStorageRootMismatch)
	}
	if err != nil {
		return fmt.Errorf("recording the storage root: %w", err)
	}
	return nil
}
