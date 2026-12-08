// Package worker runs the download queue: it claims one queued document at
// a time, refetches its message, checks content protection and storage,
// downloads it into the file store, records the outcome and evicts old
// downloads when the storage passes its threshold.
//
// It runs under the application's lifecycle context, only while the
// Telegram login is authorized and the client connected, and talks to
// MySQL, the mount and Telegram only through the ports in internal/service.
// Errors are recorded and logged as fixed classes (service.ErrorClass),
// never as their text.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// Defaults.
const (
	// DefaultMaxAttempts is how many claims a document gets before it is
	// marked failed.
	DefaultMaxAttempts = 5
	// DefaultIdlePoll bounds how long the worker waits for a signal before
	// looking at the queue or the login state again.
	DefaultIdlePoll = 30 * time.Second
	// DefaultStoragePause is how long downloading pauses when the storage
	// is full and nothing is left to evict.
	DefaultStoragePause = 10 * time.Minute
	// DefaultBackoffBase and DefaultBackoffMax shape the retry backoff:
	// base * 2^(attempt-1), capped, with jitter.
	DefaultBackoffBase = 30 * time.Second
	DefaultBackoffMax  = time.Hour

	// unknownFloodWait is assumed for a flood error without a duration.
	unknownFloodWait = 5 * time.Minute
	// bookkeepingTimeout bounds recording an outcome after the run context
	// ended (shutdown), within the shutdown deadline.
	bookkeepingTimeout = 5 * time.Second
	// errorPause is how long the worker waits after the queue itself
	// failed (MySQL down).
	errorPause = 30 * time.Second

	// DefaultStaleAfter is how long a document may stay downloading,
	// counted from its claim, before a sweep at an idle point returns it
	// to the queue. With one worker under the instance lock, such a row
	// is one whose outcome could not be recorded.
	DefaultStaleAfter = time.Minute
	// DefaultSweepInterval bounds the time between sweeps while the queue
	// keeps the worker busy.
	DefaultSweepInterval = time.Minute
	// DefaultBreakerFailures is how many consecutive failures, across
	// documents and not counting flood waits, pause the worker.
	DefaultBreakerFailures = 5
	// DefaultBreakerBase and DefaultBreakerMax shape the pause: base, then
	// doubled at each consecutive trip, capped.
	DefaultBreakerBase = time.Minute
	DefaultBreakerMax  = 30 * time.Minute
	// writeRetryBase is the first wait before retrying an outcome write;
	// it doubles, within bookkeepingTimeout.
	writeRetryBase = 100 * time.Millisecond
)

// Errors of process, each with a fixed class.
var (
	// errNoAccessHash means the account has no access hash for the channel
	// yet.
	errNoAccessHash = service.WithClass("no_access_hash", errors.New("no access hash is known for the channel"))
	// errInvalidSize means Telegram reported a size that is not positive.
	errInvalidSize = errors.New("telegram reports a document size that is not positive")
	// errPanic replaces a panic while processing a document.
	errPanic = errors.New("internal error while processing the document")
	// errNotRecorded means the file is stored but MySQL did not record it.
	errNotRecorded = errors.New("the stored file could not be recorded")
)

// LoginStatus is the part of the login service the worker needs.
type LoginStatus interface {
	Status(ctx context.Context) service.LoginStatus
	// Changed is closed at the next state change.
	Changed() <-chan struct{}
}

// Retention is the part of service.Retention the worker needs.
type Retention interface {
	Prepare(ctx context.Context, size int64) (service.EvictionResult, error)
	AfterDownload(ctx context.Context, protect, size int64, prepared service.EvictionResult) (service.EvictionResult, error)
	Reconcile(ctx context.Context) (int, error)
}

