package service_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

const (
	testHash     = "hash-0123456789abcdef"
	testCode     = "12345"
	testPassword = "correct horse battery"
	codeExpiry   = 5 * time.Minute
	codeInterval = time.Minute
	maxAttempts  = 3
	authCheck    = 10 * time.Minute
)

var testUser = service.TelegramUser{ID: 777, Username: "owner"}

// stepResult is what the fake returns for one Telegram call.
type stepResult struct {
	sent service.SentCode
	user service.TelegramUser
	err  error
	// panic makes the fake panic with a value holding the test code.
	panic bool
}

// fakeAuth is a TelegramAuth whose calls block until the test replies, so
// every intermediate state can be observed without sleeping.
type fakeAuth struct {
	results chan stepResult

	mu          sync.Mutex
	status      service.AuthStatus
	statusErr   error
	statusCalls int
	sendCalls   int
	codes       []string
	passwords   []string
	handles     []string
}

func newFakeAuth() *fakeAuth { return &fakeAuth{results: make(chan stepResult)} }

func (f *fakeAuth) wait(ctx context.Context) stepResult {
	select {
	case r := <-f.results:
		if r.panic {
			panic("fake failure holding the code " + testCode)
		}
		return r
	case <-ctx.Done():
		return stepResult{err: ctx.Err()}
	}
}

func (f *fakeAuth) SendCode(ctx context.Context) (service.SentCode, error) {
	f.mu.Lock()
	f.sendCalls++
	f.mu.Unlock()
	r := f.wait(ctx)
	return r.sent, r.err
}

func (f *fakeAuth) SignIn(ctx context.Context, handle service.CodeHandle, code string) (service.TelegramUser, error) {
	f.mu.Lock()
	f.codes = append(f.codes, code)
	f.handles = append(f.handles, handle.Reveal())
	f.mu.Unlock()
	r := f.wait(ctx)
	return r.user, r.err
}

func (f *fakeAuth) CheckPassword(ctx context.Context, password string) (service.TelegramUser, error) {
	f.mu.Lock()
	f.passwords = append(f.passwords, password)
	f.mu.Unlock()
	r := f.wait(ctx)
	return r.user, r.err
}

func (f *fakeAuth) AuthStatus(context.Context) (service.AuthStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statusCalls++
	return f.status, f.statusErr
}

func (f *fakeAuth) setStatus(st service.AuthStatus, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status, f.statusErr = st, err
}

func (f *fakeAuth) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.statusCalls
}

type fakeConn struct {
	mu sync.Mutex
	st service.ConnectionStatus
}

func (c *fakeConn) ConnectionStatus() service.ConnectionStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.st
}

func (c *fakeConn) set(st service.ConnectionStatus) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.st = st
}

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type harness struct {
	svc   *service.LoginService
	auth  *fakeAuth
	conn  *fakeConn
	clock *clock
	logs  *strings.Builder
	logMu *sync.Mutex

	// The monitor's waits: afterCalls receives each requested delay, ticks
	// ends the wait.
	afterCalls  chan time.Duration
	ticks       chan time.Time
	waitPending bool
	lastWait    time.Duration
}

// newHarness starts a service with an unauthorized session.
func newHarness(t *testing.T) *harness {
	t.Helper()
	return newHarnessWith(t, nil)
}

