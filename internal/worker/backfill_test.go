package worker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

const (
	bfChannel   = 1001
	bfPageDelay = 3 * time.Second
	bfIdlePoll  = time.Hour
)

// docKey is the dedupe key of a document.
type docKey struct{ channel, message, document int64 }

// fakeQueue is the backfill job queue and the documents table in memory.
type fakeQueue struct {
	mu        sync.Mutex
	jobs      []*service.ClaimedJob
	docs      map[docKey]service.NewDocument
	cursor    map[int64]int64
	failNext  int
	requeued  int
	recovered int64
}

func newFakeQueue() *fakeQueue {
	return &fakeQueue{docs: map[docKey]service.NewDocument{}, cursor: map[int64]int64{}}
}

func (q *fakeQueue) add(from, to int64, mimes ...string) int64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(mimes) == 0 {
		mimes = []string{"application/pdf"}
	}
	id := int64(len(q.jobs) + 1)
	q.jobs = append(q.jobs, &service.ClaimedJob{
		Job:       service.Job{ID: id, ChannelID: bfChannel, Status: service.JobQueued, FromMessageID: from, ToMessageID: to},
		MimeTypes: mimes,
	})
	return id
}

func (q *fakeQueue) job(id int64) service.Job {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.jobs[id-1].Job
}

func (q *fakeQueue) set(id int64, f func(*service.Job)) {
	q.mu.Lock()
	defer q.mu.Unlock()
	f(&q.jobs[id-1].Job)
}

func (q *fakeQueue) documents() map[docKey]service.NewDocument {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := map[docKey]service.NewDocument{}
	for k, v := range q.docs {
		out[k] = v
	}
	return out
}

func (q *fakeQueue) ClaimNextJob(context.Context) (service.ClaimedJob, bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, j := range q.jobs {
		if j.Status == service.JobQueued {
			j.Status = service.JobRunning
			j.StartedAt = time.Unix(1, 0)
			return *j, true, nil
		}
	}
	return service.ClaimedJob{}, false, nil
}

func (q *fakeQueue) running(id int64) (*service.ClaimedJob, error) {
	j := q.jobs[id-1]
	if j.Status != service.JobRunning {
		return nil, service.ErrJobStateConflict
	}
	return j, nil
}

func (q *fakeQueue) CheckpointJob(_ context.Context, id int64, page service.BackfillPage) (service.PageResult, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.failNext > 0 {
		q.failNext--
		return service.PageResult{}, errors.New("dial tcp: connection refused")
	}
	j, err := q.running(id)
	if err != nil {
		return service.PageResult{}, err
	}
	var res service.PageResult
	for _, d := range page.Documents {
		k := docKey{j.ChannelID, d.MessageID, d.DocumentID}
		if _, ok := q.docs[k]; ok {
			continue
		}
		q.docs[k] = d
		if d.SkipReason != "" {
			res.Skipped++
		} else {
			res.Queued++
		}
	}
	j.CursorMessageID = page.Cursor
	j.MessagesScanned += int64(page.Scanned)
	j.DocumentsQueued += int64(res.Queued)
	j.DocumentsSkipped += int64(res.Skipped)
	if c, ok := q.cursor[j.ChannelID]; !ok || page.Cursor < c {
		q.cursor[j.ChannelID] = page.Cursor
	}
	return res, nil
}

func (q *fakeQueue) FinishJob(_ context.Context, id int64, status service.JobStatus, lastError string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	j, err := q.running(id)
	if err != nil {
		return err
	}
	j.Status, j.LastError, j.FinishedAt = status, lastError, time.Unix(2, 0)
	return nil
}

func (q *fakeQueue) RequeueJob(_ context.Context, id int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	j, err := q.running(id)
	if err != nil {
		return err
	}
	j.Status, j.StartedAt = service.JobQueued, time.Time{}
	q.requeued++
	return nil
}

func (q *fakeQueue) RequeueRunningJobs(context.Context) (int64, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	var n int64
	for _, j := range q.jobs {
		if j.Status == service.JobRunning {
			j.Status, j.StartedAt = service.JobQueued, time.Time{}
			n++
		}
	}
	q.recovered += n
	return n, nil
}

