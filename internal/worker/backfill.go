package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// Backfill defaults.
const (
	// DefaultBackfillPageSize is the history page size, Telegram's
	// maximum.
	DefaultBackfillPageSize = service.MaxHistoryPageSize
	// DefaultBackfillPageDelay is the pause between two history pages.
	DefaultBackfillPageDelay = time.Second
	// DefaultBackfillRetryPause is how long the runner waits after a
	// transient failure before it claims a job again.
	DefaultBackfillRetryPause = 30 * time.Second
	// DefaultBackfillMaxJobFailures is how many consecutive failures of
	// one job end it failed.
	DefaultBackfillMaxJobFailures = 10
)

// History reads channel history: the part of service.TelegramChannels the
// runner needs.
type History interface {
	History(ctx context.Context, req service.HistoryRequest) (service.HistoryPage, error)
}

// Waker is woken when documents were queued.
type Waker interface {
	Wake()
}

// BackfillConfig configures NewBackfill.
type BackfillConfig struct {
	Jobs         service.BackfillQueue
	Telegram     History
	AccessHashes service.ChannelAccessHashes
	Login        LoginStatus
	// Downloads is woken after a page queued documents; nil wakes nothing.
	Downloads Waker
	// JobFinished, when set, is called after a job ended (done, failed or
	// cancelled) with its channel, so the channel's pending gap can be
	// queued. It is not called once the lock is lost.
	JobFinished func(ctx context.Context, channelID int64)
	// Fence is closed when the instance lock is lost: from then on the
	// runner writes nothing.
	Fence <-chan struct{}

	// PageSize is the history page size, 1 to service.MaxHistoryPageSize;
	// zero means DefaultBackfillPageSize.
	PageSize int
	// PageDelay is the pause between pages; zero means
	// DefaultBackfillPageDelay.
	PageDelay time.Duration
	// BreakerFailures is how many consecutive transient failures pause the
	// runner; zero means DefaultBreakerFailures.
	BreakerFailures int
	// MaxJobFailures is how many consecutive transient failures of one job,
	// while connected and not counting flood waits, end it failed; zero
	// means DefaultBackfillMaxJobFailures.
	MaxJobFailures int
	// IdlePoll, RetryPause, BreakerBase and BreakerMax override the
	// defaults when positive.
	IdlePoll    time.Duration
	RetryPause  time.Duration
	BreakerBase time.Duration
	BreakerMax  time.Duration

	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// After waits on the clock, like time.After; nil means time.After.
	After func(time.Duration) <-chan time.Time
	// Log receives progress and error classes: IDs and counts, never
	// titles, file names or error text.
	Log *slog.Logger
	// Metrics receives pages, finished jobs and breaker trips; nil records
	// nothing.
	Metrics service.BackfillMetrics
}

// Backfill runs backfill jobs one at a time: it walks a channel's history
// from the newest message (or the job's cursor) down to the oldest (or the
// job's lower bound), one page per checkpoint, and records the documents
// that match the channel's MIME filter. It only records; the download
// worker downloads. It runs only while the login is authorized and the
// client connected, and writes nothing once the instance lock is lost.
type Backfill struct {
	jobs      service.BackfillQueue
	tg        History
	hashes    service.ChannelAccessHashes
	login     LoginStatus
	downloads Waker
	finished  func(ctx context.Context, channelID int64)
	fence     <-chan struct{}
	pageSize  int
	pageDelay time.Duration
	idlePoll  time.Duration
	retry     time.Duration
	breaker   breaker
	// maxJobFailures ends a job after that many consecutive failures.
	maxJobFailures int
	now            func() time.Time
	after          func(time.Duration) <-chan time.Time
	log            *slog.Logger
	metrics        service.BackfillMetrics

	wake chan struct{}

	mu          sync.Mutex
	started     bool
	cancel      context.CancelFunc
	done        chan struct{}
	pausedUntil time.Time
	jobFailures map[int64]int
}

