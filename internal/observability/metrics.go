package observability

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// metricsScope is the instrumentation scope of the application metrics.
const metricsScope = "github.com/martinezsaweczko/telegram-download-golang"

// Metrics defaults.
const (
	// DefaultMetricsCacheTTL is how long a gauge read from MySQL or the
	// storage is reused before the refresher reads it again.
	DefaultMetricsCacheTTL = 30 * time.Second
	// DefaultMetricsQueryTimeout bounds one such read.
	DefaultMetricsQueryTimeout = 5 * time.Second
	// DefaultMetricsRetryInterval is how soon a failed read is retried. It
	// is also how often the refresher wakes up to look for due reads.
	DefaultMetricsRetryInterval = 5 * time.Second
)

// otherValue replaces an attribute value outside its closed set.
const otherValue = "other"

// downloadDurationBuckets cover a small file of a few hundred KB up to the
// largest file at the slowest rate seen (2 GiB at about 1 MB/s).
var downloadDurationBuckets = []float64{0.25, 0.5, 1, 5, 15, 30, 60, 120, 300, 600, 1200, 1800, 3600}

// metricNames lists every instrument, for the tests and the README.
var metricNames = []string{
	"tgdl.documents.downloaded", "tgdl.downloaded.bytes", "tgdl.download.duration",
	"tgdl.downloads.failed", "tgdl.downloads.skipped", "tgdl.download.retries",
	"tgdl.breaker.trips", "tgdl.storage.pauses", "tgdl.evicted.files", "tgdl.evicted.bytes",
	"tgdl.storage.used", "tgdl.storage.capacity", "tgdl.documents", "tgdl.jobs",
	"tgdl.telegram.flood_waits", "tgdl.telegram.flood_wait", "tgdl.telegram.auth_lost",
	"tgdl.telegram.login_state", "tgdl.telegram.connection_state", "tgdl.telegram.frozen",
	"tgdl.watch.updates", "tgdl.watch.gaps_reported", "tgdl.watch.gap_jobs",
	"tgdl.watch.pending_gap_channels", "tgdl.watch.running",
	"tgdl.backfill.jobs_finished", "tgdl.backfill.messages_scanned", "tgdl.backfill.documents_queued",
	"tgdl.instance_lock.held",
}

// LoginSource reports the login state; *service.LoginService implements it.
type LoginSource interface {
	Status(ctx context.Context) service.LoginStatus
}

// WatchSource reports the live watch's counters; *service.WatchService
// implements it.
type WatchSource interface {
	Status(ctx context.Context) service.WatchStatus
}

// StorageSource measures the storage; *service.Retention implements it.
type StorageSource interface {
	Usage(ctx context.Context) (service.DiskUsage, error)
}

// DocumentCounter counts documents by status.
type DocumentCounter interface {
	CountDocumentsByStatus(ctx context.Context) (map[string]int64, error)
}

// JobCounter counts jobs by status and the channels with missed messages
// pending.
type JobCounter interface {
	CountJobsByStatus(ctx context.Context) (map[service.JobStatus]int64, error)
	CountPendingGapChannels(ctx context.Context) (int64, error)
}

// MetricsConfig configures NewMetrics.
type MetricsConfig struct {
	// MeterProvider receives the instruments; nil records nothing.
	MeterProvider metric.MeterProvider
	// CacheTTL is how long a gauge read from MySQL or the storage is
	// reused; zero means DefaultMetricsCacheTTL.
	CacheTTL time.Duration
	// QueryTimeout bounds one such read; zero means
	// DefaultMetricsQueryTimeout.
	QueryTimeout time.Duration
	// RetryInterval is how soon a failed read is retried; zero means
	// DefaultMetricsRetryInterval.
	RetryInterval time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// After waits between refresh passes; nil means time.After.
	After func(time.Duration) <-chan time.Time
}