// fakeHistory serves a channel's messages like Telegram's getHistory.
type fakeHistory struct {
	mu        sync.Mutex
	msgs      []service.HistoryMessage // newest first
	protected bool
	// deleted messages count toward the page and LowestID but are not
	// returned, like messageEmpty.
	deleted    map[int64]bool
	reqs       []service.HistoryRequest
	errs       []error // returned by the next calls, in order
	beforeCall func(n int, ctx context.Context) error
}

// newFakeHistory makes messages 1..n. Every third has a PDF, every fifth a
// ZIP, message 7 is protected, the others have no document.
func newFakeHistory(n int) *fakeHistory {
	h := &fakeHistory{}
	for id := int64(n); id >= 1; id-- {
		m := service.HistoryMessage{ID: id, Date: time.Unix(id, 0)}
		switch {
		case id%3 == 0:
			m.Document = &service.HistoryDocument{ID: 100 + id, MimeType: "Application/PDF", Size: id, FileName: "doc.pdf"}
		case id%5 == 0:
			m.Document = &service.HistoryDocument{ID: 100 + id, MimeType: "application/zip", Size: id}
		}
		if id == 7 {
			m.Noforwards = true
			m.Document = &service.HistoryDocument{ID: 107, MimeType: "application/pdf", Size: 7}
		}
		h.msgs = append(h.msgs, m)
	}
	return h
}

func (h *fakeHistory) History(ctx context.Context, req service.HistoryRequest) (service.HistoryPage, error) {
	h.mu.Lock()
	h.reqs = append(h.reqs, req)
	n := len(h.reqs)
	hook := h.beforeCall
	var err error
	if len(h.errs) > 0 {
		err, h.errs = h.errs[0], h.errs[1:]
	}
	h.mu.Unlock()
	if hook != nil {
		if err := hook(n, ctx); err != nil {
			return service.HistoryPage{}, err
		}
	}
	if err != nil {
		return service.HistoryPage{}, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	page := service.HistoryPage{ChannelProtected: h.protected}
	n = 0
	for _, m := range h.msgs {
		if n == req.Limit {
			break
		}
		if (req.OffsetID == 0 || m.ID < req.OffsetID) && m.ID > req.MinID {
			n++
			page.LowestID = m.ID
			if !h.deleted[m.ID] {
				page.Messages = append(page.Messages, m)
			}
		}
	}
	return page, nil
}

func (h *fakeHistory) requests() []service.HistoryRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.reqs)
}

type countWaker struct {
	mu sync.Mutex
	n  int
}

func (w *countWaker) Wake() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.n++
}

func (w *countWaker) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.n
}

type bfHarness struct {
	clock   *clock
	queue   *fakeQueue
	hist    *fakeHistory
	login   *fakeLogin
	waker   *countWaker
	fence   chan struct{}
	metrics *recMetrics
	runner  *Backfill
}

func newBFHarness(t *testing.T, messages, pageSize int) *bfHarness {
	t.Helper()
	h := &bfHarness{clock: newClock(), queue: newFakeQueue(), hist: newFakeHistory(messages),
		login: newFakeLogin(service.StateAuthorized), waker: &countWaker{}, fence: make(chan struct{}), metrics: &recMetrics{}}
	var err error
	h.runner, err = NewBackfill(BackfillConfig{
		Jobs: h.queue, Telegram: h.hist, AccessHashes: fakeHashes{}, Login: h.login, Downloads: h.waker, Fence: h.fence,
		PageSize: pageSize, PageDelay: bfPageDelay, IdlePoll: bfIdlePoll, BreakerFailures: 3,
		Now: h.clock.Now, After: h.clock.After, Metrics: h.metrics,
	})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// autoAdvance fires every wait shorter than the idle poll at once, as if
// that time had passed, and records it; it stops at the end of the test.
// An idle-poll wait is sent on idle, so the test can see the runner idle.
func (h *bfHarness) autoAdvance(t *testing.T) (waits func() []time.Duration, idle <-chan struct{}) {
	t.Helper()
	var (
		mu  sync.Mutex
		got []time.Duration
	)
	idleCh := make(chan struct{}, 100)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case d := <-h.clock.waits:
				if d >= bfIdlePoll {
					idleCh <- struct{}{}
					continue
				}
				mu.Lock()
				got = append(got, d)
				mu.Unlock()
				h.clock.advance(d)
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-done })
	return func() []time.Duration {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got)
	}, idleCh
}

