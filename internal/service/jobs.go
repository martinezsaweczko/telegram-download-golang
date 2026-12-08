package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Listing limits shared by jobs and documents.
const (
	DefaultListLimit = 50
	MaxListLimit     = 200
)

// DefaultBackfillCooldown is how long after a channel's backfill finished,
// or after a cancelled one started, a new backfill of it is refused.
const DefaultBackfillCooldown = time.Hour

// JobServiceConfig configures NewJobService.
type JobServiceConfig struct {
	Jobs     JobRepository
	Channels ChannelRepository
	// Wake, when set, makes the backfill runner look at the queue now.
	Wake func()
	// Cooldown is the minimum time between two backfills of a channel;
	// zero means DefaultBackfillCooldown.
	Cooldown time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// JobService creates, lists and cancels backfill jobs. The backfill runner
// does the work.
type JobService struct {
	jobs     JobRepository
	channels ChannelRepository
	wake     func()
	cooldown time.Duration
	now      func() time.Time
}

// NewJobService validates cfg.
func NewJobService(cfg JobServiceConfig) (*JobService, error) {
	switch {
	case cfg.Jobs == nil || cfg.Channels == nil:
		return nil, errors.New("job service: jobs and channels are required")
	case cfg.Cooldown < 0:
		return nil, errors.New("job service: cooldown cannot be negative")
	}
	wake := cfg.Wake
	if wake == nil {
		wake = func() {}
	}
	if cfg.Cooldown == 0 {
		cfg.Cooldown = DefaultBackfillCooldown
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &JobService{jobs: cfg.Jobs, channels: cfg.Channels, wake: wake, cooldown: cfg.Cooldown, now: cfg.Now}, nil
}

// JobList is a page of jobs.
type JobList struct {
	Jobs []Job
	// NextCursor, when not zero, returns the next page.
	NextCursor int64
}

// CreateBackfill queues a backfill of a registered, enabled channel,
// optionally bounded by message IDs (inclusive, at most MaxMessageID). A
// channel has at most one queued or running backfill: a second one returns
// *ActiveJobError. Within the cooldown after the channel's last backfill
// finished, or after a cancelled one started, it returns *ThrottledError.
func (s *JobService) CreateBackfill(ctx context.Context, channelID int64, from, to *int64) (Job, error) {
	if channelID <= 0 {
		return Job{}, fmt.Errorf("%w: channel ID must be positive", ErrInvalidArgument)
	}
	var fromID, toID int64
	if from != nil {
		if *from <= 0 || *from > MaxMessageID {
			return Job{}, fmt.Errorf("%w: from_message_id must be between 1 and %d", ErrInvalidArgument, MaxMessageID)
		}
		fromID = *from
	}
	if to != nil {
		if *to <= 0 || *to > MaxMessageID {
			return Job{}, fmt.Errorf("%w: to_message_id must be between 1 and %d", ErrInvalidArgument, MaxMessageID)
		}
		toID = *to
	}
	if fromID > 0 && toID > 0 && fromID > toID {
		return Job{}, fmt.Errorf("%w: from_message_id must not be above to_message_id", ErrInvalidArgument)
	}
	ch, err := s.channels.GetChannel(ctx, channelID)
	if err != nil {
		return Job{}, err
	}
	if !ch.Enabled {
		return Job{}, ErrChannelDisabled
	}
	last, err := s.jobs.LastBackfillActivity(ctx, channelID)
	if err != nil {
		return Job{}, err
	}
	if !last.IsZero() {
		if wait := last.Add(s.cooldown).Sub(s.now()); wait > 0 {
			return Job{}, &ThrottledError{What: "backfills of this channel", RetryAfter: wait}
		}
	}
	job, err := s.jobs.CreateBackfill(ctx, channelID, fromID, toID)
	if err != nil {
		return Job{}, err
	}
	s.wake()
	return job, nil
}

// Get returns a job.
func (s *JobService) Get(ctx context.Context, id int64) (Job, error) {
	return s.jobs.GetJob(ctx, id)
}

// List returns a page of jobs, newest first. A zero limit means
// DefaultListLimit.
func (s *JobService) List(ctx context.Context, f JobFilter) (JobList, error) {
	if f.Status != "" && !f.Status.Valid() {
		return JobList{}, fmt.Errorf("%w: unknown job status", ErrInvalidArgument)
	}
	limit, err := listLimit(f.Limit)
	if err != nil {
		return JobList{}, err
	}
	if f.ChannelID < 0 || f.Before < 0 {
		return JobList{}, fmt.Errorf("%w: channel_id and cursor must be positive", ErrInvalidArgument)
	}
	f.Limit = limit + 1
	jobs, err := s.jobs.ListJobs(ctx, f)
	if err != nil {
		return JobList{}, err
	}
	out := JobList{Jobs: jobs}
	if len(jobs) > limit {
		out.Jobs = jobs[:limit]
		out.NextCursor = jobs[limit-1].ID
	}
	return out, nil
}

// Cancel cancels a queued or running job; a running job stops at its next
// page boundary.
func (s *JobService) Cancel(ctx context.Context, id int64) (Job, error) {
	return s.jobs.CancelJob(ctx, id)
}

func listLimit(n int) (int, error) {
	switch {
	case n == 0:
		return DefaultListLimit, nil
	case n < 0 || n > MaxListLimit:
		return 0, fmt.Errorf("%w: limit must be between 1 and %d", ErrInvalidArgument, MaxListLimit)
	}
	return n, nil
}

// DocumentService lists document metadata. It never returns the storage
// root's path.
type DocumentService struct {
	docs DocumentReader
}

// NewDocumentService validates its dependency.
func NewDocumentService(docs DocumentReader) (*DocumentService, error) {
	if docs == nil {
		return nil, errors.New("document service: documents are required")
	}
	return &DocumentService{docs: docs}, nil
}

// DocumentList is a page of documents.
type DocumentList struct {
	Documents []DocumentInfo
	// NextCursor, when not zero, returns the next page.
	NextCursor int64
}

// List returns a page of documents, newest first. A zero limit means
// DefaultListLimit.
func (s *DocumentService) List(ctx context.Context, f DocumentFilter) (DocumentList, error) {
	if f.Status != "" && !slices.Contains(DocumentStatuses, f.Status) {
		return DocumentList{}, fmt.Errorf("%w: unknown document status", ErrInvalidArgument)
	}
	limit, err := listLimit(f.Limit)
	if err != nil {
		return DocumentList{}, err
	}
	if f.ChannelID < 0 || f.Before < 0 {
		return DocumentList{}, fmt.Errorf("%w: channel_id and cursor must be positive", ErrInvalidArgument)
	}
	f.Limit = limit + 1
	docs, err := s.docs.ListDocuments(ctx, f)
	if err != nil {
		return DocumentList{}, err
	}
	out := DocumentList{Documents: docs}
	if len(docs) > limit {
		out.Documents = docs[:limit]
		out.NextCursor = docs[limit-1].ID
	}
	return out, nil
}

// Get returns a document.
func (s *DocumentService) Get(ctx context.Context, id int64) (DocumentInfo, error) {
	return s.docs.GetDocument(ctx, id)
}