// Metrics records the application metrics on OpenTelemetry instruments,
// exposed by the Prometheus endpoint. It implements the service's metric
// recorders, and observes gauges from the sources registered with its
// Observe methods. Every attribute value comes from a closed set: an
// unknown value is recorded as "other", never as given. A nil *Metrics
// records nothing.
//
// The gauges read from MySQL and the storage are refreshed by a background
// goroutine (Start, Shutdown); a scrape only reads the last values, so a
// slow or stalled MySQL or mount never holds a scrape.
type Metrics struct {
	downloaded       metric.Int64Counter
	downloadedBytes  metric.Int64Counter
	downloadDuration metric.Float64Histogram
	failed           metric.Int64Counter
	skipped          metric.Int64Counter
	retries          metric.Int64Counter
	breakerTrips     metric.Int64Counter
	storagePauses    metric.Int64Counter
	evictedFiles     metric.Int64Counter
	evictedBytes     metric.Int64Counter
	floodWaits       metric.Int64Counter
	floodWaitSeconds metric.Float64Counter
	authLost         metric.Int64Counter
	jobsFinished     metric.Int64Counter
	messagesScanned  metric.Int64Counter
	documentsQueued  metric.Int64Counter

	// Observed: one callback reads every source.
	storageUsed     metric.Int64ObservableGauge
	storageCapacity metric.Int64ObservableGauge
	documents       metric.Int64ObservableGauge
	jobs            metric.Int64ObservableGauge
	loginState      metric.Int64ObservableGauge
	connectionState metric.Int64ObservableGauge
	frozen          metric.Int64ObservableGauge
	watchUpdates    metric.Int64ObservableCounter
	gapsReported    metric.Int64ObservableCounter
	gapJobs         metric.Int64ObservableCounter
	pendingGaps     metric.Int64ObservableGauge
	watchRunning    metric.Int64ObservableGauge
	lockHeld        metric.Int64ObservableGauge

	now          func() time.Time
	after        func(time.Duration) <-chan time.Time
	ttl          time.Duration
	queryTimeout time.Duration
	retry        time.Duration

	mu       sync.Mutex
	lock     <-chan struct{}
	login    LoginSource
	watch    WatchSource
	storage  StorageSource
	docCount DocumentCounter
	jobCount JobCounter

	logMu sync.Mutex
	log   *slog.Logger

	storageCache refreshed[service.DiskUsage]
	docCache     refreshed[map[string]int64]
	jobCache     refreshed[map[service.JobStatus]int64]
	gapCache     refreshed[int64]

	// The refresher, between Start and Shutdown.
	runMu   sync.Mutex
	stopRun context.CancelFunc
	runDone chan struct{}
}

var (
	_ service.DownloadMetrics  = (*Metrics)(nil)
	_ service.RetentionMetrics = (*Metrics)(nil)
	_ service.BackfillMetrics  = (*Metrics)(nil)
	_ service.TelegramMetrics  = (*Metrics)(nil)
	_ service.LoginMetrics     = (*Metrics)(nil)
)