// runOne claims the next job and runs it synchronously.
func (h *bfHarness) runOne(ctx context.Context, t *testing.T) service.ClaimedJob {
	t.Helper()
	job, found, err := h.queue.ClaimNextJob(ctx)
	if err != nil || !found {
		t.Fatalf("ClaimNextJob() = %v, %v", found, err)
	}
	h.runner.runJob(ctx, testUserID, job)
	return job
}

func TestBackfillWalksTheWholeHistory(t *testing.T) {
	h := newBFHarness(t, 250, 100)
	waits, _ := h.autoAdvance(t)
	id := h.queue.add(0, 0)
	h.runOne(t.Context(), t)

	job := h.queue.job(id)
	if job.Status != service.JobDone || job.CursorMessageID != 1 || job.MessagesScanned != 250 {
		t.Fatalf("job = %+v", job)
	}
	docs := h.queue.documents()
	// 83 multiples of 3 (PDF, any case) plus message 7; ZIPs are filtered out.
	if len(docs) != 84 || job.DocumentsQueued != 83 || job.DocumentsSkipped != 1 {
		t.Errorf("documents = %d, queued %d, skipped %d", len(docs), job.DocumentsQueued, job.DocumentsSkipped)
	}
	if d := docs[docKey{bfChannel, 7, 107}]; d.SkipReason != service.SkipNoforwardsMessage {
		t.Errorf("protected message = %+v", d)
	}
	if d := docs[docKey{bfChannel, 9, 109}]; d.SkipReason != "" || d.FileName != "doc.pdf" || d.Size != 9 || d.MimeType != "Application/PDF" {
		t.Errorf("message 9 = %+v", d)
	}
	if _, ok := docs[docKey{bfChannel, 10, 110}]; ok {
		t.Error("a ZIP was recorded with a PDF filter")
	}
	reqs := h.hist.requests()
	if len(reqs) != 3 || reqs[0].OffsetID != 0 || reqs[1].OffsetID != 151 || reqs[2].OffsetID != 51 ||
		reqs[0].Limit != 100 || reqs[0].AccessHash != -555 || reqs[0].ChannelID != bfChannel {
		t.Errorf("requests = %+v", reqs)
	}
	if got := waits(); !slices.Equal(got, []time.Duration{bfPageDelay, bfPageDelay}) {
		t.Errorf("waits = %v, want two page delays", got)
	}
	if h.waker.count() != 3 || h.queue.cursor[bfChannel] != 1 {
		t.Errorf("wakes = %d, channel cursor = %d", h.waker.count(), h.queue.cursor[bfChannel])
	}
}

func TestBackfillHonoursTheRangeAndTheChannelProtection(t *testing.T) {
	h := newBFHarness(t, 250, 100)
	h.autoAdvance(t)
	h.hist.protected = true
	id := h.queue.add(20, 40)
	h.runOne(t.Context(), t)

	job := h.queue.job(id)
	if job.Status != service.JobDone || job.MessagesScanned != 21 || job.CursorMessageID != 20 {
		t.Fatalf("job = %+v", job)
	}
	reqs := h.hist.requests()
	if len(reqs) != 1 || reqs[0].OffsetID != 41 || reqs[0].MinID != 19 {
		t.Errorf("requests = %+v, want one page below 41 and above 19", reqs)
	}
	docs := h.queue.documents()
	if len(docs) != 7 || job.DocumentsSkipped != 7 || job.DocumentsQueued != 0 {
		t.Fatalf("documents = %d, job %+v", len(docs), job)
	}
	for k, d := range docs {
		if d.SkipReason != service.SkipNoforwardsChannel {
			t.Errorf("document %+v skip reason = %q, want noforwards_channel", k, d.SkipReason)
		}
	}
	if h.waker.count() != 0 {
		t.Error("only skipped documents, yet the download worker was woken")
	}
}

func TestBackfillMimeFilter(t *testing.T) {
	h := newBFHarness(t, 30, 100)
	h.autoAdvance(t)
	id := h.queue.add(0, 0, "application/zip")
	h.runOne(t.Context(), t)
	docs := h.queue.documents()
	if len(docs) != 4 || h.queue.job(id).DocumentsQueued != 4 { // 5, 10, 20, 25; 15 and 30 are PDFs
		t.Errorf("documents = %v", docs)
	}
}