// Config configures New.
type Config struct {
	Documents    service.DocumentRepository
	Files        service.FileStore
	Telegram     service.TelegramFiles
	AccessHashes service.ChannelAccessHashes
	Login        LoginStatus
	Retention    Retention
	// MaxAttempts is how many claims a document gets; zero means
	// DefaultMaxAttempts.
	MaxAttempts int
	// Fence is closed when the instance lock is lost: from then on the
	// worker writes nothing, since another instance may own the queue.
	Fence <-chan struct{}

	// IdlePoll, StoragePause, BackoffBase, BackoffMax, StaleAfter,
	// SweepInterval, BreakerBase and BreakerMax override the defaults
	// when positive.
	IdlePoll      time.Duration
	StoragePause  time.Duration
	BackoffBase   time.Duration
	BackoffMax    time.Duration
	StaleAfter    time.Duration
	SweepInterval time.Duration
	BreakerBase   time.Duration
	BreakerMax    time.Duration
	// BreakerFailures is how many consecutive failures pause the worker;
	// zero means DefaultBreakerFailures.
	BreakerFailures int

	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// After waits on the clock, like time.After; nil means time.After.
	After func(time.Duration) <-chan time.Time
	// Rand returns a uniform value in [0, n) for jitter; nil means
	// math/rand/v2.
	Rand func(n int64) int64
	// Log receives progress and error classes: IDs, counts and sizes,
	// never file names or error text.
	Log *slog.Logger
	// Metrics receives the outcomes; nil records nothing.
	Metrics service.DownloadMetrics
}

// Worker processes the download queue one document at a time.
type Worker struct {
	docs        service.DocumentRepository
	files       service.FileStore
	tg          service.TelegramFiles
	hashes      service.ChannelAccessHashes
	login       LoginStatus
	retention   Retention
	maxTries    int
	fence       <-chan struct{}
	idlePoll    time.Duration
	pause       time.Duration
	base        time.Duration
	maxDelay    time.Duration
	staleAfter  time.Duration
	sweepEvery  time.Duration
	breakerN    int
	breakerBase time.Duration
	breakerMax  time.Duration
	now         func() time.Time
	after       func(time.Duration) <-chan time.Time
	rand        func(int64) int64
	log         *slog.Logger
	metrics     service.DownloadMetrics

	wake chan struct{}

	// Only the run goroutine uses these.
	lastSweep time.Time
	failures  int
	trips     int

	mu          sync.Mutex
	started     bool
	cancel      context.CancelFunc
	done        chan struct{}
	pausedUntil time.Time
}