// NewMetrics creates the instruments on cfg.MeterProvider.
func NewMetrics(cfg MetricsConfig) (*Metrics, error) {
	if cfg.MeterProvider == nil {
		cfg.MeterProvider = metricnoop.NewMeterProvider()
	}
	if cfg.CacheTTL <= 0 {
		cfg.CacheTTL = DefaultMetricsCacheTTL
	}
	if cfg.QueryTimeout <= 0 {
		cfg.QueryTimeout = DefaultMetricsQueryTimeout
	}
	if cfg.RetryInterval <= 0 {
		cfg.RetryInterval = DefaultMetricsRetryInterval
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.After == nil {
		cfg.After = time.After
	}
	meter := cfg.MeterProvider.Meter(metricsScope)
	m := &Metrics{
		now: cfg.Now, after: cfg.After, ttl: cfg.CacheTTL, queryTimeout: cfg.QueryTimeout, retry: cfg.RetryInterval,
		log:          slog.New(slog.DiscardHandler),
		storageCache: refreshed[service.DiskUsage]{name: "storage"},
		docCache:     refreshed[map[string]int64]{name: "documents"},
		jobCache:     refreshed[map[service.JobStatus]int64]{name: "jobs"},
		gapCache:     refreshed[int64]{name: "pending_gaps"},
	}
	b := builder{meter: meter}

	m.downloaded = b.counter("tgdl.documents.downloaded", "{document}", "Documents downloaded, stored and recorded done.")
	m.downloadedBytes = b.counter("tgdl.downloaded.bytes", "By", "Bytes of the documents downloaded.")
	m.downloadDuration = b.histogram("tgdl.download.duration", "s", "Duration of a successful download, from the start of the transfer until the file is in place.")
	m.failed = b.counter("tgdl.downloads.failed", "{document}", "Documents given up on, by reason.")
	m.skipped = b.counter("tgdl.downloads.skipped", "{document}", "Documents the download worker skipped, such as protected content, by reason.")
	m.retries = b.counter("tgdl.download.retries", "{retry}", "Failed download attempts requeued with backoff, by error class.")
	m.breakerTrips = b.counter("tgdl.breaker.trips", "{trip}", "Circuit-breaker pauses after consecutive failures, by component.")
	m.storagePauses = b.counter("tgdl.storage.pauses", "{pause}", "Download pauses because the storage is full and nothing is left to evict.")
	m.evictedFiles = b.counter("tgdl.evicted.files", "{file}", "Files deleted by retention to keep the storage below its threshold.")
	m.evictedBytes = b.counter("tgdl.evicted.bytes", "By", "Bytes deleted by retention.")
	m.floodWaits = b.counter("tgdl.telegram.flood_waits", "{wait}", "Telegram flood waits the client honoured.")
	m.floodWaitSeconds = b.floatCounter("tgdl.telegram.flood_wait", "s", "Seconds of Telegram flood waits the client honoured.")
	m.authLost = b.counter("tgdl.telegram.auth_lost", "{event}", "Telegram authorizations lost while authorized; each needs a new login.")
	m.jobsFinished = b.counter("tgdl.backfill.jobs_finished", "{job}", "Backfill jobs ended, by result.")
	m.messagesScanned = b.counter("tgdl.backfill.messages_scanned", "{message}", "Channel messages scanned by backfill jobs.")
	m.documentsQueued = b.counter("tgdl.backfill.documents_queued", "{document}", "Documents queued for download by backfill jobs.")

	m.storageUsed = b.gauge("tgdl.storage.used", "By", "Storage used, as the eviction threshold measures it.")
	m.storageCapacity = b.gauge("tgdl.storage.capacity", "By", "Storage capacity the eviction threshold applies to.")
	m.documents = b.gauge("tgdl.documents", "{document}", "Documents by status.")
	m.jobs = b.gauge("tgdl.jobs", "{job}", "Backfill jobs by status.")
	m.loginState = b.gauge("tgdl.telegram.login_state", "", "1 for the current Telegram login state, 0 for the others.")
	m.connectionState = b.gauge("tgdl.telegram.connection_state", "", "1 for the current Telegram connection state, 0 for the others.")
	m.frozen = b.gauge("tgdl.telegram.frozen", "", "1 when Telegram reported the account frozen.")
	m.watchUpdates = b.observableCounter("tgdl.watch.updates", "{update}", "Live channel messages handled, by result.")
	m.gapsReported = b.observableCounter("tgdl.watch.gaps_reported", "{gap}", "Missed-update ranges Telegram reported and stored as pending.")
	m.gapJobs = b.observableCounter("tgdl.watch.gap_jobs", "{job}", "Backfill jobs queued to recover missed messages.")
	m.pendingGaps = b.gauge("tgdl.watch.pending_gap_channels", "{channel}", "Enabled channels with missed messages not yet queued for backfill.")
	m.watchRunning = b.gauge("tgdl.watch.running", "", "1 while the live update stream runs.")
	m.lockHeld = b.gauge("tgdl.instance_lock.held", "", "1 while this process holds the single-instance lock.")
	if b.err != nil {
		return nil, b.err
	}

	// One callback observes every asynchronous instrument. The returned
	// registration is not kept: the callback lives as long as the meter
	// provider, whose Shutdown (run by the caller after App.Run returns,
	// so after the refresher and the sources have stopped) ends it. The
	// callback only reads in-memory state, so a scrape racing the shutdown
	// sees the last values and never touches a closed MySQL pool.
	if _, err := meter.RegisterCallback(m.observe,
		m.storageUsed, m.storageCapacity, m.documents, m.jobs, m.loginState, m.connectionState, m.frozen,
		m.watchUpdates, m.gapsReported, m.gapJobs, m.pendingGaps, m.watchRunning, m.lockHeld,
	); err != nil {
		return nil, fmt.Errorf("register metrics callback: %w", err)
	}
	return m, nil
}

// builder creates instruments, keeping the first error.
type builder struct {
	meter metric.Meter
	err   error
}

func (b *builder) keep(name string, err error) {
	if err != nil && b.err == nil {
		b.err = fmt.Errorf("create metric %s: %w", name, err)
	}
}

func (b *builder) counter(name, unit, desc string) metric.Int64Counter {
	c, err := b.meter.Int64Counter(name, metric.WithUnit(unit), metric.WithDescription(desc))
	b.keep(name, err)
	return c
}

func (b *builder) floatCounter(name, unit, desc string) metric.Float64Counter {
	c, err := b.meter.Float64Counter(name, metric.WithUnit(unit), metric.WithDescription(desc))
	b.keep(name, err)
	return c
}

func (b *builder) histogram(name, unit, desc string) metric.Float64Histogram {
	h, err := b.meter.Float64Histogram(name, metric.WithUnit(unit), metric.WithDescription(desc),
		metric.WithExplicitBucketBoundaries(downloadDurationBuckets...))
	b.keep(name, err)
	return h
}

func (b *builder) gauge(name, unit, desc string) metric.Int64ObservableGauge {
	g, err := b.meter.Int64ObservableGauge(name, metric.WithUnit(unit), metric.WithDescription(desc))
	b.keep(name, err)
	return g
}

func (b *builder) observableCounter(name, unit, desc string) metric.Int64ObservableCounter {
	c, err := b.meter.Int64ObservableCounter(name, metric.WithUnit(unit), metric.WithDescription(desc))
	b.keep(name, err)
	return c
}

// Recorders. Each records on a context detached from cancellation, so an
// outcome recorded during shutdown is not dropped.

func attr(key, value string) metric.MeasurementOption {
	return metric.WithAttributeSet(attribute.NewSet(attribute.String(key, value)))
}

// Downloaded implements service.DownloadMetrics.
func (m *Metrics) Downloaded(ctx context.Context, bytes int64, took time.Duration) {
	if m == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	m.downloaded.Add(ctx, 1)
	m.downloadedBytes.Add(ctx, max(bytes, 0))
	m.downloadDuration.Record(ctx, max(took, 0).Seconds())
}

// DownloadFailed implements service.DownloadMetrics.
func (m *Metrics) DownloadFailed(ctx context.Context, reason service.FailReason) {
	if m == nil {
		return
	}
	m.failed.Add(context.WithoutCancel(ctx), 1, attr("reason", oneOf(reason, service.FailReasons)))
}

// DownloadSkipped implements service.DownloadMetrics.
func (m *Metrics) DownloadSkipped(ctx context.Context, reason service.SkipReason) {
	if m == nil {
		return
	}
	m.skipped.Add(context.WithoutCancel(ctx), 1, attr("reason", oneOf(reason, service.SkipReasons)))
}

// DownloadRetried implements service.DownloadMetrics.
func (m *Metrics) DownloadRetried(ctx context.Context, class string) {
	if m == nil {
		return
	}
	m.retries.Add(context.WithoutCancel(ctx), 1, attr("reason", retryReason(class)))
}

// StoragePaused implements service.DownloadMetrics.
func (m *Metrics) StoragePaused(ctx context.Context) {
	if m == nil {
		return
	}
	m.storagePauses.Add(context.WithoutCancel(ctx), 1)
}

// BreakerTripped implements service.DownloadMetrics and
// service.BackfillMetrics.
func (m *Metrics) BreakerTripped(ctx context.Context, component service.BreakerComponent) {
	if m == nil {
		return
	}
	m.breakerTrips.Add(context.WithoutCancel(ctx), 1,
		attr("component", oneOf(component, []service.BreakerComponent{service.BreakerDownload, service.BreakerBackfill})))
}

// Evicted implements service.RetentionMetrics.
func (m *Metrics) Evicted(ctx context.Context, bytes int64) {
	if m == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	m.evictedFiles.Add(ctx, 1)
	m.evictedBytes.Add(ctx, max(bytes, 0))
}

// BackfillPage implements service.BackfillMetrics.
func (m *Metrics) BackfillPage(ctx context.Context, scanned, queued int) {
	if m == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	m.messagesScanned.Add(ctx, int64(max(scanned, 0)))
	m.documentsQueued.Add(ctx, int64(max(queued, 0)))
}

// BackfillJobFinished implements service.BackfillMetrics.
func (m *Metrics) BackfillJobFinished(ctx context.Context, status service.JobStatus) {
	if m == nil {
		return
	}
	m.jobsFinished.Add(context.WithoutCancel(ctx), 1,
		attr("result", oneOf(status, []service.JobStatus{service.JobDone, service.JobFailed, service.JobCancelled})))
}

// FloodWait implements service.TelegramMetrics.
func (m *Metrics) FloodWait(ctx context.Context, wait time.Duration) {
	if m == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	m.floodWaits.Add(ctx, 1)
	m.floodWaitSeconds.Add(ctx, max(wait, 0).Seconds())
}

// AuthLost implements service.LoginMetrics.
func (m *Metrics) AuthLost(ctx context.Context) {
	if m == nil {
		return
	}
	m.authLost.Add(context.WithoutCancel(ctx), 1)
}

// Observed sources. Each Observe replaces the previous source.

// ObserveLock reports the instance lock held until lost is closed.
func (m *Metrics) ObserveLock(lost <-chan struct{}) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lock = lost
}