func TestBackfillResumesAfterACrashMidWalk(t *testing.T) {
	h := newBFHarness(t, 250, 100)
	h.autoAdvance(t)
	id := h.queue.add(0, 0)
	ctx, crash := context.WithCancel(t.Context())
	// The process dies while the second page is fetched.
	h.hist.beforeCall = func(n int, ctx context.Context) error {
		if n == 2 {
			crash()
			return ctx.Err()
		}
		return nil
	}
	h.runOne(ctx, t)
	// Left as if the process had crashed: still running.
	h.queue.set(id, func(j *service.Job) { j.Status, j.StartedAt = service.JobRunning, time.Unix(1, 0) })
	if job := h.queue.job(id); job.CursorMessageID != 151 || job.MessagesScanned != 100 {
		t.Fatalf("after the crash: %+v", job)
	}
	before := len(h.queue.documents())

	// A new runner on the same queue recovers the job and resumes.
	h.hist.beforeCall = nil
	h2 := newBFHarness(t, 250, 100)
	h2.queue, h2.hist = h.queue, h.hist
	h2.runner.jobs, h2.runner.tg = h.queue, h.hist
	_, idle := h2.autoAdvance(t)
	if err := h2.runner.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h2.runner.Shutdown(context.Background()) })
	<-idle

	job := h.queue.job(id)
	if h.queue.recovered != 1 || job.Status != service.JobDone || job.MessagesScanned != 250 || len(h.queue.documents()) != 84 || before != 33 {
		t.Fatalf("after resuming: job %+v, recovered %d, documents %d (before %d)", job, h.queue.recovered, len(h.queue.documents()), before)
	}
	reqs := h.hist.requests()
	if reqs[2].OffsetID != 151 {
		t.Errorf("resumed at offset %d, want 151", reqs[2].OffsetID)
	}
}

func TestBackfillDuplicatesAcrossJobsGiveOneDocument(t *testing.T) {
	h := newBFHarness(t, 60, 100)
	h.autoAdvance(t)
	first := h.queue.add(0, 0)
	h.runOne(t.Context(), t)
	second := h.queue.add(1, 30)
	h.runOne(t.Context(), t)
	if n := len(h.queue.documents()); n != 21 {
		t.Errorf("documents = %d, want 21", n)
	}
	if j := h.queue.job(first); j.DocumentsQueued != 20 || j.DocumentsSkipped != 1 {
		t.Errorf("first job = %+v", j)
	}
	if j := h.queue.job(second); j.Status != service.JobDone || j.DocumentsQueued != 0 || j.DocumentsSkipped != 0 || j.MessagesScanned != 30 {
		t.Errorf("second job = %+v", j)
	}
}

func TestBackfillCancelWhileRunningStopsAtAPageBoundary(t *testing.T) {
	h := newBFHarness(t, 250, 100)
	h.autoAdvance(t)
	id := h.queue.add(0, 0)
	h.hist.beforeCall = func(n int, _ context.Context) error {
		if n == 2 {
			h.queue.set(id, func(j *service.Job) { j.Status = service.JobCancelled })
		}
		return nil
	}
	h.runOne(t.Context(), t)
	job := h.queue.job(id)
	if job.Status != service.JobCancelled || job.CursorMessageID != 151 || job.MessagesScanned != 100 {
		t.Errorf("job = %+v", job)
	}
	if n := len(h.hist.requests()); n != 2 {
		t.Errorf("requests = %d, want 2", n)
	}
	if n := len(h.queue.documents()); n != 33 {
		t.Errorf("documents = %d: the page fetched after the cancel was recorded", n)
	}
}

func TestBackfillFloodWaitPausesTheRunner(t *testing.T) {
	h := newBFHarness(t, 150, 100)
	waits, idle := h.autoAdvance(t)
	id := h.queue.add(0, 0)
	h.hist.errs = []error{nil, &service.FloodWaitError{Wait: 45 * time.Second}}
	if err := h.runner.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.runner.Shutdown(context.Background()) })
	<-idle
	job := h.queue.job(id)
	if job.Status != service.JobDone || job.MessagesScanned != 150 || h.queue.requeued != 1 {
		t.Fatalf("job = %+v, requeued %d", job, h.queue.requeued)
	}
	if got := waits(); !slices.Equal(got, []time.Duration{bfPageDelay, 45 * time.Second}) {
		t.Errorf("waits = %v, want a page delay, then the flood wait", got)
	}
	reqs := h.hist.requests()
	if len(reqs) != 3 || reqs[2].OffsetID != 51 {
		t.Errorf("requests = %+v: the flooded page must be retried from the cursor", reqs)
	}
}

