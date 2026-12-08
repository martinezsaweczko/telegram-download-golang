package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/martinezsaweczko/telegram-download-golang/internal/app"
	"github.com/martinezsaweczko/telegram-download-golang/internal/config"
	"github.com/martinezsaweczko/telegram-download-golang/internal/model"
	"github.com/martinezsaweczko/telegram-download-golang/internal/observability"
	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
	"github.com/martinezsaweczko/telegram-download-golang/internal/transport/http/server"
	"github.com/martinezsaweczko/telegram-download-golang/internal/worker"
)

// recordingServer records when HTTP starts and stops.
type recordingServer struct {
	*server.HTTPServer
	ev *events
	// name prefixes the events; empty means "http".
	name string
	// stopHook runs at the start of Stop, as during a slow drain.
	stopHook func()
}

func (s *recordingServer) Start() error {
	s.ev.add(s.prefix() + ".start")
	return s.HTTPServer.Start()
}

func (s *recordingServer) Stop(ctx context.Context) error {
	s.ev.add(s.prefix() + ".stop")
	if s.stopHook != nil {
		s.stopHook()
	}
	return s.HTTPServer.Stop(ctx)
}

func (s *recordingServer) prefix() string {
	if s.name == "" {
		return "http"
	}
	return s.name
}

type lifecycle struct {
	app  *app.App
	srv  *recordingServer
	tg   *fakeTelegram
	cfg  *config.Config
	done chan error
	stop context.CancelFunc
}

// runLifecycle runs an app with fakes until the test cancels it or it
// returns on its own.
func runLifecycle(t *testing.T, tg *fakeTelegram) *lifecycle {
	t.Helper()
	return runLifecycleWith(t, tg, nil)
}

func runLifecycleWith(t *testing.T, tg *fakeTelegram, setup func(*recordingServer)) *lifecycle {
	t.Helper()
	return runLifecycleWithWorker(t, tg, setup, nil)
}

