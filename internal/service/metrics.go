package service

import (
	"context"
	"time"
)

// This file holds the metric recorders the services and workers report
// to. The observability package implements them on OpenTelemetry; the
// service layer never imports a metrics library. Every value passed is a
// count, a size, a duration or one of this package's fixed enumerations,
// never an ID, a name or error text, so the implementation can keep its
// attributes to closed sets.

// DownloadMetrics receives the download worker's outcomes.
type DownloadMetrics interface {
	// Downloaded counts a document stored and recorded done.
	Downloaded(ctx context.Context, bytes int64, took time.Duration)
	// DownloadFailed counts a document given up on.
	DownloadFailed(ctx context.Context, reason FailReason)
	// DownloadSkipped counts a document not downloaded, such as protected
	// content.
	DownloadSkipped(ctx context.Context, reason SkipReason)
	// DownloadRetried counts a failed attempt requeued with backoff; class
	// is the error's ErrorClass.
	DownloadRetried(ctx context.Context, class string)
	// StoragePaused counts a pause of downloads because the storage is full
	// and nothing is left to evict.
	StoragePaused(ctx context.Context)
	// BreakerTripped counts a circuit-breaker pause of component.
	BreakerTripped(ctx context.Context, component BreakerComponent)
}

// BreakerComponent names the worker whose circuit breaker tripped.
type BreakerComponent string

// Breaker components.
const (
	BreakerDownload BreakerComponent = "download"
	BreakerBackfill BreakerComponent = "backfill"
)

// RetentionMetrics receives retention's evictions.
type RetentionMetrics interface {
	// Evicted counts one file deleted to keep the storage below its
	// threshold.
	Evicted(ctx context.Context, bytes int64)
}

// BackfillMetrics receives the backfill runner's progress.
type BackfillMetrics interface {
	// BackfillPage counts a recorded history page: the messages it
	// scanned and the documents it queued.
	BackfillPage(ctx context.Context, scanned, queued int)
	// BackfillJobFinished counts a job that ended done, failed or
	// cancelled.
	BackfillJobFinished(ctx context.Context, status JobStatus)
	// BreakerTripped counts a circuit-breaker pause of component.
	BreakerTripped(ctx context.Context, component BreakerComponent)
}

// TelegramMetrics receives the Telegram adapter's events.
type TelegramMetrics interface {
	// FloodWait counts a flood wait the client honours.
	FloodWait(ctx context.Context, wait time.Duration)
}

// LoginMetrics receives the login service's events.
type LoginMetrics interface {
	// AuthLost counts a lost authorization: the session was revoked or
	// expired while authorized.
	AuthLost(ctx context.Context)
}

// NopMetrics records nothing. It implements every recorder of this file.
type NopMetrics struct{}

var (
	_ DownloadMetrics  = NopMetrics{}
	_ RetentionMetrics = NopMetrics{}
	_ BackfillMetrics  = NopMetrics{}
	_ TelegramMetrics  = NopMetrics{}
	_ LoginMetrics     = NopMetrics{}
)

// Downloaded implements DownloadMetrics.
func (NopMetrics) Downloaded(context.Context, int64, time.Duration) {}

// DownloadFailed implements DownloadMetrics.
func (NopMetrics) DownloadFailed(context.Context, FailReason) {}

// DownloadSkipped implements DownloadMetrics.
func (NopMetrics) DownloadSkipped(context.Context, SkipReason) {}

// DownloadRetried implements DownloadMetrics.
func (NopMetrics) DownloadRetried(context.Context, string) {}

// StoragePaused implements DownloadMetrics.
func (NopMetrics) StoragePaused(context.Context) {}

// BreakerTripped implements DownloadMetrics and BackfillMetrics.
func (NopMetrics) BreakerTripped(context.Context, BreakerComponent) {}

// Evicted implements RetentionMetrics.
func (NopMetrics) Evicted(context.Context, int64) {}

// BackfillPage implements BackfillMetrics.
func (NopMetrics) BackfillPage(context.Context, int, int) {}

// BackfillJobFinished implements BackfillMetrics.
func (NopMetrics) BackfillJobFinished(context.Context, JobStatus) {}

// FloodWait implements TelegramMetrics.
func (NopMetrics) FloodWait(context.Context, time.Duration) {}

// AuthLost implements LoginMetrics.
func (NopMetrics) AuthLost(context.Context) {}

// JobStatuses are the states of a backfill job.
var JobStatuses = []JobStatus{JobQueued, JobRunning, JobDone, JobFailed, JobCancelled}

// SkipReasons are every skip reason.
var SkipReasons = []SkipReason{SkipNoforwardsChannel, SkipNoforwardsMessage, SkipMessageDeleted, SkipNoDocument, SkipDocumentChanged}

// FailReasons are every reason a document is given up on.
var FailReasons = []FailReason{FailTooLarge, FailMaxAttempts, FailChannelNotReadable, FailInvalidSize, FailBadPath}

// LoginStates are every login state.
var LoginStates = []LoginState{
	StateUnauthorized, StateCodeRequested, StateCodeSent, StateSigningIn,
	StatePasswordRequired, StateCheckingPassword, StateAuthorized, StateFailed,
}

// ConnectionStates are every connection state.
var ConnectionStates = []ConnectionState{ConnectionUnknown, ConnectionConnecting, ConnectionConnected, ConnectionDisconnected}
