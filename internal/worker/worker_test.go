package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

const (
	capacity    = 10_000
	maxFile     = 4_000
	maxAttempts = 3
)

type harness struct {
	clock   *clock
	docs    *fakeDocs
	files   *fakeFiles
	tg      *fakeTelegram
	login   *fakeLogin
	fence   chan struct{}
	metrics *recMetrics
	worker  *Worker
}

func newHarness(t *testing.T, threshold int) *harness {
	t.Helper()
	h := &harness{clock: newClock(), files: newFakeFiles(capacity), tg: newFakeTelegram(),
		login: newFakeLogin(service.StateAuthorized), fence: make(chan struct{}), metrics: &recMetrics{}}
	h.docs = newFakeDocs(h.clock)
	retention, err := service.NewRetention(service.RetentionConfig{
		Store: h.files, Documents: h.docs, ThresholdPercent: threshold, MaxFileBytes: maxFile, Batch: 1,
		Metrics: h.metrics,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.worker, err = New(Config{
		Documents: h.docs, Files: h.files, Telegram: h.tg, AccessHashes: fakeHashes{}, Login: h.login,
		Retention: retention, MaxAttempts: maxAttempts, Fence: h.fence,
		Now: h.clock.Now, After: h.clock.After, Rand: func(int64) int64 { return 0 },
		Metrics: h.metrics,
	})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *harness) queue(messageID int64) {
	h.docs.add(service.Document{ID: messageID, ChannelID: 1001, MessageID: messageID, DocumentID: 1, MimeType: "application/pdf", OriginalFileName: "../x.pdf", SizeBytes: 100})
}

// step processes one document synchronously.
func (h *harness) step(t *testing.T) bool {
	t.Helper()
	worked, err := h.worker.step(t.Context(), testUserID)
	if err != nil {
		t.Fatalf("step() error = %v", err)
	}
	return worked
}

func mustStatus(t *testing.T, r row, status string) {
	t.Helper()
	if r.status != status {
		t.Fatalf("document %d status = %s (last error %q), want %s", r.doc.ID, r.status, r.lastError, status)
	}
}

func TestStepDownloads(t *testing.T) {
	h := newHarness(t, 90)
	data := bytes.Repeat([]byte("x"), 500)
	h.queue(1)
	h.tg.reply(1, downloadable(&fakeFile{data: data}))

	if !h.step(t) {
		t.Fatal("step() found no document")
	}
	r := h.docs.get(1)
	mustStatus(t, r, "done")
	if r.storedPath != pathFor(1) || r.sha != sha256.Sum256(data) || !r.downloadedAt.Equal(h.clock.Now()) {
		t.Errorf("done row = %+v", r)
	}
	if !bytes.Equal(h.files.files[pathFor(1)], data) {
		t.Error("stored content differs")
	}
	if ref := h.tg.refs[0]; ref != (service.DocumentRef{ChannelID: 1001, AccessHash: -555, MessageID: 1, DocumentID: 1}) {
		t.Errorf("fetched %+v", ref)
	}
	if h.step(t) {
		t.Error("second step() found a document in an empty queue")
	}
}

func TestStepSkips(t *testing.T) {
	for _, v := range []service.RemoteVerdict{
		service.VerdictNoforwardsChannel, service.VerdictNoforwardsMessage,
		service.VerdictMessageDeleted, service.VerdictNoDocument, service.VerdictDocumentChanged,
	} {
		t.Run(string(v), func(t *testing.T) {
			h := newHarness(t, 90)
			h.queue(1)
			h.tg.reply(1, verdict(v))
			h.step(t)
			r := h.docs.get(1)
			mustStatus(t, r, "skipped")
			if r.skipReason != service.SkipReason(v) {
				t.Errorf("skip reason = %s, want %s", r.skipReason, v)
			}
			if len(h.files.files) != 0 {
				t.Error("a skipped document was stored")
			}
		})
	}
}

// A refetch for an expired file reference can find the protection set.
func TestStepSkipsWhenTheRefetchFindsProtection(t *testing.T) {
	h := newHarness(t, 90)
	h.queue(1)
	h.tg.reply(1, downloadable(&fakeFile{data: []byte("abc"), err: &service.VerdictError{Verdict: service.VerdictNoforwardsMessage}}))
	h.step(t)
	r := h.docs.get(1)
	mustStatus(t, r, "skipped")
	if r.skipReason != service.SkipNoforwardsMessage {
		t.Errorf("skip reason = %s", r.skipReason)
	}
}

func TestStepRetriesThenSucceeds(t *testing.T) {
	h := newHarness(t, 90)
	h.queue(1)
	h.tg.reply(1,
		fetchReply{err: &service.ClientError{Cause: "*net.OpError"}},
		downloadable(&fakeFile{data: []byte("abc"), err: &service.IncompleteDownloadError{Written: 1, Want: 3}}),
		downloadable(&fakeFile{data: []byte("abc")}),
	)

	h.step(t)
	r := h.docs.get(1)
	mustStatus(t, r, "queued")
	// Backoff base 30s, jitter 0: the lower half, 15s.
	if want := h.clock.Now().Add(15 * time.Second); !r.nextAttempt.Equal(want) || r.doc.Attempts != 1 {
		t.Errorf("after the first failure: next %v (want %v), attempts %d", r.nextAttempt, want, r.doc.Attempts)
	}
	if r.lastError != "telegram:client" {
		t.Errorf("last error = %q, want the class telegram:client", r.lastError)
	}
	if h.step(t) {
		t.Fatal("a document was claimed before its backoff ended")
	}

	h.clock.advance(15 * time.Second)
	h.step(t)
	r = h.docs.get(1)
	mustStatus(t, r, "queued")
	if want := h.clock.Now().Add(30 * time.Second); !r.nextAttempt.Equal(want) || r.doc.Attempts != 2 {
		t.Errorf("after the second failure: next %v (want %v), attempts %d", r.nextAttempt, want, r.doc.Attempts)
	}

	h.clock.advance(30 * time.Second)
	h.step(t)
	mustStatus(t, h.docs.get(1), "done")
}

func TestStepFailsAfterMaxAttempts(t *testing.T) {
	h := newHarness(t, 90)
	h.queue(1)
	h.tg.reply(1, downloadable(&fakeFile{data: []byte("abc"), err: service.ErrHashMismatch}))
	for i := 1; i <= maxAttempts; i++ {
		h.clock.advance(time.Hour)
		if !h.step(t) {
			t.Fatalf("attempt %d: nothing claimed", i)
		}
	}
	r := h.docs.get(1)
	mustStatus(t, r, "failed")
	if r.lastError != "max_attempts: hash_mismatch" || r.doc.Attempts != maxAttempts {
		t.Errorf("failed row = %+v", r)
	}
	h.clock.advance(24 * time.Hour)
	if h.step(t) {
		t.Error("a failed document was claimed again")
	}
}

func TestStepFloodWaitPausesTheWorker(t *testing.T) {
	h := newHarness(t, 90)
	h.queue(1)
	h.tg.reply(1, fetchReply{err: &service.FloodWaitError{Wait: 2 * time.Minute}})
	h.step(t)
	r := h.docs.get(1)
	mustStatus(t, r, "queued")
	if want := h.clock.Now().Add(2 * time.Minute); !r.nextAttempt.Equal(want) || r.doc.Attempts != 0 {
		t.Errorf("after a flood wait: next %v (want %v), attempts %d (want refunded)", r.nextAttempt, want, r.doc.Attempts)
	}
	if got := h.worker.pausedFor(); got != 2*time.Minute {
		t.Errorf("worker paused for %s, want 2m", got)
	}
}

func TestStepTooLarge(t *testing.T) {
	tests := []struct {
		name      string
		threshold int
		size      int
	}{
		{name: "above the maximum file size", threshold: 90, size: maxFile + 1},
		// 30% of 10000 is 3000, below the 4000 maximum file size.
		{name: "above the threshold on an empty file system", threshold: 30, size: 3001},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, tt.threshold)
			h.queue(1)
			h.tg.reply(1, downloadable(&fakeFile{data: make([]byte, tt.size)}))
			h.step(t)
			r := h.docs.get(1)
			mustStatus(t, r, "failed")
			if r.lastError != "too_large" {
				t.Errorf("last error = %q", r.lastError)
			}
			h.clock.advance(24 * time.Hour)
			if h.step(t) {
				t.Error("a too_large document was claimed again")
			}
		})
	}
}