// NewBackfill validates cfg.
func NewBackfill(cfg BackfillConfig) (*Backfill, error) {
	switch {
	case cfg.Jobs == nil || cfg.Telegram == nil || cfg.AccessHashes == nil || cfg.Login == nil:
		return nil, errors.New("backfill: jobs, telegram, access hashes and login are required")
	case cfg.PageSize < 0 || cfg.PageSize > service.MaxHistoryPageSize:
		return nil, fmt.Errorf("backfill: page size must be between 1 and %d", service.MaxHistoryPageSize)
	case cfg.PageDelay < 0:
		return nil, errors.New("backfill: page delay cannot be negative")
	case cfg.BreakerFailures < 0:
		return nil, errors.New("backfill: breaker failures cannot be negative")
	case cfg.MaxJobFailures < 0:
		return nil, errors.New("backfill: max job failures cannot be negative")
	}
	if cfg.MaxJobFailures == 0 {
		cfg.MaxJobFailures = DefaultBackfillMaxJobFailures
	}
	if cfg.PageSize == 0 {
		cfg.PageSize = DefaultBackfillPageSize
	}
	if cfg.BreakerFailures == 0 {
		cfg.BreakerFailures = DefaultBreakerFailures
	}
	cfg.PageDelay = orDefault(cfg.PageDelay, DefaultBackfillPageDelay)
	cfg.IdlePoll = orDefault(cfg.IdlePoll, DefaultIdlePoll)
	cfg.RetryPause = orDefault(cfg.RetryPause, DefaultBackfillRetryPause)
	cfg.BreakerBase = orDefault(cfg.BreakerBase, DefaultBreakerBase)
	cfg.BreakerMax = max(orDefault(cfg.BreakerMax, DefaultBreakerMax), cfg.BreakerBase)
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.After == nil {
		cfg.After = time.After
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.JobFinished == nil {
		cfg.JobFinished = func(context.Context, int64) {}
	}
	if cfg.Metrics == nil {
		cfg.Metrics = service.NopMetrics{}
	}
	return &Backfill{
		jobs: cfg.Jobs, tg: cfg.Telegram, hashes: cfg.AccessHashes, login: cfg.Login, downloads: cfg.Downloads, finished: cfg.JobFinished,
		fence: cfg.Fence, pageSize: cfg.PageSize, pageDelay: cfg.PageDelay, idlePoll: cfg.IdlePoll, retry: cfg.RetryPause,
		breaker:        breaker{n: cfg.BreakerFailures, base: cfg.BreakerBase, max: cfg.BreakerMax},
		maxJobFailures: cfg.MaxJobFailures, jobFailures: map[int64]int{},
		now: cfg.Now, after: cfg.After, log: cfg.Log, metrics: cfg.Metrics,
		wake: make(chan struct{}, 1),
		done: make(chan struct{}),
	}, nil
}

// Start returns the jobs a previous run left running to the queue, then
// runs jobs in the background until ctx ends or Shutdown is called. Call
// it once, with the instance lock held.
func (b *Backfill) Start(ctx context.Context) error {
	b.mu.Lock()
	if b.started {
		b.mu.Unlock()
		return errors.New("backfill runner already started")
	}
	b.started = true
	b.mu.Unlock()

	n, err := b.jobs.RequeueRunningJobs(ctx)
	if err != nil {
		return fmt.Errorf("backfill recovery: %w", err)
	}
	b.log.InfoContext(ctx, "Backfill runner recovered", "requeued_jobs", n)

	runCtx, cancel := context.WithCancel(ctx)
	b.mu.Lock()
	b.cancel = cancel
	b.mu.Unlock()
	go b.run(runCtx)
	return nil
}

// Wake makes an idle runner look at the queue now, after a job was
// created.
func (b *Backfill) Wake() {
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

// Shutdown stops the runner: the history request in progress is
// cancelled, the last completed page is already checkpointed, and the job
// returns to the queue to resume at the next start. It waits until the
// runner has stopped or ctx ends.
func (b *Backfill) Shutdown(ctx context.Context) error {
	b.mu.Lock()
	cancel := b.cancel
	b.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	select {
	case <-b.done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("waiting for the backfill runner: %w", ctx.Err())
	}
}

// Done is closed when the started runner has stopped.
func (b *Backfill) Done() <-chan struct{} { return b.done }

func (b *Backfill) run(ctx context.Context) {
	defer close(b.done)
	b.log.InfoContext(ctx, "Backfill runner started")
	defer b.log.Info("Backfill runner stopped")
	for ctx.Err() == nil && !b.fenced() {
		changed := b.login.Changed()
		st := b.login.Status(ctx)
		if !ready(st) {
			b.idle(ctx, changed)
			continue
		}
		if st.FloodWait > 0 {
			// The client is honouring a flood wait: a request now would
			// only block in it.
			b.pauseUntil(b.now().Add(st.FloodWait))
		}
		if wait := b.pausedFor(); wait > 0 {
			b.sleep(ctx, wait)
			continue
		}
		job, found, err := b.jobs.ClaimNextJob(ctx)
		switch {
		case err != nil && ctx.Err() == nil:
			b.log.ErrorContext(ctx, "Claiming the next backfill job failed", "error_class", service.ClassDB)
			b.sleep(ctx, errorPause)
		case err != nil:
		case !found:
			b.idle(ctx, changed)
		default:
			b.runJob(ctx, st.User.ID, job)
		}
	}
}

// runJob walks one claimed job page by page until it is done, fails, is
// cancelled, or has to stop (shutdown, flood wait, disconnection, lock
// loss).
func (b *Backfill) runJob(ctx context.Context, userID int64, job service.ClaimedJob) {
	log := b.log.With("job", job.ID, "channel_id", job.ChannelID)
	log.InfoContext(ctx, "Backfill job started", "cursor_message_id", job.CursorMessageID,
		"from_message_id", job.FromMessageID, "to_message_id", job.ToMessageID)
	hash, found, err := b.hashes.GetChannelAccessHash(ctx, userID, job.ChannelID)
	switch {
	case err != nil:
		b.failed(ctx, job, service.WithClass(service.ClassDB, err), log)
		return
	case !found:
		b.finish(ctx, job, service.JobFailed, "no_access_hash", log)
		return
	}
	// Telegram returns messages below offset_id and above min_id.
	offset := job.CursorMessageID
	if offset == 0 && job.ToMessageID > 0 {
		offset = job.ToMessageID + 1
	}
	minID := max(job.FromMessageID-1, 0)
	for {
		if b.fenced() {
			log.WarnContext(ctx, "Instance lock lost; leaving the backfill job for the instance that holds it")
			return
		}
		if ctx.Err() != nil {
			b.requeue(ctx, job, "shutdown", log)
			return
		}
		page, err := b.tg.History(ctx, service.HistoryRequest{
			UserID: userID, ChannelID: job.ChannelID, AccessHash: hash, OffsetID: offset, MinID: minID, Limit: b.pageSize,
		})
		if err != nil {
			b.failed(ctx, job, err, log)
			return
		}
		if page.LowestID == 0 {
			// An empty response: the end of the history.
			b.finish(ctx, job, service.JobDone, "", log)
			return
		}
		if offset > 0 && page.LowestID >= offset {
			b.failed(ctx, job, errNoProgress, log)
			return
		}
		bp := backfillPage(job, page, offset, minID)
		res, err := b.checkpoint(ctx, job.ID, bp)
		switch {
		case errors.Is(err, service.ErrJobStateConflict):
			log.InfoContext(ctx, "Backfill job cancelled; stopped at a page boundary")
			b.metrics.BackfillJobFinished(ctx, service.JobCancelled)
			b.jobEnded(ctx, job)
			return
		case errors.Is(err, service.ErrFenced):
			log.WarnContext(ctx, "Instance lock lost; leaving the backfill job for the instance that holds it")
			return
		case err != nil:
			b.failed(ctx, job, service.WithClass(service.ClassDB, err), log)
			return
		}
		b.breaker.succeeded()
		b.jobSucceeded(job.ID)
		b.metrics.BackfillPage(ctx, bp.Scanned, res.Queued)
		log.DebugContext(ctx, "Backfill page recorded", "cursor_message_id", bp.Cursor, "messages", bp.Scanned,
			"documents_queued", res.Queued, "documents_skipped", res.Skipped)
		if res.Queued > 0 && b.downloads != nil {
			b.downloads.Wake()
		}
		if bp.Cursor <= minID+1 {
			b.finish(ctx, job, service.JobDone, "", log)
			return
		}
		offset = bp.Cursor
		b.sleep(ctx, b.pageDelay)
	}
}

// errNoProgress means a history page held no message below the offset.
var errNoProgress = service.WithClass("history_no_progress", errors.New("the history page did not move below the cursor"))

// backfillPage turns a non-empty history page into the documents to
// record. The cursor moves to the lowest message ID of the response, even
// when every message there was deleted, and never below the job's lower
// bound. Only documents matching the channel's MIME filter are recorded;
// those in a protected channel or message are recorded as skipped.
func backfillPage(job service.ClaimedJob, page service.HistoryPage, offset, minID int64) service.BackfillPage {
	out := service.BackfillPage{Cursor: max(page.LowestID, minID+1)}
	for _, m := range page.Messages {
		if m.ID <= minID || (offset > 0 && m.ID >= offset) {
			continue
		}
		out.Scanned++
		d := m.Document
		if d == nil || !service.MatchesMime(job.MimeTypes, d.MimeType) {
			continue
		}
		doc := service.NewDocument{
			MessageID: m.ID, DocumentID: d.ID, FileName: d.FileName, MimeType: d.MimeType, Size: max(d.Size, 0),
		}
		switch {
		case page.ChannelProtected:
			doc.SkipReason = service.SkipNoforwardsChannel
		case m.Noforwards:
			doc.SkipReason = service.SkipNoforwardsMessage
		}
		out.Documents = append(out.Documents, doc)
	}
	return out
}

// checkpoint records a page. It survives the end of the run context
// (shutdown) within a short bound, so a fetched page is not fetched again,
// and writes nothing once the instance lock is lost.
func (b *Backfill) checkpoint(ctx context.Context, id int64, page service.BackfillPage) (res service.PageResult, err error) {
	bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), bookkeepingTimeout)
	defer cancel()
	err = b.write(bctx, func(ctx context.Context) error {
		res, err = b.jobs.CheckpointJob(ctx, id, page)
		return err
	})
	return res, err
}

