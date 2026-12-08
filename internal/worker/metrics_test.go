package worker

import (
	"context"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// slowFile takes d of the clock to download.
type slowFile struct {
	*fakeFile
	clock *clock
	d     time.Duration
}

func (s slowFile) Download(ctx context.Context, w io.WriterAt) error {
	s.clock.advance(s.d)
	return s.fakeFile.Download(ctx, w)
}

func TestWorkerMetrics(t *testing.T) {
	tests := []struct {
		name string
		// setup queues document 1 and its replies; steps is how many steps
		// run, an hour apart.
		setup func(h *harness)
		steps int
		want  []string
	}{
		{
			name: "download",
			setup: func(h *harness) {
				h.tg.reply(1, downloadable(slowFile{&fakeFile{data: make([]byte, 500)}, h.clock, 7 * time.Second}))
			},
			steps: 1,
			want:  []string{"downloaded 500 7s"},
		},
		{
			name:  "skip",
			setup: func(h *harness) { h.tg.reply(1, verdict(service.VerdictNoforwardsChannel)) },
			steps: 1,
			want:  []string{"skipped noforwards_channel"},
		},
		{
			name: "retries then fails",
			setup: func(h *harness) {
				h.tg.reply(1, downloadable(&fakeFile{data: []byte("abc"), err: service.ErrHashMismatch}))
			},
			steps: maxAttempts,
			want:  []string{"retried hash_mismatch", "retried hash_mismatch", "failed max_attempts"},
		},
		{
			name:  "too large",
			setup: func(h *harness) { h.tg.reply(1, downloadable(&fakeFile{data: make([]byte, maxFile+1)})) },
			steps: 1,
			want:  []string{"failed too_large"},
		},
		{
			name: "storage full",
			setup: func(h *harness) {
				h.files.put("other", 9000)
				h.tg.reply(1, downloadable(&fakeFile{data: make([]byte, 1000)}))
			},
			steps: 1,
			want:  []string{"storage paused"},
		},
		{
			name: "flood wait is not a retry",
			setup: func(h *harness) {
				h.tg.reply(1, fetchReply{err: &service.FloodWaitError{Wait: time.Second}})
			},
			steps: 1,
			want:  nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, 90)
			h.queue(1)
			tt.setup(h)
			for range tt.steps {
				h.clock.advance(time.Hour)
				h.step(t)
			}
			if got := h.metrics.got(); !slices.Equal(got, tt.want) {
				t.Errorf("metrics = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestWorkerMetricsSkipUnrecordedOutcomes checks that an outcome whose
// write never lands is not counted. The write fails, and the lock is lost
// during its first retry wait, which ends the retries without waiting for
// the wall-clock bookkeeping deadline.
func TestWorkerMetricsSkipUnrecordedOutcomes(t *testing.T) {
	h := newHarness(t, 90)
	h.queue(1)
	h.tg.reply(1, verdict(service.VerdictMessageDeleted))
	h.docs.failWrites = 1 << 20
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = h.worker.step(t.Context(), testUserID)
	}()
	if d := <-h.clock.waits; d != writeRetryBase {
		t.Fatalf("first wait = %s, want the outcome write retry %s", d, writeRetryBase)
	}
	close(h.fence)
	<-done
	if got := h.metrics.got(); len(got) != 0 {
		t.Errorf("metrics = %q, want none for an unrecorded outcome", got)
	}
	mustStatus(t, h.docs.get(1), "downloading")
}

func TestWorkerMetricsEvictionAndBreaker(t *testing.T) {
	h := newHarness(t, 50) // 5000 bytes allowed
	base := h.clock.Now().Add(-time.Hour)
	for i, id := range []int64{7, 8, 9} {
		h.docs.addDone(id, pathFor(id), 1500, base.Add(time.Duration(i)*time.Minute))
		h.files.put(pathFor(id), 1500)
	}
	h.queue(1)
	h.tg.reply(1, downloadable(&fakeFile{data: make([]byte, 2000)}))
	h.step(t)
	if got, want := h.metrics.got(), []string{"evicted 1500", "downloaded 2000 0s"}; !slices.Equal(got, want) {
		t.Errorf("metrics = %q, want %q", got, want)
	}

	h = newHarness(t, 90)
	for id := int64(1); id <= DefaultBreakerFailures; id++ {
		h.queue(id)
		h.tg.reply(id, fetchReply{err: &service.ClientError{Cause: "*net.OpError"}})
		h.step(t)
	}
	// The fifth failure trips the breaker, then is requeued like the others.
	want := slices.Repeat([]string{"retried telegram:client"}, DefaultBreakerFailures)
	want = slices.Insert(want, DefaultBreakerFailures-1, "breaker download")
	if got := h.metrics.got(); !slices.Equal(got, want) {
		t.Errorf("metrics = %q, want %q", got, want)
	}
}

func TestBackfillMetrics(t *testing.T) {
	t.Run("pages and done", func(t *testing.T) {
		h := newBFHarness(t, 250, 100)
		h.autoAdvance(t)
		h.queue.add(0, 0)
		h.runOne(t.Context(), t)
		// 83 queued in all, as the job records (TestBackfillWalksTheWholeHistory).
		want := []string{"page 100 33", "page 100 34", "page 50 16", "job done"}
		if got := h.metrics.got(); !slices.Equal(got, want) {
			t.Errorf("metrics = %q, want %q", got, want)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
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
		if got, want := h.metrics.got(), []string{"page 100 33", "job cancelled"}; !slices.Equal(got, want) {
			t.Errorf("metrics = %q, want %q", got, want)
		}
	})
	t.Run("failed", func(t *testing.T) {
		h := newBFHarness(t, 50, 100)
		h.autoAdvance(t)
		h.queue.add(0, 0)
		h.hist.errs = []error{service.ErrChannelNotReadable}
		h.runOne(t.Context(), t)
		if got, want := h.metrics.got(), []string{"job failed"}; !slices.Equal(got, want) {
			t.Errorf("metrics = %q, want %q", got, want)
		}
	})
	t.Run("breaker", func(t *testing.T) {
		h := newBFHarness(t, 50, 100)
		h.autoAdvance(t)
		h.queue.add(0, 0)
		h.hist.errs = []error{&service.ClientError{Cause: "x"}, &service.ClientError{Cause: "x"}, &service.ClientError{Cause: "x"}}
		for range 3 {
			h.runOne(t.Context(), t)
			h.clock.advance(h.runner.pausedFor())
		}
		if got, want := h.metrics.got(), []string{"breaker backfill"}; !slices.Equal(got, want) {
			t.Errorf("metrics = %q, want %q", got, want)
		}
	})
}