// ObserveLogin reports the login state, the connection state and the
// freeze.
func (m *Metrics) ObserveLogin(src LoginSource) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.login = src
}

// ObserveWatch reports the live watch's counters and whether it runs.
func (m *Metrics) ObserveWatch(src WatchSource) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.watch = src
}

// ObserveStorage reports the storage usage, read by the refresher at
// most once per cache TTL.
func (m *Metrics) ObserveStorage(src StorageSource) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.storage = src
}

// ObserveDocuments reports the documents by status, counted by the
// refresher at most once per cache TTL.
func (m *Metrics) ObserveDocuments(src DocumentCounter) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.docCount = src
}

// ObserveJobs reports the jobs by status and the pending gaps, counted by
// the refresher at most once per cache TTL.
func (m *Metrics) ObserveJobs(src JobCounter) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.jobCount = src
}

// observe is the callback of every observed instrument. It reads only
// memory: the lock channel, the login and watch status (both in-memory
// snapshots) and the values the refresher last stored. A source that is
// not registered, or whose last read failed, reports nothing.
func (m *Metrics) observe(ctx context.Context, o metric.Observer) error {
	m.mu.Lock()
	lock, login, watch := m.lock, m.login, m.watch
	m.mu.Unlock()

	held := int64(0)
	if lock != nil && !closed(lock) {
		held = 1
	}
	o.ObserveInt64(m.lockHeld, held)

	if login != nil {
		st := login.Status(ctx)
		for _, s := range service.LoginStates {
			o.ObserveInt64(m.loginState, boolInt(st.State == s), attr("state", string(s)))
		}
		for _, s := range service.ConnectionStates {
			o.ObserveInt64(m.connectionState, boolInt(st.Connection.State == s), attr("state", string(s)))
		}
		o.ObserveInt64(m.frozen, boolInt(st.Connection.Frozen))
	}

	if watch != nil {
		st := watch.Status(ctx)
		for result, n := range map[string]int64{
			"recorded": st.Recorded, "skipped": st.Skipped, "ignored": st.Ignored,
			"duplicate": st.Duplicates, "over_cap": st.OverCap,
		} {
			o.ObserveInt64(m.watchUpdates, n, attr("result", result))
		}
		o.ObserveInt64(m.gapsReported, st.GapsReported)
		o.ObserveInt64(m.gapJobs, st.GapJobs)
		o.ObserveInt64(m.watchRunning, boolInt(st.Running))
	}

	if u, ok := m.storageCache.load(); ok {
		o.ObserveInt64(m.storageUsed, u.UsedBytes)
		o.ObserveInt64(m.storageCapacity, u.CapacityBytes())
	}
	if counts, ok := m.docCache.load(); ok {
		// Every known status, zero included; an unknown one is left out.
		for _, s := range service.DocumentStatuses {
			o.ObserveInt64(m.documents, counts[s], attr("status", s))
		}
	}
	if counts, ok := m.jobCache.load(); ok {
		for _, s := range service.JobStatuses {
			o.ObserveInt64(m.jobs, counts[s], attr("status", string(s)))
		}
	}
	if n, ok := m.gapCache.load(); ok {
		o.ObserveInt64(m.pendingGaps, n)
	}
	return nil
}

