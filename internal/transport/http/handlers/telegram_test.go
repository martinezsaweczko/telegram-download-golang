package handlers_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/martinezsaweczko/telegram-download-golang/internal/model"
	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
	"github.com/martinezsaweczko/telegram-download-golang/internal/transport/http/handlers"
	"github.com/martinezsaweczko/telegram-download-golang/internal/transport/http/middleware"
)

const (
	secretHash     = "phone-code-hash-SECRET"
	secretCode     = "13579"
	secretPassword = "pa55word-SECRET"
)

// scriptedAuth is a TelegramAuth whose results are set by the test. Every
// call returns at once.
type scriptedAuth struct {
	mu       sync.Mutex
	signInFn func() (service.TelegramUser, error)
}

func (a *scriptedAuth) SendCode(context.Context) (service.SentCode, error) {
	return service.SentCode{Handle: service.NewCodeHandle(secretHash), Delivery: service.CodeDeliveryApp}, nil
}

func (a *scriptedAuth) SignIn(context.Context, service.CodeHandle, string) (service.TelegramUser, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.signInFn != nil {
		return a.signInFn()
	}
	return service.TelegramUser{}, service.ErrPasswordNeeded
}

func (a *scriptedAuth) CheckPassword(context.Context, string) (service.TelegramUser, error) {
	return service.TelegramUser{ID: 99, Username: "owner"}, nil
}

func (a *scriptedAuth) AuthStatus(context.Context) (service.AuthStatus, error) {
	return service.AuthStatus{}, nil
}

type staticConn struct{}

func (staticConn) ConnectionStatus() service.ConnectionStatus {
	return service.ConnectionStatus{State: service.ConnectionConnected}
}

// newLoginRouter serves the Telegram routes of a real LoginService backed by
// scripted Telegram calls, behind a body limit.
func newLoginRouter(t *testing.T, auth service.TelegramAuth) (http.Handler, *service.LoginService) {
	t.Helper()
	svc, err := service.NewLoginService(service.LoginServiceConfig{
		Telegram:     auth,
		Connection:   staticConn{},
		CodeExpiry:   time.Minute,
		CodeInterval: time.Minute,
		MaxAttempts:  3,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Shutdown(context.Background()) })
	router := newTestRouter()
	(&handlers.TelegramHandlerConfig{Log: discardLogger(), Login: svc, BasePath: testBasePath}).NewTelegramHandler().RegisterRoutes(router, markHeader)
	return middleware.BodyLimit(256)(router), svc
}

func do(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

// settle waits for the background step started by the last request by
// polling the status; each poll is an HTTP request, never a sleep.
func settle(t *testing.T, h http.Handler, busy string) model.TelegramStatus {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var st model.TelegramStatus
		rec := do(h, http.MethodGet, testBasePath+"/telegram/status", "")
		if err := json.NewDecoder(rec.Body).Decode(&st); err != nil {
			t.Fatalf("decode status: %v", err)
		}
		if st.LoginState != busy {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("state stuck in %s", busy)
		}
	}
}

