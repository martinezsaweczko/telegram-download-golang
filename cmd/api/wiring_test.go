package main

import (
	"context"
	"errors"
	"testing"

	mysqlrepo "github.com/martinezsaweczko/telegram-download-golang/internal/repository/mysql"
	tgclient "github.com/martinezsaweczko/telegram-download-golang/internal/telegram"
)

type stubStore struct {
	data []byte
	err  error
}

func (s *stubStore) Load(context.Context) ([]byte, error) { return s.data, s.err }
func (s *stubStore) Store(_ context.Context, data []byte) error {
	s.data = data
	return s.err
}

func TestSessionStoreMapsNotFound(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		wantErr error
	}{
		{name: "not found", err: mysqlrepo.ErrSessionNotFound, wantErr: tgclient.ErrSessionNotFound},
		{name: "other error passes through", err: errors.New("decrypting telegram session: authentication failed")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := sessionStore{store: &stubStore{err: tt.err}, lost: make(chan struct{})}.Load(t.Context())
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Errorf("Load() error = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr == nil && (errors.Is(err, tgclient.ErrSessionNotFound) || !errors.Is(err, tt.err)) {
				t.Errorf("Load() error = %v, want %v unchanged", err, tt.err)
			}
		})
	}
	store := &stubStore{}
	s := sessionStore{store: store, lost: make(chan struct{})}
	if err := s.Store(t.Context(), []byte("x")); err != nil || string(store.data) != "x" {
		t.Errorf("Store() = %v, data %q", err, store.data)
	}
	if data, err := s.Load(t.Context()); err != nil || string(data) != "x" {
		t.Errorf("Load() = %q, %v", data, err)
	}
}

func TestSessionStoreRefusesWritesAfterTheLockIsLost(t *testing.T) {
	store := &stubStore{data: []byte("current owner's session")}
	lost := make(chan struct{})
	s := sessionStore{store: store, lost: lost}
	close(lost)
	if err := s.Store(t.Context(), []byte("stale")); !errors.Is(err, errSessionWriteRefused) {
		t.Errorf("Store() after the loss error = %v, want errSessionWriteRefused", err)
	}
	if string(store.data) != "current owner's session" {
		t.Errorf("stored %q after the loss", store.data)
	}
	// Reads still work.
	if data, err := s.Load(t.Context()); err != nil || len(data) == 0 {
		t.Errorf("Load() = %q, %v", data, err)
	}
}

func TestAccountKeyPrefix(t *testing.T) {
	for in, want := range map[string]string{
		"acct-0123456789abcdef0123456789abcdef": "acct-0123...",
		"short":                                 "short",
	} {
		if got := accountKeyPrefix(in); got != want {
			t.Errorf("accountKeyPrefix(%q) = %q, want %q", in, got, want)
		}
	}
}