// New validates cfg.
func New(cfg Config) (*Worker, error) {
	switch {
	case cfg.Documents == nil || cfg.Files == nil || cfg.Telegram == nil || cfg.AccessHashes == nil ||
		cfg.Login == nil || cfg.Retention == nil:
		return nil, errors.New("worker: documents, files, telegram, access hashes, login and retention are required")
	case cfg.MaxAttempts < 0:
		return nil, errors.New("worker: max attempts cannot be negative")
	case cfg.BreakerFailures < 0:
		return nil, errors.New("worker: breaker failures cannot be negative")
	}
	if cfg.MaxAttempts == 0 {
		cfg.MaxAttempts = DefaultMaxAttempts
	}
	if cfg.BreakerFailures == 0 {
		cfg.BreakerFailures = DefaultBreakerFailures
	}
	cfg.IdlePoll = orDefault(cfg.IdlePoll, DefaultIdlePoll)
	cfg.StoragePause = orDefault(cfg.StoragePause, DefaultStoragePause)
	cfg.BackoffBase = orDefault(cfg.BackoffBase, DefaultBackoffBase)
	cfg.BackoffMax = max(orDefault(cfg.BackoffMax, DefaultBackoffMax), cfg.BackoffBase)
	cfg.StaleAfter = orDefault(cfg.StaleAfter, DefaultStaleAfter)
	cfg.SweepInterval = orDefault(cfg.SweepInterval, DefaultSweepInterval)
	cfg.BreakerBase = orDefault(cfg.BreakerBase, DefaultBreakerBase)
	cfg.BreakerMax = max(orDefault(cfg.BreakerMax, DefaultBreakerMax), cfg.BreakerBase)
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.After == nil {
		cfg.After = time.After
	}
	if cfg.Rand == nil {
		cfg.Rand = rand.Int64N
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.Metrics == nil {
		cfg.Metrics = service.NopMetrics{}
	}
	return &Worker{
		docs: cfg.Documents, files: cfg.Files, tg: cfg.Telegram, hashes: cfg.AccessHashes,
		login: cfg.Login, retention: cfg.Retention, maxTries: cfg.MaxAttempts, fence: cfg.Fence,
		idlePoll: cfg.IdlePoll, pause: cfg.StoragePause, base: cfg.BackoffBase, maxDelay: cfg.BackoffMax,
		staleAfter: cfg.StaleAfter, sweepEvery: cfg.SweepInterval,
		breakerN: cfg.BreakerFailures, breakerBase: cfg.BreakerBase, breakerMax: cfg.BreakerMax,
		now: cfg.Now, after: cfg.After, rand: cfg.Rand, log: cfg.Log, metrics: cfg.Metrics,
		wake: make(chan struct{}, 1),
		done: make(chan struct{}),
	}, nil
}

func orDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

// Start recovers from a previous run, then processes the queue in the
// background until ctx ends or Shutdown is called. Recovery returns every
// downloading document to the queue, removes stale temporary files and
// marks evicted the done documents whose file is missing; it fails when
// too many are missing. Call it once, with the instance lock held.
func (w *Worker) Start(ctx context.Context) error {
	w.mu.Lock()
	if w.started {
		w.mu.Unlock()
		return errors.New("worker already started")
	}
	w.started = true
	w.mu.Unlock()

	requeued, err := w.docs.RequeueDownloading(ctx)
	if err != nil {
		return fmt.Errorf("download worker recovery: %w", err)
	}
	temps, err := w.files.CleanStaleTemps(ctx)
	if err != nil {
		return fmt.Errorf("download worker recovery: %w", err)
	}
	missing, err := w.retention.Reconcile(ctx)
	if err != nil {
		return fmt.Errorf("download worker recovery: %w", err)
	}
	w.log.InfoContext(ctx, "Download worker recovered",
		"requeued_downloads", requeued, "stale_temp_files", temps, "missing_files_marked_evicted", missing)

	runCtx, cancel := context.WithCancel(ctx)
	w.mu.Lock()
	w.cancel = cancel
	w.mu.Unlock()
	w.lastSweep = w.now()
	go w.run(runCtx)
	return nil
}

// Wake makes an idle worker look at the queue now, for example after new
// documents were queued.
func (w *Worker) Wake() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// Shutdown stops claiming, cancels the download in progress, which goes
// back to the queue, and waits until the worker has stopped or ctx ends.
func (w *Worker) Shutdown(ctx context.Context) error {
	w.mu.Lock()
	cancel := w.cancel
	w.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	select {
	case <-w.done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("waiting for the download worker: %w", ctx.Err())
	}
}

// Done is closed when the started worker has stopped.
func (w *Worker) Done() <-chan struct{} { return w.done }

func (w *Worker) run(ctx context.Context) {
	defer close(w.done)
	w.log.InfoContext(ctx, "Download worker started")
	defer w.log.Info("Download worker stopped")
	for ctx.Err() == nil && !w.fenced() {
		changed := w.login.Changed()
		st := w.login.Status(ctx)
		// Not while logged out, nor while the client is disconnected: a
		// network outage must not use up the documents' attempts.
		if !ready(st) {
			w.sweep(ctx)
			w.idle(ctx, changed)
			continue
		}
		if wait := w.pausedFor(); wait > 0 {
			w.sweep(ctx)
			w.wait(ctx, wait)
			continue
		}
		w.maybeSweep(ctx)
		worked, err := w.step(ctx, st.User.ID)
		switch {
		case err != nil:
			w.log.ErrorContext(ctx, "Claiming the next document failed", "error_class", service.ErrorClass(err))
			w.wait(ctx, errorPause)
		case !worked:
			w.sweep(ctx)
			w.idle(ctx, changed)
		}
	}
}

func ready(st service.LoginStatus) bool {
	return st.State == service.StateAuthorized && st.User != nil && st.Connection.State == service.ConnectionConnected
}

// sweep returns to the queue the documents left downloading longer than
// staleAfter, as when recording an outcome failed. It runs only between
// documents, when this worker, the only one under the instance lock, has
// none in progress.
func (w *Worker) sweep(ctx context.Context) {
	if w.fenced() || ctx.Err() != nil {
		return
	}
	w.lastSweep = w.now()
	n, err := w.docs.RequeueStaleDownloading(ctx, w.staleAfter)
	switch {
	case err != nil && ctx.Err() == nil:
		w.log.ErrorContext(ctx, "Requeueing stale downloads failed", "error_class", service.ClassDB)
	case n > 0:
		w.log.WarnContext(ctx, "Requeued downloads whose outcome was not recorded", "requeued", n)
	}
}

// maybeSweep sweeps when the last sweep is older than the sweep interval,
// so a queue that never lets the worker idle still gets swept.
func (w *Worker) maybeSweep(ctx context.Context) {
	if w.now().Sub(w.lastSweep) >= w.sweepEvery {
		w.sweep(ctx)
	}
}

// idle waits for a login change, a wake-up or the idle poll.
func (w *Worker) idle(ctx context.Context, changed <-chan struct{}) {
	select {
	case <-ctx.Done():
	case <-w.fence:
	case <-changed:
	case <-w.wake:
	case <-w.after(w.idlePoll):
	}
}

// wait waits for d, or until the worker stops.
func (w *Worker) wait(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-w.fence:
	case <-w.after(d):
	}
}

