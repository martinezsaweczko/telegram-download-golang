package observability

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	promclient "github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// fakeClock is a settable clock.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type fakeLogin struct{ st service.LoginStatus }

func (f fakeLogin) Status(context.Context) service.LoginStatus { return f.st }

type fakeWatch struct{ st service.WatchStatus }

func (f fakeWatch) Status(context.Context) service.WatchStatus { return f.st }

// fakeCounts counts its queries, so tests can check the cache.
type fakeCounts struct {
	mu      sync.Mutex
	queries int
	docs    map[string]int64
	jobs    map[service.JobStatus]int64
	gaps    int64
	usage   service.DiskUsage
	err     error
}

func (f *fakeCounts) count() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries++
}

func (f *fakeCounts) CountDocumentsByStatus(context.Context) (map[string]int64, error) {
	f.count()
	return f.docs, f.err
}

func (f *fakeCounts) CountJobsByStatus(context.Context) (map[service.JobStatus]int64, error) {
	f.count()
	return f.jobs, f.err
}

func (f *fakeCounts) CountPendingGapChannels(context.Context) (int64, error) {
	f.count()
	return f.gaps, f.err
}

func (f *fakeCounts) Usage(context.Context) (service.DiskUsage, error) {
	f.count()
	return f.usage, f.err
}

func (f *fakeCounts) queryCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.queries
}

func newTestMetrics(t *testing.T, clock *fakeClock) (*Metrics, *sdkmetric.ManualReader) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	cfg := MetricsConfig{MeterProvider: mp}
	if clock != nil {
		cfg.Now = clock.now
	}
	m, err := NewMetrics(cfg)
	if err != nil {
		t.Fatalf("NewMetrics() error = %v", err)
	}
	return m, reader
}

func collect(t *testing.T, r *sdkmetric.ManualReader) map[string]metricdata.Metrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := r.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect() error = %v", err)
	}
	out := map[string]metricdata.Metrics{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			out[m.Name] = m
		}
	}
	return out
}

// point is one data point: its attributes and value.
type point struct {
	attrs attribute.Set
	value float64
}

func points(m metricdata.Metrics) []point {
	var out []point
	switch d := m.Data.(type) {
	case metricdata.Sum[int64]:
		for _, p := range d.DataPoints {
			out = append(out, point{p.Attributes, float64(p.Value)})
		}
	case metricdata.Sum[float64]:
		for _, p := range d.DataPoints {
			out = append(out, point{p.Attributes, p.Value})
		}
	case metricdata.Gauge[int64]:
		for _, p := range d.DataPoints {
			out = append(out, point{p.Attributes, float64(p.Value)})
		}
	case metricdata.Histogram[float64]:
		for _, p := range d.DataPoints {
			out = append(out, point{p.Attributes, float64(p.Count)})
		}
	}
	return out
}

// value returns the value of the point of m whose attribute key has val,
// or of its only point when key is empty.
func value(t *testing.T, got map[string]metricdata.Metrics, name, key, val string) float64 {
	t.Helper()
	m, ok := got[name]
	if !ok {
		t.Fatalf("metric %s not collected", name)
	}
	for _, p := range points(m) {
		if key == "" {
			return p.value
		}
		if v, ok := p.attrs.Value(attribute.Key(key)); ok && v.AsString() == val {
			return p.value
		}
	}
	t.Fatalf("metric %s has no point with %s=%q", name, key, val)
	return 0
}

