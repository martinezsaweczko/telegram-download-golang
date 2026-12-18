package worker

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// clock is a manual clock. After records every wait on waits, so a test
// can see the worker idle without sleeping.
type clock struct {
	mu    sync.Mutex
	now   time.Time
	timer []pendingTimer
	waits chan time.Duration
}

type pendingTimer struct {
	at time.Time
	ch chan time.Time
}

func newClock() *clock {
	return &clock{now: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC), waits: make(chan time.Duration, 1000)}
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	c.timer = append(c.timer, pendingTimer{at: c.now.Add(d), ch: ch})
	c.waits <- d
	return ch
}

// advance moves the clock and fires the timers that are due.
func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	kept := c.timer[:0]
	for _, t := range c.timer {
		if !t.at.After(c.now) {
			t.ch <- c.now
			continue
		}
		kept = append(kept, t)
	}
	c.timer = kept
}

// row is a document in fakeDocs.
type row struct {
	doc          service.Document
	status       string
	nextAttempt  time.Time
	skipReason   service.SkipReason
	lastError    string
	storedPath   string
	sha          [32]byte
	downloadedAt time.Time
	updatedAt    time.Time
}

// fakeDocs is the document queue in memory.
type fakeDocs struct {
	clock *clock
	mu    sync.Mutex
	rows  []*row
	// claimed receives every claimed document ID.
	claimed chan int64
	// recorded receives every recorded outcome as "<status>:<id>".
	recorded chan string
	claimErr error
	// failWrites makes that many outcome writes fail first.
	failWrites int
	// writes counts outcome write calls.
	writes int
}

func newFakeDocs(c *clock) *fakeDocs {
	return &fakeDocs{clock: c, claimed: make(chan int64, 100), recorded: make(chan string, 100)}
}

func (f *fakeDocs) add(doc service.Document) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows = append(f.rows, &row{doc: doc, status: "queued", nextAttempt: f.clock.Now()})
}

// addDone adds a done document downloaded at the given time.
func (f *fakeDocs) addDone(id int64, path string, size int64, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows = append(f.rows, &row{doc: service.Document{ID: id, SizeBytes: size}, status: "done", storedPath: path, downloadedAt: at})
}

func (f *fakeDocs) get(id int64) row {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.rows {
		if r.doc.ID == id {
			return *r
		}
	}
	return row{}
}

func (f *fakeDocs) find(id int64, status string) (*row, error) {
	for _, r := range f.rows {
		if r.doc.ID == id {
			if r.status != status {
				return nil, service.ErrDocumentStateConflict
			}
			return r, nil
		}
	}
	return nil, service.ErrDocumentStateConflict
}

func (f *fakeDocs) ClaimNext(context.Context) (service.Document, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.claimErr != nil {
		return service.Document{}, false, f.claimErr
	}
	now := f.clock.Now()
	var best *row
	for _, r := range f.rows {
		if r.status != "queued" || r.nextAttempt.After(now) {
			continue
		}
		if best == nil || r.nextAttempt.Before(best.nextAttempt) || (r.nextAttempt.Equal(best.nextAttempt) && r.doc.ID < best.doc.ID) {
			best = r
		}
	}
	if best == nil {
		return service.Document{}, false, nil
	}
	best.status = "downloading"
	best.updatedAt = now
	best.doc.Attempts++
	f.claimed <- best.doc.ID
	return best.doc, true, nil
}

func (f *fakeDocs) outcome(id int64, from, to string, apply func(*row)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes++
	if f.failWrites > 0 {
		f.failWrites--
		return errors.New("dial tcp 10.0.0.5:3306: connect: connection refused")
	}
	r, err := f.find(id, from)
	if err != nil {
		return err
	}
	r.status = to
	r.updatedAt = f.clock.Now()
	apply(r)
	f.recorded <- to + ":" + string(rune('0'+id))
	return nil
}

