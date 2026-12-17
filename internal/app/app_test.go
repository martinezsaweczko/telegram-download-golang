package app_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/martinezsaweczko/telegram-download-golang/internal/app"
	"github.com/martinezsaweczko/telegram-download-golang/internal/config"
	"github.com/martinezsaweczko/telegram-download-golang/internal/observability"
	"github.com/martinezsaweczko/telegram-download-golang/internal/transport/http/server"
)

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return &config.Config{
		Server: config.ServerConfig{
			Address:           "127.0.0.1",
			ReadHeaderTimeout: time.Second,
			ShutdownTimeout:   5 * time.Second,
			MaxBodyBytes:      1 << 10,
		},
		Log:           config.LogConfig{Level: "info", FilePath: config.LogStdout},
		Observability: config.ObservabilityConfig{ServiceName: "test"},
		JWT: config.JWTConfig{
			PrivateKey: key,
			PublicKey:  &key.PublicKey,
			Issuer:     "test",
			TokenTTL:   time.Minute,
		},
		Telegram: config.TelegramConfig{
			StartTimeout:      time.Second,
			LoginCodeExpiry:   time.Minute,
			LoginCodeInterval: time.Minute,
			LoginMaxAttempts:  3,
		},
	}
}

// get issues a GET request, closes the body and returns the status code and
// response headers.
func get(t *testing.T, url string) (int, http.Header) {
	t.Helper()
	// Redirects are returned, not followed, so tests see the redirect itself.
	client := &http.Client{
		Timeout:       2 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode, resp.Header
}

func TestRunServesProbesAndShutsDownOnCancel(t *testing.T) {
	cfg := testConfig(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := (&server.HTTPServerConfig{Address: "127.0.0.1", Port: 0, ReadHeaderTimeout: time.Second, Log: log}).New()
	tp := sdktrace.NewTracerProvider()
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

	a := newFakeTelegram().install(app.NewApp(cfg).
		WithServer(srv).
		WithLog(log).
		WithObservability(&observability.ObservabilityInst{Trace: tp, MeterProvider: metricnoop.NewMeterProvider()}).
		WithBasePath("/api/v1"))

	if a.Ready() {
		t.Fatal("Ready() = true before Run")
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()

	waitStarted(t, a, done)

	base := "http://" + srv.Addr().String()
	for _, path := range []string{"/livez", "/readyz", "/api/v1/health"} {
		status, header := get(t, base+path)
		if status != http.StatusOK {
			t.Errorf("GET %s status = %d, want 200", path, status)
		}
		if header.Get("X-Request-ID") == "" {
			t.Errorf("GET %s has no X-Request-ID: global middleware not applied", path)
		}
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run() error = %v, want nil after cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run() did not return after cancellation")
	}
	if a.Ready() {
		t.Error("Ready() = true after shutdown")
	}
}

// startApp runs the app on an ephemeral port until the test ends and
// returns its base URL.
func startApp(t *testing.T, cfg *config.Config, obs *observability.ObservabilityInst) string {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := (&server.HTTPServerConfig{Address: "127.0.0.1", Port: 0, ReadHeaderTimeout: time.Second, Log: log}).New()
	a := newFakeTelegram().install(app.NewApp(cfg).WithServer(srv).WithLog(log).WithObservability(obs).WithBasePath("/api/v1"))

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
	return "http://" + srv.Addr().String()
}

// waitStarted waits until the app serves, failing if Run returns first.
func waitStarted(t *testing.T, a *app.App, done chan error) {
	t.Helper()
	select {
	case <-a.Started():
	case err := <-done:
		done <- err // for the cleanup that waits for Run
		t.Fatalf("Run() returned before serving: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("app did not become ready")
	}
}

func TestRunInstrumentsRequests(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		_ = mp.Shutdown(context.Background())
	})
	base := startApp(t, testConfig(t), &observability.ObservabilityInst{Trace: tp, MeterProvider: mp, Propagator: propagation.TraceContext{}})

	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	req, err := http.NewRequest(http.MethodGet, base+"/api/v1/version", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("traceparent", "00-"+traceID+"-00f067aa0ba902b7-01")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET version: %v", err)
	}
	_ = resp.Body.Close()
	get(t, base+"/livez")

	var server sdktrace.ReadOnlySpan
	for _, s := range recorder.Ended() {
		if s.Name() == "GET /livez" {
			t.Error("probe /livez was traced, want it excluded")
		}
		if s.Name() == "GET /api/v1/version" {
			server = s
		}
	}
	if server == nil {
		t.Fatalf("no server span named after the route; spans = %d", len(recorder.Ended()))
	}
	if got := server.SpanContext().TraceID().String(); got != traceID {
		t.Errorf("server span trace ID = %s, want propagated %s", got, traceID)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("collect: %v", err)
	}
	routes := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if sum, ok := m.Data.(metricdata.Sum[int64]); ok && m.Name == "http.server.requests" {
				for _, dp := range sum.DataPoints {
					route, _ := dp.Attributes.Value("http.route")
					routes[route.AsString()] += dp.Value
				}
			}
		}
	}
	for _, route := range []string{"/api/v1/version", "/livez"} {
		if routes[route] != 1 {
			t.Errorf("http.server.requests{http.route=%q} = %d, want 1 (all routes: %v)", route, routes[route], routes)
		}
	}
}