// exercise records every event, with valid and with unknown values, and
// observes sources reporting unknown statuses too.
func exercise(ctx context.Context, m *Metrics) {
	m.Downloaded(ctx, 100, 3*time.Second)
	m.Downloaded(ctx, -5, -time.Second)
	for _, r := range service.FailReasons {
		m.DownloadFailed(ctx, r)
	}
	m.DownloadFailed(ctx, "some_new_reason")
	for _, r := range service.SkipReasons {
		m.DownloadSkipped(ctx, r)
	}
	m.DownloadSkipped(ctx, "file name.pdf")
	for _, class := range []string{
		service.ClassStorageIO, service.ClassDB, "telegram:FLOOD_WAIT", "telegram:client",
		"telegram:FILE_REFERENCE_EXPIRED", "telegram:SOME_NEW_RPC_ERROR", "verdict:message_deleted",
		"no_access_hash", "history_no_progress", "an arbitrary string", "",
	} {
		m.DownloadRetried(ctx, class)
	}
	m.StoragePaused(ctx)
	m.BreakerTripped(ctx, service.BreakerDownload)
	m.BreakerTripped(ctx, service.BreakerBackfill)
	m.BreakerTripped(ctx, "channel 12345")
	m.Evicted(ctx, 10)
	m.BackfillPage(ctx, 100, 3)
	for _, s := range service.JobStatuses {
		m.BackfillJobFinished(ctx, s)
	}
	m.FloodWait(ctx, 1500*time.Millisecond)
	m.AuthLost(ctx)

	m.ObserveLock(make(chan struct{}))
	m.ObserveLogin(fakeLogin{service.LoginStatus{State: "weird", Connection: service.ConnectionStatus{State: "odd", Frozen: true}}})
	m.ObserveWatch(fakeWatch{service.WatchStatus{Running: true, Recorded: 1, Skipped: 2, Ignored: 3, Duplicates: 4, OverCap: 5, GapsReported: 6, GapJobs: 7}})
	counts := &fakeCounts{
		docs:  map[string]int64{"queued": 3, "done": 2, "not_a_status": 9},
		jobs:  map[service.JobStatus]int64{service.JobRunning: 1, "bogus": 4},
		gaps:  2,
		usage: service.DiskUsage{UsedBytes: 40, AvailableBytes: 60},
	}
	m.ObserveDocuments(counts)
	m.ObserveJobs(counts)
	m.ObserveStorage(counts)
	m.Refresh(ctx)
}

// allowedValues is the closed set of every attribute key the metrics use.
func allowedValues() map[string][]string {
	reasons := []string{"other"}
	for _, r := range service.FailReasons {
		reasons = append(reasons, string(r))
	}
	for _, r := range service.SkipReasons {
		reasons = append(reasons, string(r))
	}
	reasons = append(reasons, retryReasons()...)
	states := []string{}
	for _, s := range service.LoginStates {
		states = append(states, string(s))
	}
	for _, s := range service.ConnectionStates {
		states = append(states, string(s))
	}
	jobStatuses := []string{}
	for _, s := range service.JobStatuses {
		jobStatuses = append(jobStatuses, string(s))
	}
	return map[string][]string{
		"reason":    reasons,
		"component": {string(service.BreakerDownload), string(service.BreakerBackfill), "other"},
		"result":    append([]string{"recorded", "skipped", "ignored", "duplicate", "over_cap", "other"}, jobStatuses...),
		"status":    append(slices.Clone(service.DocumentStatuses), jobStatuses...),
		"state":     states,
	}
}

func TestMetricsAttributesComeFromClosedSets(t *testing.T) {
	m, reader := newTestMetrics(t, nil)
	exercise(t.Context(), m)
	got := collect(t, reader)
	allowed := allowedValues()
	if len(got) != len(metricNames) {
		var names []string
		for n := range got {
			names = append(names, n)
		}
		slices.Sort(names)
		t.Errorf("collected %d metrics, want %d: %v", len(got), len(metricNames), names)
	}
	for name, md := range got {
		if !strings.HasPrefix(name, "tgdl.") {
			t.Errorf("metric %s lacks the tgdl. prefix", name)
		}
		for _, p := range points(md) {
			for _, kv := range p.attrs.ToSlice() {
				set, ok := allowed[string(kv.Key)]
				if !ok {
					t.Errorf("%s: attribute %s is not in the closed key set", name, kv.Key)
					continue
				}
				if !slices.Contains(set, kv.Value.AsString()) {
					t.Errorf("%s: %s=%q is not in its closed set", name, kv.Key, kv.Value.AsString())
				}
			}
		}
	}
}