func (f *fakeDocs) MarkDone(_ context.Context, id int64, path string, sha [32]byte, at time.Time) error {
	return f.outcome(id, "downloading", "done", func(r *row) { r.storedPath, r.sha, r.downloadedAt = path, sha, at })
}

func (f *fakeDocs) MarkSkipped(_ context.Context, id int64, reason service.SkipReason) error {
	return f.outcome(id, "downloading", "skipped", func(r *row) { r.skipReason = reason })
}

func (f *fakeDocs) MarkFailed(_ context.Context, id int64, reason service.FailReason, detail string) error {
	return f.outcome(id, "downloading", "failed", func(r *row) {
		r.lastError = string(reason)
		if detail != "" {
			r.lastError += ": " + detail
		}
	})
}

func (f *fakeDocs) Requeue(_ context.Context, id int64, p service.RequeueParams) error {
	return f.outcome(id, "downloading", "queued", func(r *row) {
		r.nextAttempt, r.lastError = p.NextAttemptAt, p.LastError
		if p.RefundAttempt {
			r.doc.Attempts--
		}
	})
}

func (f *fakeDocs) RequeueDownloading(context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for _, r := range f.rows {
		if r.status == "downloading" {
			r.status = "queued"
			n++
		}
	}
	return n, nil
}

func (f *fakeDocs) RequeueStaleDownloading(_ context.Context, olderThan time.Duration) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	cutoff := f.clock.Now().Add(-olderThan)
	for _, r := range f.rows {
		if r.status == "downloading" && r.updatedAt.Before(cutoff) {
			r.status = "queued"
			n++
			f.recorded <- "stale:" + string(rune('0'+r.doc.ID))
		}
	}
	return n, nil
}

func (f *fakeDocs) FailDone(_ context.Context, id int64, reason service.FailReason) error {
	return f.outcome(id, "done", "failed", func(r *row) { r.storedPath, r.lastError = "", string(reason) })
}

func (f *fakeDocs) SumDoneBytes(context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var sum int64
	for _, r := range f.rows {
		if r.status == "done" {
			sum += r.doc.SizeBytes
		}
	}
	return sum, nil
}

// setDownloading puts a row in downloading, claimed at the given time.
func (f *fakeDocs) setDownloading(id int64, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.rows {
		if r.doc.ID == id {
			r.status, r.updatedAt = "downloading", at
		}
	}
}

func (f *fakeDocs) ListOldestDone(_ context.Context, limit int, exclude int64) ([]service.StoredDocument, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var done []*row
	for _, r := range f.rows {
		if r.status == "done" && r.doc.ID != exclude {
			done = append(done, r)
		}
	}
	slices.SortFunc(done, func(a, b *row) int {
		return cmp.Or(a.downloadedAt.Compare(b.downloadedAt), cmp.Compare(a.doc.ID, b.doc.ID))
	})
	var out []service.StoredDocument
	for _, r := range done[:min(limit, len(done))] {
		out = append(out, service.StoredDocument{ID: r.doc.ID, StoredPath: r.storedPath, SizeBytes: r.doc.SizeBytes})
	}
	return out, nil
}

func (f *fakeDocs) ListDoneAfter(_ context.Context, after int64, limit int) ([]service.StoredDocument, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []service.StoredDocument
	for _, r := range f.rows {
		if r.status == "done" && r.doc.ID > after && len(out) < limit {
			out = append(out, service.StoredDocument{ID: r.doc.ID, StoredPath: r.storedPath, SizeBytes: r.doc.SizeBytes})
		}
	}
	slices.SortFunc(out, func(a, b service.StoredDocument) int { return cmp.Compare(a.ID, b.ID) })
	return out, nil
}

func (f *fakeDocs) MarkEvicted(_ context.Context, id int64) error {
	return f.outcome(id, "done", "evicted", func(r *row) { r.storedPath = "" })
}