func TestStepEvictsTheOldestBeforeAndAfter(t *testing.T) {
	h := newHarness(t, 50) // 5000 bytes allowed
	base := h.clock.Now().Add(-time.Hour)
	// Done documents 7 (oldest), 8, 9: 4500 bytes.
	for i, id := range []int64{7, 8, 9} {
		h.docs.addDone(id, pathFor(id), 1500, base.Add(time.Duration(i)*time.Minute))
		h.files.put(pathFor(id), 1500)
	}
	h.queue(1)
	h.tg.reply(1, downloadable(&fakeFile{data: make([]byte, 2000)}))

	h.step(t)
	mustStatus(t, h.docs.get(1), "done")
	// Before: 4500 + 2000 > 5000, so 7 goes (3000 + 2000 fits).
	mustStatus(t, h.docs.get(7), "evicted")
	mustStatus(t, h.docs.get(8), "done")
	mustStatus(t, h.docs.get(9), "done")
	if h.files.has(pathFor(7)) || !h.files.has(pathFor(1)) {
		t.Errorf("files = %v", h.files.deleted)
	}

	// Usage is now exactly 5000. A smaller threshold after the fact makes
	// AfterDownload evict, but never the new file.
	h2 := newHarness(t, 20) // 2000 allowed
	h2.docs.addDone(7, pathFor(7), 1000, base)
	h2.files.put(pathFor(7), 1000)
	h2.queue(1)
	h2.tg.reply(1, downloadable(&fakeFile{data: make([]byte, 1500)}))
	h2.step(t)
	mustStatus(t, h2.docs.get(1), "done")
	mustStatus(t, h2.docs.get(7), "evicted")
	if !h2.files.has(pathFor(1)) {
		t.Error("the new download was evicted")
	}
}

