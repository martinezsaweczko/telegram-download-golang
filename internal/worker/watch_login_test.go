package worker

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// fakeAuth is a TelegramAuth whose authorization the test sets; a code
// login always succeeds.
type fakeAuth struct {
	mu         sync.Mutex
	authorized bool
}

func (a *fakeAuth) set(authorized bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.authorized = authorized
}

func (a *fakeAuth) SendCode(context.Context) (service.SentCode, error) {
	return service.SentCode{Handle: service.NewCodeHandle("hash"), Delivery: service.CodeDeliveryApp}, nil
}

func (a *fakeAuth) SignIn(context.Context, service.CodeHandle, string) (service.TelegramUser, error) {
	a.set(true)
	return service.TelegramUser{ID: testUserID}, nil
}

func (a *fakeAuth) CheckPassword(context.Context, string) (service.TelegramUser, error) {
	return service.TelegramUser{}, errors.New("no 2FA")
}

func (a *fakeAuth) AuthStatus(context.Context) (service.AuthStatus, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.authorized {
		return service.AuthStatus{}, nil
	}
	return service.AuthStatus{Authorized: true, User: service.TelegramUser{ID: testUserID}}, nil
}

type connected struct{}

func (connected) ConnectionStatus() service.ConnectionStatus {
	return service.ConnectionStatus{State: service.ConnectionConnected}
}

// waitState waits on the login's change notifications until it reaches
// state.
func waitState(t *testing.T, login *service.LoginService, state service.LoginState) {
	t.Helper()
	for {
		changed := login.Changed()
		st := login.Status(t.Context())
		if st.State == state {
			return
		}
		if st.State == service.StateFailed {
			t.Fatalf("login failed (%s) waiting for %s", st.FailureReason, state)
		}
		<-changed
	}
}

// The watch follows the real login service: a login after startup starts
// the update manager, and a session found revoked by the periodic check
// (failed(auth_lost)) stops it.
func TestWatchFollowsTheLoginService(t *testing.T) {
	clock := newClock()
	auth := &fakeAuth{}
	login, err := service.NewLoginService(service.LoginServiceConfig{
		Telegram: auth, Connection: connected{}, Now: clock.Now, After: clock.After,
		CodeExpiry: time.Hour, CodeInterval: time.Minute, MaxAttempts: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := login.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		if err := login.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	// The login's periodic check is armed.
	check := <-clock.waits

	updates := newFakeUpdates()
	w, err := NewWatch(WatchConfig{Updates: updates, Sink: &fakeWatchSink{}, Login: login, Now: clock.Now, After: clock.After})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := w.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})

	if _, err := login.RequestCode(ctx); err != nil {
		t.Fatal(err)
	}
	waitState(t, login, service.StateCodeSent)
	if _, err := login.SubmitCode(ctx, "12345"); err != nil {
		t.Fatal(err)
	}
	waitState(t, login, service.StateAuthorized)
	if id := <-updates.started; id != testUserID {
		t.Fatalf("manager started for user %d", id)
	}

	// The session is revoked from another device; the next check finds
	// it.
	auth.set(false)
	clock.advance(check)
	if err := <-updates.stopped; !errors.Is(err, context.Canceled) {
		t.Fatalf("manager stopped with %v, want context.Canceled", err)
	}
	if st := login.Status(ctx); st.State != service.StateFailed || st.FailureReason != service.ReasonAuthLost {
		t.Fatalf("login = %s (%s), want failed(auth_lost)", st.State, st.FailureReason)
	}
	if err := w.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := updates.runCount(); n != 1 || updates.activeRuns() != 0 {
		t.Errorf("%d runs, %d active; want 1 run, none active", n, updates.activeRuns())
	}
}
