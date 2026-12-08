package service

import (
	"context"
	"errors"
	"testing"
	"time"
)

// memJobs is a JobRepository in memory, newest first.
type memJobs struct {
	jobs    []Job
	filters []JobFilter
	// last is LastBackfillActivity's answer.
	last time.Time
}

func (m *memJobs) LastBackfillActivity(context.Context, int64) (time.Time, error) { return m.last, nil }

func (m *memJobs) CreateBackfill(_ context.Context, channelID, from, to int64) (Job, error) {
	for _, j := range m.jobs {
		if j.ChannelID == channelID && (j.Status == JobQueued || j.Status == JobRunning) {
			return Job{}, &ActiveJobError{JobID: j.ID}
		}
	}
	j := Job{ID: int64(len(m.jobs) + 1), Kind: JobKindBackfill, ChannelID: channelID, Status: JobQueued, FromMessageID: from, ToMessageID: to}
	m.jobs = append(m.jobs, j)
	return j, nil
}

func (m *memJobs) GetJob(_ context.Context, id int64) (Job, error) {
	for _, j := range m.jobs {
		if j.ID == id {
			return j, nil
		}
	}
	return Job{}, ErrJobNotFound
}

func (m *memJobs) ListJobs(_ context.Context, f JobFilter) ([]Job, error) {
	m.filters = append(m.filters, f)
	var out []Job
	for i := len(m.jobs) - 1; i >= 0 && len(out) < f.Limit; i-- {
		if f.Before == 0 || m.jobs[i].ID < f.Before {
			out = append(out, m.jobs[i])
		}
	}
	return out, nil
}

func (m *memJobs) CancelJob(_ context.Context, id int64) (Job, error) {
	for i, j := range m.jobs {
		if j.ID == id {
			if j.Status != JobQueued && j.Status != JobRunning {
				return Job{}, ErrJobStateConflict
			}
			m.jobs[i].Status = JobCancelled
			return m.jobs[i], nil
		}
	}
	return Job{}, ErrJobNotFound
}

func TestCreateBackfill(t *testing.T) {
	ptr := func(v int64) *int64 { return &v }
	tests := []struct {
		name     string
		channel  int64
		from, to *int64
		wantErr  error
	}{
		{name: "whole history", channel: 1},
		{name: "range", channel: 1, from: ptr(10), to: ptr(20)},
		{name: "single message", channel: 1, from: ptr(10), to: ptr(10)},
		{name: "only from", channel: 1, from: ptr(10)},
		{name: "inverted range", channel: 1, from: ptr(20), to: ptr(10), wantErr: ErrInvalidArgument},
		{name: "zero from", channel: 1, from: ptr(0), wantErr: ErrInvalidArgument},
		{name: "negative to", channel: 1, to: ptr(-1), wantErr: ErrInvalidArgument},
		{name: "from above int32", channel: 1, from: ptr(MaxMessageID + 1), wantErr: ErrInvalidArgument},
		{name: "to above int32", channel: 1, to: ptr(MaxMessageID + 1), wantErr: ErrInvalidArgument},
		{name: "largest message ID", channel: 1, from: ptr(MaxMessageID), to: ptr(MaxMessageID)},
		{name: "unknown channel", channel: 9, wantErr: ErrChannelNotFound},
		{name: "disabled channel", channel: 2, wantErr: ErrChannelDisabled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			channels := newMemChannels()
			channels.rows[1] = Channel{ID: 1, Enabled: true}
			channels.rows[2] = Channel{ID: 2}
			jobs := &memJobs{}
			woken := 0
			svc, err := NewJobService(JobServiceConfig{Jobs: jobs, Channels: channels, Wake: func() { woken++ }})
			if err != nil {
				t.Fatal(err)
			}
			job, err := svc.CreateBackfill(t.Context(), tt.channel, tt.from, tt.to)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("CreateBackfill() error = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr != nil {
				if len(jobs.jobs) != 0 || woken != 0 {
					t.Error("a refused job was created or woke the runner")
				}
				return
			}
			if job.Status != JobQueued || woken != 1 {
				t.Errorf("job = %+v, woken %d", job, woken)
			}
		})
	}
}