// SetLogger sets the logger of the refresher's failure and recovery
// records; nil discards them.
func (m *Metrics) SetLogger(log *slog.Logger) {
	if m == nil {
		return
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	m.logMu.Lock()
	defer m.logMu.Unlock()
	m.log = log
}

func (m *Metrics) logger() *slog.Logger {
	m.logMu.Lock()
	defer m.logMu.Unlock()
	return m.log
}

// Start runs the refresher until Shutdown or until ctx ends: a first pass
// at once, then a pass every retry interval, each reading only the sources
// that are due (a TTL after a successful read, a retry interval after a
// failed one). log, when not nil, replaces the logger. A second Start
// while the refresher runs does nothing.
func (m *Metrics) Start(ctx context.Context, log *slog.Logger) {
	if m == nil {
		return
	}
	if log != nil {
		m.SetLogger(log)
	}
	m.runMu.Lock()
	defer m.runMu.Unlock()
	if m.stopRun != nil {
		return
	}
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	m.stopRun, m.runDone = cancel, done
	go func() {
		defer close(done)
		for {
			m.Refresh(rctx)
			select {
			case <-rctx.Done():
				return
			case <-m.after(m.retry):
			}
		}
	}()
}

// Shutdown stops the refresher, cancelling a read in progress, and waits
// for it until ctx ends. The last values stay observable.
func (m *Metrics) Shutdown(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.runMu.Lock()
	cancel, done := m.stopRun, m.runDone
	m.stopRun, m.runDone = nil, nil
	m.runMu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("stopping the metrics refresher: %w", ctx.Err())
	}
}