// failed handles an error of a page: the job ends failed when the error is
// permanent, and otherwise returns to the queue to resume from its cursor.
func (b *Backfill) failed(ctx context.Context, job service.ClaimedJob, err error, log *slog.Logger) {
	class := service.ErrorClass(err)
	var flood *service.FloodWaitError
	switch {
	case b.fenced() || errors.Is(err, service.ErrFenced):
		log.WarnContext(ctx, "Instance lock lost; leaving the backfill job for the instance that holds it")
	case ctx.Err() != nil:
		b.requeue(ctx, job, "shutdown", log)
	case errors.As(err, &flood):
		wait := flood.Wait
		if wait <= 0 {
			wait = unknownFloodWait
		}
		b.pauseUntil(b.now().Add(wait))
		log.WarnContext(ctx, "Telegram flood wait; pausing backfills", "error_class", class, "flood_wait", wait)
		b.requeue(ctx, job, class, log)
	case permanent(err):
		log.WarnContext(ctx, "Backfill job failed", "error_class", class)
		b.finish(ctx, job, service.JobFailed, class, log)
	case !b.connected(ctx):
		log.InfoContext(ctx, "Backfill interrupted while disconnected; requeued", "error_class", class)
		b.requeue(ctx, job, class, log)
	case b.jobFailed(job.ID) >= b.maxJobFailures:
		log.WarnContext(ctx, "Backfill job failed too many times in a row", "error_class", class, "consecutive_failures", b.maxJobFailures)
		b.finish(ctx, job, service.JobFailed, class, log)
	default:
		pause := b.retry
		if d, tripped := b.breaker.failed(); tripped {
			pause = max(pause, d)
			b.metrics.BreakerTripped(ctx, service.BreakerBackfill)
			log.WarnContext(ctx, "Too many consecutive backfill failures; pausing backfills",
				"consecutive_failures", b.breaker.n, "pause", d, "trips", b.breaker.trips)
		}
		b.pauseUntil(b.now().Add(pause))
		log.WarnContext(ctx, "Backfill page failed; requeued", "error_class", class, "retry_in", pause)
		b.requeue(ctx, job, class, log)
	}
}