func (w *Worker) fenced() bool {
	select {
	case <-w.fence:
		return true
	default:
		return false
	}
}

func (w *Worker) pausedFor() time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.pausedUntil.Sub(w.now())
}

func (w *Worker) pauseUntil(t time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if t.After(w.pausedUntil) {
		w.pausedUntil = t
	}
}

// step claims and processes one document. It reports whether there was
// one; the error is only for a failed claim.
func (w *Worker) step(ctx context.Context, userID int64) (bool, error) {
	doc, found, err := w.docs.ClaimNext(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return false, nil
		}
		return false, service.WithClass(service.ClassDB, err)
	}
	if !found {
		return false, nil
	}
	log := w.log.With("document", doc.ID, "channel_id", doc.ChannelID, "message_id", doc.MessageID, "attempt", doc.Attempts)
	if doc.Attempts > w.maxTries {
		// Requeued at startup after its last attempt was interrupted by a
		// crash: give up without trying again.
		bctx, cancel := w.bookkeeping(ctx)
		defer cancel()
		log.WarnContext(bctx, "Download failed; no attempts left", "error_class", "interrupted")
		if w.terminal(bctx, doc, log, func(ctx context.Context) error {
			return w.docs.MarkFailed(ctx, doc.ID, service.FailMaxAttempts, "interrupted")
		}) {
			w.metrics.DownloadFailed(bctx, service.FailMaxAttempts)
		}
		return true, nil
	}
	err = w.process(ctx, userID, doc, log)
	w.record(ctx, doc, err, log)
	return true, nil
}

// bookkeeping returns a context for recording an outcome: it survives the
// end of the run context (shutdown), within a short bound.
func (w *Worker) bookkeeping(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), bookkeepingTimeout)
}

// fileSpec is the file of a document. The MIME type and name come from the
// row, so the final path is the same for storing and for removing it.
func fileSpec(doc service.Document, size int64) service.FileSpec {
	return service.FileSpec{
		ChannelID: doc.ChannelID, MessageID: doc.MessageID, DocumentID: doc.DocumentID,
		MimeType: doc.MimeType, OriginalName: doc.OriginalFileName, Size: size,
	}
}

