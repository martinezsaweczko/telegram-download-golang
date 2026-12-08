//go:build integration

package mysql

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

func TestLiveStoreRecordsMarkAndDocuments(t *testing.T) {
	db := migratedDB(t)
	channels, live := NewChannelStore(db), NewLiveStore(db)
	ctx := t.Context()
	mustCreateChannel(t, channels, 1)
	before, err := channels.GetChannel(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}

	doc := &service.NewDocument{MessageID: 10, DocumentID: 500, FileName: strings.Repeat("ü", 40000), MimeType: strings.Repeat("m", 300), Size: 9}
	res, err := live.RecordLive(ctx, service.LiveRecord{ChannelID: 1, MarkMessageID: 10, Document: doc})
	if err != nil || res.PreviousMark != 0 || !res.Inserted {
		t.Fatalf("first RecordLive() = %+v, %v; want inserted with no previous mark", res, err)
	}
	// The same message again (a redelivery, or an edit) is one row.
	res, err = live.RecordLive(ctx, service.LiveRecord{ChannelID: 1, MarkMessageID: 10, Document: doc})
	if err != nil || res.PreviousMark != 10 || res.Inserted {
		t.Fatalf("duplicate RecordLive() = %+v, %v; want not inserted, previous mark 10", res, err)
	}
	// An older message, or one without a mark, never lowers the mark.
	if res, err = live.RecordLive(ctx, service.LiveRecord{ChannelID: 1, MarkMessageID: 4}); err != nil || res.PreviousMark != 10 {
		t.Fatalf("older RecordLive() = %+v, %v", res, err)
	}
	if res, err = live.RecordLive(ctx, service.LiveRecord{ChannelID: 1, MarkMessageID: 12}); err != nil || res.PreviousMark != 10 {
		t.Fatalf("newer RecordLive() = %+v, %v", res, err)
	}
	var mark int64
	if err := db.QueryRowContext(ctx, "SELECT live_message_id FROM channels WHERE channel_id = 1").Scan(&mark); err != nil || mark != 12 {
		t.Fatalf("live mark = %d, %v; want 12", mark, err)
	}
	after, err := channels.GetChannel(ctx, 1)
	if err != nil || !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("updated_at moved from %v to %v: the live mark must not look like a registration change", before.UpdatedAt, after.UpdatedAt)
	}

	var (
		count       int
		name, mime  string
		status      string
		skipReason  *string
		storedBytes int
	)
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*), MAX(original_file_name), MAX(mime_type), MAX(status), MAX(skip_reason), MAX(LENGTH(original_file_name)) FROM documents WHERE channel_id = 1").
		Scan(&count, &name, &mime, &status, &skipReason, &storedBytes); err != nil {
		t.Fatal(err)
	}
	if count != 1 || status != "queued" || skipReason != nil || utf8.RuneCountInString(mime) != documentMimeTypeLen || storedBytes > maxTextBytes || !utf8.ValidString(name) {
		t.Errorf("documents: %d rows, %s, skip %v, mime %d chars, name %d bytes", count, status, skipReason, utf8.RuneCountInString(mime), storedBytes)
	}

	// A protected delivery of the queued document turns it skipped.
	skipped := *doc
	skipped.SkipReason = service.SkipNoforwardsChannel
	if res, err = live.RecordLive(ctx, service.LiveRecord{ChannelID: 1, Document: &skipped}); err != nil || !res.Inserted {
		t.Fatalf("protected RecordLive() = %+v, %v; want the row turned skipped", res, err)
	}
	if err := db.QueryRowContext(ctx, "SELECT status FROM documents WHERE channel_id = 1").Scan(&status); err != nil || status != "skipped" {
		t.Errorf("status = %s, %v; want skipped", status, err)
	}

	if _, err := live.RecordLive(ctx, service.LiveRecord{ChannelID: 99, MarkMessageID: 1}); !errors.Is(err, service.ErrChannelNotFound) {
		t.Errorf("RecordLive(unknown channel) error = %v, want ErrChannelNotFound", err)
	}
}

func TestLiveStoreLastKnownMessageID(t *testing.T) {
	db := migratedDB(t)
	channels, live := NewChannelStore(db), NewLiveStore(db)
	ctx := t.Context()
	mustCreateChannel(t, channels, 1)

	check := func(want int64) {
		t.Helper()
		if got, err := live.LastKnownMessageID(ctx, 1); err != nil || got != want {
			t.Fatalf("LastKnownMessageID() = %d, %v; want %d", got, err, want)
		}
	}
	check(0)
	if _, err := db.ExecContext(ctx, "UPDATE channels SET backfill_cursor_message_id = 7 WHERE channel_id = 1"); err != nil {
		t.Fatal(err)
	}
	check(7)
	if _, err := live.RecordLive(ctx, service.LiveRecord{ChannelID: 1, Document: &service.NewDocument{MessageID: 40, DocumentID: 1, MimeType: "application/pdf"}}); err != nil {
		t.Fatal(err)
	}
	check(40)
	if _, err := live.RecordLive(ctx, service.LiveRecord{ChannelID: 1, MarkMessageID: 55}); err != nil {
		t.Fatal(err)
	}
	check(55)
	if got, err := live.LastKnownMessageID(ctx, 99); err != nil || got != 0 {
		t.Errorf("LastKnownMessageID(unknown) = %d, %v; want 0", got, err)
	}
}