// permanent reports whether retrying cannot help: the channel cannot be
// read, or Telegram refused the request itself (4xx other than a flood
// wait).
func permanent(err error) bool {
	if errors.Is(err, service.ErrChannelNotReadable) || errors.Is(err, service.ErrInvalidArgument) {
		return true
	}
	var rpc *service.RPCError
	return errors.As(err, &rpc) && rpc.Code >= http.StatusBadRequest && rpc.Code < http.StatusInternalServerError &&
		rpc.Code != http.StatusUnauthorized && rpc.Code != 420
}

func (b *Backfill) connected(ctx context.Context) bool {
	return b.login.Status(ctx).Connection.State == service.ConnectionConnected
}

// jobFailed counts a consecutive failure of the job and returns the count.
func (b *Backfill) jobFailed(id int64) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.jobFailures[id]++
	return b.jobFailures[id]
}

// jobSucceeded resets the job's consecutive failures.
func (b *Backfill) jobSucceeded(id int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.jobFailures, id)
}

func (b *Backfill) finish(ctx context.Context, job service.ClaimedJob, status service.JobStatus, class string, log *slog.Logger) {
	b.jobSucceeded(job.ID)
	bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), bookkeepingTimeout)
	defer cancel()
	err := b.write(bctx, func(ctx context.Context) error { return b.jobs.FinishJob(ctx, job.ID, status, class) })
	switch {
	case err == nil:
		log.InfoContext(bctx, "Backfill job finished", "status", status, "error_class", class)
		b.metrics.BackfillJobFinished(bctx, status)
		b.jobEnded(bctx, job)
	case errors.Is(err, service.ErrJobStateConflict):
		log.InfoContext(bctx, "Backfill job cancelled before it finished")
		b.metrics.BackfillJobFinished(bctx, service.JobCancelled)
		b.jobEnded(bctx, job)
	default:
		b.writeFailed(bctx, err, log)
	}
}