func TestStepPausesWhenNothingIsLeftToEvict(t *testing.T) {
	h := newHarness(t, 50)
	h.files.put("other", 4800) // not ours: never evicted
	h.queue(1)
	h.tg.reply(1, downloadable(&fakeFile{data: make([]byte, 1000)}))
	h.step(t)
	r := h.docs.get(1)
	mustStatus(t, r, "queued")
	if want := h.clock.Now().Add(DefaultStoragePause); !r.nextAttempt.Equal(want) || r.doc.Attempts != 0 {
		t.Errorf("paused row: next %v (want %v), attempts %d", r.nextAttempt, want, r.doc.Attempts)
	}
	if h.worker.pausedFor() != DefaultStoragePause {
		t.Errorf("worker paused for %s", h.worker.pausedFor())
	}
	if !h.files.has("other") {
		t.Error("a file not referenced by a done document was deleted")
	}
}

func TestStepRetriesWithoutAnAccessHash(t *testing.T) {
	h := newHarness(t, 90)
	h.docs.add(service.Document{ID: 1, ChannelID: 2002, MessageID: 1, DocumentID: 1})
	h.step(t)
	r := h.docs.get(1)
	mustStatus(t, r, "queued")
	if r.doc.Attempts != 1 || len(h.tg.refs) != 0 {
		t.Errorf("row %+v, fetches %d", r, len(h.tg.refs))
	}
}

func TestStepChannelNotReadable(t *testing.T) {
	h := newHarness(t, 90)
	h.queue(1)
	h.tg.reply(1, fetchReply{err: service.ErrChannelNotReadable})
	h.step(t)
	r := h.docs.get(1)
	mustStatus(t, r, "failed")
	if r.lastError != "channel_not_readable" {
		t.Errorf("last error = %q", r.lastError)
	}
}

func TestStepWritesNothingOnceFenced(t *testing.T) {
	h := newHarness(t, 90)
	h.queue(1)
	h.tg.reply(1, downloadable(&fakeFile{data: []byte("abc")}))
	close(h.fence)
	h.step(t)
	mustStatus(t, h.docs.get(1), "downloading")
	if len(h.files.files) != 0 {
		t.Error("a file was stored after the lock was lost")
	}
}