func TestGapJobs(t *testing.T) {
	db := migratedDB(t)
	channels, jobs := NewChannelStore(db), NewJobStore(db)
	ctx := t.Context()
	mustCreateChannel(t, channels, 1)

	if last, err := jobs.LastGapJobCreated(ctx, 1); err != nil || !last.IsZero() {
		t.Fatalf("LastGapJobCreated() with no jobs = %v, %v", last, err)
	}
	if last, err := jobs.LastAnyGapJobCreated(ctx); err != nil || !last.IsZero() {
		t.Fatalf("LastAnyGapJobCreated() with no jobs = %v, %v", last, err)
	}
	if q, err := jobs.QueuePendingGap(ctx, 1, 100); err != nil || q.Job != nil {
		t.Fatalf("QueuePendingGap() with nothing pending = %+v, %v", q, err)
	}
	manual, err := jobs.CreateBackfill(ctx, 1, 0, 0)
	if err != nil || manual.Origin != service.JobOriginManual {
		t.Fatalf("CreateBackfill() = %+v, %v; want origin manual", manual, err)
	}
	if _, err := jobs.AddPendingGap(ctx, 1, service.GapRange{From: 5, To: 9}); err != nil {
		t.Fatal(err)
	}
	// One active job per channel, whatever the origin; the range stays.
	_, err = jobs.QueuePendingGap(ctx, 1, 100)
	var active *service.ActiveJobError
	if !errors.As(err, &active) || active.JobID != manual.ID {
		t.Fatalf("QueuePendingGap() beside an active job error = %v", err)
	}
	if got := pendingGap(t, db, 1); got != (service.GapRange{From: 5, To: 9}) {
		t.Fatalf("pending after a refused job = %+v", got)
	}
	if _, err := jobs.CancelJob(ctx, manual.ID); err != nil {
		t.Fatal(err)
	}
	q, err := jobs.QueuePendingGap(ctx, 1, 100)
	if err != nil || q.Job == nil || !q.Remaining.IsZero() {
		t.Fatalf("QueuePendingGap() = %+v, %v", q, err)
	}
	gap := *q.Job
	if gap.Origin != service.JobOriginGap || gap.FromMessageID != 5 || gap.ToMessageID != 9 || gap.Status != service.JobQueued {
		t.Fatalf("gap job = %+v", gap)
	}
	if got := pendingGap(t, db, 1); !got.IsZero() {
		t.Errorf("pending after the job = %+v, want none", got)
	}
	listed, err := jobs.ListJobs(ctx, service.JobFilter{ChannelID: 1, Limit: 10})
	if err != nil || len(listed) != 2 || listed[0].Origin != service.JobOriginGap || listed[1].Origin != service.JobOriginManual {
		t.Fatalf("ListJobs() = %+v, %v", listed, err)
	}
	for name, read := range map[string]func() (time.Time, error){
		"LastGapJobCreated":    func() (time.Time, error) { return jobs.LastGapJobCreated(ctx, 1) },
		"LastAnyGapJobCreated": func() (time.Time, error) { return jobs.LastAnyGapJobCreated(ctx) },
	} {
		if last, err := read(); err != nil || !last.Equal(gap.CreatedAt) {
			t.Errorf("%s() = %v, %v; want %v", name, last, err, gap.CreatedAt)
		}
	}

	// A finished gap job does not hold back a manual backfill.
	claimed, found, err := jobs.ClaimNextJob(ctx)
	if err != nil || !found || claimed.ID != gap.ID || claimed.Origin != service.JobOriginGap {
		t.Fatalf("ClaimNextJob() = %+v, %v, %v", claimed, found, err)
	}
	if err := jobs.FinishJob(ctx, gap.ID, service.JobDone, ""); err != nil {
		t.Fatal(err)
	}
	if lastManual, err := jobs.LastBackfillActivity(ctx, 1); err != nil || !lastManual.IsZero() {
		t.Errorf("LastBackfillActivity() after a gap job = %v, %v; want zero", lastManual, err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE jobs SET finished_at = ? WHERE id = ?", time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC), gap.ID); err != nil {
		t.Fatal(err)
	}
	if lastManual, _ := jobs.LastBackfillActivity(ctx, 1); !lastManual.IsZero() {
		t.Errorf("LastBackfillActivity() counts a gap job: %v", lastManual)
	}
}

// pendingGap reads a channel's pending range.
func pendingGap(t *testing.T, db *sql.DB, channelID int64) service.GapRange {
	t.Helper()
	var from, to sql.NullInt64
	if err := db.QueryRowContext(t.Context(),
		"SELECT pending_gap_from_message_id, pending_gap_to_message_id FROM channels WHERE channel_id = ?", channelID).Scan(&from, &to); err != nil {
		t.Fatal(err)
	}
	return service.GapRange{From: from.Int64, To: to.Int64}
}

func TestPendingGapsMergeAndDrainInChunks(t *testing.T) {
	db := migratedDB(t)
	channels, jobs := NewChannelStore(db), NewJobStore(db)
	ctx := t.Context()
	mustCreateChannel(t, channels, 1)
	mustCreateChannel(t, channels, 2)

	for _, tt := range []struct {
		add, want service.GapRange
	}{
		{service.GapRange{From: 100, To: 200}, service.GapRange{From: 100, To: 200}},
		{service.GapRange{From: 150, To: 250}, service.GapRange{From: 100, To: 250}}, // overlapping
		{service.GapRange{From: 251, To: 260}, service.GapRange{From: 100, To: 260}}, // adjacent
		{service.GapRange{From: 120, To: 130}, service.GapRange{From: 100, To: 260}}, // inside
		{service.GapRange{From: 10, To: 20}, service.GapRange{From: 10, To: 260}},    // separate: one range covers both
	} {
		got, err := jobs.AddPendingGap(ctx, 1, tt.add)
		if err != nil || got != tt.want {
			t.Fatalf("AddPendingGap(%+v) = %+v, %v; want %+v", tt.add, got, err, tt.want)
		}
	}
	if got := pendingGap(t, db, 1); got != (service.GapRange{From: 10, To: 260}) {
		t.Fatalf("stored pending = %+v", got)
	}
	for _, bad := range []service.GapRange{{From: 0, To: 5}, {From: 9, To: 8}, {}} {
		if _, err := jobs.AddPendingGap(ctx, 1, bad); !errors.Is(err, service.ErrInvalidArgument) {
			t.Errorf("AddPendingGap(%+v) error = %v, want ErrInvalidArgument", bad, err)
		}
	}
	if _, err := jobs.AddPendingGap(ctx, 99, service.GapRange{From: 1, To: 2}); !errors.Is(err, service.ErrChannelNotFound) {
		t.Errorf("AddPendingGap(unknown channel) error = %v", err)
	}
	if ids, err := jobs.PendingGapChannels(ctx); err != nil || len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("PendingGapChannels() = %v, %v; want [1]", ids, err)
	}

	// The newest 100 first; the rest stays pending.
	q, err := jobs.QueuePendingGap(ctx, 1, 100)
	if err != nil || q.Job == nil || q.Job.FromMessageID != 161 || q.Job.ToMessageID != 260 || q.Remaining != (service.GapRange{From: 10, To: 160}) {
		t.Fatalf("first chunk = %+v, %v", q, err)
	}
	if got := pendingGap(t, db, 1); got != q.Remaining {
		t.Fatalf("stored pending = %+v, want %+v", got, q.Remaining)
	}
	if _, err := jobs.CancelJob(ctx, q.Job.ID); err != nil {
		t.Fatal(err)
	}
	q, err = jobs.QueuePendingGap(ctx, 1, 1000)
	if err != nil || q.Job == nil || q.Job.FromMessageID != 10 || q.Job.ToMessageID != 160 || !q.Remaining.IsZero() {
		t.Fatalf("last chunk = %+v, %v", q, err)
	}
	if ids, err := jobs.PendingGapChannels(ctx); err != nil || len(ids) != 0 {
		t.Fatalf("PendingGapChannels() after draining = %v, %v", ids, err)
	}

	// A disabled channel keeps its range and is not listed.
	if _, err := jobs.AddPendingGap(ctx, 2, service.GapRange{From: 1, To: 3}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE channels SET enabled = FALSE WHERE channel_id = 2"); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.QueuePendingGap(ctx, 2, 100); !errors.Is(err, service.ErrChannelDisabled) {
		t.Errorf("QueuePendingGap(disabled) error = %v", err)
	}
	if ids, err := jobs.PendingGapChannels(ctx); err != nil || len(ids) != 0 {
		t.Errorf("PendingGapChannels() lists a disabled channel: %v, %v", ids, err)
	}
	if got := pendingGap(t, db, 2); got != (service.GapRange{From: 1, To: 3}) {
		t.Errorf("disabled channel's pending = %+v", got)
	}
	if _, err := jobs.QueuePendingGap(ctx, 99, 100); !errors.Is(err, service.ErrChannelNotFound) {
		t.Errorf("QueuePendingGap(unknown channel) error = %v", err)
	}
}
