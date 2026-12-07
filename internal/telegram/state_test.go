package telegram

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gotd/td/session"
	td "github.com/gotd/td/telegram"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

func TestConnStateFollowsCallbacks(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	s := newConnState(func() time.Time { return now })
	if got := s.status().State; got != service.ConnectionUnknown {
		t.Errorf("initial state = %s, want unknown", got)
	}

	for _, tt := range []struct {
		in   td.ConnectionState
		want service.ConnectionState
	}{
		{td.ConnectionStateConnecting, service.ConnectionConnecting},
		{td.ConnectionStateReady, service.ConnectionConnected},
		{td.ConnectionStateDisconnected, service.ConnectionDisconnected},
	} {
		got, changed := s.onConnectionState(tt.in)
		if got != tt.want || !changed || s.status().State != tt.want {
			t.Errorf("onConnectionState(%s) = %s, %v", tt.in, got, changed)
		}
		if _, changed := s.onConnectionState(tt.in); changed {
			t.Errorf("repeated %s reported as a change", tt.in)
		}
	}

	s.onFloodWait(30 * time.Second)
	s.onFloodWait(10 * time.Second) // a shorter wait does not shorten the deadline
	s.onFrozen()
	s.onAuthLost()
	st := s.status()
	if !st.FloodWaitUntil.Equal(now.Add(30*time.Second)) || !st.Frozen || !st.AuthLost {
		t.Errorf("status = %+v", st)
	}
	s.onAuthorized()
	if s.status().AuthLost {
		t.Error("onAuthorized did not clear AuthLost")
	}
}

type memStore struct {
	data []byte
	err  error
}

func (m *memStore) Load(context.Context) ([]byte, error) {
	if m.err != nil {
		return nil, m.err
	}
	if m.data == nil {
		return nil, ErrSessionNotFound
	}
	return m.data, nil
}

func (m *memStore) Store(_ context.Context, data []byte) error {
	if m.err != nil {
		return m.err
	}
	m.data = append([]byte(nil), data...)
	return nil
}

func TestSessionStorageMapsNotFound(t *testing.T) {
	store := &memStore{}
	s := sessionStorage{store: store}
	if _, err := s.LoadSession(t.Context()); !errors.Is(err, session.ErrNotFound) {
		t.Errorf("LoadSession() on an empty store error = %v, want session.ErrNotFound", err)
	}
	if err := s.StoreSession(t.Context(), []byte("data")); err != nil {
		t.Fatalf("StoreSession() error = %v", err)
	}
	if got, err := s.LoadSession(t.Context()); err != nil || string(got) != "data" {
		t.Errorf("LoadSession() = %q, %v", got, err)
	}

	broken := sessionStorage{store: &memStore{err: errors.New("decrypt failed")}}
	if _, err := broken.LoadSession(t.Context()); err == nil || errors.Is(err, session.ErrNotFound) {
		t.Errorf("LoadSession() with a failing store error = %v, want a real error (never a silent new session)", err)
	}
	if err := broken.StoreSession(t.Context(), nil); err == nil {
		t.Error("StoreSession() with a failing store = nil")
	}
}

func TestNewValidates(t *testing.T) {
	valid := Config{APIID: 1, APIHash: testAPIHash, Phone: testPhone, Session: &memStore{}}
	for name, mutate := range map[string]func(*Config){
		"no api id":   func(c *Config) { c.APIID = 0 },
		"no api hash": func(c *Config) { c.APIHash = "" },
		"no phone":    func(c *Config) { c.Phone = "" },
		"no session":  func(c *Config) { c.Session = nil },
	} {
		cfg := valid
		mutate(&cfg)
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: New() = nil error", name)
		}
	}
	c, err := New(valid)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	// Shutdown before Start does nothing and prevents a later Start.
	if err := c.Shutdown(t.Context()); err != nil {
		t.Errorf("Shutdown() before Start error = %v", err)
	}
}