// fakeFiles is a file store in memory with a fixed capacity.
type fakeFiles struct {
	mu       sync.Mutex
	capacity int64
	files    map[string][]byte
	temps    int
	deleted  []string
	// saveErr fails Save after fill; afterSave runs once a file is in
	// place; deleteFinalErr fails DeleteFinal.
	saveErr        error
	afterSave      func()
	deleteFinalErr error
}

func newFakeFiles(capacity int64) *fakeFiles {
	return &fakeFiles{capacity: capacity, files: map[string][]byte{}}
}

type memWriter struct {
	mu  sync.Mutex
	buf []byte
}

func (m *memWriter) WriteAt(p []byte, off int64) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if int(off)+len(p) > len(m.buf) {
		return 0, errors.New("write past the size")
	}
	copy(m.buf[off:], p)
	return len(p), nil
}

func (f *fakeFiles) Save(ctx context.Context, spec service.FileSpec, fill service.FillFunc) (service.StoredFile, error) {
	w := &memWriter{buf: make([]byte, spec.Size)}
	if err := fill(ctx, w); err != nil {
		return service.StoredFile{}, err
	}
	if err := ctx.Err(); err != nil {
		return service.StoredFile{}, err
	}
	if f.saveErr != nil {
		return service.StoredFile{}, f.saveErr
	}
	path := pathFor(spec.MessageID)
	f.mu.Lock()
	f.files[path] = w.buf
	hook := f.afterSave
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return service.StoredFile{Path: path, SHA256: sha256.Sum256(w.buf), Size: spec.Size}, nil
}

func (f *fakeFiles) DeleteFinal(ctx context.Context, spec service.FileSpec) error {
	if f.deleteFinalErr != nil {
		return f.deleteFinalErr
	}
	return f.Delete(ctx, pathFor(spec.MessageID))
}

func (f *fakeFiles) Delete(_ context.Context, path string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.files, path)
	f.deleted = append(f.deleted, path)
	return nil
}

func (f *fakeFiles) Exists(_ context.Context, path string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.files[path]
	return ok, nil
}

func (f *fakeFiles) EnsureMeta(context.Context, string, string) (bool, error) {
	return false, nil
}

func (f *fakeFiles) CleanStaleTemps(context.Context) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := f.temps
	f.temps = 0
	return n, nil
}

func (f *fakeFiles) Usage(context.Context) (service.DiskUsage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var used int64
	for _, b := range f.files {
		used += int64(len(b))
	}
	return service.DiskUsage{UsedBytes: used, AvailableBytes: f.capacity - used}, nil
}

func (f *fakeFiles) put(path string, size int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[path] = make([]byte, size)
}

func (f *fakeFiles) has(path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.files[path]
	return ok
}

func pathFor(messageID int64) string { return "1001/" + string(rune('0'+messageID)) + "-1.pdf" }

// fakeTelegram answers FetchDocument per message ID.
type fakeTelegram struct {
	mu      sync.Mutex
	results map[int64][]fetchReply
	refs    []service.DocumentRef
	// onFetch runs at each fetch.
	onFetch func()
}

type fetchReply struct {
	res service.FetchResult
	err error
}

func newFakeTelegram() *fakeTelegram { return &fakeTelegram{results: map[int64][]fetchReply{}} }

// reply queues answers for a message; the last one repeats.
func (f *fakeTelegram) reply(messageID int64, replies ...fetchReply) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.results[messageID] = append(f.results[messageID], replies...)
}

func (f *fakeTelegram) FetchDocument(_ context.Context, ref service.DocumentRef) (service.FetchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refs = append(f.refs, ref)
	if f.onFetch != nil {
		f.onFetch()
	}
	q := f.results[ref.MessageID]
	if len(q) == 0 {
		return service.FetchResult{}, errors.New("fake: no reply")
	}
	r := q[0]
	if len(q) > 1 {
		f.results[ref.MessageID] = q[1:]
	}
	return r.res, r.err
}

func downloadable(file service.RemoteFile) fetchReply {
	return fetchReply{res: service.FetchResult{Verdict: service.VerdictDownloadable, File: file}}
}