func TestBackfillShutdownCheckpointsAndRequeues(t *testing.T) {
	h := newBFHarness(t, 250, 100)
	h.autoAdvance(t)
	id := h.queue.add(0, 0)
	inFlight := make(chan struct{})
	h.hist.beforeCall = func(n int, ctx context.Context) error {
		if n == 2 {
			close(inFlight)
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	if err := h.runner.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	<-inFlight
	if err := h.runner.Shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	job := h.queue.job(id)
	if job.Status != service.JobQueued || !job.StartedAt.IsZero() || job.CursorMessageID != 151 || len(h.queue.documents()) != 33 {
		t.Errorf("after shutdown: %+v, documents %d", job, len(h.queue.documents()))
	}
}

func TestBackfillFailures(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		wantStatus  service.JobStatus
		wantError   string
		wantPause   time.Duration
		disconnect  bool
		noHash      bool
		wantRequeue bool
	}{
		{name: "channel private", err: &service.RPCError{Code: 400, Type: "CHANNEL_PRIVATE"}, wantStatus: service.JobFailed, wantError: "telegram:CHANNEL_PRIVATE"},
		{name: "not readable", err: service.ErrChannelNotReadable, wantStatus: service.JobFailed, wantError: service.ClassChannelNotReadable},
		{name: "server error", err: &service.RPCError{Code: 500, Type: "INTERNAL"}, wantStatus: service.JobQueued, wantPause: DefaultBackfillRetryPause, wantRequeue: true},
		{name: "network while disconnected", err: &service.ClientError{Cause: "*net.OpError"}, disconnect: true, wantStatus: service.JobQueued, wantRequeue: true},
		{name: "auth lost", err: &service.RPCError{Code: 401, Type: "AUTH_KEY_UNREGISTERED"}, wantStatus: service.JobQueued, wantPause: DefaultBackfillRetryPause, wantRequeue: true},
		{name: "no access hash", noHash: true, wantStatus: service.JobFailed, wantError: "no_access_hash"},
		{name: "request out of range", err: service.WithClass("history_request_invalid", fmt.Errorf("x: %w", service.ErrInvalidArgument)),
			wantStatus: service.JobFailed, wantError: "history_request_invalid"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newBFHarness(t, 50, 100)
			h.autoAdvance(t)
			id := h.queue.add(0, 0)
			if tt.err != nil {
				h.hist.errs = []error{tt.err}
			}
			h.login.disconnected = tt.disconnect
			job, _, _ := h.queue.ClaimNextJob(t.Context())
			if tt.noHash {
				job.ChannelID = 999
				h.queue.set(id, func(j *service.Job) { j.ChannelID = 999 })
			}
			h.runner.runJob(t.Context(), testUserID, job)
			got := h.queue.job(id)
			if got.Status != tt.wantStatus || got.LastError != tt.wantError {
				t.Errorf("job = %+v, want %s %q", got, tt.wantStatus, tt.wantError)
			}
			if p := max(h.runner.pausedFor(), 0); p != tt.wantPause {
				t.Errorf("paused for %v, want %v", p, tt.wantPause)
			}
			if (h.queue.requeued == 1) != tt.wantRequeue {
				t.Errorf("requeued %d", h.queue.requeued)
			}
		})
	}
}

func TestBackfillBreakerPausesAfterConsecutiveFailures(t *testing.T) {
	h := newBFHarness(t, 50, 100)
	h.autoAdvance(t)
	id := h.queue.add(0, 0)
	h.hist.errs = []error{&service.ClientError{Cause: "x"}, &service.ClientError{Cause: "x"}, &service.ClientError{Cause: "x"}}
	for i := range 3 {
		h.runOne(t.Context(), t)
		want := DefaultBackfillRetryPause
		if i == 2 {
			// The third failure trips the breaker: its pause is longer.
			want = max(DefaultBreakerBase, DefaultBackfillRetryPause)
		}
		if p := h.runner.pausedFor(); p != want {
			t.Fatalf("after failure %d paused for %v, want %v", i+1, p, want)
		}
		h.clock.advance(h.runner.pausedFor())
	}
	h.runOne(t.Context(), t)
	if job := h.queue.job(id); job.Status != service.JobDone {
		t.Errorf("job = %+v", job)
	}
	if h.runner.breaker.failures != 0 || h.runner.breaker.trips != 0 {
		t.Errorf("breaker not reset by a success: %+v", h.runner.breaker)
	}
}

