//go:build integration

package mysql

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// A skip for protected content found by a later page or job turns a queued
// or failed document into skipped; a document downloading, done, skipped
// or evicted is left as it is.
func TestDuplicateSkipTurnsQueuedAndFailedRows(t *testing.T) {
	db := migratedDB(t)
	channels, jobs := NewChannelStore(db), NewJobStore(db)
	ctx := t.Context()
	mustCreateChannel(t, channels, 1)

	statuses := []string{"queued", "failed", "downloading", "done", "skipped", "evicted"}
	var first []service.NewDocument
	for i := range statuses {
		first = append(first, service.NewDocument{MessageID: int64(10 + i), DocumentID: 1, MimeType: "application/pdf", Size: 5})
	}
	job, _ := jobs.CreateBackfill(ctx, 1, 0, 0)
	if _, _, err := jobs.ClaimNextJob(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.CheckpointJob(ctx, job.ID, service.BackfillPage{Cursor: 10, Scanned: 6, Documents: first}); err != nil {
		t.Fatal(err)
	}
	for i, st := range statuses {
		var q string
		switch st {
		case "done":
			q = "UPDATE documents SET status = 'done', stored_path = 'x', content_sha256 = REPEAT('a', 32) WHERE message_id = ?"
		case "skipped":
			q = "UPDATE documents SET status = 'skipped', skip_reason = 'mime' WHERE message_id = ?"
		default:
			q = "UPDATE documents SET status = '" + st + "' WHERE message_id = ?"
		}
		if _, err := db.ExecContext(ctx, q, 10+i); err != nil {
			t.Fatalf("set %s: %v", st, err)
		}
	}
	if err := jobs.FinishJob(ctx, job.ID, service.JobDone, ""); err != nil {
		t.Fatal(err)
	}

	second := make([]service.NewDocument, len(first))
	for i, d := range first {
		d.SkipReason = service.SkipNoforwardsMessage
		second[i] = d
	}
	job2, _ := jobs.CreateBackfill(ctx, 1, 0, 0)
	if _, _, err := jobs.ClaimNextJob(ctx); err != nil {
		t.Fatal(err)
	}
	res, err := jobs.CheckpointJob(ctx, job2.ID, service.BackfillPage{Cursor: 10, Scanned: 6, Documents: second})
	if err != nil {
		t.Fatal(err)
	}
	if res != (service.PageResult{Skipped: 2}) {
		t.Errorf("checkpoint = %+v, want 2 skipped", res)
	}
	want := map[string][2]string{
		"queued": {"skipped", "noforwards_message"}, "failed": {"skipped", "noforwards_message"},
		"downloading": {"downloading", ""}, "done": {"done", ""}, "skipped": {"skipped", "mime"}, "evicted": {"evicted", ""},
	}
	for i, st := range statuses {
		var status string
		var reason sql.NullString
		if err := db.QueryRowContext(ctx, "SELECT status, skip_reason FROM documents WHERE message_id = ?", 10+i).Scan(&status, &reason); err != nil {
			t.Fatal(err)
		}
		if got := [2]string{status, reason.String}; got != want[st] {
			t.Errorf("%s row after a protected duplicate = %v, want %v", st, got, want[st])
		}
	}
}

func TestCreateBackfillRequiresAnEnabledChannel(t *testing.T) {
	db := migratedDB(t)
	channels, jobs := NewChannelStore(db), NewJobStore(db)
	ctx := t.Context()
	mustCreateChannel(t, channels, 1)
	if _, err := channels.UpdateChannel(ctx, 1, service.ChannelUpdate{Enabled: new(false)}); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.CreateBackfill(ctx, 1, 0, 0); !errors.Is(err, service.ErrChannelDisabled) {
		t.Errorf("disabled channel error = %v", err)
	}
	if _, err := jobs.CreateBackfill(ctx, 99, 0, 0); !errors.Is(err, service.ErrChannelNotFound) {
		t.Errorf("unknown channel error = %v", err)
	}
	var n int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM jobs").Scan(&n); err != nil || n != 0 {
		t.Errorf("jobs = %d (%v), want 0", n, err)
	}
}