func runLifecycleWithWorker(t *testing.T, tg *fakeTelegram, setup func(*recordingServer), worker *fakeWorker, extra ...func(*app.App) *app.App) *lifecycle {
	t.Helper()
	cfg := testConfig(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := &recordingServer{
		HTTPServer: (&server.HTTPServerConfig{Address: "127.0.0.1", ReadHeaderTimeout: time.Second, Log: log}).New(),
		ev:         tg.ev,
	}
	if setup != nil {
		setup(srv)
	}
	a := tg.install(app.NewApp(cfg).
		WithServer(srv).
		WithLog(log).
		WithObservability(&observability.ObservabilityInst{Trace: tracenoop.NewTracerProvider(), MeterProvider: metricnoop.NewMeterProvider()}).
		WithBasePath("/api/v1"))
	if worker != nil {
		a = tg.installWorker(a, worker)
	}
	for _, f := range extra {
		a = f(a)
	}
	ctx, cancel := context.WithCancel(context.Background())
	l := &lifecycle{app: a, srv: srv, tg: tg, cfg: cfg, done: make(chan error, 1), stop: cancel}
	go func() { l.done <- a.Run(ctx) }()
	t.Cleanup(cancel)
	return l
}

func (l *lifecycle) waitReady(t *testing.T) {
	t.Helper()
	waitStarted(t, l.app, l.done)
}

// waitStopped fails unless the client is stopped within a short time.
func waitStopped(t *testing.T, c *fakeClient, when string) {
	t.Helper()
	select {
	case <-c.stopped():
	case <-time.After(2 * time.Second):
		t.Fatalf("client not stopped promptly after the lock was lost %s", when)
	}
}

func (l *lifecycle) wait(t *testing.T) error {
	t.Helper()
	select {
	case err := <-l.done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Run() did not return")
		return nil
	}
}

func TestRunStartsAndStopsInOrder(t *testing.T) {
	l := runLifecycle(t, newFakeTelegram())
	l.waitReady(t)
	l.stop()
	if err := l.wait(t); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	want := []string{
		"lock.acquire", "telegram.new", "telegram.start", "telegram.auth_status", "http.start",
		"http.stop", "telegram.shutdown", "lock.release",
	}
	if got := l.tg.ev.get(); !reflect.DeepEqual(got, want) {
		t.Errorf("lifecycle = %v\nwant        %v", got, want)
	}
}

func TestRunStartsAndStopsTheMetricsListenerBesideHTTP(t *testing.T) {
	tg := newFakeTelegram()
	log := slog.New(slog.DiscardHandler)
	metricsSrv := &recordingServer{
		HTTPServer: (&server.HTTPServerConfig{Address: "127.0.0.1", ReadHeaderTimeout: time.Second, Log: log}).New(),
		ev:         tg.ev,
		name:       "metrics",
	}
	l := runLifecycleWithWorker(t, tg, nil, nil, func(a *app.App) *app.App { return a.WithMetricsServer(metricsSrv) })
	l.waitReady(t)
	l.stop()
	if err := l.wait(t); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	want := []string{
		"lock.acquire", "telegram.new", "telegram.start", "telegram.auth_status", "metrics.start", "http.start",
		"http.stop", "metrics.stop", "telegram.shutdown", "lock.release",
	}
	if got := tg.ev.get(); !reflect.DeepEqual(got, want) {
		t.Errorf("lifecycle = %v\nwant        %v", got, want)
	}
}

func TestRunStartsTheWorkerAfterLoginAndStopsItBeforeTheClient(t *testing.T) {
	tg := newFakeTelegram()
	worker := &fakeWorker{ev: tg.ev}
	l := runLifecycleWithWorker(t, tg, nil, worker)
	l.waitReady(t)
	l.stop()
	if err := l.wait(t); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	want := []string{
		"lock.acquire", "telegram.new", "telegram.start", "telegram.auth_status", "downloads.new", "downloads.start", "http.start",
		"http.stop", "downloads.shutdown", "telegram.shutdown", "lock.release",
	}
	if got := tg.ev.get(); !reflect.DeepEqual(got, want) {
		t.Errorf("lifecycle = %v\nwant        %v", got, want)
	}
	if worker.lock != app.InstanceLock(tg.lock) || worker.login == nil {
		t.Error("the worker factory did not get the lock and the login service")
	}
}

func TestRunStartsTheBackfillAfterTheWorkerAndStopsItFirst(t *testing.T) {
	tg := newFakeTelegram()
	worker := &fakeWorker{ev: tg.ev}
	backfill := &fakeBackfill{ev: tg.ev}
	var gotDownloads app.DownloadWorker
	l := runLifecycleWithWorker(t, tg, nil, worker, func(a *app.App) *app.App { return tg.installCatalog(a, backfill, &gotDownloads) })
	l.waitReady(t)
	l.stop()
	if err := l.wait(t); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	want := []string{
		"lock.acquire", "telegram.new", "telegram.start", "telegram.auth_status", "downloads.new", "downloads.start",
		"catalog.new", "backfill.start", "http.start",
		"http.stop", "backfill.shutdown", "downloads.shutdown", "telegram.shutdown", "lock.release",
	}
	if got := tg.ev.get(); !reflect.DeepEqual(got, want) {
		t.Errorf("lifecycle = %v\nwant        %v", got, want)
	}
	if gotDownloads != app.DownloadWorker(worker) {
		t.Error("the catalog factory did not get the download worker")
	}
}

func TestRunFailsWhenTheBackfillCannotStart(t *testing.T) {
	tg := newFakeTelegram()
	backfill := &fakeBackfill{ev: tg.ev, startErr: errors.New("jobs table missing")}
	var gotDownloads app.DownloadWorker
	l := runLifecycleWithWorker(t, tg, nil, nil, func(a *app.App) *app.App { return tg.installCatalog(a, backfill, &gotDownloads) })
	err := l.wait(t)
	if err == nil || !strings.Contains(err.Error(), "jobs table missing") {
		t.Fatalf("Run() error = %v", err)
	}
	want := []string{
		"lock.acquire", "telegram.new", "telegram.start", "telegram.auth_status", "catalog.new", "backfill.start",
		"telegram.shutdown", "lock.release",
	}
	if got := tg.ev.get(); !reflect.DeepEqual(got, want) {
		t.Errorf("lifecycle = %v\nwant        %v", got, want)
	}
	if gotDownloads != nil {
		t.Errorf("downloads = %v without a download worker, want nil", gotDownloads)
	}
}

func TestRunFailsWhenTheWorkerCannotStart(t *testing.T) {
	tg := newFakeTelegram()
	worker := &fakeWorker{ev: tg.ev, startErr: errors.New("storage marker missing")}
	l := runLifecycleWithWorker(t, tg, nil, worker)
	err := l.wait(t)
	if err == nil || !strings.Contains(err.Error(), "storage marker missing") {
		t.Fatalf("Run() error = %v", err)
	}
	want := []string{
		"lock.acquire", "telegram.new", "telegram.start", "telegram.auth_status", "downloads.new", "downloads.start",
		"telegram.shutdown", "lock.release",
	}
	if got := tg.ev.get(); !reflect.DeepEqual(got, want) {
		t.Errorf("lifecycle = %v\nwant        %v", got, want)
	}
}

func TestRunWithLockHeldElsewhereNeverConnects(t *testing.T) {
	tg := newFakeTelegram()
	held := errors.New("instance lock is held by another session")
	tg.lockErr = held
	l := runLifecycle(t, tg)
	err := l.wait(t)
	if !errors.Is(err, held) {
		t.Fatalf("Run() error = %v, want the lock error", err)
	}
	if got := tg.ev.get(); !reflect.DeepEqual(got, []string{"lock.acquire"}) {
		t.Errorf("lifecycle = %v, want only the lock attempt: no Telegram client, no HTTP", got)
	}
	if tg.factories != 0 {
		t.Errorf("Telegram factory called %d times", tg.factories)
	}
}

func TestRunStopsTheClientWhenTheLockIsLost(t *testing.T) {
	tg := newFakeTelegram()
	l := runLifecycle(t, tg)
	l.waitReady(t)
	tg.lock.lose()
	waitStopped(t, tg.client, "while serving")

	err := l.wait(t)
	if !errors.Is(err, app.ErrInstanceLockLost) {
		t.Fatalf("Run() error = %v, want ErrInstanceLockLost", err)
	}
	got := tg.ev.get()
	want := []string{
		"lock.acquire", "telegram.new", "telegram.start", "telegram.auth_status", "http.start",
		"telegram.stop", "telegram.shutdown", "http.stop", "lock.release",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("lifecycle = %v\nwant        %v (client stopped and shut down first)", got, want)
	}
	tg.client.mu.Lock()
	deadline := tg.client.shutdownDeadline
	tg.client.mu.Unlock()
	if left := time.Until(deadline); deadline.IsZero() || left > 5*time.Second {
		t.Errorf("client shutdown after the loss has %v left, want at most 5s", left)
	}
	if l.app.Ready() {
		t.Error("still ready after the lock was lost")
	}
}

func TestRunAbortsStartupWhenTheLockIsLost(t *testing.T) {
	tg := newFakeTelegram()
	tg.client.startHook = func(ctx context.Context) error {
		tg.lock.lose()
		<-ctx.Done() // the startup context is cancelled by the loss
		return ctx.Err()
	}
	l := runLifecycle(t, tg)
	err := l.wait(t)
	if !errors.Is(err, app.ErrInstanceLockLost) || !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want ErrInstanceLockLost and the cancelled start", err)
	}
	waitStopped(t, tg.client, "during the client start")
	want := []string{"lock.acquire", "telegram.new", "telegram.start", "telegram.stop", "telegram.shutdown", "lock.release"}
	if got := tg.ev.get(); !reflect.DeepEqual(got, want) {
		t.Errorf("lifecycle = %v\nwant        %v", got, want)
	}
}