func TestBackfillWritesNothingOnceFenced(t *testing.T) {
	h := newBFHarness(t, 250, 100)
	h.autoAdvance(t)
	id := h.queue.add(0, 0)
	h.hist.beforeCall = func(n int, _ context.Context) error {
		if n == 2 {
			close(h.fence)
		}
		return nil
	}
	h.runOne(t.Context(), t)
	job := h.queue.job(id)
	if job.Status != service.JobRunning || job.CursorMessageID != 151 || len(h.queue.documents()) != 33 {
		t.Errorf("after the fence: %+v, documents %d", job, len(h.queue.documents()))
	}
}

func TestBackfillRetriesACheckpointWrite(t *testing.T) {
	h := newBFHarness(t, 50, 100)
	waits, _ := h.autoAdvance(t)
	id := h.queue.add(0, 0)
	h.queue.failNext = 2
	h.runOne(t.Context(), t)
	if job := h.queue.job(id); job.Status != service.JobDone || len(h.queue.documents()) != 17 {
		t.Errorf("job = %+v", job)
	}
	if got := waits(); !slices.Equal(got, []time.Duration{writeRetryBase, 2 * writeRetryBase}) {
		t.Errorf("waits = %v", got)
	}
}

func TestBackfillIdlesWhileNotReadyAndWakes(t *testing.T) {
	h := newBFHarness(t, 10, 100)
	_, idle := h.autoAdvance(t)
	h.login.set(service.StateUnauthorized)
	id := h.queue.add(0, 0)
	if err := h.runner.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.runner.Shutdown(context.Background()) })
	<-idle
	if job := h.queue.job(id); job.Status != service.JobQueued || len(h.hist.requests()) != 0 {
		t.Fatalf("worked while unauthorized: %+v", job)
	}
	h.login.set(service.StateAuthorized)
	<-idle
	if job := h.queue.job(id); job.Status != service.JobDone {
		t.Fatalf("job = %+v after login", job)
	}
	// A new job wakes the idle runner.
	id2 := h.queue.add(0, 0)
	h.runner.Wake()
	<-idle
	if job := h.queue.job(id2); job.Status != service.JobDone {
		t.Fatalf("woken job = %+v", job)
	}
}

func TestNewBackfillValidates(t *testing.T) {
	ok := BackfillConfig{Jobs: newFakeQueue(), Telegram: &fakeHistory{}, AccessHashes: fakeHashes{}, Login: newFakeLogin(service.StateAuthorized)}
	if _, err := NewBackfill(ok); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*BackfillConfig){
		func(c *BackfillConfig) { c.Jobs = nil },
		func(c *BackfillConfig) { c.PageSize = 101 },
		func(c *BackfillConfig) { c.PageSize = -1 },
		func(c *BackfillConfig) { c.PageDelay = -1 },
		func(c *BackfillConfig) { c.BreakerFailures = -1 },
	} {
		c := ok
		mutate(&c)
		if _, err := NewBackfill(c); err == nil {
			t.Errorf("NewBackfill(%+v) succeeded", c)
		}
	}
}

// A page of deleted messages does not end the walk: the cursor moves past
// it to the lowest ID of the response.
func TestBackfillWalksPastAPageOfDeletedMessages(t *testing.T) {
	h := newBFHarness(t, 250, 100)
	h.autoAdvance(t)
	h.hist.deleted = map[int64]bool{}
	for id := int64(51); id <= 150; id++ {
		h.hist.deleted[id] = true
	}
	id := h.queue.add(0, 0)
	h.runOne(t.Context(), t)
	job := h.queue.job(id)
	if job.Status != service.JobDone || job.CursorMessageID != 1 || job.MessagesScanned != 150 {
		t.Fatalf("job = %+v, want done at cursor 1 with 150 messages scanned", job)
	}
	if n := len(h.hist.requests()); n != 3 {
		t.Errorf("history requests = %d, want 3 (the last page reaches message 1)", n)
	}
}