func verdict(v service.RemoteVerdict) fetchReply {
	return fetchReply{res: service.FetchResult{Verdict: v}}
}

// fakeFile is a remote document.
type fakeFile struct {
	data []byte
	err  error
	// started, when set, is closed when Download starts, and Download
	// then blocks until its context ends.
	started chan struct{}
}

func (f *fakeFile) Size() int64      { return int64(len(f.data)) }
func (f *fakeFile) MimeType() string { return "application/pdf" }

func (f *fakeFile) Download(ctx context.Context, w io.WriterAt) error {
	if f.started != nil {
		close(f.started)
		<-ctx.Done()
		return ctx.Err()
	}
	if f.err != nil {
		return f.err
	}
	_, err := w.WriteAt(f.data, 0)
	return err
}

// fakeHashes knows the access hash of channel 1001.
type fakeHashes struct{}

func (fakeHashes) GetChannelAccessHash(_ context.Context, userID, channelID int64) (int64, bool, error) {
	if userID == testUserID && channelID == 1001 {
		return -555, true, nil
	}
	return 0, false, nil
}

const testUserID = 77

// fakeLogin is a login state.
type fakeLogin struct {
	mu           sync.Mutex
	state        service.LoginState
	disconnected bool
	// floodWaits are reported by the next Status calls, one each.
	floodWaits []time.Duration
	changed    chan struct{}
}

func newFakeLogin(state service.LoginState) *fakeLogin {
	return &fakeLogin{state: state, changed: make(chan struct{})}
}

func (l *fakeLogin) Status(context.Context) service.LoginStatus {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := service.LoginStatus{State: l.state, Connection: service.ConnectionStatus{State: service.ConnectionConnected}}
	if l.disconnected {
		st.Connection.State = service.ConnectionDisconnected
	}
	if l.state == service.StateAuthorized {
		st.User = &service.TelegramUser{ID: testUserID}
	}
	if len(l.floodWaits) > 0 {
		st.FloodWait, l.floodWaits = l.floodWaits[0], l.floodWaits[1:]
	}
	return st
}

func (l *fakeLogin) Changed() <-chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.changed
}

func (l *fakeLogin) set(state service.LoginState) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.state = state
	close(l.changed)
	l.changed = make(chan struct{})
}

// recMetrics records every metric event as a short string.
type recMetrics struct {
	mu     sync.Mutex
	events []string
}

var (
	_ service.DownloadMetrics  = (*recMetrics)(nil)
	_ service.RetentionMetrics = (*recMetrics)(nil)
	_ service.BackfillMetrics  = (*recMetrics)(nil)
)

func (m *recMetrics) add(format string, args ...any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, fmt.Sprintf(format, args...))
}

func (m *recMetrics) got() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.events)
}

func (m *recMetrics) Downloaded(_ context.Context, bytes int64, took time.Duration) {
	m.add("downloaded %d %s", bytes, took)
}
func (m *recMetrics) DownloadFailed(_ context.Context, r service.FailReason) { m.add("failed %s", r) }
func (m *recMetrics) DownloadSkipped(_ context.Context, r service.SkipReason) {
	m.add("skipped %s", r)
}
func (m *recMetrics) DownloadRetried(_ context.Context, class string) { m.add("retried %s", class) }
func (m *recMetrics) StoragePaused(context.Context)                   { m.add("storage paused") }
func (m *recMetrics) BreakerTripped(_ context.Context, c service.BreakerComponent) {
	m.add("breaker %s", c)
}
func (m *recMetrics) Evicted(_ context.Context, bytes int64) { m.add("evicted %d", bytes) }
func (m *recMetrics) BackfillPage(_ context.Context, scanned, queued int) {
	m.add("page %d %d", scanned, queued)
}
func (m *recMetrics) BackfillJobFinished(_ context.Context, s service.JobStatus) {
	m.add("job %s", s)
}