func TestRunAbortsStartupWhenTheLockIsLostDuringTheLoginCheck(t *testing.T) {
	tg := newFakeTelegram()
	tg.client.authHook = func(context.Context) {
		tg.lock.lose()
		<-tg.client.stopped() // the watcher stops the client
	}
	l := runLifecycle(t, tg)
	err := l.wait(t)
	if !errors.Is(err, app.ErrInstanceLockLost) {
		t.Fatalf("Run() error = %v, want ErrInstanceLockLost", err)
	}
	for _, e := range tg.ev.get() {
		if e == "http.start" {
			t.Error("HTTP started after the lock was lost")
		}
	}
	if l.app.Ready() {
		t.Error("ready after the lock was lost")
	}
}

func TestRunStopsTheClientWhenTheLockIsLostDuringShutdown(t *testing.T) {
	tg := newFakeTelegram()
	l := runLifecycleWith(t, tg, func(srv *recordingServer) {
		// A slow HTTP drain: the lock is lost while requests finish.
		srv.stopHook = func() {
			tg.lock.lose()
			waitStopped(t, tg.client, "during the HTTP drain")
		}
	})
	l.waitReady(t)
	l.stop()
	err := l.wait(t)
	if !errors.Is(err, app.ErrInstanceLockLost) {
		t.Fatalf("Run() error = %v, want ErrInstanceLockLost", err)
	}
	want := []string{
		"lock.acquire", "telegram.new", "telegram.start", "telegram.auth_status", "http.start",
		"http.stop", "telegram.stop", "telegram.shutdown", "lock.release",
	}
	if got := tg.ev.get(); !reflect.DeepEqual(got, want) {
		t.Errorf("lifecycle = %v\nwant        %v", got, want)
	}
}