// process downloads one claimed document and marks it done.
func (w *Worker) process(ctx context.Context, userID int64, doc service.Document, log *slog.Logger) (err error) {
	defer func() {
		if r := recover(); r != nil {
			// Only the type: the value could hold anything.
			log.ErrorContext(ctx, "Panic while processing a document", "panic_type", fmt.Sprintf("%T", r))
			err = errPanic
		}
	}()
	accessHash, found, err := w.hashes.GetChannelAccessHash(ctx, userID, doc.ChannelID)
	if err != nil {
		return fmt.Errorf("looking up the channel access hash: %w", service.WithClass(service.ClassDB, err))
	}
	if !found {
		return errNoAccessHash
	}
	res, err := w.tg.FetchDocument(ctx, service.DocumentRef{
		ChannelID: doc.ChannelID, AccessHash: accessHash, MessageID: doc.MessageID, DocumentID: doc.DocumentID,
	})
	if err != nil {
		return err
	}
	if res.Verdict != service.VerdictDownloadable {
		return &service.VerdictError{Verdict: res.Verdict}
	}
	size := res.File.Size()
	if size <= 0 {
		return errInvalidSize
	}
	if w.fenced() {
		return service.ErrFenced
	}
	prepared, err := w.retention.Prepare(ctx, size)
	if err != nil {
		return err
	}
	if w.fenced() {
		return service.ErrFenced
	}
	start := w.now()
	stored, err := w.files.Save(ctx, fileSpec(doc, size), res.File.Download)
	if err != nil {
		return service.WithClass(service.ClassStorageIO, err)
	}
	if w.fenced() {
		return service.ErrFenced
	}
	// The file is in place: record it even if shutdown started meanwhile,
	// so a stored file is not downloaded again.
	dctx, cancel := w.bookkeeping(ctx)
	defer cancel()
	if err := w.write(dctx, func(ctx context.Context) error {
		return w.docs.MarkDone(ctx, doc.ID, stored.Path, stored.SHA256, w.now())
	}); err != nil {
		if errors.Is(err, service.ErrFenced) {
			return err
		}
		return fmt.Errorf("%w: %w", errNotRecorded, service.WithClass(service.ClassDB, err))
	}
	took := w.now().Sub(start)
	log.InfoContext(ctx, "Document downloaded", "bytes", stored.Size, "duration", took)
	w.metrics.Downloaded(dctx, stored.Size, took)
	w.succeeded()
	w.evictAfter(ctx, doc.ID, size, prepared, log)
	return nil
}