// Refresh reads every registered source that is due, each bounded by the
// query timeout, and stores the results for the scrapes. Start calls it
// periodically; tests call it directly.
func (m *Metrics) Refresh(ctx context.Context) {
	if m == nil {
		return
	}
	m.mu.Lock()
	storage, docCount, jobCount := m.storage, m.docCount, m.jobCount
	m.mu.Unlock()
	if storage != nil {
		m.storageCache.refresh(ctx, m, storage.Usage)
	}
	if docCount != nil {
		m.docCache.refresh(ctx, m, docCount.CountDocumentsByStatus)
	}
	if jobCount != nil {
		m.jobCache.refresh(ctx, m, jobCount.CountJobsByStatus)
		m.gapCache.refresh(ctx, m, jobCount.CountPendingGapChannels)
	}
}

// refreshed holds the last value of a slow source. Only the refresher
// writes it; the lock is never held during a read, so a scrape never
// waits for one.
type refreshed[T any] struct {
	name string

	mu  sync.Mutex
	val T
	ok  bool

	// Refresher state, under refreshMu, which a scrape never takes.
	refreshMu sync.Mutex
	due       time.Time
	failing   bool
}

func (r *refreshed[T]) load() (T, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.val, r.ok
}

// refresh reads the source when it is due. A failed read drops the value,
// so its series disappear instead of going stale, and is retried after the
// retry interval. The first failure of a run and the recovery are logged
// with the error class only: a driver error can carry addresses.
func (r *refreshed[T]) refresh(ctx context.Context, m *Metrics, read func(context.Context) (T, error)) {
	r.refreshMu.Lock()
	defer r.refreshMu.Unlock()
	now := m.now()
	if now.Before(r.due) || ctx.Err() != nil {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, m.queryTimeout)
	val, err := read(rctx)
	cancel()

	r.mu.Lock()
	if err != nil {
		var zero T
		r.val, r.ok = zero, false
	} else {
		r.val, r.ok = val, true
	}
	r.mu.Unlock()

	switch {
	case err != nil:
		r.due = now.Add(m.retry)
		if !r.failing && ctx.Err() == nil {
			m.logger().WarnContext(ctx, "Metrics refresh failed; its gauges are omitted until it recovers",
				"source", r.name, "error_class", service.ErrorClass(err), "retry_in", m.retry)
		}
		r.failing = r.failing || ctx.Err() == nil
	default:
		r.due = now.Add(m.ttl)
		if r.failing {
			m.logger().InfoContext(ctx, "Metrics refresh recovered", "source", r.name)
		}
		r.failing = false
	}
}