func TestRunFailsWhenTheClientCannotStart(t *testing.T) {
	tg := newFakeTelegram()
	tg.client.startErr = errors.New("dial tcp: connection refused")
	l := runLifecycle(t, tg)
	err := l.wait(t)
	if !errors.Is(err, tg.client.startErr) {
		t.Fatalf("Run() error = %v, want the start error", err)
	}
	want := []string{"lock.acquire", "telegram.new", "telegram.start", "telegram.shutdown", "lock.release"}
	if got := tg.ev.get(); !reflect.DeepEqual(got, want) {
		t.Errorf("lifecycle = %v, want %v", got, want)
	}
}

func TestRunReturnsWhenTheClientStops(t *testing.T) {
	tg := newFakeTelegram()
	l := runLifecycle(t, tg)
	l.waitReady(t)
	fatal := errors.New("permanent connection error")
	tg.client.finish(fatal)
	err := l.wait(t)
	if !errors.Is(err, fatal) {
		t.Fatalf("Run() error = %v, want the client's error", err)
	}
}

func TestTelegramRoutesNeedATokenAndReportTheStoredSession(t *testing.T) {
	tg := newFakeTelegram()
	tg.client.status = service.AuthStatus{Authorized: true, User: service.TelegramUser{ID: 5, Username: "owner"}}
	l := runLifecycle(t, tg)
	l.waitReady(t)
	base := "http://" + l.srv.Addr().String() + "/api/v1"

	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/telegram/status"},
		{http.MethodPost, "/telegram/login/code"},
		{http.MethodPost, "/telegram/login/code/submit"},
		{http.MethodPost, "/telegram/login/password"},
	} {
		req, _ := http.NewRequest(route.method, base+route.path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s without a token = %d, want 401", route.method, route.path, resp.StatusCode)
		}
	}

	jwt, err := service.NewJWTService(service.JWTServiceConfig{
		PrivateKey: l.cfg.JWT.PrivateKey, PublicKey: l.cfg.JWT.PublicKey,
		Issuer: l.cfg.JWT.Issuer, TTL: time.Minute, Log: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	token, err := jwt.GenerateToken("tester")
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodGet, base+"/telegram/status", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var st model.TelegramStatus
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || st.LoginState != "authorized" || st.User == nil || st.User.ID != 5 {
		t.Errorf("status = %d %+v, want 200 authorized as user 5", resp.StatusCode, st)
	}

	// Readiness does not depend on Telegram.
	if status, _ := get(t, "http://"+l.srv.Addr().String()+"/readyz"); status != http.StatusOK {
		t.Errorf("/readyz = %d, want 200", status)
	}
}

func TestReadinessDoesNotNeedTelegramLogin(t *testing.T) {
	tg := newFakeTelegram() // unauthorized session
	l := runLifecycle(t, tg)
	l.waitReady(t)
	if status, _ := get(t, "http://"+l.srv.Addr().String()+"/readyz"); status != http.StatusOK {
		t.Errorf("/readyz of a logged-out service = %d, want 200", status)
	}
}

func TestRunUsesTheInjectedShutdownDeadline(t *testing.T) {
	tg := newFakeTelegram()
	cfg := testConfig(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := (&server.HTTPServerConfig{Address: "127.0.0.1", ReadHeaderTimeout: time.Second, Log: log}).New()
	var gotDeadline time.Time
	lock := &deadlineLock{fakeLock: tg.lock, got: &gotDeadline}
	want := time.Now().Add(42 * time.Second)
	a := tg.install(app.NewApp(cfg).WithServer(srv).WithLog(log).
		WithObservability(&observability.ObservabilityInst{Trace: tracenoop.NewTracerProvider(), MeterProvider: metricnoop.NewMeterProvider()}).
		WithShutdownDeadline(func() time.Time { return want })).
		WithInstanceLock(func(context.Context) (app.InstanceLock, error) { return lock, nil })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	waitStarted(t, a, done)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !gotDeadline.Equal(want) {
		t.Errorf("lock released with deadline %v, want the injected %v", gotDeadline, want)
	}
}

type deadlineLock struct {
	*fakeLock
	got *time.Time
}

func (l *deadlineLock) Release(ctx context.Context) error {
	*l.got, _ = ctx.Deadline()
	return l.fakeLock.Release(ctx)
}

// eventIndex returns the position of name in events, or -1.
func eventIndex(events []string, name string) int {
	for i, e := range events {
		if e == name {
			return i
		}
	}
	return -1
}

func TestRunStartsTheWatchAfterTheBackfillAndStopsItBeforeTheClient(t *testing.T) {
	tg := newFakeTelegram()
	tg.client.status = service.AuthStatus{Authorized: true, User: service.TelegramUser{ID: 5}}
	downloads := &fakeWorker{ev: tg.ev}
	backfill := &fakeBackfill{ev: tg.ev}
	var watch *worker.Watch
	l := runLifecycleWithWorker(t, tg, nil, downloads, func(a *app.App) *app.App {
		return tg.installWatchCatalog(a, backfill, tg.lock.Lost(), &watch)
	})
	l.waitReady(t)
	if id := <-tg.client.watching; id != 5 {
		t.Fatalf("update manager runs for user %d, want 5", id)
	}
	l.stop()
	if err := l.wait(t); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	<-watch.Done()
	got := tg.ev.get()
	start := []string{
		"lock.acquire", "telegram.new", "telegram.start", "telegram.auth_status", "downloads.new", "downloads.start",
		"catalog.new", "backfill.start", "watch.start",
	}
	if !reflect.DeepEqual(got[:len(start)], start) {
		t.Errorf("startup = %v\nwant      %v", got[:len(start)], start)
	}
	// The watch is shut down with intake, after HTTP and before the
	// backfill, the downloads and the client. Its update manager runs under
	// the run context, so it may stop even earlier, as soon as shutdown
	// begins; it always stops before the client.
	order := []string{"http.stop", "watch.shutdown", "backfill.shutdown", "downloads.shutdown", "telegram.shutdown", "lock.release"}
	last := -1
	for _, e := range order {
		i := eventIndex(got, e)
		if i <= last {
			t.Fatalf("lifecycle = %v: %s out of order, want %v", got, e, order)
		}
		last = i
	}
	if i := eventIndex(got, "updates.stop"); i < 0 || i > eventIndex(got, "backfill.shutdown") {
		t.Errorf("lifecycle = %v: the update manager stopped after the watch's shutdown returned", got)
	}
}

func TestRunStopsTheWatchWhenTheLockIsLost(t *testing.T) {
	tg := newFakeTelegram()
	tg.client.status = service.AuthStatus{Authorized: true, User: service.TelegramUser{ID: 5}}
	var watch *worker.Watch
	l := runLifecycleWithWorker(t, tg, nil, nil, func(a *app.App) *app.App {
		return tg.installWatchCatalog(a, &fakeBackfill{ev: tg.ev}, tg.lock.Lost(), &watch)
	})
	l.waitReady(t)
	<-tg.client.watching
	tg.lock.lose()
	// The watch stops on the fence by itself, without waiting for the
	// shutdown, and the client is stopped at once.
	<-watch.Done()
	waitStopped(t, tg.client, "while watching")
	if err := l.wait(t); !errors.Is(err, app.ErrInstanceLockLost) {
		t.Fatalf("Run() error = %v, want ErrInstanceLockLost", err)
	}
	got := tg.ev.get()
	if eventIndex(got, "updates.stop") < 0 || eventIndex(got, "telegram.stop") > eventIndex(got, "telegram.shutdown") {
		t.Errorf("lifecycle = %v", got)
	}
	if n := strings.Count(strings.Join(got, ","), "updates.run"); n != 1 {
		t.Errorf("update manager started %d times, want 1 (never after the loss)", n)
	}
}

func TestRunWatchWaitsForALogin(t *testing.T) {
	tg := newFakeTelegram() // unauthorized session
	var watch *worker.Watch
	l := runLifecycleWithWorker(t, tg, nil, nil, func(a *app.App) *app.App {
		return tg.installWatchCatalog(a, &fakeBackfill{ev: tg.ev}, tg.lock.Lost(), &watch)
	})
	l.waitReady(t)
	l.stop()
	if err := l.wait(t); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	<-watch.Done()
	if got := tg.ev.get(); eventIndex(got, "updates.run") >= 0 {
		t.Errorf("update manager ran while logged out: %v", got)
	}
}

func TestRunObservesTheLockAndTheLogin(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	metrics, err := observability.NewMetrics(observability.MetricsConfig{MeterProvider: mp})
	if err != nil {
		t.Fatal(err)
	}
	l := runLifecycleWithWorker(t, newFakeTelegram(), nil, nil, func(a *app.App) *app.App {
		return a.WithObservability(&observability.ObservabilityInst{Trace: tracenoop.NewTracerProvider(), MeterProvider: mp, Metrics: metrics})
	})
	l.waitReady(t)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatal(err)
	}
	gauges := map[string][]metricdata.DataPoint[int64]{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if g, ok := m.Data.(metricdata.Gauge[int64]); ok {
				gauges[m.Name] = g.DataPoints
			}
		}
	}
	if p := gauges["tgdl.instance_lock.held"]; len(p) != 1 || p[0].Value != 1 {
		t.Errorf("instance lock held = %+v, want 1", p)
	}
	var current int64
	for _, p := range gauges["tgdl.telegram.login_state"] {
		current += p.Value
	}
	if current != 1 {
		t.Errorf("login states marked current = %d, want exactly 1 (%+v)", current, gauges["tgdl.telegram.login_state"])
	}

	l.stop()
	if err := l.wait(t); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
}