func TestMetricsValues(t *testing.T) {
	m, reader := newTestMetrics(t, nil)
	exercise(t.Context(), m)
	got := collect(t, reader)
	tests := []struct {
		name, key, val string
		want           float64
	}{
		{"tgdl.documents.downloaded", "", "", 2},
		{"tgdl.downloaded.bytes", "", "", 100},
		{"tgdl.download.duration", "", "", 2},
		{"tgdl.downloads.failed", "reason", "max_attempts", 1},
		{"tgdl.downloads.failed", "reason", "other", 1},
		{"tgdl.downloads.skipped", "reason", "noforwards_channel", 1},
		{"tgdl.downloads.skipped", "reason", "other", 1},
		{"tgdl.download.retries", "reason", "telegram_rpc", 2},
		{"tgdl.download.retries", "reason", "telegram_flood_wait", 1},
		{"tgdl.download.retries", "reason", "verdict", 1},
		{"tgdl.download.retries", "reason", "other", 2},
		{"tgdl.breaker.trips", "component", "backfill", 1},
		{"tgdl.breaker.trips", "component", "other", 1},
		{"tgdl.storage.pauses", "", "", 1},
		{"tgdl.evicted.files", "", "", 1},
		{"tgdl.evicted.bytes", "", "", 10},
		{"tgdl.storage.used", "", "", 40},
		{"tgdl.storage.capacity", "", "", 100},
		{"tgdl.documents", "status", "queued", 3},
		{"tgdl.documents", "status", "evicted", 0},
		{"tgdl.jobs", "status", "running", 1},
		{"tgdl.jobs", "status", "queued", 0},
		{"tgdl.backfill.messages_scanned", "", "", 100},
		{"tgdl.backfill.documents_queued", "", "", 3},
		{"tgdl.backfill.jobs_finished", "result", "cancelled", 1},
		{"tgdl.telegram.flood_waits", "", "", 1},
		{"tgdl.telegram.flood_wait", "", "", 1.5},
		{"tgdl.telegram.auth_lost", "", "", 1},
		{"tgdl.telegram.login_state", "state", "authorized", 0},
		{"tgdl.telegram.connection_state", "state", "connected", 0},
		{"tgdl.telegram.frozen", "", "", 1},
		{"tgdl.watch.updates", "result", "recorded", 1},
		{"tgdl.watch.updates", "result", "duplicate", 4},
		{"tgdl.watch.updates", "result", "over_cap", 5},
		{"tgdl.watch.gaps_reported", "", "", 6},
		{"tgdl.watch.gap_jobs", "", "", 7},
		{"tgdl.watch.pending_gap_channels", "", "", 2},
		{"tgdl.watch.running", "", "", 1},
		{"tgdl.instance_lock.held", "", "", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name+"/"+tt.val, func(t *testing.T) {
			if v := value(t, got, tt.name, tt.key, tt.val); v != tt.want {
				t.Errorf("%s{%s=%q} = %v, want %v", tt.name, tt.key, tt.val, v, tt.want)
			}
		})
	}
}

func TestMetricsEnumGaugesMarkTheCurrentState(t *testing.T) {
	m, reader := newTestMetrics(t, nil)
	m.ObserveLogin(fakeLogin{service.LoginStatus{State: service.StateAuthorized, Connection: service.ConnectionStatus{State: service.ConnectionConnected}}})
	got := collect(t, reader)
	for _, s := range service.LoginStates {
		want := 0.0
		if s == service.StateAuthorized {
			want = 1
		}
		if v := value(t, got, "tgdl.telegram.login_state", "state", string(s)); v != want {
			t.Errorf("login_state{state=%s} = %v, want %v", s, v, want)
		}
	}
	for _, s := range service.ConnectionStates {
		want := 0.0
		if s == service.ConnectionConnected {
			want = 1
		}
		if v := value(t, got, "tgdl.telegram.connection_state", "state", string(s)); v != want {
			t.Errorf("connection_state{state=%s} = %v, want %v", s, v, want)
		}
	}
	if v := value(t, got, "tgdl.telegram.frozen", "", ""); v != 0 {
		t.Errorf("frozen = %v, want 0", v)
	}
}