func TestCreateBackfillRefusesASecondActiveJob(t *testing.T) {
	channels := newMemChannels()
	channels.rows[1] = Channel{ID: 1, Enabled: true}
	svc, _ := NewJobService(JobServiceConfig{Jobs: &memJobs{}, Channels: channels})
	first, err := svc.CreateBackfill(t.Context(), 1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.CreateBackfill(t.Context(), 1, nil, nil)
	var active *ActiveJobError
	if !errors.As(err, &active) || active.JobID != first.ID || !errors.Is(err, ErrJobActive) {
		t.Fatalf("second CreateBackfill() error = %v, want ActiveJobError{%d}", err, first.ID)
	}
	if _, err := svc.Cancel(t.Context(), first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Cancel(t.Context(), first.ID); !errors.Is(err, ErrJobStateConflict) {
		t.Errorf("second Cancel() error = %v", err)
	}
	if _, err := svc.CreateBackfill(t.Context(), 1, nil, nil); err != nil {
		t.Errorf("CreateBackfill() after cancel error = %v", err)
	}
}

func TestListJobsPaginates(t *testing.T) {
	jobs := &memJobs{}
	for i := range 5 {
		jobs.jobs = append(jobs.jobs, Job{ID: int64(i + 1), Status: JobDone})
	}
	svc, _ := NewJobService(JobServiceConfig{Jobs: jobs, Channels: newMemChannels()})
	page, err := svc.List(t.Context(), JobFilter{Limit: 2})
	if err != nil || len(page.Jobs) != 2 || page.Jobs[0].ID != 5 || page.NextCursor != 4 {
		t.Fatalf("first page = %+v, %v", page, err)
	}
	page, err = svc.List(t.Context(), JobFilter{Limit: 2, Before: page.NextCursor})
	if err != nil || len(page.Jobs) != 2 || page.Jobs[0].ID != 3 || page.NextCursor != 2 {
		t.Fatalf("second page = %+v, %v", page, err)
	}
	page, err = svc.List(t.Context(), JobFilter{Limit: 2, Before: page.NextCursor})
	if err != nil || len(page.Jobs) != 1 || page.NextCursor != 0 {
		t.Fatalf("last page = %+v, %v", page, err)
	}
	if _, err := svc.List(t.Context(), JobFilter{}); err != nil || jobs.filters[len(jobs.filters)-1].Limit != DefaultListLimit+1 {
		t.Errorf("default limit: %v, filters %+v", err, jobs.filters)
	}
	for _, f := range []JobFilter{{Limit: MaxListLimit + 1}, {Limit: -1}, {Status: "paused"}, {ChannelID: -1}, {Before: -1}} {
		if _, err := svc.List(t.Context(), f); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("List(%+v) error = %v, want ErrInvalidArgument", f, err)
		}
	}
}

// memDocs is a DocumentReader in memory.
type memDocs struct{ docs []DocumentInfo }

func (m *memDocs) ListDocuments(_ context.Context, f DocumentFilter) ([]DocumentInfo, error) {
	var out []DocumentInfo
	for i := len(m.docs) - 1; i >= 0 && len(out) < f.Limit; i-- {
		d := m.docs[i]
		if (f.Before == 0 || d.ID < f.Before) && (f.Status == "" || d.Status == f.Status) {
			out = append(out, d)
		}
	}
	return out, nil
}

func (m *memDocs) GetDocument(_ context.Context, id int64) (DocumentInfo, error) {
	for _, d := range m.docs {
		if d.ID == id {
			return d, nil
		}
	}
	return DocumentInfo{}, ErrDocumentNotFound
}

func TestListDocuments(t *testing.T) {
	docs := &memDocs{}
	for i := range 3 {
		docs.docs = append(docs.docs, DocumentInfo{ID: int64(i + 1), Status: "queued"})
	}
	svc, err := NewDocumentService(docs)
	if err != nil {
		t.Fatal(err)
	}
	page, err := svc.List(t.Context(), DocumentFilter{Limit: 2, Status: "queued"})
	if err != nil || len(page.Documents) != 2 || page.NextCursor != 2 {
		t.Fatalf("List() = %+v, %v", page, err)
	}
	if _, err := svc.List(t.Context(), DocumentFilter{Status: "lost"}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("unknown status error = %v", err)
	}
	if _, err := svc.Get(t.Context(), 9); !errors.Is(err, ErrDocumentNotFound) {
		t.Errorf("Get(unknown) error = %v", err)
	}
}

func TestCreateBackfillCooldown(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name      string
		last      time.Time
		cooldown  time.Duration
		wantRetry time.Duration
	}{
		{name: "never ran", last: time.Time{}},
		{name: "finished 10 minutes ago", last: now.Add(-10 * time.Minute), wantRetry: 50 * time.Minute},
		{name: "finished an hour ago", last: now.Add(-time.Hour)},
		{name: "custom cooldown", last: now.Add(-10 * time.Minute), cooldown: 15 * time.Minute, wantRetry: 5 * time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			channels := newMemChannels()
			channels.rows[1] = Channel{ID: 1, Enabled: true}
			jobs := &memJobs{last: tt.last}
			svc, err := NewJobService(JobServiceConfig{Jobs: jobs, Channels: channels, Cooldown: tt.cooldown, Now: func() time.Time { return now }})
			if err != nil {
				t.Fatal(err)
			}
			_, err = svc.CreateBackfill(t.Context(), 1, nil, nil)
			var throttled *ThrottledError
			switch {
			case tt.wantRetry == 0 && err != nil:
				t.Fatalf("CreateBackfill() error = %v", err)
			case tt.wantRetry > 0 && (!errors.As(err, &throttled) || throttled.RetryAfter != tt.wantRetry):
				t.Fatalf("CreateBackfill() error = %v, want a retry after %v", err, tt.wantRetry)
			case tt.wantRetry > 0 && len(jobs.jobs) != 0:
				t.Error("a throttled backfill was created")
			}
		})
	}
}