func TestStartRecoversFromACrash(t *testing.T) {
	h := newHarness(t, 90)
	h.queue(1)
	h.queue(2)
	if _, _, err := h.docs.ClaimNext(t.Context()); err != nil { // left downloading by a crash
		t.Fatal(err)
	}
	h.docs.addDone(5, pathFor(5), 10, h.clock.Now()) // deleted, never recorded
	for id := int64(6); id <= 9; id++ {
		h.docs.addDone(id, pathFor(id), 10, h.clock.Now())
		h.files.put(pathFor(id), 10)
	}
	h.files.temps = 3
	h.login.set(service.StateUnauthorized)

	if err := h.worker.Start(t.Context()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	t.Cleanup(func() { _ = h.worker.Shutdown(context.Background()) })
	mustStatus(t, h.docs.get(1), "queued")
	mustStatus(t, h.docs.get(5), "evicted")
	mustStatus(t, h.docs.get(6), "done")
	if h.files.temps != 0 {
		t.Error("stale temporary files were not cleaned")
	}
}

func TestWorkerIdlesWhileUnauthorized(t *testing.T) {
	h := newHarness(t, 90)
	h.login.set(service.StateUnauthorized)
	h.queue(1)
	h.tg.reply(1, downloadable(&fakeFile{data: []byte("abc")}))
	if err := h.worker.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.worker.Shutdown(context.Background()) })

	// The worker waits for a login change, with a bounded poll.
	if d := <-h.clock.waits; d != DefaultIdlePoll {
		t.Fatalf("idle wait = %s, want %s", d, DefaultIdlePoll)
	}
	// A poll while still unauthorized claims nothing.
	h.clock.advance(DefaultIdlePoll)
	if d := <-h.clock.waits; d != DefaultIdlePoll {
		t.Fatalf("second idle wait = %s", d)
	}
	select {
	case id := <-h.docs.claimed:
		t.Fatalf("claimed document %d while unauthorized", id)
	default:
	}

	h.login.set(service.StateAuthorized)
	if id := <-h.docs.claimed; id != 1 {
		t.Fatalf("claimed %d, want 1", id)
	}
	if got := <-h.docs.recorded; got != "done:1" {
		t.Fatalf("recorded %s, want done:1", got)
	}
}

func TestWorkerIdlesWhileDisconnected(t *testing.T) {
	h := newHarness(t, 90)
	h.login.mu.Lock()
	h.login.disconnected = true
	h.login.mu.Unlock()
	h.queue(1)
	if err := h.worker.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.worker.Shutdown(context.Background()) })
	if d := <-h.clock.waits; d != DefaultIdlePoll {
		t.Fatalf("idle wait = %s, want %s", d, DefaultIdlePoll)
	}
	if n := len(h.docs.claimed); n != 0 {
		t.Fatalf("claimed %d documents while disconnected", n)
	}
}

func TestWorkerShutdownMidDownloadRequeues(t *testing.T) {
	h := newHarness(t, 90)
	h.queue(1)
	started := make(chan struct{})
	h.tg.reply(1, downloadable(&fakeFile{data: []byte("abc"), started: started}))
	if err := h.worker.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.worker.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	r := h.docs.get(1)
	mustStatus(t, r, "queued")
	if r.doc.Attempts != 0 || !r.nextAttempt.Equal(h.clock.Now()) {
		t.Errorf("requeued row = %+v, want the attempt refunded and due now", r)
	}
	if len(h.files.files) != 0 {
		t.Error("a partial file was stored")
	}
	if id := <-h.docs.claimed; id != 1 {
		t.Fatalf("claimed %d, want 1", id)
	}
	if n := len(h.docs.claimed); n != 0 {
		t.Errorf("claimed %d more documents after shutdown", n)
	}
}

func TestWorkerFloodWaitPausesTheLoop(t *testing.T) {
	h := newHarness(t, 90)
	h.queue(1)
	h.queue(2)
	h.tg.reply(1, fetchReply{err: &service.FloodWaitError{Wait: time.Minute}}, downloadable(&fakeFile{data: []byte("def")}))
	h.tg.reply(2, downloadable(&fakeFile{data: []byte("abc")}))
	if err := h.worker.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.worker.Shutdown(context.Background()) })

	if id := <-h.docs.claimed; id != 1 {
		t.Fatalf("claimed %d first, want 1", id)
	}
	if got := <-h.docs.recorded; got != "queued:1" {
		t.Fatalf("recorded %s, want queued:1", got)
	}
	// Document 2 is due, but the whole worker waits out the flood wait.
	if d := <-h.clock.waits; d != time.Minute {
		t.Fatalf("wait = %s, want the flood wait", d)
	}
	if n := len(h.docs.claimed); n != 0 {
		t.Fatalf("claimed %d documents during the flood wait", n)
	}
	h.clock.advance(time.Minute)
	got := map[string]bool{}
	for range 2 {
		got[<-h.docs.recorded] = true
	}
	if !got["done:1"] || !got["done:2"] {
		t.Fatalf("recorded %v after the flood wait, want both done", got)
	}
}