func TestMetricsLockGauge(t *testing.T) {
	m, reader := newTestMetrics(t, nil)
	if v := value(t, collect(t, reader), "tgdl.instance_lock.held", "", ""); v != 0 {
		t.Errorf("lock held before any lock = %v, want 0", v)
	}
	lost := make(chan struct{})
	m.ObserveLock(lost)
	if v := value(t, collect(t, reader), "tgdl.instance_lock.held", "", ""); v != 1 {
		t.Errorf("lock held = %v, want 1", v)
	}
	close(lost)
	if v := value(t, collect(t, reader), "tgdl.instance_lock.held", "", ""); v != 0 {
		t.Errorf("lock held after loss = %v, want 0", v)
	}
}

// TestMetricsRefreshCachesForTheTTL checks that MySQL and the storage are
// read only by Refresh, at most once per TTL, and never by a scrape.
func TestMetricsRefreshCachesForTheTTL(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1000, 0)}
	m, reader := newTestMetrics(t, clock)
	counts := &fakeCounts{docs: map[string]int64{"queued": 1}, jobs: map[service.JobStatus]int64{}, usage: service.DiskUsage{UsedBytes: 1}}
	m.ObserveDocuments(counts)
	m.ObserveJobs(counts)
	m.ObserveStorage(counts)

	got := collect(t, reader)
	if n := counts.queryCount(); n != 0 {
		t.Fatalf("a scrape ran %d queries, want none", n)
	}
	if len(points(got["tgdl.documents"])) > 0 {
		t.Error("documents gauge reported points before the first refresh")
	}

	m.Refresh(t.Context())
	first := counts.queryCount()
	if first != 4 {
		t.Fatalf("first refresh ran %d queries, want 4 (documents, jobs, pending gaps, storage)", first)
	}
	for range 5 {
		collect(t, reader)
		m.Refresh(t.Context())
	}
	if n := counts.queryCount(); n != first {
		t.Errorf("refreshes and scrapes within the TTL ran %d queries, want none", n-first)
	}
	clock.advance(DefaultMetricsCacheTTL)
	m.Refresh(t.Context())
	if n := counts.queryCount(); n != 2*first {
		t.Errorf("a refresh after the TTL ran %d queries, want %d", n-first, first)
	}
	got = collect(t, reader)
	if v := value(t, got, "tgdl.documents", "status", "queued"); v != 1 {
		t.Errorf("documents{queued} = %v, want 1", v)
	}
}

// TestMetricsRefreshErrorRetriesSoonerAndLogs checks that a failing source
// reports no points, is retried after the retry interval instead of the
// TTL, and logs its first failure and its recovery with the error class
// only.
func TestMetricsRefreshErrorRetriesSoonerAndLogs(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1000, 0)}
	m, reader := newTestMetrics(t, clock)
	logs := &recordingHandler{}
	m.SetLogger(slog.New(logs))
	counts := &fakeCounts{docs: map[string]int64{"queued": 1}, err: errors.New("dial tcp 10.0.0.7:3306: secret detail")}
	m.ObserveDocuments(counts)

	m.Refresh(t.Context())
	if len(points(collect(t, reader)["tgdl.documents"])) > 0 {
		t.Error("documents gauge reported points while its query fails")
	}
	failed := counts.queryCount()
	clock.advance(DefaultMetricsRetryInterval - time.Second)
	m.Refresh(t.Context())
	if n := counts.queryCount(); n != failed {
		t.Errorf("a failed source was retried before the retry interval (%d queries)", n-failed)
	}
	clock.advance(time.Second)
	m.Refresh(t.Context())
	if n := counts.queryCount(); n != failed+1 {
		t.Errorf("a failed source was not retried after the retry interval (%d queries)", n-failed)
	}
	if got := logs.messages(); len(got) != 1 {
		t.Errorf("logs after two failures = %v, want one failure record", got)
	}

	counts.mu.Lock()
	counts.err = nil
	counts.mu.Unlock()
	clock.advance(DefaultMetricsRetryInterval)
	m.Refresh(t.Context())
	if v := value(t, collect(t, reader), "tgdl.documents", "status", "queued"); v != 1 {
		t.Errorf("documents{queued} after recovery = %v, want 1", v)
	}
	got := logs.messages()
	if len(got) != 2 {
		t.Fatalf("logs = %v, want a failure and a recovery", got)
	}
	for _, r := range logs.all() {
		r.Attrs(func(a slog.Attr) bool {
			if strings.Contains(a.Value.String(), "secret detail") || strings.Contains(a.Value.String(), "10.0.0.7") {
				t.Errorf("log %q carries the error text: %s=%v", r.Message, a.Key, a.Value)
			}
			return true
		})
	}
	if class := logs.attr(0, "error_class"); class != service.ClassInternal {
		t.Errorf("failure log error_class = %q, want %q", class, service.ClassInternal)
	}
	if source := logs.attr(0, "source"); source != "documents" {
		t.Errorf("failure log source = %q, want documents", source)
	}
}

