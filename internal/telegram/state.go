package telegram

import (
	"sync"
	"time"

	td "github.com/gotd/td/telegram"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// connState collects what the client's callbacks report. The callbacks run
// inside gotd and must not block, so they only update this value; the
// service reads it through Client.ConnectionStatus.
type connState struct {
	now func() time.Time

	mu         sync.Mutex
	state      service.ConnectionState
	frozen     bool
	floodUntil time.Time
	authLost   bool
}

func newConnState(now func() time.Time) *connState {
	return &connState{now: now, state: service.ConnectionUnknown}
}

// setConnection records a primary connection state change and reports
// whether it changed.
func (s *connState) setConnection(st service.ConnectionState) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := s.state != st
	s.state = st
	return changed
}

// onConnectionState maps gotd's connection state.
func (s *connState) onConnectionState(st td.ConnectionState) (service.ConnectionState, bool) {
	mapped := service.ConnectionUnknown
	switch st {
	case td.ConnectionStateConnecting:
		mapped = service.ConnectionConnecting
	case td.ConnectionStateReady:
		mapped = service.ConnectionConnected
	case td.ConnectionStateDisconnected:
		mapped = service.ConnectionDisconnected
	}
	return mapped, s.setConnection(mapped)
}

// onFloodWait records a flood wait the Waiter is honouring.
func (s *connState) onFloodWait(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if until := s.now().Add(d); until.After(s.floodUntil) {
		s.floodUntil = until
	}
}

func (s *connState) onAuthLost() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.authLost = true
}

func (s *connState) onFrozen() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.frozen = true
}

// onAuthorized clears a lost authorization after a login succeeded or the
// session was found authorized.
func (s *connState) onAuthorized() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.authLost = false
}

func (s *connState) status() service.ConnectionStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return service.ConnectionStatus{
		State:          s.state,
		Frozen:         s.frozen,
		FloodWaitUntil: s.floodUntil,
		AuthLost:       s.authLost,
	}
}