// record turns a failure of process into a transition of the document.
func (w *Worker) record(ctx context.Context, doc service.Document, err error, log *slog.Logger) {
	if err == nil {
		return
	}
	if w.fenced() || errors.Is(err, service.ErrFenced) {
		log.WarnContext(ctx, "Instance lock lost; leaving the document for the instance that holds it")
		return
	}
	bctx, cancel := w.bookkeeping(ctx)
	defer cancel()
	now := w.now()
	class := service.ErrorClass(err)

	var (
		verdict *service.VerdictError
		flood   *service.FloodWaitError
		noSpace *service.NoSpaceError
	)
	switch {
	case ctx.Err() != nil:
		log.InfoContext(bctx, "Download interrupted by shutdown; requeued")
		w.requeue(bctx, doc, service.RequeueParams{NextAttemptAt: now, LastError: "interrupted", RefundAttempt: true}, log)
	case errors.As(err, &verdict):
		log.InfoContext(bctx, "Document skipped", "reason", verdict.Verdict)
		if w.terminal(bctx, doc, log, func(ctx context.Context) error {
			return w.docs.MarkSkipped(ctx, doc.ID, verdict.Verdict.SkipReason())
		}) {
			w.metrics.DownloadSkipped(bctx, verdict.Verdict.SkipReason())
		}
	case errors.Is(err, service.ErrTooLarge):
		log.WarnContext(bctx, "Document too large for the storage; not retried", "error_class", class)
		w.fail(bctx, doc, service.FailTooLarge, "", log)
	case errors.Is(err, service.ErrChannelNotReadable):
		log.WarnContext(bctx, "The account cannot read the channel; not retried", "error_class", class)
		w.fail(bctx, doc, service.FailChannelNotReadable, "", log)
	case errors.Is(err, errInvalidSize):
		log.WarnContext(bctx, "Document has no valid size; not retried")
		w.fail(bctx, doc, service.FailInvalidSize, "", log)
	case errors.As(err, &noSpace):
		until := now.Add(w.pause)
		w.pauseUntil(until)
		log.WarnContext(bctx, "Storage full and nothing left to evict; pausing downloads",
			"used_percent", noSpace.Usage.UsedPercent(), "used_bytes", noSpace.Usage.UsedBytes,
			"available_bytes", noSpace.Usage.AvailableBytes, "needed_bytes", noSpace.Need, "pause", w.pause)
		w.metrics.StoragePaused(bctx)
		w.requeue(bctx, doc, service.RequeueParams{NextAttemptAt: until, LastError: class, RefundAttempt: true}, log)
	case errors.As(err, &flood):
		wait := flood.Wait
		if wait <= 0 {
			wait = unknownFloodWait
		}
		until := now.Add(wait)
		w.pauseUntil(until)
		log.WarnContext(bctx, "Telegram flood wait; pausing downloads", "error_class", class, "flood_wait", wait)
		w.requeue(bctx, doc, service.RequeueParams{NextAttemptAt: until, LastError: class, RefundAttempt: true}, log)
	case !w.connected(bctx):
		// The connection dropped during the download: not the document's
		// fault, so the attempt is refunded. The loop idles until the
		// client is connected again.
		log.InfoContext(bctx, "Download failed while disconnected; requeued without using an attempt", "error_class", class)
		w.requeue(bctx, doc, service.RequeueParams{NextAttemptAt: now, LastError: class, RefundAttempt: true}, log)
	default:
		w.countFailure(bctx, now, log)
		w.retry(bctx, doc, class, now, log)
	}
}

// connected reports whether the Telegram client is connected now.
func (w *Worker) connected(ctx context.Context) bool {
	return w.login.Status(ctx).Connection.State == service.ConnectionConnected
}

// retry requeues the document with backoff, or fails it once its attempts
// are spent.
func (w *Worker) retry(ctx context.Context, doc service.Document, class string, now time.Time, log *slog.Logger) {
	if doc.Attempts >= w.maxTries {
		log.WarnContext(ctx, "Download failed; no attempts left", "error_class", class)
		w.fail(ctx, doc, service.FailMaxAttempts, class, log)
		return
	}
	delay := w.backoff(doc.Attempts)
	log.WarnContext(ctx, "Download failed; will retry", "error_class", class, "retry_in", delay)
	if w.requeue(ctx, doc, service.RequeueParams{NextAttemptAt: now.Add(delay), LastError: class}, log) {
		w.metrics.DownloadRetried(ctx, class)
	}
}

func (w *Worker) fail(ctx context.Context, doc service.Document, reason service.FailReason, class string, log *slog.Logger) {
	if w.terminal(ctx, doc, log, func(ctx context.Context) error {
		return w.docs.MarkFailed(ctx, doc.ID, reason, class)
	}) {
		w.metrics.DownloadFailed(ctx, reason)
	}
}

// terminal records a skipped or failed outcome after removing the final
// file, which an earlier attempt may have renamed into place: protected
// or abandoned content never stays on disk. When the file cannot be
// removed, the document is requeued after the storage pause instead, so
// the removal is retried. It reports whether the outcome was recorded.
func (w *Worker) terminal(ctx context.Context, doc service.Document, log *slog.Logger, mark func(context.Context) error) bool {
	if err := w.files.DeleteFinal(ctx, fileSpec(doc, doc.SizeBytes)); err != nil {
		log.ErrorContext(ctx, "Removing the file of an abandoned document failed; requeued",
			"error_class", service.ErrorClass(service.WithClass(service.ClassStorageIO, err)))
		w.requeue(ctx, doc, service.RequeueParams{NextAttemptAt: w.now().Add(w.pause), LastError: service.ClassStorageIO, RefundAttempt: true}, log)
		return false
	}
	if err := w.write(ctx, mark); err != nil {
		w.writeFailed(ctx, err, log)
		return false
	}
	return true
}