// blockingCounter blocks every count until its context ends, and reports
// that it was cancelled.
type blockingCounter struct {
	entered   chan struct{}
	cancelled chan struct{}
}

func (b blockingCounter) CountDocumentsByStatus(ctx context.Context) (map[string]int64, error) {
	b.entered <- struct{}{}
	<-ctx.Done()
	close(b.cancelled)
	return nil, ctx.Err()
}

// TestRunRefreshesMetricsUntilShutdown checks that Run starts the metrics
// refresher, and that its shutdown cancels a stalled refresh and waits for
// it before Run returns.
func TestRunRefreshesMetricsUntilShutdown(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	metrics, err := observability.NewMetrics(observability.MetricsConfig{MeterProvider: mp, QueryTimeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	counter := blockingCounter{entered: make(chan struct{}, 1), cancelled: make(chan struct{})}
	metrics.ObserveDocuments(counter)
	l := runLifecycleWithWorker(t, newFakeTelegram(), nil, nil, func(a *app.App) *app.App {
		return a.WithObservability(&observability.ObservabilityInst{Trace: tracenoop.NewTracerProvider(), MeterProvider: mp, Metrics: metrics})
	})
	l.waitReady(t)
	<-counter.entered // the refresher runs and is stuck in the count

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("a scrape during a stalled refresh failed: %v", err)
	}

	l.stop()
	if err := l.wait(t); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	select {
	case <-counter.cancelled:
	default:
		t.Error("Run returned before the metrics refresher was stopped")
	}
}
