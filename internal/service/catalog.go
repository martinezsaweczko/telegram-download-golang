package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"
)

// This file holds the ports of the channel catalog: registered channels,
// backfill jobs, the document listing, and Telegram's channel and history
// access. The adapters (internal/repository/mysql, internal/telegram)
// implement them; none of their types appear here.

// ChannelKind is the kind of a Telegram channel.
type ChannelKind string

// Channel kinds. Basic groups are not channels and are never listed.
const (
	ChannelBroadcast  ChannelKind = "broadcast"
	ChannelSupergroup ChannelKind = "supergroup"
)

// TelegramChannel is a channel as Telegram reports it.
type TelegramChannel struct {
	ID       int64
	Title    string
	Username string
	Kind     ChannelKind
	// Protected is the channel's noforwards flag: its content cannot be
	// downloaded.
	Protected bool
	// Left is true when the account is not a member.
	Left bool
}

// DialogList is the account's readable channels.
type DialogList struct {
	Channels []TelegramChannel
	// Truncated is true when the account has more dialogs than one listing
	// reads.
	Truncated bool
}

// HistoryRequest asks for one page of a channel's history, newest first.
type HistoryRequest struct {
	// UserID is the account whose access hashes are refreshed when
	// AccessHash is stale; zero refreshes nothing.
	UserID     int64
	ChannelID  int64
	AccessHash int64
	// OffsetID returns messages with an ID below it; zero starts at the
	// newest message.
	OffsetID int64
	// MinID returns messages with an ID above it; zero for no bound.
	MinID int64
	// Limit is the page size, 1 to MaxHistoryPageSize.
	Limit int
}

// MaxHistoryPageSize is the largest history page Telegram returns.
const MaxHistoryPageSize = 100

// MaxMessageID is the largest message ID Telegram uses (int32).
const MaxMessageID = math.MaxInt32

// HistoryDocument is the document attached to a message.
type HistoryDocument struct {
	ID       int64
	MimeType string
	Size     int64
	// FileName is the untrusted name from the filename attribute; empty
	// when there is none.
	FileName string
}

// HistoryMessage is one message of a history page.
type HistoryMessage struct {
	ID   int64
	Date time.Time
	// Noforwards is the message's own protection flag.
	Noforwards bool
	// Document is set when the message carries a document.
	Document *HistoryDocument
}

// HistoryPage is a page of history, newest message first.
type HistoryPage struct {
	Messages []HistoryMessage
	// ChannelProtected is the channel's noforwards flag; Telegram does not
	// set the message flag for channel-wide protection.
	ChannelProtected bool
	// LowestID is the lowest message ID in the response, including
	// deleted (empty) messages and others not returned in Messages; zero
	// when the response held no message, the end of the history.
	LowestID int64
}

// TelegramChannels lists, resolves and reads channels the account can
// already read. It never joins one. Errors are *RPCError, *ClientError,
// *FloodWaitError, context errors or the sentinels below; they carry no
// text from Telegram. Every access hash seen is stored for userID.
type TelegramChannels interface {
	// ListChannels returns the broadcast channels and supergroups among
	// the account's dialogs.
	ListChannels(ctx context.Context, userID int64) (DialogList, error)
	// ResolveUsername resolves a public username (without "@").
	ResolveUsername(ctx context.Context, userID int64, username string) (TelegramChannel, error)
	// ResolveChannelID resolves a channel by ID, through the stored access
	// hash or else the dialogs.
	ResolveChannelID(ctx context.Context, userID, channelID int64) (TelegramChannel, error)
	// History returns one page of a channel's history.
	History(ctx context.Context, req HistoryRequest) (HistoryPage, error)
}

// ChannelAccessHashStore keeps the account's channel access hashes.
type ChannelAccessHashStore interface {
	ChannelAccessHashes
	SetChannelAccessHash(ctx context.Context, userID, channelID, accessHash int64) error
}

// Errors of TelegramChannels.
var (
	// ErrChannelNotJoined means the account is not a member of the
	// channel. Joining is an explicit action in a Telegram app.
	ErrChannelNotJoined = errors.New("telegram: the account is not a member of the channel; join it in a Telegram app first")
	// ErrTelegramChannelNotFound means no channel has that username.
	ErrTelegramChannelNotFound = errors.New("telegram: no channel with that username")
	// ErrNotAChannel means the username or ID belongs to a user, a bot or
	// a basic group.
	ErrNotAChannel = errors.New("telegram: not a channel or supergroup")
)

