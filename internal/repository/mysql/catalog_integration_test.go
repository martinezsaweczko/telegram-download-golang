//go:build integration

package mysql

import (
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

func mustCreateChannel(t *testing.T, s *ChannelStore, id int64) {
	t.Helper()
	if err := s.CreateChannel(t.Context(), service.Channel{ID: id, Title: "t", MimeTypes: []string{"application/pdf"}, Enabled: true}); err != nil {
		t.Fatalf("CreateChannel(%d) error = %v", id, err)
	}
}

func TestChannelStore(t *testing.T) {
	db := migratedDB(t)
	s := NewChannelStore(db)
	ctx := t.Context()

	long := strings.Repeat("ü", 300)
	in := service.Channel{ID: 1001, Username: strings.Repeat("u", 70), Title: long, MimeTypes: []string{"application/pdf", "application/epub+zip"}, Enabled: true}
	if err := s.CreateChannel(ctx, in); err != nil {
		t.Fatalf("CreateChannel() error = %v", err)
	}
	if err := s.CreateChannel(ctx, in); !errors.Is(err, service.ErrChannelExists) {
		t.Fatalf("second CreateChannel() error = %v, want ErrChannelExists", err)
	}
	if err := s.CreateChannel(ctx, service.Channel{ID: 1000, Title: "no username", MimeTypes: []string{"text/plain"}, Enabled: true}); err != nil {
		t.Fatal(err)
	}

	got, err := s.GetChannel(ctx, 1001)
	if err != nil {
		t.Fatal(err)
	}
	if utf8.RuneCountInString(got.Title) != channelTitleLen || len(got.Username) != channelUsernameLen ||
		!reflect.DeepEqual(got.MimeTypes, in.MimeTypes) || !got.Enabled || got.BackfillCursor != 0 || got.CreatedAt.IsZero() {
		t.Errorf("GetChannel() = %+v", got)
	}
	if _, err := s.GetChannel(ctx, 5); !errors.Is(err, service.ErrChannelNotFound) {
		t.Errorf("GetChannel(unknown) error = %v", err)
	}
	list, err := s.ListChannels(ctx)
	if err != nil || len(list) != 2 || list[0].ID != 1000 || list[0].Username != "" || list[1].ID != 1001 {
		t.Fatalf("ListChannels() = %+v, %v", list, err)
	}

	updated, err := s.UpdateChannel(ctx, 1001, service.ChannelUpdate{MimeTypes: []string{"text/plain"}})
	if err != nil || !reflect.DeepEqual(updated.MimeTypes, []string{"text/plain"}) || !updated.Enabled {
		t.Fatalf("UpdateChannel(mime) = %+v, %v", updated, err)
	}
	if _, err := s.UpdateChannel(ctx, 5, service.ChannelUpdate{MimeTypes: []string{"a/b"}}); !errors.Is(err, service.ErrChannelNotFound) {
		t.Errorf("UpdateChannel(unknown) error = %v", err)
	}
}

func TestDisablingAChannelCancelsItsActiveJobs(t *testing.T) {
	db := migratedDB(t)
	channels, jobs := NewChannelStore(db), NewJobStore(db)
	ctx := t.Context()
	mustCreateChannel(t, channels, 1)
	mustCreateChannel(t, channels, 2)
	j1, err := jobs.CreateBackfill(ctx, 1, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	other, err := jobs.CreateBackfill(ctx, 2, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := jobs.ClaimNextJob(ctx); err != nil {
		t.Fatal(err)
	}

	disabled := false
	ch, err := channels.UpdateChannel(ctx, 1, service.ChannelUpdate{Enabled: &disabled})
	if err != nil || ch.Enabled {
		t.Fatalf("UpdateChannel(disable) = %+v, %v", ch, err)
	}
	got, err := jobs.GetJob(ctx, j1.ID)
	if err != nil || got.Status != service.JobCancelled || got.FinishedAt.IsZero() || got.StartedAt.IsZero() {
		t.Errorf("job of the disabled channel = %+v, %v", got, err)
	}
	if got, _ := jobs.GetJob(ctx, other.ID); got.Status != service.JobQueued {
		t.Errorf("job of another channel = %s, want queued", got.Status)
	}
	// The running job's next checkpoint is refused and writes nothing.
	_, err = jobs.CheckpointJob(ctx, j1.ID, service.BackfillPage{Cursor: 50, Scanned: 1,
		Documents: []service.NewDocument{{MessageID: 50, DocumentID: 1, MimeType: "application/pdf", Size: 1}}})
	if !errors.Is(err, service.ErrJobStateConflict) {
		t.Errorf("CheckpointJob() after cancel error = %v, want ErrJobStateConflict", err)
	}
	var n int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM documents").Scan(&n); err != nil || n != 0 {
		t.Errorf("documents = %d (%v), want 0", n, err)
	}
}

func TestJobStoreLifecycle(t *testing.T) {
	db := migratedDB(t)
	channels, jobs := NewChannelStore(db), NewJobStore(db)
	ctx := t.Context()
	mustCreateChannel(t, channels, 1)

	if _, err := jobs.CreateBackfill(ctx, 99, 0, 0); !errors.Is(err, service.ErrChannelNotFound) {
		t.Errorf("CreateBackfill(unknown channel) error = %v", err)
	}
	if _, err := jobs.CreateBackfill(ctx, 1, 10, 5); !errors.Is(err, service.ErrInvalidArgument) {
		t.Errorf("CreateBackfill(inverted range) error = %v", err)
	}
	job, err := jobs.CreateBackfill(ctx, 1, 5, 300)
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != service.JobQueued || job.Kind != "backfill" || job.FromMessageID != 5 || job.ToMessageID != 300 || !job.StartedAt.IsZero() {
		t.Errorf("created job = %+v", job)
	}
	_, err = jobs.CreateBackfill(ctx, 1, 0, 0)
	var active *service.ActiveJobError
	if !errors.As(err, &active) || active.JobID != job.ID {
		t.Fatalf("second CreateBackfill() error = %v, want ActiveJobError{%d}", err, job.ID)
	}

	claimed, found, err := jobs.ClaimNextJob(ctx)
	if err != nil || !found || claimed.ID != job.ID || claimed.Status != service.JobRunning || claimed.StartedAt.IsZero() ||
		!reflect.DeepEqual(claimed.MimeTypes, []string{"application/pdf"}) {
		t.Fatalf("ClaimNextJob() = %+v, %v, %v", claimed, found, err)
	}
	if _, found, _ := jobs.ClaimNextJob(ctx); found {
		t.Error("a running job was claimed again")
	}
	// Still active while running.
	if _, err := jobs.CreateBackfill(ctx, 1, 0, 0); !errors.As(err, &active) {
		t.Errorf("CreateBackfill() while running error = %v", err)
	}

	page := service.BackfillPage{Cursor: 200, Scanned: 100, Documents: []service.NewDocument{
		{MessageID: 300, DocumentID: 7, FileName: strings.Repeat("ñ", 40000), MimeType: "application/pdf", Size: 10},
		{MessageID: 299, DocumentID: 8, MimeType: strings.Repeat("m", 300), Size: 20, SkipReason: service.SkipNoforwardsMessage},
		{MessageID: 300, DocumentID: 7, MimeType: "application/pdf", Size: 10}, // duplicate within the page
	}}
	res, err := jobs.CheckpointJob(ctx, job.ID, page)
	if err != nil || res != (service.PageResult{Queued: 1, Skipped: 1}) {
		t.Fatalf("CheckpointJob() = %+v, %v", res, err)
	}
	got, _ := jobs.GetJob(ctx, job.ID)
	if got.CursorMessageID != 200 || got.MessagesScanned != 100 || got.DocumentsQueued != 1 || got.DocumentsSkipped != 1 {
		t.Errorf("after checkpoint: %+v", got)
	}
	ch, _ := channels.GetChannel(ctx, 1)
	if ch.BackfillCursor != 200 {
		t.Errorf("channel backfill cursor = %d, want 200", ch.BackfillCursor)
	}
	var (
		status, skip, mime string
		nameBytes          int
	)
	if err := db.QueryRowContext(ctx,
		"SELECT status, COALESCE(skip_reason, ''), mime_type, LENGTH(COALESCE(original_file_name, '')) FROM documents WHERE message_id = 299").
		Scan(&status, &skip, &mime, &nameBytes); err != nil || status != "skipped" || skip != "noforwards_message" || utf8.RuneCountInString(mime) != documentMimeTypeLen {
		t.Errorf("skipped row = %s %s %d (%v)", status, skip, len(mime), err)
	}
	if err := db.QueryRowContext(ctx, "SELECT LENGTH(original_file_name) FROM documents WHERE message_id = 300").Scan(&nameBytes); err != nil || nameBytes > maxTextBytes {
		t.Errorf("file name bytes = %d (%v)", nameBytes, err)
	}

	// Shutdown: requeue keeps the cursor and clears started_at.
	if err := jobs.RequeueJob(ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	if err := jobs.RequeueJob(ctx, job.ID); !errors.Is(err, service.ErrJobStateConflict) {
		t.Errorf("RequeueJob(queued) error = %v", err)
	}
	got, _ = jobs.GetJob(ctx, job.ID)
	if got.Status != service.JobQueued || !got.StartedAt.IsZero() || got.CursorMessageID != 200 {
		t.Errorf("after requeue: %+v", got)
	}
	if _, _, err := jobs.ClaimNextJob(ctx); err != nil {
		t.Fatal(err)
	}
	// An older backfill cursor is never raised by a newer range.
	if _, err := jobs.CheckpointJob(ctx, job.ID, service.BackfillPage{Cursor: 100, Scanned: 5}); err != nil {
		t.Fatal(err)
	}
	if err := jobs.FinishJob(ctx, job.ID, service.JobDone, ""); err != nil {
		t.Fatal(err)
	}
	if err := jobs.FinishJob(ctx, job.ID, service.JobFailed, "x"); !errors.Is(err, service.ErrJobStateConflict) {
		t.Errorf("FinishJob(done) error = %v", err)
	}
	got, _ = jobs.GetJob(ctx, job.ID)
	if got.Status != service.JobDone || got.FinishedAt.IsZero() || got.MessagesScanned != 105 {
		t.Errorf("finished job = %+v", got)
	}
	if _, err := jobs.CancelJob(ctx, job.ID); !errors.Is(err, service.ErrJobStateConflict) {
		t.Errorf("CancelJob(done) error = %v", err)
	}
	if _, err := jobs.CancelJob(ctx, 999); !errors.Is(err, service.ErrJobNotFound) {
		t.Errorf("CancelJob(unknown) error = %v", err)
	}

	// A newer range after the first job leaves the channel cursor alone.
	second, err := jobs.CreateBackfill(ctx, 1, 0, 0)
	if err != nil {
		t.Fatalf("CreateBackfill() after done error = %v", err)
	}
	if _, _, err := jobs.ClaimNextJob(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.CheckpointJob(ctx, second.ID, service.BackfillPage{Cursor: 900, Scanned: 1}); err != nil {
		t.Fatal(err)
	}
	if ch, _ := channels.GetChannel(ctx, 1); ch.BackfillCursor != 100 {
		t.Errorf("channel backfill cursor = %d, want 100", ch.BackfillCursor)
	}
	if err := jobs.FinishJob(ctx, second.ID, service.JobFailed, "channel_not_readable"); err != nil {
		t.Fatal(err)
	}
	if got, _ := jobs.GetJob(ctx, second.ID); got.LastError != "channel_not_readable" || got.Status != service.JobFailed {
		t.Errorf("failed job = %+v", got)
	}
}

func TestJobDuplicatesAcrossJobsGiveOneDocument(t *testing.T) {
	db := migratedDB(t)
	channels, jobs := NewChannelStore(db), NewJobStore(db)
	ctx := t.Context()
	mustCreateChannel(t, channels, 1)
	doc := service.NewDocument{MessageID: 10, DocumentID: 3, MimeType: "application/pdf", Size: 5}
	for i := range 2 {
		job, err := jobs.CreateBackfill(ctx, 1, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := jobs.ClaimNextJob(ctx); err != nil {
			t.Fatal(err)
		}
		res, err := jobs.CheckpointJob(ctx, job.ID, service.BackfillPage{Cursor: 10, Scanned: 1, Documents: []service.NewDocument{doc}})
		if err != nil {
			t.Fatal(err)
		}
		want := service.PageResult{Queued: 1}
		if i == 1 {
			want = service.PageResult{}
		}
		if res != want {
			t.Errorf("job %d checkpoint = %+v, want %+v", i+1, res, want)
		}
		if err := jobs.FinishJob(ctx, job.ID, service.JobDone, ""); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM documents").Scan(&n); err != nil || n != 1 {
		t.Errorf("documents = %d (%v), want 1", n, err)
	}
}

func TestJobRequeueRunningAfterACrash(t *testing.T) {
	db := migratedDB(t)
	channels, jobs := NewChannelStore(db), NewJobStore(db)
	ctx := t.Context()
	mustCreateChannel(t, channels, 1)
	mustCreateChannel(t, channels, 2)
	a, _ := jobs.CreateBackfill(ctx, 1, 0, 0)
	b, _ := jobs.CreateBackfill(ctx, 2, 0, 0)
	if _, _, err := jobs.ClaimNextJob(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.CheckpointJob(ctx, a.ID, service.BackfillPage{Cursor: 40, Scanned: 3}); err != nil {
		t.Fatal(err)
	}
	n, err := jobs.RequeueRunningJobs(ctx)
	if err != nil || n != 1 {
		t.Fatalf("RequeueRunningJobs() = %d, %v", n, err)
	}
	got, _ := jobs.GetJob(ctx, a.ID)
	if got.Status != service.JobQueued || !got.StartedAt.IsZero() || got.CursorMessageID != 40 {
		t.Errorf("requeued job = %+v", got)
	}
	// The oldest queued job is claimed first, and resumes from its cursor.
	claimed, _, _ := jobs.ClaimNextJob(ctx)
	if claimed.ID != a.ID || claimed.CursorMessageID != 40 {
		t.Errorf("claimed %+v, want job %d at cursor 40", claimed.Job, a.ID)
	}
	if claimed, _, _ := jobs.ClaimNextJob(ctx); claimed.ID != b.ID {
		t.Errorf("claimed %d, want %d", claimed.ID, b.ID)
	}
}

func TestJobConcurrentClaimersNeverShareAJob(t *testing.T) {
	db := migratedDB(t)
	channels, jobs := NewChannelStore(db), NewJobStore(db)
	const n = 12
	for i := range n {
		mustCreateChannel(t, channels, int64(i+1))
		if _, err := jobs.CreateBackfill(t.Context(), int64(i+1), 0, 0); err != nil {
			t.Fatal(err)
		}
	}
	var (
		mu  sync.Mutex
		got = map[int64]int{}
		wg  sync.WaitGroup
	)
	for range 4 {
		wg.Go(func() {
			for {
				job, found, err := jobs.ClaimNextJob(t.Context())
				if err != nil {
					t.Errorf("ClaimNextJob() error = %v", err)
					return
				}
				if !found {
					return
				}
				mu.Lock()
				got[job.ID]++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(got) != n {
		t.Errorf("claimed %d distinct jobs, want %d", len(got), n)
	}
	for id, c := range got {
		if c != 1 {
			t.Errorf("job %d claimed %d times", id, c)
		}
	}
}

func TestJobConcurrentCreatesKeepOneActive(t *testing.T) {
	db := migratedDB(t)
	channels, jobs := NewChannelStore(db), NewJobStore(db)
	mustCreateChannel(t, channels, 1)
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		created int
		refused int
	)
	for range 8 {
		wg.Go(func() {
			_, err := jobs.CreateBackfill(t.Context(), 1, 0, 0)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				created++
			case errors.Is(err, service.ErrJobActive):
				refused++
			default:
				t.Errorf("CreateBackfill() error = %v", err)
			}
		})
	}
	wg.Wait()
	if created != 1 || refused != 7 {
		t.Errorf("created %d, refused %d; want 1 and 7", created, refused)
	}
}

func TestJobListFilters(t *testing.T) {
	db := migratedDB(t)
	channels, jobs := NewChannelStore(db), NewJobStore(db)
	ctx := t.Context()
	mustCreateChannel(t, channels, 1)
	mustCreateChannel(t, channels, 2)
	var ids []int64
	for range 3 {
		j, err := jobs.CreateBackfill(ctx, 1, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := jobs.CancelJob(ctx, j.ID); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, j.ID)
	}
	j2, _ := jobs.CreateBackfill(ctx, 2, 0, 0)

	all, err := jobs.ListJobs(ctx, service.JobFilter{Limit: 10})
	if err != nil || len(all) != 4 || all[0].ID != j2.ID {
		t.Fatalf("ListJobs(all) = %d jobs, %v", len(all), err)
	}
	byChannel, _ := jobs.ListJobs(ctx, service.JobFilter{ChannelID: 1, Status: service.JobCancelled, Before: ids[2], Limit: 1})
	if len(byChannel) != 1 || byChannel[0].ID != ids[1] {
		t.Errorf("ListJobs(channel 1, cancelled, before %d) = %+v", ids[2], byChannel)
	}
	queued, _ := jobs.ListJobs(ctx, service.JobFilter{Status: service.JobQueued, Limit: 10})
	if len(queued) != 1 || queued[0].ID != j2.ID {
		t.Errorf("ListJobs(queued) = %+v", queued)
	}
}

func TestDocumentReads(t *testing.T) {
	db := migratedDB(t)
	ids := seedDocuments(t, db, 3)
	s := NewDocumentStore(db)
	ctx := t.Context()
	doc := mustClaim(t, s)
	sum := [32]byte{1, 2, 3}
	if err := s.MarkDone(ctx, doc.ID, "1001/1-5001.pdf", sum, time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}

	got, err := s.GetDocument(ctx, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "done" || got.StoredPath != "1001/1-5001.pdf" || !reflect.DeepEqual(got.SHA256, sum[:]) ||
		got.MessageID != 1 || got.DocumentID != 5001 || got.SizeBytes != 100 || got.MimeType != "application/pdf" ||
		!strings.HasPrefix(got.OriginalFileName, "../name") || got.DownloadedAt.IsZero() || got.Attempts != 1 {
		t.Errorf("GetDocument() = %+v", got)
	}
	if _, err := s.GetDocument(ctx, 9999); !errors.Is(err, service.ErrDocumentNotFound) {
		t.Errorf("GetDocument(unknown) error = %v", err)
	}
	list, err := s.ListDocuments(ctx, service.DocumentFilter{ChannelID: testChannel, Status: "queued", Limit: 10})
	if err != nil || len(list) != 2 || list[0].ID != ids[2] || list[1].ID != ids[1] || list[0].SHA256 != nil {
		t.Fatalf("ListDocuments(queued) = %+v, %v", list, err)
	}
	page, _ := s.ListDocuments(ctx, service.DocumentFilter{Before: ids[2], Limit: 1})
	if len(page) != 1 || page[0].ID != ids[1] {
		t.Errorf("ListDocuments(before) = %+v", page)
	}
	if none, _ := s.ListDocuments(ctx, service.DocumentFilter{ChannelID: 5, Limit: 10}); len(none) != 0 {
		t.Errorf("ListDocuments(other channel) = %+v", none)
	}
}