func TestTelegramLoginFlowOverHTTP(t *testing.T) {
	h, _ := newLoginRouter(t, &scriptedAuth{})
	var bodies []string
	check := func(rec *httptest.ResponseRecorder, wantStatus int, wantState string) {
		t.Helper()
		bodies = append(bodies, rec.Body.String())
		if rec.Code != wantStatus {
			t.Fatalf("status = %d, want %d (body %s)", rec.Code, wantStatus, rec.Body.String())
		}
		if rec.Header().Get("X-Wrapped") != "yes" {
			t.Error("route not wrapped by the given middleware")
		}
		var st model.TelegramStatus
		if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil || st.LoginState != wantState {
			t.Fatalf("body = %s (err %v), want state %s", rec.Body.String(), err, wantState)
		}
	}

	check(do(h, http.MethodGet, testBasePath+"/telegram/status", ""), http.StatusOK, "unauthorized")
	check(do(h, http.MethodPost, testBasePath+"/telegram/login/code", ""), http.StatusAccepted, "code_requested")
	st := settle(t, h, "code_requested")
	if st.LoginState != "code_sent" || st.CodeDelivery != "app" || st.ExpiresAt == nil || st.RetryAfterSeconds != 60 || st.AttemptsLeft != 3 || st.ConnectionState != "connected" {
		t.Fatalf("after the code request: %+v", st)
	}

	check(do(h, http.MethodPost, testBasePath+"/telegram/login/code/submit", `{"code":"`+secretCode+`"}`), http.StatusAccepted, "signing_in")
	if st := settle(t, h, "signing_in"); st.LoginState != "password_required" {
		t.Fatalf("after the code: %+v", st)
	}
	check(do(h, http.MethodPost, testBasePath+"/telegram/login/password", `{"password":"`+secretPassword+`"}`), http.StatusAccepted, "checking_password")
	st = settle(t, h, "checking_password")
	if st.LoginState != "authorized" || st.User == nil || st.User.ID != 99 || st.User.Username != "owner" {
		t.Fatalf("after the password: %+v", st)
	}
	rec := do(h, http.MethodGet, testBasePath+"/telegram/status", "")
	bodies = append(bodies, rec.Body.String())

	for _, body := range bodies {
		for _, secret := range []string{secretHash, secretCode, secretPassword, "phone"} {
			if strings.Contains(body, secret) {
				t.Errorf("response contains %q: %s", secret, body)
			}
		}
	}
}

func TestTelegramLoginRejectsBadRequests(t *testing.T) {
	h, _ := newLoginRouter(t, &scriptedAuth{signInFn: func() (service.TelegramUser, error) { return service.TelegramUser{}, service.ErrInvalidCode }})
	if rec := do(h, http.MethodPost, testBasePath+"/telegram/login/code", ""); rec.Code != http.StatusAccepted {
		t.Fatalf("code request = %d", rec.Code)
	}
	settle(t, h, "code_requested")

	tests := []struct {
		name       string
		path       string
		body       string
		wantStatus int
	}{
		{name: "malformed JSON", path: "/telegram/login/code/submit", body: `{"code":`, wantStatus: http.StatusBadRequest},
		{name: "unknown field", path: "/telegram/login/code/submit", body: `{"code":"12345","phone":"+34600000000"}`, wantStatus: http.StatusBadRequest},
		{name: "trailing data", path: "/telegram/login/code/submit", body: `{"code":"12345"} {"code":"54321"}`, wantStatus: http.StatusBadRequest},
		{name: "code as number", path: "/telegram/login/code/submit", body: `{"code":12345}`, wantStatus: http.StatusBadRequest},
		{name: "missing code", path: "/telegram/login/code/submit", body: `{}`, wantStatus: http.StatusBadRequest},
		{name: "letters in code", path: "/telegram/login/code/submit", body: `{"code":"12a45"}`, wantStatus: http.StatusBadRequest},
		{name: "code too long", path: "/telegram/login/code/submit", body: `{"code":"123456789"}`, wantStatus: http.StatusBadRequest},
		{name: "oversized body", path: "/telegram/login/code/submit", body: `{"code":"` + strings.Repeat("1", 300) + `"}`, wantStatus: http.StatusRequestEntityTooLarge},
		{name: "empty password", path: "/telegram/login/password", body: `{"password":""}`, wantStatus: http.StatusBadRequest},
		{name: "password before code", path: "/telegram/login/password", body: `{"password":"` + secretPassword + `"}`, wantStatus: http.StatusConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := do(h, http.MethodPost, testBasePath+tt.path, tt.body)
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tt.wantStatus, rec.Body.String())
			}
			var e model.HTTPError
			if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil || e.Message == "" {
				t.Errorf("body = %s, want a model.HTTPError", rec.Body.String())
			}
			for _, secret := range []string{"12345", "12a45", secretPassword, "+34600000000"} {
				if strings.Contains(rec.Body.String(), secret) {
					t.Errorf("error body echoes input %q: %s", secret, rec.Body.String())
				}
			}
		})
	}
	// None of the rejected requests counted as an attempt.
	if st := settle(t, h, ""); st.AttemptsLeft != 3 || st.LoginState != "code_sent" {
		t.Errorf("after bad requests: %+v", st)
	}

	// A wrong code is reported through the status.
	do(h, http.MethodPost, testBasePath+"/telegram/login/code/submit", `{"code":"54321"}`)
	if st := settle(t, h, "signing_in"); st.LastError != "invalid_code" || st.AttemptsLeft != 2 {
		t.Errorf("after a wrong code: %+v", st)
	}

	// A second code request inside the interval is rate limited.
	rec := do(h, http.MethodPost, testBasePath+"/telegram/login/code", "")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "60" {
		t.Errorf("second code request = %d Retry-After %q, want 429 and 60", rec.Code, rec.Header().Get("Retry-After"))
	}
}

