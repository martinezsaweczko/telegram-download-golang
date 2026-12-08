package app_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	metricnoop "go.opentelemetry.io/otel/metric/noop"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/martinezsaweczko/telegram-download-golang/internal/app"
	"github.com/martinezsaweczko/telegram-download-golang/internal/config"
	"github.com/martinezsaweczko/telegram-download-golang/internal/observability"
	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
	"github.com/martinezsaweczko/telegram-download-golang/internal/transport/http/server"
)

// syncBuffer is a bytes.Buffer safe for the server's concurrent log writes.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// authDisabledConfig returns a test configuration with authentication
// disabled and no JWT keys at all.
func authDisabledConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := testConfig(t)
	cfg.Auth.Disabled = true
	cfg.JWT = config.JWTConfig{Issuer: config.DefaultJWTIssuer, TokenTTL: config.DefaultJWTTokenTTL}
	return cfg
}

// startAppLogging runs the app like startApp, logging into the returned buffer.
func startAppLogging(t *testing.T, cfg *config.Config, tg *fakeTelegram) (string, *syncBuffer) {
	t.Helper()
	logs := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	srv := (&server.HTTPServerConfig{Address: "127.0.0.1", Port: 0, ReadHeaderTimeout: time.Second, Log: log}).New()
	a := tg.installEmptyCatalog(tg.install(app.NewApp(cfg).WithServer(srv).WithLog(log).
		WithObservability(&observability.ObservabilityInst{Trace: tracenoop.NewTracerProvider(), MeterProvider: metricnoop.NewMeterProvider()}).
		WithBasePath("/api/v1")))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run() error = %v", err)
		}
	})
	waitStarted(t, a, done)
	return "http://" + srv.Addr().String(), logs
}

const authDisabledWarning = "Authentication disabled"

func TestProtectedRoutesFollowAuthSetting(t *testing.T) {
	routes := []string{
		"/api/v1/dummyBusinessLogic", "/api/v1/telegram/status", "/api/v1/telegram/dialogs",
		"/api/v1/channels", "/api/v1/jobs", "/api/v1/documents",
	}
	tests := []struct {
		name        string
		cfg         func(*testing.T) *config.Config
		wantStatus  int
		wantWarning bool
	}{
		{name: "auth enabled needs a token", cfg: testConfig, wantStatus: http.StatusUnauthorized},
		{name: "auth disabled serves without a token", cfg: authDisabledConfig, wantStatus: http.StatusOK, wantWarning: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tg := newFakeTelegram()
			tg.client.status = service.AuthStatus{Authorized: true, User: service.TelegramUser{ID: 5, Username: "owner"}}
			base, logs := startAppLogging(t, tt.cfg(t), tg)
			for _, route := range routes {
				if status, _ := get(t, base+route); status != tt.wantStatus {
					t.Errorf("GET %s without a token = %d, want %d", route, status, tt.wantStatus)
				}
			}
			// The token endpoint never exists without the dev flag.
			if status, _ := get(t, base+"/api/v1/token"); status != http.StatusNotFound {
				t.Errorf("GET /api/v1/token = %d, want 404", status)
			}

			out := logs.String()
			var warning string
			for line := range strings.SplitSeq(out, "\n") {
				if strings.Contains(line, authDisabledWarning) {
					warning = line
				}
			}
			if !tt.wantWarning {
				if warning != "" {
					t.Errorf("auth-disabled warning logged with auth enabled: %s", warning)
				}
				return
			}
			if warning == "" {
				t.Fatalf("no auth-disabled warning logged:\n%s", out)
			}
			for _, want := range []string{"level=WARN", "anyone", "internal network"} {
				if !strings.Contains(warning, want) {
					t.Errorf("warning %q lacks %q", warning, want)
				}
			}
		})
	}
}

func TestRunRejectsAuthDisabledWithDevTokenEndpoint(t *testing.T) {
	cfg := authDisabledConfig(t)
	cfg.JWT.DevTokenEndpoint = true
	tg := newFakeTelegram()
	log := slog.New(slog.DiscardHandler)
	srv := (&server.HTTPServerConfig{Address: "127.0.0.1", ReadHeaderTimeout: time.Second, Log: log}).New()
	a := tg.installEmptyCatalog(tg.install(app.NewApp(cfg).WithServer(srv).WithLog(log).
		WithObservability(&observability.ObservabilityInst{Trace: tracenoop.NewTracerProvider(), MeterProvider: metricnoop.NewMeterProvider()}).
		WithBasePath("/api/v1")))

	err := a.Run(context.Background())
	if !errors.Is(err, config.ErrAuthDisabledWithDevToken) {
		t.Fatalf("Run() error = %v, want it to reject the dev token endpoint", err)
	}
	select {
	case <-a.Started():
		t.Error("app served with an invalid authentication configuration")
	default:
	}
}