// stalledCounts blocks every read until its context ends.
type stalledCounts struct{ entered chan struct{} }

func (s stalledCounts) CountDocumentsByStatus(ctx context.Context) (map[string]int64, error) {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestMetricsStalledSourceNeverBlocksTheScrape runs the background
// refresher against a source that never answers, and checks that scrapes
// still return at once and that Shutdown stops the refresher.
func TestMetricsStalledSourceNeverBlocksTheScrape(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	m, err := NewMetrics(MetricsConfig{MeterProvider: mp, QueryTimeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	src := stalledCounts{entered: make(chan struct{}, 1)}
	m.ObserveDocuments(src)
	m.ObserveLock(make(chan struct{}))

	m.Start(t.Context(), slog.New(slog.DiscardHandler))
	<-src.entered // the refresher is now stuck in the read

	done := make(chan map[string]metricdata.Metrics, 1)
	go func() {
		var rm metricdata.ResourceMetrics
		_ = reader.Collect(context.Background(), &rm)
		got := map[string]metricdata.Metrics{}
		for _, sm := range rm.ScopeMetrics {
			for _, md := range sm.Metrics {
				got[md.Name] = md
			}
		}
		done <- got
	}()
	got := <-done
	if len(points(got["tgdl.instance_lock.held"])) == 0 {
		t.Error("the scrape during a stalled refresh lost the lock gauge")
	}
	if len(points(got["tgdl.documents"])) > 0 {
		t.Error("the stalled source reported points")
	}
	if err := m.Shutdown(t.Context()); err != nil {
		t.Errorf("Shutdown() error = %v", err)
	}
}

// TestMetricsRefresherRunsOnEveryTick drives the refresher's wake-ups by
// hand and checks it refreshes on a tick and stops on Shutdown.
func TestMetricsRefresherRunsOnEveryTick(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1000, 0)}
	ticks := make(chan time.Time)
	waits := make(chan time.Duration, 8)
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	m, err := NewMetrics(MetricsConfig{
		MeterProvider: mp,
		Now:           clock.now,
		After: func(d time.Duration) <-chan time.Time {
			waits <- d
			return ticks
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	counts := &fakeCounts{docs: map[string]int64{"done": 3}}
	m.ObserveDocuments(counts)
	m.Start(t.Context(), nil)

	if d := <-waits; d != DefaultMetricsRetryInterval {
		t.Errorf("refresher waits %v between passes, want %v", d, DefaultMetricsRetryInterval)
	}
	if n := counts.queryCount(); n != 1 {
		t.Errorf("queries after start = %d, want 1 (the first pass runs at once)", n)
	}
	clock.advance(DefaultMetricsCacheTTL)
	ticks <- clock.now()
	<-waits // the second pass has finished
	if n := counts.queryCount(); n != 2 {
		t.Errorf("queries after a tick past the TTL = %d, want 2", n)
	}
	if err := m.Shutdown(t.Context()); err != nil {
		t.Errorf("Shutdown() error = %v", err)
	}
	if err := m.Shutdown(t.Context()); err != nil {
		t.Errorf("second Shutdown() error = %v", err)
	}
}

// recordingHandler keeps every log record.
type recordingHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *recordingHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *recordingHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, r.Clone())
	return nil
}
func (h *recordingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordingHandler) WithGroup(string) slog.Handler      { return h }

func (h *recordingHandler) all() []slog.Record {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.records)
}

func (h *recordingHandler) messages() []string {
	var out []string
	for _, r := range h.all() {
		out = append(out, r.Message)
	}
	return out
}

func (h *recordingHandler) attr(i int, key string) string {
	recs := h.all()
	if i >= len(recs) {
		return ""
	}
	var v string
	recs[i].Attrs(func(a slog.Attr) bool {
		if a.Key == key {
			v = a.Value.String()
			return false
		}
		return true
	})
	return v
}

func TestMetricsDownloadDurationBuckets(t *testing.T) {
	m, reader := newTestMetrics(t, nil)
	m.Downloaded(t.Context(), 1, 300*time.Millisecond)
	h, ok := collect(t, reader)["tgdl.download.duration"].Data.(metricdata.Histogram[float64])
	if !ok || len(h.DataPoints) != 1 {
		t.Fatalf("download duration is not one histogram point: %+v", h)
	}
	p := h.DataPoints[0]
	if !slices.Equal(p.Bounds[:3], []float64{0.25, 0.5, 1}) {
		t.Errorf("first bounds = %v, want [0.25 0.5 1]", p.Bounds[:3])
	}
	if p.BucketCounts[1] != 1 {
		t.Errorf("a 0.3s download landed in buckets %v, want the (0.25, 0.5] bucket", p.BucketCounts)
	}
}

func TestMetricsNilIsSafe(t *testing.T) {
	var m *Metrics
	exercise(t.Context(), m)
}

// TestMetricsPrometheusNames pins the names the Prometheus endpoint
// exposes, which the README documents.
func TestMetricsPrometheusNames(t *testing.T) {
	registry := promclient.NewRegistry()
	exporter, err := prometheus.New(prometheus.WithRegisterer(registry))
	if err != nil {
		t.Fatal(err)
	}
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(exporter))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	m, err := NewMetrics(MetricsConfig{MeterProvider: mp})
	if err != nil {
		t.Fatal(err)
	}
	exercise(t.Context(), m)

	rec := httptest.NewRecorder()
	promhttp.HandlerFor(registry, promhttp.HandlerOpts{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := rec.Body.String()
	want := []string{
		"tgdl_documents_downloaded_total", "tgdl_downloaded_bytes_total", "tgdl_download_duration_seconds_bucket",
		"tgdl_downloads_failed_total", "tgdl_downloads_skipped_total", "tgdl_download_retries_total",
		"tgdl_breaker_trips_total", "tgdl_storage_pauses_total", "tgdl_evicted_files_total", "tgdl_evicted_bytes_total",
		"tgdl_storage_used_bytes", "tgdl_storage_capacity_bytes", "tgdl_documents", "tgdl_jobs",
		"tgdl_telegram_flood_waits_total", "tgdl_telegram_flood_wait_seconds_total", "tgdl_telegram_auth_lost_total",
		"tgdl_telegram_login_state", "tgdl_telegram_connection_state", "tgdl_telegram_frozen",
		"tgdl_watch_updates_total", "tgdl_watch_gaps_reported_total", "tgdl_watch_gap_jobs_total",
		"tgdl_watch_pending_gap_channels", "tgdl_watch_running",
		"tgdl_backfill_jobs_finished_total", "tgdl_backfill_messages_scanned_total", "tgdl_backfill_documents_queued_total",
		"tgdl_instance_lock_held",
	}
	for _, name := range want {
		if !strings.Contains(body, "\n"+name+"{") {
			t.Errorf("Prometheus output lacks %s", name)
		}
	}
	if len(want) != len(metricNames) {
		t.Errorf("pinned %d Prometheus names for %d metrics", len(want), len(metricNames))
	}
}