// fakeLogin returns a fixed error from every step.
type fakeLogin struct{ err error }

func (f fakeLogin) RequestCode(context.Context) (service.LoginStatus, error) {
	return service.LoginStatus{State: service.StateFailed}, f.err
}

func (f fakeLogin) SubmitCode(context.Context, string) (service.LoginStatus, error) {
	return service.LoginStatus{}, f.err
}

func (f fakeLogin) SubmitPassword(context.Context, string) (service.LoginStatus, error) {
	return service.LoginStatus{}, f.err
}

func (f fakeLogin) Status(context.Context) service.LoginStatus {
	return service.LoginStatus{
		State:      service.StateFailed,
		RetryAfter: 1500 * time.Millisecond,
		FloodWait:  time.Nanosecond,
		Connection: service.ConnectionStatus{State: service.ConnectionDisconnected, Frozen: true},
	}
}

func TestTelegramHandlerMapsErrors(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantRetry  string
		wantMsg    string
	}{
		{name: "rate limited", err: &service.RateLimitError{RetryAfter: 1200 * time.Millisecond}, wantStatus: http.StatusTooManyRequests, wantRetry: "2"},
		{name: "invalid transition", err: &service.TransitionError{Action: "request a login code", State: service.StateAuthorized}, wantStatus: http.StatusConflict, wantMsg: "authorized"},
		{name: "not started", err: service.ErrLoginNotStarted, wantStatus: http.StatusServiceUnavailable},
		{name: "account frozen", err: service.ErrAccountFrozen, wantStatus: http.StatusConflict, wantMsg: "frozen"},
		{name: "unexpected", err: errors.New("database exploded: dsn user:pw@"), wantStatus: http.StatusInternalServerError, wantMsg: "internal server error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := newTestRouter()
			(&handlers.TelegramHandlerConfig{Log: discardLogger(), Login: fakeLogin{err: tt.err}, BasePath: testBasePath}).NewTelegramHandler().RegisterRoutes(router)
			rec := do(router, http.MethodPost, testBasePath+"/telegram/login/code", "")
			if rec.Code != tt.wantStatus || rec.Header().Get("Retry-After") != tt.wantRetry {
				t.Errorf("status = %d Retry-After %q, want %d %q", rec.Code, rec.Header().Get("Retry-After"), tt.wantStatus, tt.wantRetry)
			}
			var e model.HTTPError
			if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil || !strings.Contains(e.Message, tt.wantMsg) {
				t.Errorf("body = %s, want a message containing %q", rec.Body.String(), tt.wantMsg)
			}
			if strings.Contains(rec.Body.String(), "pw@") {
				t.Errorf("internal error details leaked: %s", rec.Body.String())
			}
		})
	}

	router := newTestRouter()
	(&handlers.TelegramHandlerConfig{Log: discardLogger(), Login: fakeLogin{}, BasePath: testBasePath}).NewTelegramHandler().RegisterRoutes(router)
	var st model.TelegramStatus
	rec := do(router, http.MethodGet, testBasePath+"/telegram/status", "")
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.RetryAfterSeconds != 2 || st.FloodWaitSeconds != 1 || st.ConnectionState != "disconnected" || !st.Frozen || st.User != nil || st.ExpiresAt != nil {
		t.Errorf("status = %+v", st)
	}
	if rec := do(router, http.MethodDelete, testBasePath+"/telegram/status", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("DELETE status = %d, want 405", rec.Code)
	}
}