// jobEnded reports an ended job's channel, unless the lock is lost.
func (b *Backfill) jobEnded(ctx context.Context, job service.ClaimedJob) {
	if b.fenced() {
		return
	}
	bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), bookkeepingTimeout)
	defer cancel()
	b.finished(bctx, job.ChannelID)
}

func (b *Backfill) requeue(ctx context.Context, job service.ClaimedJob, reason string, log *slog.Logger) {
	bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), bookkeepingTimeout)
	defer cancel()
	err := b.write(bctx, func(ctx context.Context) error { return b.jobs.RequeueJob(ctx, job.ID) })
	switch {
	case err == nil:
		log.InfoContext(bctx, "Backfill job requeued; it resumes from its cursor", "reason", reason)
	case errors.Is(err, service.ErrJobStateConflict):
		log.InfoContext(bctx, "Backfill job cancelled")
	default:
		b.writeFailed(bctx, err, log)
	}
}

// writeFailed logs a transition that could not be recorded. A job left
// running is requeued at the next start.
func (b *Backfill) writeFailed(ctx context.Context, err error, log *slog.Logger) {
	if errors.Is(err, service.ErrFenced) {
		log.WarnContext(ctx, "Instance lock lost; leaving the backfill job for the instance that holds it")
		return
	}
	log.ErrorContext(ctx, "Recording the backfill job failed; it is requeued at the next start", "error_class", service.ClassDB)
}

// write runs a transition, retrying with a short, doubling backoff until
// ctx ends. A state conflict is final, and nothing is written once the
// instance lock is lost.
func (b *Backfill) write(ctx context.Context, f func(context.Context) error) error {
	delay := writeRetryBase
	for {
		if b.fenced() {
			return service.ErrFenced
		}
		err := f(ctx)
		if err == nil || errors.Is(err, service.ErrJobStateConflict) || errors.Is(err, service.ErrJobNotFound) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-b.fence:
			return service.ErrFenced
		case <-b.after(delay):
		}
		delay *= 2
	}
}

func (b *Backfill) idle(ctx context.Context, changed <-chan struct{}) {
	select {
	case <-ctx.Done():
	case <-b.fence:
	case <-changed:
	case <-b.wake:
	case <-b.after(b.idlePoll):
	}
}

func (b *Backfill) sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-b.fence:
	case <-b.after(d):
	}
}

func (b *Backfill) fenced() bool {
	select {
	case <-b.fence:
		return true
	default:
		return false
	}
}

func (b *Backfill) pausedFor() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pausedUntil.Sub(b.now())
}

func (b *Backfill) pauseUntil(t time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if t.After(b.pausedUntil) {
		b.pausedUntil = t
	}
}

// breaker counts consecutive failures: after n in a row it trips with a
// pause of base, doubled at each consecutive trip up to max. Only the run
// goroutine uses it.
type breaker struct {
	n         int
	base, max time.Duration
	failures  int
	trips     int
}

// failed counts a failure and returns the pause when it trips.
func (br *breaker) failed() (time.Duration, bool) {
	br.failures++
	if br.failures < br.n {
		return 0, false
	}
	d := br.base
	for i := 0; i < br.trips && d < br.max; i++ {
		d *= 2
	}
	d = min(d, br.max)
	br.trips++
	br.failures = 0
	return d, true
}

func (br *breaker) succeeded() { br.failures, br.trips = 0, 0 }