// requeue returns the document to the queue and reports whether that was
// recorded.
func (w *Worker) requeue(ctx context.Context, doc service.Document, p service.RequeueParams, log *slog.Logger) bool {
	if err := w.write(ctx, func(ctx context.Context) error { return w.docs.Requeue(ctx, doc.ID, p) }); err != nil {
		w.writeFailed(ctx, err, log)
		return false
	}
	return true
}

// writeFailed logs an outcome that could not be recorded. The row stays
// downloading until a sweep or the next start requeues it.
func (w *Worker) writeFailed(ctx context.Context, err error, log *slog.Logger) {
	if errors.Is(err, service.ErrFenced) {
		log.WarnContext(ctx, "Instance lock lost; leaving the document for the instance that holds it")
		return
	}
	log.ErrorContext(ctx, "Recording the download outcome failed; a later sweep requeues it",
		"error_class", service.ErrorClass(service.WithClass(service.ClassDB, err)))
}

// write runs an outcome write, retrying with a short, doubling backoff
// until ctx (the bookkeeping bound) ends. A state conflict is final, and
// nothing is written once the instance lock is lost.
func (w *Worker) write(ctx context.Context, f func(context.Context) error) error {
	delay := writeRetryBase
	for {
		if w.fenced() {
			return service.ErrFenced
		}
		err := f(ctx)
		if err == nil || errors.Is(err, service.ErrDocumentStateConflict) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-w.fence:
			return service.ErrFenced
		case <-w.after(delay):
		}
		delay *= 2
	}
}

// countFailure counts a failure toward the circuit breaker: after breakerN in a
// row, across documents, the worker pauses, longer at each consecutive
// trip. Flood waits, skips and refunded interruptions do not count.
func (w *Worker) countFailure(ctx context.Context, now time.Time, log *slog.Logger) {
	w.failures++
	if w.failures < w.breakerN {
		return
	}
	d := w.breakerBase
	for i := 0; i < w.trips && d < w.breakerMax; i++ {
		d *= 2
	}
	d = min(d, w.breakerMax)
	w.trips++
	w.failures = 0
	w.pauseUntil(now.Add(d))
	w.metrics.BreakerTripped(ctx, service.BreakerDownload)
	log.WarnContext(ctx, "Too many consecutive download failures; pausing downloads",
		"consecutive_failures", w.breakerN, "pause", d, "trips", w.trips)
}

// succeeded resets the circuit breaker.
func (w *Worker) succeeded() {
	w.failures, w.trips = 0, 0
}

// backoff is base * 2^(attempt-1), capped at the maximum, with jitter in
// its upper half.
func (w *Worker) backoff(attempt int) time.Duration {
	d := w.base
	for i := 1; i < attempt && d < w.maxDelay; i++ {
		d *= 2
	}
	d = min(d, w.maxDelay)
	half := d / 2
	return half + time.Duration(w.rand(int64(half)+1))
}

// evictAfter evicts after a completed download, never the new file,
// continuing the eviction run of its Prepare.
func (w *Worker) evictAfter(ctx context.Context, protect, size int64, prepared service.EvictionResult, log *slog.Logger) {
	_, err := w.retention.AfterDownload(ctx, protect, size, prepared)
	var noSpace *service.NoSpaceError
	switch {
	case err == nil:
	case errors.As(err, &noSpace):
		log.WarnContext(ctx, "Storage above its threshold and nothing left to evict",
			"used_percent", noSpace.Usage.UsedPercent(), "used_bytes", noSpace.Usage.UsedBytes,
			"available_bytes", noSpace.Usage.AvailableBytes)
	case ctx.Err() == nil:
		log.ErrorContext(ctx, "Eviction after a download failed", "error_class", service.ErrorClass(err))
	}
}
