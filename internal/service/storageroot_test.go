package service

import (
	"context"
	"errors"
	"testing"
)

type fakeRoots struct {
	id       string
	getErr   error
	recordFn func(id string) error
	recorded []string
}

func (f *fakeRoots) RecordedRootID(context.Context) (string, bool, error) {
	return f.id, f.id != "", f.getErr
}

func (f *fakeRoots) RecordRootID(_ context.Context, id string) error {
	if f.recordFn != nil {
		if err := f.recordFn(id); err != nil {
			return err
		}
	}
	if f.id != "" {
		return ErrStorageRootConflict
	}
	f.id = id
	f.recorded = append(f.recorded, id)
	return nil
}

func TestVerifyStorageRoot(t *testing.T) {
	const a, b = "aaaa", "bbbb"
	tests := []struct {
		name     string
		recorded string
		marker   string
		init     bool
		recordFn func(string) error
		getErr   error
		wantErr  error
		wantID   string
	}{
		{name: "matches", recorded: a, marker: a, wantID: a},
		{name: "matches with init", recorded: a, marker: a, init: true, wantID: a},
		{name: "mismatch", recorded: a, marker: b, wantErr: ErrStorageRootMismatch, wantID: a},
		{name: "mismatch is never overwritten by init", recorded: a, marker: b, init: true, wantErr: ErrStorageRootMismatch, wantID: a},
		{name: "none recorded without init", marker: a, wantErr: ErrStorageRootMismatch},
		{name: "none recorded with init records", marker: a, init: true, wantID: a},
		{name: "marker without ID", recorded: a, wantErr: ErrStorageRootMismatch, wantID: a},
		{name: "recorded meanwhile", marker: a, init: true, recordFn: func(string) error { return ErrStorageRootConflict }, wantErr: ErrStorageRootMismatch},
		{name: "read error", marker: a, getErr: errors.New("down"), wantErr: errors.New("")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			roots := &fakeRoots{id: tt.recorded, recordFn: tt.recordFn, getErr: tt.getErr}
			err := VerifyStorageRoot(t.Context(), roots, tt.marker, tt.init)
			switch {
			case tt.wantErr == nil && err != nil:
				t.Fatalf("VerifyStorageRoot() error = %v", err)
			case tt.wantErr != nil && err == nil:
				t.Fatal("VerifyStorageRoot() error = nil")
			case tt.wantErr != nil && tt.wantErr.Error() != "" && !errors.Is(err, tt.wantErr):
				t.Fatalf("VerifyStorageRoot() error = %v, want %v", err, tt.wantErr)
			}
			if tt.getErr == nil && roots.id != tt.wantID {
				t.Errorf("recorded ID = %q, want %q", roots.id, tt.wantID)
			}
		})
	}
}