func TestWorkerKeepsRunningWhenClaimFails(t *testing.T) {
	h := newHarness(t, 90)
	h.docs.claimErr = errors.New("mysql down")
	if err := h.worker.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.worker.Shutdown(context.Background()) })
	if d := <-h.clock.waits; d != errorPause {
		t.Fatalf("wait after a claim error = %s, want %s", d, errorPause)
	}
}

func TestBackoffGrowsAndCaps(t *testing.T) {
	h := newHarness(t, 90)
	h.worker.rand = func(n int64) int64 { return n - 1 } // top of the jitter
	for attempt, want := range map[int]time.Duration{1: 30 * time.Second, 2: time.Minute, 3: 2 * time.Minute, 10: time.Hour, 100: time.Hour} {
		if got := h.worker.backoff(attempt); got != want {
			t.Errorf("backoff(%d) = %s, want %s", attempt, got, want)
		}
	}
}

func TestNewValidates(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Error("New(empty) error = nil")
	}
}

// A row requeued at startup with its attempts already spent (its last
// attempt was interrupted by a crash) fails without another try.
func TestStepFailsARowRequeuedWithItsAttemptsSpent(t *testing.T) {
	h := newHarness(t, 90)
	h.docs.add(service.Document{ID: 1, ChannelID: 1001, MessageID: 1, DocumentID: 1, MimeType: "application/pdf", Attempts: maxAttempts})
	h.docs.setDownloading(1, h.clock.Now())
	h.files.put(pathFor(1), 3) // renamed into place before the crash
	if _, err := h.docs.RequeueDownloading(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.step(t)
	r := h.docs.get(1)
	mustStatus(t, r, "failed")
	if r.lastError != "max_attempts: interrupted" || r.doc.Attempts != maxAttempts+1 {
		t.Errorf("failed row = %+v", r)
	}
	if len(h.tg.refs) != 0 {
		t.Error("a document without attempts left was fetched")
	}
	if h.files.has(pathFor(1)) {
		t.Error("the file of a failed document stayed on disk")
	}
}

// Outcome writes are retried with a short backoff.
func TestStepRetriesOutcomeWrites(t *testing.T) {
	for _, tt := range []struct {
		name  string
		reply fetchReply
		want  string
	}{
		{name: "done", reply: downloadable(&fakeFile{data: []byte("abc")}), want: "done"},
		{name: "skipped", reply: verdict(service.VerdictNoforwardsChannel), want: "skipped"},
		{name: "requeued", reply: fetchReply{err: &service.ClientError{Cause: "*net.OpError"}}, want: "queued"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, 90)
			h.queue(1)
			h.tg.reply(1, tt.reply)
			h.docs.failWrites = 2
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = h.worker.step(t.Context(), testUserID)
			}()
			for _, want := range []time.Duration{writeRetryBase, 2 * writeRetryBase} {
				if d := <-h.clock.waits; d != want {
					t.Fatalf("retry wait = %s, want %s", d, want)
				}
				h.clock.advance(want)
			}
			<-done
			mustStatus(t, h.docs.get(1), tt.want)
			if h.docs.writes != 3 {
				t.Errorf("writes = %d, want 3", h.docs.writes)
			}
		})
	}
}

// A write that keeps failing leaves the row downloading; a sweep at an
// idle point requeues it once it is stale.
func TestSweepRequeuesStaleDownloads(t *testing.T) {
	h := newHarness(t, 90)
	h.queue(1)
	h.queue(2)
	h.docs.setDownloading(1, h.clock.Now().Add(-2*DefaultStaleAfter))
	h.docs.setDownloading(2, h.clock.Now().Add(-DefaultStaleAfter/2))
	h.worker.sweep(t.Context())
	mustStatus(t, h.docs.get(1), "queued")
	mustStatus(t, h.docs.get(2), "downloading")

	// Nothing is swept once fenced.
	h.docs.setDownloading(1, h.clock.Now().Add(-time.Hour))
	close(h.fence)
	h.worker.sweep(t.Context())
	mustStatus(t, h.docs.get(1), "downloading")
}