func TestRunServesMetricsOnlyWithHandler(t *testing.T) {
	metrics := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})
	tests := []struct {
		name       string
		handler    http.Handler
		wantStatus int
	}{
		{name: "handler provided", handler: metrics, wantStatus: http.StatusTeapot},
		{name: "no handler leaves the path unregistered", wantStatus: http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig(t)
			cfg.Observability.MetricsPath = "/metrics"
			base := startApp(t, cfg, &observability.ObservabilityInst{
				Trace:          tracenoop.NewTracerProvider(),
				MeterProvider:  metricnoop.NewMeterProvider(),
				MetricsHandler: tt.handler,
			})
			if status, _ := get(t, base+"/metrics"); status != tt.wantStatus {
				t.Errorf("GET /metrics status = %d, want %d", status, tt.wantStatus)
			}
		})
	}
}

// TestRunServesMetricsOnItsOwnListener checks that with a metrics server
// the metrics path is served there only, and that the metrics listener
// serves nothing else.
func TestRunServesMetricsOnItsOwnListener(t *testing.T) {
	cfg := testConfig(t)
	cfg.Observability.MetricsPath = "/metrics"
	log := slog.New(slog.DiscardHandler)
	srv := (&server.HTTPServerConfig{Address: "127.0.0.1", ReadHeaderTimeout: time.Second, Log: log}).New()
	metricsSrv := (&server.HTTPServerConfig{Address: "127.0.0.1", ReadHeaderTimeout: time.Second, Log: log}).New()
	a := newFakeTelegram().install(app.NewApp(cfg).WithServer(srv).WithMetricsServer(metricsSrv).WithLog(log).
		WithObservability(&observability.ObservabilityInst{
			Trace:         tracenoop.NewTracerProvider(),
			MeterProvider: metricnoop.NewMeterProvider(),
			MetricsHandler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusTeapot)
			}),
		}).WithBasePath("/api/v1"))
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
	api := "http://" + srv.Addr().String()
	metrics := "http://" + metricsSrv.Addr().String()

	tests := []struct {
		name, url    string
		wantStatus   int
		wantLocation string
	}{
		{"metrics on the metrics listener", metrics + "/metrics", http.StatusTeapot, ""},
		{"no metrics on the API listener", api + "/metrics", http.StatusNotFound, ""},
		{"API still on the API listener", api + "/livez", http.StatusOK, ""},
		{"no probe on the metrics listener", metrics + "/livez", http.StatusNotFound, ""},
		{"no API route on the metrics listener", metrics + "/api/v1/version", http.StatusNotFound, ""},
		{"no Telegram route on the metrics listener", metrics + "/api/v1/telegram/status", http.StatusNotFound, ""},
		{"no swagger on the metrics listener", metrics + "/swagger/index.html", http.StatusNotFound, ""},
		{"root redirects to swagger on the API listener", api + "/", http.StatusFound, "/swagger/index.html"},
		{"no root redirect on the metrics listener", metrics + "/", http.StatusNotFound, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, header := get(t, tt.url)
			if status != tt.wantStatus {
				t.Errorf("GET %s = %d, want %d", tt.url, status, tt.wantStatus)
			}
			if got := header.Get("Location"); got != tt.wantLocation {
				t.Errorf("GET %s Location = %q, want %q", tt.url, got, tt.wantLocation)
			}
		})
	}
}

func TestRunRequiresDependencies(t *testing.T) {
	if err := app.NewApp(testConfig(t)).Run(context.Background()); err == nil {
		t.Fatal("Run() without server = nil error, want error")
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := (&server.HTTPServerConfig{Address: "127.0.0.1", ReadHeaderTimeout: time.Second, Log: log}).New()
	obs := &observability.ObservabilityInst{Trace: tracenoop.NewTracerProvider(), MeterProvider: metricnoop.NewMeterProvider()}
	base := func() *app.App { return app.NewApp(testConfig(t)).WithServer(srv).WithLog(log).WithObservability(obs) }
	if err := base().WithTelegram(func(app.InstanceLock) (app.TelegramClient, error) { return nil, nil }).Run(context.Background()); err == nil {
		t.Error("Run() without an instance lock = nil error, want error")
	}
	if err := base().WithInstanceLock(func(context.Context) (app.InstanceLock, error) { return nil, nil }).Run(context.Background()); err == nil {
		t.Error("Run() without a Telegram factory = nil error, want error")
	}
}