// Channel is a registered channel.
type Channel struct {
	ID       int64
	Username string
	Title    string
	// MimeTypes are the exact MIME types downloaded, lower case.
	MimeTypes []string
	Enabled   bool
	// BackfillCursor is the oldest message ID a backfill reached; zero
	// when none ran.
	BackfillCursor int64
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// ChannelUpdate changes a registered channel; nil fields stay.
type ChannelUpdate struct {
	Enabled   *bool
	MimeTypes []string
}

// ChannelRepository stores registered channels. Rows are never deleted:
// documents and jobs reference them.
type ChannelRepository interface {
	// CreateChannel inserts a channel, or returns ErrChannelExists.
	CreateChannel(ctx context.Context, ch Channel) error
	// GetChannel returns a channel or ErrChannelNotFound.
	GetChannel(ctx context.Context, id int64) (Channel, error)
	// ListChannels returns every registered channel by ID.
	ListChannels(ctx context.Context) ([]Channel, error)
	// UpdateChannel applies u and returns the channel. Disabling a channel
	// also cancels its queued and running jobs.
	UpdateChannel(ctx context.Context, id int64, u ChannelUpdate) (Channel, error)
	// CountEnabledChannels returns the number of enabled channels.
	CountEnabledChannels(ctx context.Context) (int, error)
}

// JobStatus is the state of a job:
//
//	queued --claim--> running --> done | failed | cancelled
//	running --requeue (shutdown, crash, transient error)--> queued
//	queued --cancel--> cancelled
type JobStatus string

// Job states.
const (
	JobQueued    JobStatus = "queued"
	JobRunning   JobStatus = "running"
	JobDone      JobStatus = "done"
	JobFailed    JobStatus = "failed"
	JobCancelled JobStatus = "cancelled"
)

// Valid reports whether s is a known state.
func (s JobStatus) Valid() bool {
	switch s {
	case JobQueued, JobRunning, JobDone, JobFailed, JobCancelled:
		return true
	}
	return false
}

// JobKindBackfill is the only job kind.
const JobKindBackfill = "backfill"

// JobOrigin says who created a job.
type JobOrigin string

// Job origins.
const (
	// JobOriginManual is a job created through the API.
	JobOriginManual JobOrigin = "manual"
	// JobOriginGap is a job the live watch created to recover missed
	// updates.
	JobOriginGap JobOrigin = "gap"
)

// Job is a backfill job.
type Job struct {
	ID        int64
	Kind      string
	Origin    JobOrigin
	ChannelID int64
	Status    JobStatus
	// FromMessageID and ToMessageID bound the walk (inclusive); zero for
	// the oldest and the newest message.
	FromMessageID int64
	ToMessageID   int64
	// CursorMessageID is the last (oldest) message processed; zero before
	// the first page.
	CursorMessageID  int64
	MessagesScanned  int64
	DocumentsQueued  int64
	DocumentsSkipped int64
	// LastError is an error class (ErrorClass), never Telegram text.
	LastError  string
	CreatedAt  time.Time
	UpdatedAt  time.Time
	StartedAt  time.Time
	FinishedAt time.Time
}

// JobFilter selects jobs, newest first.
type JobFilter struct {
	// ChannelID, when not zero, selects one channel.
	ChannelID int64
	// Status, when set, selects one state.
	Status JobStatus
	// Before, when not zero, returns jobs with a lower ID (the cursor).
	Before int64
	Limit  int
}

// ThrottledError means the service refuses a request that would call
// Telegram too often; it may be retried after RetryAfter.
type ThrottledError struct {
	// What names the limited operation, for the message.
	What       string
	RetryAfter time.Duration
}

func (e *ThrottledError) Error() string {
	return fmt.Sprintf("too many %s: retry in %s", e.What, e.RetryAfter.Round(time.Second))
}

// ActiveJobError means the channel already has a queued or running
// backfill.
type ActiveJobError struct{ JobID int64 }

func (e *ActiveJobError) Error() string {
	return fmt.Sprintf("the channel already has an active backfill job (%d)", e.JobID)
}

// Is makes errors.Is(err, ErrJobActive) match.
func (e *ActiveJobError) Is(target error) bool { return target == ErrJobActive }

// JobRepository stores jobs for the API.
type JobRepository interface {
	// CreateBackfill queues a backfill job. It returns *ActiveJobError
	// when the channel already has a queued or running one, and
	// ErrChannelNotFound for an unknown channel.
	CreateBackfill(ctx context.Context, channelID, fromMessageID, toMessageID int64) (Job, error)
	// GetJob returns a job or ErrJobNotFound.
	GetJob(ctx context.Context, id int64) (Job, error)
	// ListJobs returns up to f.Limit jobs, newest first.
	ListJobs(ctx context.Context, f JobFilter) ([]Job, error)
	// CancelJob cancels a queued or running job. A running job stops at
	// its next page boundary. It returns ErrJobNotFound, or
	// ErrJobStateConflict when the job already ended.
	CancelJob(ctx context.Context, id int64) (Job, error)
	// LastBackfillActivity returns when the channel's manual backfills
	// last read its history: the latest finished_at of a done job or
	// started_at of a cancelled job that had started. Gap jobs do not
	// count. Zero when there is none.
	LastBackfillActivity(ctx context.Context, channelID int64) (time.Time, error)
}

// ClaimedJob is a job claimed by the backfill runner, with its channel's
// filter at claim time.
type ClaimedJob struct {
	Job
	MimeTypes []string
}

// NewDocument is a document found by a backfill.
type NewDocument struct {
	MessageID  int64
	DocumentID int64
	// FileName is untrusted; the repository truncates it.
	FileName string
	MimeType string
	Size     int64
	// SkipReason, when set, inserts the document as skipped.
	SkipReason SkipReason
}

// BackfillPage is the outcome of one history page.
type BackfillPage struct {
	// Cursor is the oldest message ID of the page.
	Cursor int64
	// Scanned is the number of messages in the page.
	Scanned   int
	Documents []NewDocument
}

// PageResult counts the documents a checkpoint inserted; documents already
// known are not counted.
type PageResult struct {
	Queued  int
	Skipped int
}

// BackfillQueue is the job queue of the backfill runner. Every transition
// requires the job to be running and otherwise returns an error matching
// ErrJobStateConflict (for example after a cancel).
type BackfillQueue interface {
	// ClaimNextJob marks the oldest queued job running and returns it.
	ClaimNextJob(ctx context.Context) (job ClaimedJob, found bool, err error)
	// CheckpointJob inserts the page's documents (duplicates are ignored),
	// advances the cursor and counters and the channel's backfill cursor,
	// in one transaction.
	CheckpointJob(ctx context.Context, id int64, page BackfillPage) (PageResult, error)
	// FinishJob ends a running job as done or failed.
	FinishJob(ctx context.Context, id int64, status JobStatus, lastError string) error
	// RequeueJob returns a running job to the queue and clears started_at.
	RequeueJob(ctx context.Context, id int64) error
	// RequeueRunningJobs requeues every running job, after a crash.
	RequeueRunningJobs(ctx context.Context) (int64, error)
}

// DocumentInfo is a document's metadata for the API.
type DocumentInfo struct {
	ID               int64
	ChannelID        int64
	MessageID        int64
	DocumentID       int64
	OriginalFileName string
	MimeType         string
	SizeBytes        int64
	Status           string
	SkipReason       string
	// LastError is a reason and error class, never Telegram text.
	LastError string
	Attempts  int
	// StoredPath is relative to the storage root.
	StoredPath    string
	SHA256        []byte
	NextAttemptAt time.Time
	DownloadedAt  time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// DocumentStatuses are the states a document can be listed by.
var DocumentStatuses = []string{"queued", "downloading", "done", "skipped", "failed", "evicted"}

// DocumentFilter selects documents, newest first.
type DocumentFilter struct {
	ChannelID int64
	Status    string
	// Before, when not zero, returns documents with a lower ID.
	Before int64
	Limit  int
}

// DocumentReader reads documents for the API.
type DocumentReader interface {
	// ListDocuments returns up to f.Limit documents, newest first.
	ListDocuments(ctx context.Context, f DocumentFilter) ([]DocumentInfo, error)
	// GetDocument returns a document or ErrDocumentNotFound.
	GetDocument(ctx context.Context, id int64) (DocumentInfo, error)
}

// Errors of the catalog.
var (
	// ErrInvalidArgument means a request value is invalid; the wrapping
	// error says which.
	ErrInvalidArgument = errors.New("invalid argument")
	// ErrChannelNotFound means the channel is not registered.
	ErrChannelNotFound = errors.New("channel not registered")
	// ErrChannelExists means the channel is already registered.
	ErrChannelExists = errors.New("channel already registered; use PATCH to change it")
	// ErrChannelDisabled means the channel is disabled.
	ErrChannelDisabled = errors.New("channel is disabled")
	// ErrJobNotFound means no job has that ID.
	ErrJobNotFound = errors.New("job not found")
	// ErrJobActive means the channel already has an active backfill.
	ErrJobActive = errors.New("the channel already has an active backfill job")
	// ErrJobStateConflict means the job is not in the state the operation
	// requires.
	ErrJobStateConflict = errors.New("job is not in the expected state")
	// ErrDocumentNotFound means no document has that ID.
	ErrDocumentNotFound = errors.New("document not found")
	// ErrChannelLimit means the maximum number of enabled channels is
	// registered.
	ErrChannelLimit = errors.New("too many enabled channels; disable one first")
	// ErrTelegramUnavailable means the account is not authorized or the
	// client is not connected.
	ErrTelegramUnavailable = errors.New("telegram is not available: the account is not authorized or not connected")
)