func TestWorkerSweepsWhenIdle(t *testing.T) {
	h := newHarness(t, 90)
	if err := h.worker.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.worker.Shutdown(context.Background()) })
	if d := <-h.clock.waits; d != DefaultIdlePoll {
		t.Fatalf("idle wait = %s", d)
	}
	// An outcome write failed for good a while ago.
	h.queue(1)
	h.docs.setDownloading(1, h.clock.Now().Add(-time.Hour))
	h.tg.reply(1, downloadable(&fakeFile{data: []byte("abc")}))
	h.clock.advance(DefaultIdlePoll)
	if got := <-h.docs.recorded; got != "stale:1" {
		t.Fatalf("recorded %s, want stale:1", got)
	}
	h.worker.Wake()
	if got := <-h.docs.recorded; got != "done:1" {
		t.Fatalf("recorded %s, want done:1", got)
	}
}

// While the queue keeps the worker busy, sweeps still run on an interval.
func TestWorkerSweepsOnAnIntervalWhileBusy(t *testing.T) {
	h := newHarness(t, 90)
	h.queue(1)
	h.docs.setDownloading(1, h.clock.Now().Add(-time.Hour))
	h.worker.lastSweep = h.clock.Now()
	h.worker.maybeSweep(t.Context())
	mustStatus(t, h.docs.get(1), "downloading")
	h.clock.advance(DefaultSweepInterval)
	h.worker.maybeSweep(t.Context())
	mustStatus(t, h.docs.get(1), "queued")
}

// A shutdown right after the rename must not requeue a stored file.
func TestStepRecordsAStoredFileDespiteShutdown(t *testing.T) {
	h := newHarness(t, 90)
	h.queue(1)
	h.tg.reply(1, downloadable(&fakeFile{data: []byte("abc")}))
	ctx, cancel := context.WithCancel(t.Context())
	h.files.afterSave = cancel
	if _, err := h.worker.step(ctx, testUserID); err != nil {
		t.Fatal(err)
	}
	r := h.docs.get(1)
	mustStatus(t, r, "done")
	if r.doc.Attempts != 1 || !h.files.has(pathFor(1)) {
		t.Errorf("row %+v, file present %v", r, h.files.has(pathFor(1)))
	}
}

// The fence is checked before Prepare: nothing is evicted after the lock
// is lost.
func TestStepEvictsNothingOnceFenced(t *testing.T) {
	h := newHarness(t, 50)
	h.docs.addDone(7, pathFor(7), 4500, h.clock.Now().Add(-time.Hour))
	h.files.put(pathFor(7), 4500)
	h.queue(1)
	h.tg.reply(1, downloadable(&fakeFile{data: make([]byte, 1000)}))
	h.tg.onFetch = func() { close(h.fence) }
	h.step(t)
	mustStatus(t, h.docs.get(7), "done")
	mustStatus(t, h.docs.get(1), "downloading")
	if !h.files.has(pathFor(7)) || len(h.files.deleted) != 0 {
		t.Errorf("deleted %v after the lock was lost", h.files.deleted)
	}
}

// A download that fails because the connection dropped does not use up an
// attempt, nor count toward the breaker.
func TestStepRefundsTheAttemptWhenDisconnected(t *testing.T) {
	h := newHarness(t, 90)
	h.queue(1)
	h.tg.reply(1, downloadable(&fakeFile{data: []byte("abc"), err: &service.ClientError{Cause: "*net.OpError"}}))
	h.tg.onFetch = func() {
		h.login.mu.Lock()
		h.login.disconnected = true
		h.login.mu.Unlock()
	}
	h.step(t)
	r := h.docs.get(1)
	mustStatus(t, r, "queued")
	if r.doc.Attempts != 0 || !r.nextAttempt.Equal(h.clock.Now()) || r.lastError != "telegram:client" {
		t.Errorf("requeued row = %+v, want the attempt refunded and due now", r)
	}
	if h.worker.failures != 0 {
		t.Errorf("breaker failures = %d, want 0", h.worker.failures)
	}
}

