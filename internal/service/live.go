package service

import (
	"context"
	"time"
)

// This file holds the ports of the live watch: what the Telegram adapter
// passes from its update stream, the update state it persists, and the
// storage the watch service records into. No gotd type appears here.

// Protection is what an update says about a channel's noforwards flag.
type Protection int

// Protection states. The zero value is unknown: the update did not carry
// the full channel (it was missing or a min constructor), so the download
// worker's refetch decides.
const (
	ProtectionUnknown Protection = iota
	ProtectionNone
	ProtectionProtected
)

// LiveMessage is a channel message from the update stream: a new post, or
// an edit of one.
type LiveMessage struct {
	ChannelID int64
	MessageID int64
	Date      time.Time
	// Edit is true for an edited message. An edit is recorded like a new
	// message when it carries a matching document, but never moves the
	// channel's live mark.
	Edit bool
	// Noforwards is the message's own protection flag.
	Noforwards bool
	// Channel is the channel's protection as the update's entities report
	// it; Telegram does not set the message flag for channel-wide
	// protection.
	Channel Protection
	// Document is set when the message carries a document.
	Document *HistoryDocument
}

// LiveGap reports channel updates Telegram could not deliver
// (updates.channelDifferenceTooLong): the messages between the last one
// known and Latest were missed.
type LiveGap struct {
	ChannelID int64
	// TopMessageID is the channel's newest message ID; zero when unknown.
	TopMessageID int64
	// Latest are the newest messages Telegram returned with the gap. Some
	// may have been seen before.
	Latest []LiveMessage
}

// LiveSink receives the update stream. The adapter calls it from its
// update handlers, which only record work: they never call Telegram.
// Updates can be delivered again, so both methods are idempotent. An error
// from HandleMessage stops the update manager before it stores the new
// state, so the update is delivered again after a restart.
type LiveSink interface {
	HandleMessage(ctx context.Context, m LiveMessage) error
	HandleGap(ctx context.Context, gap LiveGap) error
}

// TelegramUpdates runs the account's update stream.
type TelegramUpdates interface {
	// WatchUpdates runs the update manager for the authorized user until
	// ctx ends (returning ctx's error) or it fails. Updates go to sink.
	// started, when set, is called once the manager has loaded its state
	// and receives updates. Only one call runs at a time.
	WatchUpdates(ctx context.Context, userID int64, sink LiveSink, started func()) error
}

// UpdateState is the common update state of an account (pts, qts, date and
// seq), as Telegram's updates.state.
type UpdateState struct {
	Pts, Qts, Date, Seq int
}

// UpdateStateStore persists the update state, with the semantics of gotd's
// in-memory storage: Get* report found=false instead of an error; the Set*
// of a single field and SetChannelPts fail when the user has no common
// state; SetState replaces the state and forgets the channels' pts;
// ForEachChannels fails when the user has no state.
type UpdateStateStore interface {
	GetState(ctx context.Context, userID int64) (state UpdateState, found bool, err error)
	SetState(ctx context.Context, userID int64, state UpdateState) error
	SetPts(ctx context.Context, userID int64, pts int) error
	SetQts(ctx context.Context, userID int64, qts int) error
	SetDate(ctx context.Context, userID int64, date int) error
	SetSeq(ctx context.Context, userID int64, seq int) error
	SetDateSeq(ctx context.Context, userID int64, date, seq int) error
	GetChannelPts(ctx context.Context, userID, channelID int64) (pts int, found bool, err error)
	SetChannelPts(ctx context.Context, userID, channelID int64, pts int) error
	ForEachChannels(ctx context.Context, userID int64, f func(ctx context.Context, channelID int64, pts int) error) error
}

// UserAccessHashStore keeps the access hashes of users the update stream
// mentions.
type UserAccessHashStore interface {
	GetUserAccessHash(ctx context.Context, userID, targetUserID int64) (accessHash int64, found bool, err error)
	SetUserAccessHash(ctx context.Context, userID, targetUserID, accessHash int64) error
}

// LiveRecord is one live message to record.
type LiveRecord struct {
	ChannelID int64
	// MarkMessageID, when positive, raises the channel's live mark (the
	// newest message ID seen live) to it.
	MarkMessageID int64
	// Document, when set, is inserted unless known, as a backfill would.
	Document *NewDocument
}

// LiveResult is what RecordLive changed.
type LiveResult struct {
	// PreviousMark is the live mark before this record; zero when none.
	PreviousMark int64
	// Inserted is true when the document was inserted, or a known queued
	// or failed one turned skipped.
	Inserted bool
}

// LiveRepository stores what the live watch sees.
type LiveRepository interface {
	// RecordLive raises the channel's live mark and inserts the document
	// in one transaction. The document insert deduplicates on (channel,
	// message, document) like a backfill checkpoint.
	RecordLive(ctx context.Context, r LiveRecord) (LiveResult, error)
	// LastKnownMessageID returns the newest message ID known for the
	// channel: the greatest of its live mark, its backfill cursor and its
	// documents' message IDs. Zero when none is known.
	LastKnownMessageID(ctx context.Context, channelID int64) (int64, error)
}

// GapRange is an inclusive range of missed message IDs; the zero value is
// no range.
type GapRange struct {
	From, To int64
}

// IsZero reports whether r is no range.
func (r GapRange) IsZero() bool { return r == GapRange{} }

// Len returns the number of messages in r.
func (r GapRange) Len() int64 {
	if r.IsZero() {
		return 0
	}
	return r.To - r.From + 1
}

// QueuedGap is what QueuePendingGap did.
type QueuedGap struct {
	// Job is the gap job created; nil when nothing was pending.
	Job *Job
	// Remaining is what is still pending after the job: the older part of
	// a range larger than the cap.
	Remaining GapRange
}

// GapJobRepository keeps each channel's pending missed range and turns it
// into backfill jobs of origin gap.
type GapJobRepository interface {
	// AddPendingGap merges r into the channel's pending range and returns
	// the result: overlapping, adjacent and separate ranges become the
	// one range that covers both. ErrChannelNotFound when the channel is
	// not registered.
	AddPendingGap(ctx context.Context, channelID int64, r GapRange) (GapRange, error)
	// QueuePendingGap creates a gap job for the newest maxMessages of the
	// channel's pending range and leaves the rest pending, in one
	// transaction. It returns *ActiveJobError or ErrJobActive when the
	// channel has an active job, ErrChannelDisabled or ErrChannelNotFound;
	// the range then stays pending.
	QueuePendingGap(ctx context.Context, channelID, maxMessages int64) (QueuedGap, error)
	// PendingGapChannels lists the enabled channels with a pending range.
	PendingGapChannels(ctx context.Context) ([]int64, error)
	// LastGapJobCreated returns when the channel's newest gap job was
	// created; zero when there is none.
	LastGapJobCreated(ctx context.Context, channelID int64) (time.Time, error)
	// LastAnyGapJobCreated returns when the newest gap job of any channel
	// was created; zero when there is none.
	LastAnyGapJobCreated(ctx context.Context) (time.Time, error)
}