// The runner does not call Telegram while the client honours a flood
// wait: it pauses until the wait ends.
func TestBackfillHonoursTheClientFloodWait(t *testing.T) {
	h := newBFHarness(t, 10, 100)
	waits, idle := h.autoAdvance(t)
	h.login.floodWaits = []time.Duration{10 * time.Minute}
	id := h.queue.add(0, 0)
	if err := h.runner.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.runner.Shutdown(context.Background()) })
	<-idle
	if job := h.queue.job(id); job.Status != service.JobDone {
		t.Fatalf("job = %+v", job)
	}
	if w := waits(); len(w) == 0 || w[0] != 10*time.Minute {
		t.Errorf("waits = %v, want the 10m flood wait before any request", w)
	}
}

// A job that keeps failing while connected ends failed with its class.
func TestBackfillFailsAJobAfterConsecutiveFailures(t *testing.T) {
	h := newBFHarness(t, 50, 100)
	h.autoAdvance(t)
	h.runner.maxJobFailures = 4
	id := h.queue.add(0, 0)
	for range 4 {
		h.hist.errs = append(h.hist.errs, &service.RPCError{Code: 500, Type: "INTERNAL"})
	}
	for i := range 4 {
		h.runOne(t.Context(), t)
		want := service.JobQueued
		if i == 3 {
			want = service.JobFailed
		}
		if job := h.queue.job(id); job.Status != want {
			t.Fatalf("after failure %d job = %+v, want %s", i+1, job, want)
		}
		h.clock.advance(max(h.runner.pausedFor(), 0))
	}
	if job := h.queue.job(id); job.LastError != "telegram:INTERNAL" {
		t.Errorf("last error = %q", job.LastError)
	}
	if len(h.runner.jobFailures) != 0 {
		t.Errorf("failure counts kept after the job ended: %v", h.runner.jobFailures)
	}
}

// A successful page resets the job's failure count.
func TestBackfillSuccessResetsTheJobFailures(t *testing.T) {
	h := newBFHarness(t, 250, 100)
	h.autoAdvance(t)
	h.runner.maxJobFailures = 2
	id := h.queue.add(0, 0)
	h.hist.errs = []error{&service.RPCError{Code: 500, Type: "INTERNAL"}}
	h.runOne(t.Context(), t)
	h.clock.advance(max(h.runner.pausedFor(), 0))
	// One page succeeds, then the next fails: one failure in a row.
	h.hist.beforeCall = func(n int, _ context.Context) error {
		if n == 3 {
			return &service.RPCError{Code: 500, Type: "INTERNAL"}
		}
		return nil
	}
	h.runOne(t.Context(), t)
	if job := h.queue.job(id); job.Status != service.JobQueued {
		t.Fatalf("job = %+v, want queued after a success between failures", job)
	}
}

// An ended job reports its channel, so a pending gap can follow it; a job
// requeued at shutdown does not.
func TestBackfillReportsEndedJobs(t *testing.T) {
	tests := []struct {
		name   string
		cancel bool
		fail   bool
		want   []int64
	}{
		{name: "done", want: []int64{bfChannel}},
		{name: "cancelled", cancel: true, want: []int64{bfChannel}},
		{name: "failed", fail: true, want: []int64{bfChannel}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newBFHarness(t, 250, 100)
			var got []int64
			h.runner.finished = func(_ context.Context, channelID int64) { got = append(got, channelID) }
			h.autoAdvance(t)
			id := h.queue.add(0, 0)
			h.hist.beforeCall = func(n int, _ context.Context) error {
				switch {
				case tt.cancel && n == 2:
					h.queue.set(id, func(j *service.Job) { j.Status = service.JobCancelled })
				case tt.fail:
					return service.ErrChannelNotReadable
				}
				return nil
			}
			h.runOne(t.Context(), t)
			if !slices.Equal(got, tt.want) {
				t.Errorf("reported %v, want %v", got, tt.want)
			}
		})
	}

	h := newBFHarness(t, 250, 100)
	var got []int64
	h.runner.finished = func(_ context.Context, channelID int64) { got = append(got, channelID) }
	h.queue.add(0, 0)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	h.runOne(ctx, t)
	if len(got) != 0 {
		t.Errorf("a requeued job was reported: %v", got)
	}
}