func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// oneOf returns v when it is in allowed, otherwise "other".
func oneOf[T ~string](v T, allowed []T) string {
	if slices.Contains(allowed, v) {
		return string(v)
	}
	return otherValue
}

// Retry reasons: the fixed error classes, with every Telegram RPC error
// folded into one value, since RPC types are open-ended.
const (
	retryTelegramRPC       = "telegram_rpc"
	retryTelegramFloodWait = "telegram_flood_wait"
	retryTelegramClient    = "telegram_client"
	retryVerdict           = "verdict"
)

// retryReasons is the closed set of retry reasons, "other" excepted.
func retryReasons() []string {
	return []string{
		service.ClassStorageIO, service.ClassDB, service.ClassHashMismatch, service.ClassSizeMismatch,
		service.ClassTooLarge, service.ClassNoSpace, service.ClassChannelNotReadable, service.ClassBadPath,
		service.ClassFenced, service.ClassCanceled, service.ClassTimeout, service.ClassInternal,
		"no_access_hash", "history_no_progress",
		retryTelegramRPC, retryTelegramFloodWait, retryTelegramClient, retryVerdict,
	}
}

// retryReason maps an error class (service.ErrorClass) to a closed set.
func retryReason(class string) string {
	switch {
	case class == service.ClassTelegramPrefix+"FLOOD_WAIT":
		return retryTelegramFloodWait
	case class == service.ClassTelegramPrefix+"client":
		return retryTelegramClient
	case strings.HasPrefix(class, service.ClassTelegramPrefix):
		return retryTelegramRPC
	case strings.HasPrefix(class, "verdict:"):
		return retryVerdict
	case class != "" && slices.Contains(retryReasons(), class):
		return class
	default:
		return otherValue
	}
}