// newHarnessWith starts a service after setup adjusts its configuration
// and the fake.
func newHarnessWith(t *testing.T, setup func(*service.LoginServiceConfig, *fakeAuth)) *harness {
	t.Helper()
	h := &harness{
		auth:       newFakeAuth(),
		conn:       &fakeConn{st: service.ConnectionStatus{State: service.ConnectionConnected}},
		clock:      &clock{now: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)},
		logs:       &strings.Builder{},
		logMu:      &sync.Mutex{},
		afterCalls: make(chan time.Duration, 100),
		ticks:      make(chan time.Time),
	}
	cfg := service.LoginServiceConfig{
		Telegram:          h.auth,
		Connection:        h.conn,
		CodeExpiry:        codeExpiry,
		CodeInterval:      codeInterval,
		MaxAttempts:       maxAttempts,
		AuthCheckInterval: authCheck,
		Now:               h.clock.Now,
		After: func(d time.Duration) <-chan time.Time {
			h.afterCalls <- d
			return h.ticks
		},
		Log: slog.New(slog.NewTextHandler(&lockedWriter{mu: h.logMu, w: h.logs}, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	if setup != nil {
		setup(&cfg, h.auth)
	}
	svc, err := service.NewLoginService(cfg)
	if err != nil {
		t.Fatalf("NewLoginService() error = %v", err)
	}
	h.svc = svc
	if err := svc.Start(t.Context()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	t.Cleanup(func() {
		if err := svc.Shutdown(context.Background()); err != nil {
			t.Errorf("Shutdown() error = %v", err)
		}
		logs := h.logText()
		for _, secret := range []string{testHash, testCode, testPassword, "54321"} {
			if strings.Contains(logs, secret) {
				t.Errorf("logs contain a secret:\n%s", logs)
			}
		}
	})
	return h
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func (h *harness) logText() string {
	h.logMu.Lock()
	defer h.logMu.Unlock()
	return h.logs.String()
}

// fireCheck ends the monitor's current wait and waits until it has handled
// it. It returns the delay that was waited for and the next one.
func (h *harness) fireCheck(t *testing.T) (waited, next time.Duration) {
	t.Helper()
	waited = h.nextWait(t)
	h.ticks <- h.clock.Now()
	next = h.nextWait(t)
	h.waitPending = true
	return waited, next
}

func (h *harness) nextWait(t *testing.T) time.Duration {
	t.Helper()
	if h.waitPending {
		h.waitPending = false
		return h.lastWait
	}
	select {
	case d := <-h.afterCalls:
		h.lastWait = d
		return d
	case <-time.After(5 * time.Second):
		t.Fatal("the authorization monitor did not wait")
		return 0
	}
}

// reply answers the pending Telegram call and waits for the step to finish.
func (h *harness) reply(r stepResult) {
	h.auth.results <- r
	h.svc.WaitIdle()
}

func (h *harness) state(t *testing.T) service.LoginStatus {
	t.Helper()
	return h.svc.Status(t.Context())
}

func mustState(t *testing.T, st service.LoginStatus, want service.LoginState, reason service.FailureReason) {
	t.Helper()
	if st.State != want || st.FailureReason != reason {
		t.Fatalf("state = %s (reason %q), want %s (reason %q)", st.State, st.FailureReason, want, reason)
	}
}

// toCodeSent requests a code and lets Telegram send it.
func (h *harness) toCodeSent(t *testing.T) {
	t.Helper()
	st, err := h.svc.RequestCode(t.Context())
	if err != nil {
		t.Fatalf("RequestCode() error = %v", err)
	}
	mustState(t, st, service.StateCodeRequested, "")
	h.reply(stepResult{sent: service.SentCode{Handle: service.NewCodeHandle(testHash), Delivery: service.CodeDeliveryApp}})
	mustState(t, h.state(t), service.StateCodeSent, "")
}

// toPasswordRequired goes through a code that needs 2FA.
func (h *harness) toPasswordRequired(t *testing.T) {
	t.Helper()
	h.toCodeSent(t)
	if _, err := h.svc.SubmitCode(t.Context(), testCode); err != nil {
		t.Fatalf("SubmitCode() error = %v", err)
	}
	h.reply(stepResult{err: fmt.Errorf("sign in: %w", service.ErrPasswordNeeded)})
	mustState(t, h.state(t), service.StatePasswordRequired, "")
}

func TestLoginStartsAuthorizedWithStoredSession(t *testing.T) {
	auth := newFakeAuth()
	auth.status = service.AuthStatus{Authorized: true, User: testUser}
	svc, err := service.NewLoginService(service.LoginServiceConfig{Telegram: auth, CodeExpiry: time.Minute, CodeInterval: time.Minute, MaxAttempts: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Start(t.Context()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	t.Cleanup(func() { _ = svc.Shutdown(context.Background()) })
	st := svc.Status(t.Context())
	mustState(t, st, service.StateAuthorized, "")
	if st.User == nil || *st.User != testUser {
		t.Errorf("user = %+v, want %+v", st.User, testUser)
	}
	if st.Connection.State != service.ConnectionUnknown {
		t.Errorf("connection = %s without a Connection, want unknown", st.Connection.State)
	}
	if _, err := svc.RequestCode(t.Context()); !errors.Is(err, service.ErrInvalidTransition) {
		t.Errorf("RequestCode() when authorized error = %v, want ErrInvalidTransition", err)
	}
	if auth.sendCalls != 0 {
		t.Errorf("SendCode called %d times, want 0", auth.sendCalls)
	}
}

func TestLoginStartSurvivesAFailedStatusCheck(t *testing.T) {
	h := newHarnessWith(t, func(_ *service.LoginServiceConfig, auth *fakeAuth) {
		auth.statusErr = &service.FloodWaitError{Wait: 30 * time.Second}
	})
	// Not fatal: the service runs, unauthorized, and accepts a login.
	mustState(t, h.state(t), service.StateUnauthorized, "")

	// Still failing: the retry backs off.
	waited, next := h.fireCheck(t)
	if waited != 5*time.Second || next != 10*time.Second {
		t.Errorf("retry delays = %s then %s, want 5s then 10s", waited, next)
	}
	mustState(t, h.state(t), service.StateUnauthorized, "")

	// The check succeeds: the stored session was authorized after all.
	h.auth.setStatus(service.AuthStatus{Authorized: true, User: testUser}, nil)
	_, next = h.fireCheck(t)
	mustState(t, h.state(t), service.StateAuthorized, "")
	if next != authCheck {
		t.Errorf("after a successful check the next wait is %s, want the check interval %s", next, authCheck)
	}
	if logs := h.logText(); !strings.Contains(logs, "flood_wait=30s") {
		t.Errorf("the failed check is not logged with its flood wait:\n%s", logs)
	}
}

func TestLoginStartTwiceFails(t *testing.T) {
	h := newHarness(t)
	if err := h.svc.Start(t.Context()); !errors.Is(err, service.ErrLoginAlreadyStarted) {
		t.Errorf("second Start() error = %v, want ErrLoginAlreadyStarted", err)
	}
}

func TestLoginChecksTheAuthorizationPeriodically(t *testing.T) {
	h := newHarness(t)
	// Unauthorized: the periodic check does not call Telegram.
	before := h.auth.calls()
	if waited, _ := h.fireCheck(t); waited != authCheck {
		t.Errorf("waited %s, want the check interval %s", waited, authCheck)
	}
	if h.auth.calls() != before {
		t.Error("AuthStatus called while not authorized")
	}

	h.toCodeSent(t)
	if _, err := h.svc.SubmitCode(t.Context(), testCode); err != nil {
		t.Fatal(err)
	}
	h.reply(stepResult{user: testUser})
	mustState(t, h.state(t), service.StateAuthorized, "")

	h.auth.setStatus(service.AuthStatus{Authorized: true, User: testUser}, nil)
	h.fireCheck(t)
	mustState(t, h.state(t), service.StateAuthorized, "")

	// A transient error only logs.
	h.auth.setStatus(service.AuthStatus{}, errors.New("connection reset"))
	h.fireCheck(t)
	mustState(t, h.state(t), service.StateAuthorized, "")

	// A definite "not authorized" is a lost authorization.
	h.auth.setStatus(service.AuthStatus{}, nil)
	h.fireCheck(t)
	mustState(t, h.state(t), service.StateFailed, service.ReasonAuthLost)
}

func TestLoginWithCode(t *testing.T) {
	h := newHarness(t)
	mustState(t, h.state(t), service.StateUnauthorized, "")

	h.toCodeSent(t)
	st := h.state(t)
	if st.CodeDelivery != service.CodeDeliveryApp || st.AttemptsLeft != maxAttempts || !st.ExpiresAt.Equal(h.clock.Now().Add(codeExpiry)) {
		t.Errorf("code_sent status = %+v", st)
	}
	if st.RetryAfter != codeInterval {
		t.Errorf("RetryAfter = %s, want the code interval %s", st.RetryAfter, codeInterval)
	}

	st, err := h.svc.SubmitCode(t.Context(), testCode)
	if err != nil {
		t.Fatalf("SubmitCode() error = %v", err)
	}
	mustState(t, st, service.StateSigningIn, "")
	h.reply(stepResult{user: testUser})

	st = h.state(t)
	mustState(t, st, service.StateAuthorized, "")
	if st.User == nil || *st.User != testUser {
		t.Errorf("user = %+v, want %+v", st.User, testUser)
	}
	if h.auth.codes[0] != testCode || h.auth.handles[0] != testHash {
		t.Errorf("SignIn got code %q handle %q", h.auth.codes[0], h.auth.handles[0])
	}
	if h.svc.HoldsCodeHandle() {
		t.Error("code hash kept after authorization")
	}
	if st.ExpiresAt != (time.Time{}) || st.CodeDelivery != "" || st.AttemptsLeft != 0 {
		t.Errorf("authorized status keeps attempt data: %+v", st)
	}
}

func TestLoginWithPassword(t *testing.T) {
	h := newHarness(t)
	h.clock.advance(0)
	h.toPasswordRequired(t)
	if h.svc.HoldsCodeHandle() {
		t.Error("code hash kept after the code was accepted")
	}
	if st := h.state(t); !st.ExpiresAt.Equal(h.clock.Now().Add(codeExpiry)) {
		t.Errorf("2FA step expires at %v, want a fresh expiry", st.ExpiresAt)
	}

	st, err := h.svc.SubmitPassword(t.Context(), testPassword)
	if err != nil {
		t.Fatalf("SubmitPassword() error = %v", err)
	}
	mustState(t, st, service.StateCheckingPassword, "")
	h.reply(stepResult{user: testUser})
	mustState(t, h.state(t), service.StateAuthorized, "")
	if h.auth.passwords[0] != testPassword {
		t.Errorf("CheckPassword got %q", h.auth.passwords[0])
	}
}

func TestLoginRejectsInvalidTransitions(t *testing.T) {
	type action func(h *harness, ctx context.Context) error
	request := func(h *harness, ctx context.Context) error { _, err := h.svc.RequestCode(ctx); return err }
	code := func(h *harness, ctx context.Context) error { _, err := h.svc.SubmitCode(ctx, testCode); return err }
	password := func(h *harness, ctx context.Context) error {
		_, err := h.svc.SubmitPassword(ctx, testPassword)
		return err
	}

	tests := []struct {
		name    string
		setup   func(t *testing.T, h *harness)
		actions map[string]action
	}{
		{name: "unauthorized", setup: func(*testing.T, *harness) {}, actions: map[string]action{"code": code, "password": password}},
		{name: "code_requested", setup: func(t *testing.T, h *harness) {
			if _, err := h.svc.RequestCode(t.Context()); err != nil {
				t.Fatal(err)
			}
		}, actions: map[string]action{"request": request, "code": code, "password": password}},
		{name: "code_sent", setup: func(t *testing.T, h *harness) { h.toCodeSent(t) }, actions: map[string]action{"password": password}},
		{name: "signing_in", setup: func(t *testing.T, h *harness) {
			h.toCodeSent(t)
			h.clock.advance(codeInterval)
			if _, err := h.svc.SubmitCode(t.Context(), testCode); err != nil {
				t.Fatal(err)
			}
		}, actions: map[string]action{"request": request, "code": code, "password": password}},
		{name: "password_required", setup: func(t *testing.T, h *harness) { h.toPasswordRequired(t) }, actions: map[string]action{"code": code}},
		{name: "checking_password", setup: func(t *testing.T, h *harness) {
			h.toPasswordRequired(t)
			h.clock.advance(codeInterval)
			if _, err := h.svc.SubmitPassword(t.Context(), testPassword); err != nil {
				t.Fatal(err)
			}
		}, actions: map[string]action{"request": request, "code": code, "password": password}},
		{name: "authorized", setup: func(t *testing.T, h *harness) {
			h.toCodeSent(t)
			if _, err := h.svc.SubmitCode(t.Context(), testCode); err != nil {
				t.Fatal(err)
			}
			h.reply(stepResult{user: testUser})
		}, actions: map[string]action{"request": request, "code": code, "password": password}},
		{name: "failed", setup: func(t *testing.T, h *harness) {
			if _, err := h.svc.RequestCode(t.Context()); err != nil {
				t.Fatal(err)
			}
			h.reply(stepResult{err: service.ErrInvalidPhone})
		}, actions: map[string]action{"code": code, "password": password}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			tt.setup(t, h)
			before := h.state(t).State
			for name, act := range tt.actions {
				err := act(h, t.Context())
				var te *service.TransitionError
				if !errors.Is(err, service.ErrInvalidTransition) || !errors.As(err, &te) || te.State != before {
					t.Errorf("%s in %s: error = %v, want a TransitionError from %s", name, before, err, before)
				}
				if after := h.state(t).State; after != before {
					t.Errorf("%s in %s changed the state to %s", name, before, after)
				}
			}
		})
	}
}

func TestLoginWrongCodesForceNewCode(t *testing.T) {
	h := newHarness(t)
	h.toCodeSent(t)
	for i := 1; i < maxAttempts; i++ {
		if _, err := h.svc.SubmitCode(t.Context(), "54321"); err != nil {
			t.Fatalf("SubmitCode() error = %v", err)
		}
		h.reply(stepResult{err: service.ErrInvalidCode})
		st := h.state(t)
		mustState(t, st, service.StateCodeSent, "")
		if st.LastError != service.AttemptInvalidCode || st.AttemptsLeft != maxAttempts-i {
			t.Fatalf("after %d wrong codes: last error %q attempts left %d", i, st.LastError, st.AttemptsLeft)
		}
		if !h.svc.HoldsCodeHandle() {
			t.Fatal("code hash dropped after a wrong code; the right code could not be submitted")
		}
	}
	if _, err := h.svc.SubmitCode(t.Context(), "54321"); err != nil {
		t.Fatal(err)
	}
	h.reply(stepResult{err: service.ErrInvalidCode})
	mustState(t, h.state(t), service.StateFailed, service.ReasonTooManyAttempts)
	if h.svc.HoldsCodeHandle() {
		t.Error("code hash kept after the attempt failed")
	}
	if _, err := h.svc.SubmitCode(t.Context(), testCode); !errors.Is(err, service.ErrInvalidTransition) {
		t.Errorf("SubmitCode() after too many attempts error = %v, want ErrInvalidTransition", err)
	}

	// A new code resets the counter.
	h.clock.advance(codeInterval)
	h.toCodeSent(t)
	if st := h.state(t); st.AttemptsLeft != maxAttempts || st.LastError != "" {
		t.Errorf("new code: attempts left %d last error %q", st.AttemptsLeft, st.LastError)
	}
}

func TestLoginPasswordHasItsOwnAttemptBudget(t *testing.T) {
	h := newHarness(t)
	h.toCodeSent(t)
	// Wrong codes up to one short of the limit, then the right code.
	for range maxAttempts - 1 {
		if _, err := h.svc.SubmitCode(t.Context(), "54321"); err != nil {
			t.Fatal(err)
		}
		h.reply(stepResult{err: service.ErrInvalidCode})
	}
	if _, err := h.svc.SubmitCode(t.Context(), testCode); err != nil {
		t.Fatal(err)
	}
	h.reply(stepResult{err: service.ErrPasswordNeeded})
	st := h.state(t)
	mustState(t, st, service.StatePasswordRequired, "")
	if st.AttemptsLeft != maxAttempts {
		t.Fatalf("2FA step attempts left = %d, want a fresh budget of %d", st.AttemptsLeft, maxAttempts)
	}

	for i := 1; i < maxAttempts; i++ {
		if _, err := h.svc.SubmitPassword(t.Context(), "wrong"); err != nil {
			t.Fatal(err)
		}
		h.reply(stepResult{err: service.ErrInvalidPassword})
		st := h.state(t)
		mustState(t, st, service.StatePasswordRequired, "")
		if st.LastError != service.AttemptInvalidPassword || st.AttemptsLeft != maxAttempts-i {
			t.Fatalf("after %d wrong passwords: last error %q attempts left %d", i, st.LastError, st.AttemptsLeft)
		}
	}
	if _, err := h.svc.SubmitPassword(t.Context(), "wrong again"); err != nil {
		t.Fatal(err)
	}
	h.reply(stepResult{err: service.ErrInvalidPassword})
	mustState(t, h.state(t), service.StateFailed, service.ReasonTooManyAttempts)
}

func TestLoginDailyWrongGuessCap(t *testing.T) {
	h := newHarnessWith(t, func(cfg *service.LoginServiceConfig, _ *fakeAuth) {
		cfg.WrongGuessesPerDay = 4
	})
	start := h.clock.Now()
	h.toCodeSent(t)
	for range 2 {
		if _, err := h.svc.SubmitCode(t.Context(), "54321"); err != nil {
			t.Fatal(err)
		}
		h.reply(stepResult{err: service.ErrInvalidCode})
	}
	if _, err := h.svc.SubmitCode(t.Context(), testCode); err != nil {
		t.Fatal(err)
	}
	h.reply(stepResult{err: service.ErrPasswordNeeded})
	// The password budget is 3, but only 2 guesses are left today.
	if st := h.state(t); st.AttemptsLeft != 2 {
		t.Errorf("attempts left = %d, want 2 (daily cap)", st.AttemptsLeft)
	}
	if _, err := h.svc.SubmitPassword(t.Context(), "wrong"); err != nil {
		t.Fatal(err)
	}
	h.reply(stepResult{err: service.ErrInvalidPassword})
	h.clock.advance(time.Minute)
	if _, err := h.svc.SubmitPassword(t.Context(), "wrong"); err != nil {
		t.Fatal(err)
	}
	h.reply(stepResult{err: service.ErrInvalidPassword})
	mustState(t, h.state(t), service.StateFailed, service.ReasonTooManyAttempts)

	// No new code until the first guess leaves the 24h window.
	_, err := h.svc.RequestCode(t.Context())
	var rl *service.RateLimitError
	if !errors.As(err, &rl) {
		t.Fatalf("RequestCode() at the daily guess cap error = %v, want RateLimitError", err)
	}
	if want := start.Add(24 * time.Hour).Sub(h.clock.Now()); rl.RetryAfter != want {
		t.Errorf("RetryAfter = %s, want %s", rl.RetryAfter, want)
	}
	if st := h.state(t); st.RetryAfter != rl.RetryAfter {
		t.Errorf("status RetryAfter = %s, want %s", st.RetryAfter, rl.RetryAfter)
	}
	h.clock.advance(rl.RetryAfter)
	if _, err := h.svc.RequestCode(t.Context()); err != nil {
		t.Errorf("RequestCode() once the window frees error = %v", err)
	}
}

func TestLoginCodeRequestCaps(t *testing.T) {
	h := newHarness(t)
	start := h.clock.Now()
	request := func() error {
		t.Helper()
		_, err := h.svc.RequestCode(t.Context())
		if err == nil {
			h.reply(stepResult{sent: service.SentCode{Handle: service.NewCodeHandle(testHash)}})
		}
		return err
	}
	retryAfter := func(err error) time.Duration {
		t.Helper()
		var rl *service.RateLimitError
		if !errors.As(err, &rl) {
			t.Fatalf("RequestCode() error = %v, want RateLimitError", err)
		}
		return rl.RetryAfter
	}

	// Five per hour, a minute apart.
	for i := range service.DefaultCodeRequestsPerHour {
		if err := request(); err != nil {
			t.Fatalf("request %d: %v", i+1, err)
		}
		h.clock.advance(codeInterval)
	}
	wait := retryAfter(request())
	if want := start.Add(time.Hour).Sub(h.clock.Now()); wait != want {
		t.Errorf("hourly cap RetryAfter = %s, want %s", wait, want)
	}
	h.clock.advance(wait)

	// Ten per day.
	for i := service.DefaultCodeRequestsPerHour; i < service.DefaultCodeRequestsPerDay; i++ {
		if err := request(); err != nil {
			t.Fatalf("request %d: %v", i+1, err)
		}
		h.clock.advance(codeInterval)
	}
	wait = retryAfter(request())
	if want := start.Add(24 * time.Hour).Sub(h.clock.Now()); wait != want {
		t.Errorf("daily cap RetryAfter = %s, want %s", wait, want)
	}
	if got := h.auth.sendCalls; got != service.DefaultCodeRequestsPerDay {
		t.Errorf("SendCode calls = %d, want %d", got, service.DefaultCodeRequestsPerDay)
	}
	h.clock.advance(wait)
	if err := request(); err != nil {
		t.Errorf("RequestCode() once the day frees error = %v", err)
	}
}

func TestLoginRefusesCodesWhileFrozen(t *testing.T) {
	h := newHarness(t)
	h.conn.set(service.ConnectionStatus{State: service.ConnectionConnected, Frozen: true})
	if _, err := h.svc.RequestCode(t.Context()); !errors.Is(err, service.ErrAccountFrozen) {
		t.Fatalf("RequestCode() while frozen error = %v, want ErrAccountFrozen", err)
	}
	if h.auth.sendCalls != 0 {
		t.Errorf("SendCode called %d times while frozen", h.auth.sendCalls)
	}
	mustState(t, h.state(t), service.StateUnauthorized, "")
}

func TestLoginStepPanicEndsTheAttempt(t *testing.T) {
	h := newHarness(t)
	h.toCodeSent(t)
	if _, err := h.svc.SubmitCode(t.Context(), testCode); err != nil {
		t.Fatal(err)
	}
	h.reply(stepResult{panic: true})
	mustState(t, h.state(t), service.StateFailed, service.ReasonInternalError)
	if h.svc.HoldsCodeHandle() {
		t.Error("code hash kept after a panic")
	}
	if logs := h.logText(); !strings.Contains(logs, "panicked") || !strings.Contains(logs, "panic_type=string") {
		t.Errorf("panic not logged:\n%s", logs)
	}
	// The service still works.
	h.clock.advance(codeInterval)
	h.toCodeSent(t)
}

func TestLoginCodeExpires(t *testing.T) {
	t.Run("pending code", func(t *testing.T) {
		h := newHarness(t)
		h.toCodeSent(t)
		h.clock.advance(codeExpiry - time.Second)
		mustState(t, h.state(t), service.StateCodeSent, "")
		h.clock.advance(time.Second)
		mustState(t, h.state(t), service.StateFailed, service.ReasonCodeExpired)
		if h.svc.HoldsCodeHandle() {
			t.Error("code hash kept after expiry")
		}
		if _, err := h.svc.SubmitCode(t.Context(), testCode); !errors.Is(err, service.ErrInvalidTransition) {
			t.Errorf("SubmitCode() after expiry error = %v, want ErrInvalidTransition", err)
		}
		if len(h.auth.codes) != 0 {
			t.Error("an expired code reached Telegram")
		}
	})
	t.Run("expiry checked on submit", func(t *testing.T) {
		h := newHarness(t)
		h.toPasswordRequired(t)
		h.clock.advance(codeExpiry)
		if _, err := h.svc.SubmitPassword(t.Context(), testPassword); !errors.Is(err, service.ErrInvalidTransition) {
			t.Errorf("SubmitPassword() after expiry error = %v, want ErrInvalidTransition", err)
		}
		mustState(t, h.state(t), service.StateFailed, service.ReasonCodeExpired)
	})
	t.Run("telegram reports expiry", func(t *testing.T) {
		h := newHarness(t)
		h.toCodeSent(t)
		if _, err := h.svc.SubmitCode(t.Context(), testCode); err != nil {
			t.Fatal(err)
		}
		h.reply(stepResult{err: service.ErrCodeExpired})
		mustState(t, h.state(t), service.StateFailed, service.ReasonCodeExpired)
	})
}

func TestLoginCodeRequestRateLimit(t *testing.T) {
	h := newHarness(t)
	h.toCodeSent(t)
	h.clock.advance(20 * time.Second)

	_, err := h.svc.RequestCode(t.Context())
	var rl *service.RateLimitError
	if !errors.As(err, &rl) || rl.RetryAfter != 40*time.Second {
		t.Fatalf("RequestCode() 20s later error = %v, want RateLimitError with 40s", err)
	}
	mustState(t, h.state(t), service.StateCodeSent, "")
	if h.auth.sendCalls != 1 {
		t.Errorf("SendCode calls = %d, want 1", h.auth.sendCalls)
	}

	h.clock.advance(40 * time.Second)
	if _, err := h.svc.RequestCode(t.Context()); err != nil {
		t.Fatalf("RequestCode() after the interval error = %v", err)
	}
	if h.svc.HoldsCodeHandle() {
		t.Error("old code hash kept after a new code request")
	}
	h.reply(stepResult{sent: service.SentCode{Handle: service.NewCodeHandle("second"), Delivery: service.CodeDeliverySMS}})
	if st := h.state(t); st.State != service.StateCodeSent || st.CodeDelivery != service.CodeDeliverySMS {
		t.Errorf("after the second code: %+v", st)
	}
}

func TestLoginFloodWaits(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		wantRetry time.Duration
	}{
		{name: "flood wait with duration", err: fmt.Errorf("send code: %w", &service.FloodWaitError{Wait: 30 * time.Minute}), wantRetry: 30 * time.Minute},
		{name: "shorter than the interval keeps the interval", err: &service.FloodWaitError{Wait: 10 * time.Second}, wantRetry: codeInterval},
		{name: "flood without duration", err: &service.FloodWaitError{}, wantRetry: time.Hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			if _, err := h.svc.RequestCode(t.Context()); err != nil {
				t.Fatal(err)
			}
			h.reply(stepResult{err: tt.err})
			st := h.state(t)
			mustState(t, st, service.StateFailed, service.ReasonFloodWait)
			if st.RetryAfter != tt.wantRetry {
				t.Errorf("RetryAfter = %s, want %s", st.RetryAfter, tt.wantRetry)
			}
			h.clock.advance(tt.wantRetry - time.Second)
			var rl *service.RateLimitError
			if _, err := h.svc.RequestCode(t.Context()); !errors.As(err, &rl) || rl.RetryAfter != time.Second {
				t.Errorf("RequestCode() 1s before the end error = %v, want RateLimitError of 1s", err)
			}
			h.clock.advance(time.Second)
			if _, err := h.svc.RequestCode(t.Context()); err != nil {
				t.Errorf("RequestCode() after the wait error = %v", err)
			}
		})
	}

	t.Run("flood wait on sign in", func(t *testing.T) {
		h := newHarness(t)
		h.toCodeSent(t)
		if _, err := h.svc.SubmitCode(t.Context(), testCode); err != nil {
			t.Fatal(err)
		}
		h.reply(stepResult{err: &service.FloodWaitError{Wait: 2 * time.Hour}})
		st := h.state(t)
		mustState(t, st, service.StateFailed, service.ReasonFloodWait)
		if st.RetryAfter != 2*time.Hour {
			t.Errorf("RetryAfter = %s, want 2h", st.RetryAfter)
		}
	})

	t.Run("client flood wait is reported", func(t *testing.T) {
		h := newHarness(t)
		h.conn.set(service.ConnectionStatus{State: service.ConnectionConnected, FloodWaitUntil: h.clock.Now().Add(42 * time.Second)})
		if st := h.state(t); st.FloodWait != 42*time.Second {
			t.Errorf("FloodWait = %s, want 42s", st.FloodWait)
		}
	})
}

func TestLoginTelegramErrorsEndTheAttempt(t *testing.T) {
	tests := []struct {
		err    error
		reason service.FailureReason
	}{
		{service.ErrInvalidPhone, service.ReasonInvalidPhone},
		{service.ErrPhoneBanned, service.ReasonPhoneBanned},
		{service.ErrSignUpRequired, service.ReasonSignUpRequired},
		{context.DeadlineExceeded, service.ReasonTimeout},
		{errors.New("rpc error code 500: INTERNAL"), service.ReasonTelegramError},
	}
	for _, tt := range tests {
		t.Run(string(tt.reason), func(t *testing.T) {
			h := newHarness(t)
			h.toCodeSent(t)
			if _, err := h.svc.SubmitCode(t.Context(), testCode); err != nil {
				t.Fatal(err)
			}
			h.reply(stepResult{err: fmt.Errorf("sign in: %w", tt.err)})
			mustState(t, h.state(t), service.StateFailed, tt.reason)
			if h.svc.HoldsCodeHandle() {
				t.Error("code hash kept after failure")
			}
		})
	}
}

func TestLoginValidatesInputWithoutCountingAttempts(t *testing.T) {
	h := newHarness(t)
	h.toCodeSent(t)
	for _, code := range []string{"", "123", "123456789", "12a45", " 12345", "١٢٣٤٥"} {
		if _, err := h.svc.SubmitCode(t.Context(), code); !errors.Is(err, service.ErrInvalidInput) {
			t.Errorf("SubmitCode(%q) error = %v, want ErrInvalidInput", code, err)
		}
	}
	if st := h.state(t); st.State != service.StateCodeSent || st.AttemptsLeft != maxAttempts {
		t.Errorf("after invalid input: %+v", st)
	}
	if len(h.auth.codes) != 0 {
		t.Errorf("invalid codes reached Telegram: %d", len(h.auth.codes))
	}

	h2 := newHarness(t)
	h2.toPasswordRequired(t)
	for _, pw := range []string{"", strings.Repeat("x", 257), "bad\xffutf8"} {
		if _, err := h2.svc.SubmitPassword(t.Context(), pw); !errors.Is(err, service.ErrInvalidInput) {
			t.Errorf("SubmitPassword(len %d) error = %v, want ErrInvalidInput", len(pw), err)
		}
	}
	// Spaces are part of the password: not trimmed, not rejected.
	if _, err := h2.svc.SubmitPassword(t.Context(), " "+testPassword+" "); err != nil {
		t.Errorf("SubmitPassword() with spaces error = %v", err)
	}
	h2.reply(stepResult{user: testUser})
	if got := h2.auth.passwords[0]; got != " "+testPassword+" " {
		t.Errorf("password passed as %q, want it untrimmed", got)
	}
}

func TestLoginConcurrentSubmissionsStartOneStep(t *testing.T) {
	h := newHarness(t)
	h.toCodeSent(t)

	const n = 16
	var wg sync.WaitGroup
	errs := make(chan error, n)
	start := make(chan struct{})
	for range n {
		wg.Go(func() {
			<-start
			_, err := h.svc.SubmitCode(t.Context(), testCode)
			errs <- err
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	accepted := 0
	for err := range errs {
		switch {
		case err == nil:
			accepted++
		case !errors.Is(err, service.ErrInvalidTransition):
			t.Errorf("concurrent SubmitCode() error = %v, want nil or ErrInvalidTransition", err)
		}
	}
	if accepted != 1 {
		t.Fatalf("accepted submissions = %d, want 1", accepted)
	}
	h.reply(stepResult{user: testUser})
	if len(h.auth.codes) != 1 {
		t.Errorf("SignIn calls = %d, want 1", len(h.auth.codes))
	}
	mustState(t, h.state(t), service.StateAuthorized, "")
}

func TestLoginAuthLost(t *testing.T) {
	h := newHarness(t)
	h.toCodeSent(t)
	if _, err := h.svc.SubmitCode(t.Context(), testCode); err != nil {
		t.Fatal(err)
	}
	h.reply(stepResult{user: testUser})
	mustState(t, h.state(t), service.StateAuthorized, "")

	h.conn.set(service.ConnectionStatus{State: service.ConnectionConnected, AuthLost: true})
	st := h.state(t)
	mustState(t, st, service.StateFailed, service.ReasonAuthLost)
	if st.User != nil {
		t.Errorf("user = %+v after the authorization was lost", st.User)
	}
	// A new login is possible once the interval allows a new code.
	h.clock.advance(codeInterval)
	if _, err := h.svc.RequestCode(t.Context()); err != nil {
		t.Errorf("RequestCode() after auth loss error = %v", err)
	}
}

func TestLoginShutdownCancelsSteps(t *testing.T) {
	h := newHarness(t)
	if _, err := h.svc.RequestCode(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The fake returns ctx.Err() once the step's context is cancelled.
	if err := h.svc.Shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	if _, err := h.svc.RequestCode(t.Context()); !errors.Is(err, service.ErrLoginNotStarted) {
		t.Errorf("RequestCode() after Shutdown error = %v, want ErrLoginNotStarted", err)
	}
	// The cancelled step's result was ignored.
	mustState(t, h.state(t), service.StateCodeRequested, "")
}

func TestLoginShutdownHonoursItsDeadline(t *testing.T) {
	auth := &stuckAuth{release: make(chan struct{})}
	t.Cleanup(func() { close(auth.release) })
	svc, err := service.NewLoginService(service.LoginServiceConfig{Telegram: auth, CodeExpiry: time.Minute, CodeInterval: time.Minute, MaxAttempts: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RequestCode(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := svc.Shutdown(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Shutdown() with a step ignoring cancellation error = %v, want context.Canceled", err)
	}
}

// stuckAuth ignores cancellation in SendCode until released.
type stuckAuth struct {
	fakeAuth
	release chan struct{}
}

func (s *stuckAuth) SendCode(context.Context) (service.SentCode, error) {
	<-s.release
	return service.SentCode{}, errors.New("released")
}

func TestLoginStatusNeverContainsSecrets(t *testing.T) {
	h := newHarness(t)
	h.toCodeSent(t)
	st := h.state(t)
	h.clock.advance(time.Second)
	_, _ = h.svc.SubmitCode(t.Context(), testCode)
	inFlight := h.state(t)
	h.reply(stepResult{err: service.ErrPasswordNeeded})
	_, _ = h.svc.SubmitPassword(t.Context(), testPassword)
	checking := h.state(t)
	h.reply(stepResult{user: testUser})

	for _, s := range []service.LoginStatus{st, inFlight, checking, h.state(t)} {
		out := fmt.Sprintf("%+v %#v", s, s)
		for _, secret := range []string{testHash, testCode, testPassword} {
			if strings.Contains(out, secret) {
				t.Errorf("status %s contains a secret: %s", s.State, out)
			}
		}
	}

	handle := service.NewCodeHandle(testHash)
	var logged strings.Builder
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("x", "handle", handle)
	for _, out := range []string{fmt.Sprintf("%v %+v %#v %s %q %x", handle, handle, handle, handle, handle, handle), logged.String()} {
		if strings.Contains(out, testHash) {
			t.Errorf("CodeHandle printed its value: %s", out)
		}
	}
	if handle.Reveal() != testHash {
		t.Error("Reveal() lost the value")
	}
}

func TestNewLoginServiceValidates(t *testing.T) {
	valid := service.LoginServiceConfig{Telegram: newFakeAuth(), CodeExpiry: time.Minute, CodeInterval: time.Minute, MaxAttempts: 1}
	tests := map[string]func(c *service.LoginServiceConfig){
		"no telegram":      func(c *service.LoginServiceConfig) { c.Telegram = nil },
		"zero expiry":      func(c *service.LoginServiceConfig) { c.CodeExpiry = 0 },
		"zero interval":    func(c *service.LoginServiceConfig) { c.CodeInterval = 0 },
		"zero attempts":    func(c *service.LoginServiceConfig) { c.MaxAttempts = 0 },
		"negative timeout": func(c *service.LoginServiceConfig) { c.StepTimeout = -1 },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			cfg := valid
			mutate(&cfg)
			if _, err := service.NewLoginService(cfg); err == nil {
				t.Error("NewLoginService() = nil error")
			}
		})
	}
}

func TestLoginChangedSignalsEveryStateChange(t *testing.T) {
	h := newHarness(t)
	changed := h.svc.Changed()
	select {
	case <-changed:
		t.Fatal("Changed() closed without a state change")
	default:
	}
	if _, err := h.svc.RequestCode(t.Context()); err != nil {
		t.Fatalf("RequestCode() error = %v", err)
	}
	select {
	case <-changed:
	default:
		t.Fatal("Changed() not closed after unauthorized -> code_requested")
	}
	next := h.svc.Changed()
	if next == changed {
		t.Fatal("Changed() returned the closed channel again")
	}
	h.reply(stepResult{sent: service.SentCode{Handle: service.NewCodeHandle(testHash), Delivery: service.CodeDeliveryApp}})
	select {
	case <-next:
	case <-time.After(5 * time.Second):
		t.Fatal("Changed() not closed after code_requested -> code_sent")
	}
}

// authLostCounter counts AuthLost calls.
type authLostCounter struct{ n atomic.Int32 }

func (c *authLostCounter) AuthLost(context.Context) { c.n.Add(1) }

func TestLoginCountsLostAuthorizations(t *testing.T) {
	counter := &authLostCounter{}
	h := newHarnessWith(t, func(cfg *service.LoginServiceConfig, _ *fakeAuth) { cfg.Metrics = counter })

	// A code that expires ends the attempt, but loses no authorization.
	h.toCodeSent(t)
	h.clock.advance(codeExpiry)
	mustState(t, h.state(t), service.StateFailed, service.ReasonCodeExpired)
	if n := counter.n.Load(); n != 0 {
		t.Fatalf("AuthLost counted %d times for an expired code", n)
	}

	h.clock.advance(codeInterval)
	h.toCodeSent(t)
	if _, err := h.svc.SubmitCode(t.Context(), testCode); err != nil {
		t.Fatal(err)
	}
	h.reply(stepResult{user: testUser})
	mustState(t, h.state(t), service.StateAuthorized, "")
	h.conn.set(service.ConnectionStatus{State: service.ConnectionConnected, AuthLost: true})
	mustState(t, h.state(t), service.StateFailed, service.ReasonAuthLost)
	// Reading the state again does not count the same loss twice.
	h.state(t)
	if n := counter.n.Load(); n != 1 {
		t.Errorf("AuthLost counted %d times, want 1", n)
	}
}