// A queued job of a channel disabled behind the store's back is never
// claimed.
func TestClaimSkipsJobsOfDisabledChannels(t *testing.T) {
	db := migratedDB(t)
	channels, jobs := NewChannelStore(db), NewJobStore(db)
	ctx := t.Context()
	mustCreateChannel(t, channels, 1)
	mustCreateChannel(t, channels, 2)
	a, _ := jobs.CreateBackfill(ctx, 1, 0, 0)
	b, _ := jobs.CreateBackfill(ctx, 2, 0, 0)
	if _, err := db.ExecContext(ctx, "UPDATE channels SET enabled = FALSE WHERE channel_id = 1"); err != nil {
		t.Fatal(err)
	}
	claimed, found, err := jobs.ClaimNextJob(ctx)
	if err != nil || !found || claimed.ID != b.ID {
		t.Fatalf("ClaimNextJob() = %d, %v, %v; want job %d", claimed.ID, found, err, b.ID)
	}
	if _, found, _ := jobs.ClaimNextJob(ctx); found {
		t.Error("claimed the job of a disabled channel")
	}
	if got, _ := jobs.GetJob(ctx, a.ID); got.Status != service.JobQueued {
		t.Errorf("job of the disabled channel = %+v", got)
	}
}

func TestLastBackfillActivity(t *testing.T) {
	db := migratedDB(t)
	channels, jobs := NewChannelStore(db), NewJobStore(db)
	ctx := t.Context()
	mustCreateChannel(t, channels, 1)

	if last, err := jobs.LastBackfillActivity(ctx, 1); err != nil || !last.IsZero() {
		t.Fatalf("no jobs: %v, %v", last, err)
	}
	// A job cancelled before it started does not count.
	j, _ := jobs.CreateBackfill(ctx, 1, 0, 0)
	if _, err := jobs.CancelJob(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if last, _ := jobs.LastBackfillActivity(ctx, 1); !last.IsZero() {
		t.Errorf("cancelled before starting: %v, want zero", last)
	}
	// A cancelled job that started counts from its start.
	j, _ = jobs.CreateBackfill(ctx, 1, 0, 0)
	claimed, _, _ := jobs.ClaimNextJob(ctx)
	if _, err := jobs.CancelJob(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := jobs.GetJob(ctx, claimed.ID)
	if last, _ := jobs.LastBackfillActivity(ctx, 1); !last.Equal(got.StartedAt) {
		t.Errorf("cancelled after starting: %v, want started_at %v", last, got.StartedAt)
	}
	// A done job counts from its end; a failed one does not count.
	if _, err := db.ExecContext(ctx,
		`INSERT INTO jobs (kind, channel_id, status, started_at, finished_at) VALUES
		('backfill', 1, 'done', '2030-01-01 00:00:00', '2030-01-01 01:00:00'),
		('backfill', 1, 'failed', '2031-01-01 00:00:00', '2031-01-01 01:00:00')`); err != nil {
		t.Fatal(err)
	}
	if last, _ := jobs.LastBackfillActivity(ctx, 1); !last.Equal(time.Date(2030, 1, 1, 1, 0, 0, 0, time.UTC)) {
		t.Errorf("after a done job: %v, want its finished_at", last)
	}
}

func TestCountEnabledChannels(t *testing.T) {
	db := migratedDB(t)
	channels := NewChannelStore(db)
	ctx := t.Context()
	for id := range int64(3) {
		mustCreateChannel(t, channels, id+1)
	}
	if _, err := channels.UpdateChannel(ctx, 2, service.ChannelUpdate{Enabled: new(false)}); err != nil {
		t.Fatal(err)
	}
	if n, err := channels.CountEnabledChannels(ctx); err != nil || n != 2 {
		t.Errorf("CountEnabledChannels() = %d, %v; want 2", n, err)
	}
}

// Every list query shape uses its index, without a filesort, whether the
// filter is selective (channel 3 holds 1% of the rows, 'failed' 2%) or
// not.
func TestListQueriesUseTheirIndexes(t *testing.T) {
	db := migratedDB(t)
	ctx := t.Context()
	channels := NewChannelStore(db)
	for id := range int64(3) {
		mustCreateChannel(t, channels, id+1)
	}
	digits := "(SELECT 0 d UNION ALL SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 3 UNION ALL SELECT 4 UNION ALL SELECT 5 UNION ALL SELECT 6 UNION ALL SELECT 7 UNION ALL SELECT 8 UNION ALL SELECT 9)"
	seq := "SELECT 1 + a.d + 10 * b.d + 100 * c.d + 1000 * e.d AS n FROM " + digits + " a, " + digits + " b, " + digits + " c, " + digits + " e"
	if _, err := db.ExecContext(ctx,
		`INSERT INTO documents (channel_id, message_id, document_id, mime_type, size_bytes, status, skip_reason)
		SELECT IF(n % 100 = 1, 3, 1 + n % 2), n, n, 'application/pdf', 1, IF(n % 50 = 0, 'failed', 'queued'), NULL
		FROM (`+seq+`) s`); err != nil {
		t.Fatalf("seed documents: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO jobs (kind, channel_id, status, finished_at)
		SELECT 'backfill', IF(n % 100 = 1, 3, 1 + n % 2), IF(n % 50 = 0, 'failed', 'done'), UTC_TIMESTAMP(6) FROM (`+seq+`) s`); err != nil {
		t.Fatalf("seed jobs: %v", err)
	}
	for _, table := range []string{"documents", "jobs"} {
		rows, err := db.QueryContext(ctx, "ANALYZE TABLE "+table)
		if err != nil {
			t.Fatal(err)
		}
		_ = rows.Close()
	}

	tests := []struct {
		name  string
		query string
		args  []any
		want  string
	}{
		{"documents", documentListQueries[0][0], []any{int64(9000), 50}, "PRIMARY"},
		{"documents by status", documentListQueries[0][1], []any{"'failed'", int64(9000), 50}, "ix_documents_status_id"},
		{"documents by channel", documentListQueries[1][0], []any{int64(3), int64(9000), 50}, "ix_documents_channel_id"},
		{"documents by channel and status", documentListQueries[1][1], []any{int64(1), "'failed'", int64(9000), 50}, "ix_documents_channel_status_id"},
		{"jobs", jobListQueries[0][0], []any{int64(9000), 50}, "PRIMARY"},
		{"jobs by status", jobListQueries[0][1], []any{"'failed'", int64(9000), 50}, "ix_jobs_status_id"},
		{"jobs by channel", jobListQueries[1][0], []any{int64(3), int64(9000), 50}, "ix_jobs_channel_id"},
		{"jobs by channel and status", jobListQueries[1][1], []any{int64(1), "'failed'", int64(9000), 50}, "ix_jobs_channel_id"},
		{"documents by a common status", documentListQueries[0][1], []any{"'queued'", int64(9000), 50}, "ix_documents_status_id"},
		{"documents by a large channel and a common status", documentListQueries[1][1], []any{int64(1), "'queued'", int64(9000), 50}, "ix_documents_channel_status_id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := tt.query
			for _, a := range tt.args {
				q = strings.Replace(q, "?", fmt.Sprint(a), 1)
			}
			var cols [12]sql.NullString
			ptrs := make([]any, len(cols))
			for i := range cols {
				ptrs[i] = &cols[i]
			}
			if err := db.QueryRowContext(ctx, "EXPLAIN "+q).Scan(ptrs...); err != nil {
				t.Fatalf("EXPLAIN: %v", err)
			}
			key, extra := cols[6].String, cols[11].String
			if !slices.Contains(strings.Fields(tt.want), key) || strings.Contains(extra, "filesort") {
				t.Errorf("plan uses key %q (extra %q), want %q without a filesort", key, extra, tt.want)
			}
		})
	}
}