// Protected or abandoned content never stays on disk, even when an earlier
// attempt renamed the file into place.
func TestStepRemovesTheFileOfAnAbandonedDocument(t *testing.T) {
	tests := []struct {
		name   string
		reply  fetchReply
		status string
	}{
		{name: "protected channel", reply: verdict(service.VerdictNoforwardsChannel), status: "skipped"},
		{name: "protected message after a refetch", reply: downloadable(&fakeFile{data: []byte("abc"), err: &service.VerdictError{Verdict: service.VerdictNoforwardsMessage}}), status: "skipped"},
		{name: "deleted message", reply: verdict(service.VerdictMessageDeleted), status: "skipped"},
		{name: "too large", reply: downloadable(&fakeFile{data: make([]byte, maxFile+1)}), status: "failed"},
		{name: "not readable", reply: fetchReply{err: service.ErrChannelNotReadable}, status: "failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, 90)
			h.queue(1)
			h.files.put(pathFor(1), 3)
			h.tg.reply(1, tt.reply)
			h.step(t)
			mustStatus(t, h.docs.get(1), tt.status)
			if h.files.has(pathFor(1)) {
				t.Error("the file stayed on disk")
			}
		})
	}
	t.Run("removal fails", func(t *testing.T) {
		h := newHarness(t, 90)
		h.queue(1)
		h.files.put(pathFor(1), 3)
		h.files.deleteFinalErr = errors.New("remove /data/downloads/1001/1-1.pdf: permission denied")
		h.tg.reply(1, verdict(service.VerdictNoforwardsChannel))
		h.step(t)
		r := h.docs.get(1)
		mustStatus(t, r, "queued")
		if r.lastError != service.ClassStorageIO || r.doc.Attempts != 0 || !r.nextAttempt.Equal(h.clock.Now().Add(DefaultStoragePause)) {
			t.Errorf("row = %+v, want requeued after the storage pause", r)
		}
	})
}

func TestBreakerPausesAfterConsecutiveFailures(t *testing.T) {
	h := newHarness(t, 90)
	fail := func(id int64) {
		t.Helper()
		h.queue(id)
		h.tg.reply(id, fetchReply{err: &service.ClientError{Cause: "*net.OpError"}})
		h.step(t)
		mustStatus(t, h.docs.get(id), "queued")
	}
	for id := int64(1); id < DefaultBreakerFailures; id++ {
		fail(id)
		if h.worker.pausedFor() > 0 {
			t.Fatalf("paused after %d failures", id)
		}
	}
	fail(DefaultBreakerFailures)
	if got := h.worker.pausedFor(); got != DefaultBreakerBase {
		t.Fatalf("paused for %s after %d failures, want %s", got, DefaultBreakerFailures, DefaultBreakerBase)
	}
	// A second trip doubles the pause: the same documents fail again.
	for range DefaultBreakerFailures {
		h.clock.advance(time.Hour)
		h.step(t)
	}
	if got := h.worker.pausedFor(); got != 2*DefaultBreakerBase {
		t.Fatalf("second trip paused for %s, want %s", got, 2*DefaultBreakerBase)
	}
	// The pause is capped.
	h.worker.trips = 10
	h.worker.failures = DefaultBreakerFailures - 1
	h.worker.countFailure(t.Context(), h.clock.Now(), h.worker.log)
	if got := h.worker.pausedFor(); got != DefaultBreakerMax {
		t.Fatalf("capped pause = %s, want %s", got, DefaultBreakerMax)
	}
}

func TestBreakerIgnoresFloodWaitsAndResetsOnSuccess(t *testing.T) {
	h := newHarness(t, 90)
	h.worker.failures, h.worker.trips = DefaultBreakerFailures-1, 2
	h.queue(1)
	h.tg.reply(1, fetchReply{err: &service.FloodWaitError{Wait: time.Second}}, downloadable(&fakeFile{data: []byte("abc")}))
	h.step(t)
	if h.worker.failures != DefaultBreakerFailures-1 || h.worker.pausedFor() != time.Second {
		t.Fatalf("after a flood wait: failures %d, paused %s", h.worker.failures, h.worker.pausedFor())
	}
	h.clock.advance(time.Second)
	h.step(t)
	mustStatus(t, h.docs.get(1), "done")
	if h.worker.failures != 0 || h.worker.trips != 0 {
		t.Errorf("after a success: failures %d, trips %d", h.worker.failures, h.worker.trips)
	}
}

