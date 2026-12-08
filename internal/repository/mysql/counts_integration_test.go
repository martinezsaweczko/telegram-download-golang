//go:build integration

package mysql

import (
	"maps"
	"testing"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

func TestStatusCounts(t *testing.T) {
	db := migratedDB(t)
	ctx := t.Context()
	channels, docs, jobs := NewChannelStore(db), NewDocumentStore(db), NewJobStore(db)

	// Empty tables count nothing.
	if got, err := docs.CountDocumentsByStatus(ctx); err != nil || len(got) != 0 {
		t.Fatalf("CountDocumentsByStatus() on empty = %v, %v; want empty", got, err)
	}
	if got, err := jobs.CountJobsByStatus(ctx); err != nil || len(got) != 0 {
		t.Fatalf("CountJobsByStatus() on empty = %v, %v; want empty", got, err)
	}
	if n, err := jobs.CountPendingGapChannels(ctx); err != nil || n != 0 {
		t.Fatalf("CountPendingGapChannels() on empty = %d, %v; want 0", n, err)
	}

	mustCreateChannel(t, channels, 1)
	mustCreateChannel(t, channels, 2)
	mustCreateChannel(t, channels, 3)
	for _, q := range []string{
		"INSERT INTO documents (channel_id, message_id, document_id, mime_type, size_bytes, status) VALUES (1, 1, 1, 'application/pdf', 1, 'queued')",
		"INSERT INTO documents (channel_id, message_id, document_id, mime_type, size_bytes, status) VALUES (1, 2, 2, 'application/pdf', 1, 'queued')",
		"INSERT INTO documents (channel_id, message_id, document_id, mime_type, size_bytes, status, skip_reason) VALUES (1, 3, 3, 'application/pdf', 1, 'skipped', 'noforwards_channel')",
		"INSERT INTO documents (channel_id, message_id, document_id, mime_type, size_bytes, status) VALUES (2, 1, 4, 'application/pdf', 1, 'failed')",
		"INSERT INTO jobs (kind, channel_id, status, finished_at) VALUES ('backfill', 1, 'done', UTC_TIMESTAMP(6))",
		"INSERT INTO jobs (kind, channel_id, status, finished_at) VALUES ('backfill', 1, 'done', UTC_TIMESTAMP(6))",
		"INSERT INTO jobs (kind, channel_id, status) VALUES ('backfill', 2, 'queued')",
		// Pending gaps: an enabled channel counts, a disabled one does not.
		"UPDATE channels SET pending_gap_from_message_id = 5, pending_gap_to_message_id = 9 WHERE channel_id IN (1, 3)",
		"UPDATE channels SET enabled = FALSE WHERE channel_id = 3",
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	gotDocs, err := docs.CountDocumentsByStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]int64{"queued": 2, "skipped": 1, "failed": 1}; !maps.Equal(gotDocs, want) {
		t.Errorf("CountDocumentsByStatus() = %v, want %v", gotDocs, want)
	}
	gotJobs, err := jobs.CountJobsByStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[service.JobStatus]int64{service.JobDone: 2, service.JobQueued: 1}; !maps.Equal(gotJobs, want) {
		t.Errorf("CountJobsByStatus() = %v, want %v", gotJobs, want)
	}
	if n, err := jobs.CountPendingGapChannels(ctx); err != nil || n != 1 {
		t.Errorf("CountPendingGapChannels() = %d, %v; want 1 (the disabled channel does not count)", n, err)
	}
}