// last_error and the logs carry only fixed classes, never error text.
func TestErrorsAreRecordedAsClasses(t *testing.T) {
	const secret = "/data/downloads/1001/secret-name.pdf"
	tests := []struct {
		name  string
		setup func(h *harness)
		want  string
	}{
		{name: "storage", setup: func(h *harness) {
			h.files.saveErr = &fs.PathError{Op: "rename", Path: secret, Err: syscall.EIO}
			h.tg.reply(1, downloadable(&fakeFile{data: []byte("abc")}))
		}, want: service.ClassStorageIO},
		{name: "size", setup: func(h *harness) {
			h.files.saveErr = &service.SizeMismatchError{Written: 1, Want: 3}
			h.tg.reply(1, downloadable(&fakeFile{data: []byte("abc")}))
		}, want: service.ClassSizeMismatch},
		{name: "rpc", setup: func(h *harness) {
			h.tg.reply(1, fetchReply{err: fmt.Errorf("%s: %w", secret, &service.RPCError{Code: 400, Type: "FILE_REFERENCE_EXPIRED"})})
		}, want: "telegram:FILE_REFERENCE_EXPIRED"},
		{name: "unknown", setup: func(h *harness) {
			h.tg.reply(1, fetchReply{err: errors.New(secret)})
		}, want: service.ClassInternal},
		{name: "no access hash", setup: func(h *harness) {
			h.docs.mu.Lock()
			h.docs.rows[0].doc.ChannelID = 2002
			h.docs.mu.Unlock()
		}, want: "no_access_hash"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, 90)
			var logs bytes.Buffer
			h.worker.log = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			h.queue(1)
			tt.setup(h)
			h.step(t)
			r := h.docs.get(1)
			mustStatus(t, r, "queued")
			if r.lastError != tt.want {
				t.Errorf("last error = %q, want %q", r.lastError, tt.want)
			}
			if strings.Contains(logs.String(), "secret-name") {
				t.Errorf("logs carry error text:\n%s", logs.String())
			}
			if !strings.Contains(logs.String(), "error_class="+tt.want) {
				t.Errorf("logs lack error_class=%s:\n%s", tt.want, logs.String())
			}
		})
	}
}

func TestStartRefusesMassMissingFiles(t *testing.T) {
	h := newHarness(t, 90)
	const n = service.DefaultReconcileMinMissing + 1
	for id := int64(1); id <= n; id++ {
		h.docs.addDone(id, fmt.Sprintf("1001/%d-1.pdf", id), 10, h.clock.Now())
	}
	if err := h.worker.Start(t.Context()); !errors.Is(err, service.ErrMassReconcile) {
		t.Fatalf("Start() error = %v, want ErrMassReconcile", err)
	}
	for id := int64(1); id <= n; id++ {
		mustStatus(t, h.docs.get(id), "done")
	}
}

// Every attempt asks Telegram again, so protection set after a failed
// attempt skips the document on the next one, at either level.
func TestStepRechecksProtectionOnEveryAttempt(t *testing.T) {
	for _, v := range []service.RemoteVerdict{service.VerdictNoforwardsChannel, service.VerdictNoforwardsMessage} {
		t.Run(string(v), func(t *testing.T) {
			h := newHarness(t, 90)
			h.queue(1)
			h.tg.reply(1, downloadable(&fakeFile{data: []byte("abc"), err: service.ErrHashMismatch}), verdict(v))
			h.step(t)
			mustStatus(t, h.docs.get(1), "queued")
			h.clock.advance(time.Hour)
			h.step(t)
			r := h.docs.get(1)
			mustStatus(t, r, "skipped")
			if r.skipReason != service.SkipReason(v) || len(h.files.files) != 0 || len(h.tg.refs) != 2 {
				t.Errorf("skip reason %s, %d files, %d fetches; want %s, none, 2", r.skipReason, len(h.files.files), len(h.tg.refs), v)
			}
		})
	}
}

// The live watch queues a document when the update did not show the
// channel's protection (missing or min channel entity). The worker's
// refetch reads both flags before any download, so a protected channel or
// message still ends skipped with nothing stored.
func TestStepSkipsALiveDocumentOfUnknownProtection(t *testing.T) {
	for _, v := range []service.RemoteVerdict{service.VerdictNoforwardsChannel, service.VerdictNoforwardsMessage} {
		t.Run(string(v), func(t *testing.T) {
			h := newHarness(t, 90)
			h.queue(1)
			h.tg.reply(1, verdict(v))
			h.step(t)
			r := h.docs.get(1)
			mustStatus(t, r, "skipped")
			if r.skipReason != service.SkipReason(v) || len(h.files.files) != 0 || len(h.tg.refs) != 1 {
				t.Errorf("skip reason %s, %d files, %d fetches; want %s, none, 1", r.skipReason, len(h.files.files), len(h.tg.refs), v)
			}
		})
	}
}
