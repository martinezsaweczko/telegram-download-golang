package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/bits"
	"time"
)

// This file holds the ports the download worker and retention need: the
// document queue in MySQL, the file store on the mount and Telegram's file
// access. The adapters (internal/repository/mysql, internal/repository/
// filestore, internal/telegram) implement them; none of their types appear
// here.

// Document is a queued document claimed for download.
type Document struct {
	ID         int64
	ChannelID  int64
	MessageID  int64
	DocumentID int64
	MimeType   string
	// OriginalFileName is the untrusted name from Telegram. It never
	// reaches a path or a log.
	OriginalFileName string
	// SizeBytes is the size recorded when the document was queued.
	SizeBytes int64
	// Attempts counts claims, this one included.
	Attempts int
}

// StoredDocument is a done document whose file is on the mount.
type StoredDocument struct {
	ID         int64
	StoredPath string
	SizeBytes  int64
	// OriginalFileName is the untrusted name from Telegram, for the
	// file's sidecar.
	OriginalFileName string
}

// RequeueParams says when a claimed document becomes eligible again.
type RequeueParams struct {
	// NextAttemptAt is when it may be claimed again.
	NextAttemptAt time.Time
	// LastError is a short description without Telegram text; the
	// repository truncates it to the column size.
	LastError string
	// RefundAttempt undoes the attempt counted by the claim, for interruptions
	// that are not the document's fault (shutdown, flood wait, no space).
	RefundAttempt bool
}

// ErrDocumentStateConflict means an outcome was recorded for a document that
// is not in the state the transition requires (for example marking done a
// document that is no longer downloading).
var ErrDocumentStateConflict = errors.New("document is not in the expected state")

// DocumentRepository is the document queue. Every transition is explicit:
//
//	queued --ClaimNext--> downloading
//	downloading --MarkDone--> done --MarkEvicted--> evicted
//	downloading --MarkSkipped--> skipped
//	downloading --MarkFailed--> failed
//	downloading --Requeue / RequeueDownloading / RequeueStaleDownloading--> queued
//	done --FailDone--> failed (a done row whose stored path is unusable)
//
// An outcome for a document in another state returns an error matching
// ErrDocumentStateConflict. Evicted, skipped and failed documents are never
// requeued.
type DocumentRepository interface {
	// ClaimNext marks the next eligible queued document downloading,
	// counts the attempt and returns it; found is false when none is due.
	ClaimNext(ctx context.Context) (doc Document, found bool, err error)
	// MarkDone records the stored file.
	MarkDone(ctx context.Context, id int64, storedPath string, sha256 [32]byte, downloadedAt time.Time) error
	// MarkSkipped records why the document is not downloaded.
	MarkSkipped(ctx context.Context, id int64, reason SkipReason) error
	// MarkFailed gives up on the document.
	MarkFailed(ctx context.Context, id int64, reason FailReason, detail string) error
	// Requeue returns a downloading document to the queue.
	Requeue(ctx context.Context, id int64, p RequeueParams) error
	// RequeueDownloading returns every downloading document to the queue,
	// after a crash. It returns how many it requeued.
	RequeueDownloading(ctx context.Context) (int64, error)
	// RequeueStaleDownloading returns to the queue the documents left
	// downloading for longer than olderThan, as when recording an outcome
	// failed. Their attempts stay counted. It returns how many.
	RequeueStaleDownloading(ctx context.Context, olderThan time.Duration) (int64, error)
	// ListOldestDone returns up to limit done documents, oldest download
	// first (downloaded_at, then id), excluding the document exclude.
	ListOldestDone(ctx context.Context, limit int, exclude int64) ([]StoredDocument, error)
	// ListDoneAfter returns up to limit done documents with an ID above
	// afterID, in ID order, for reconciling the mount.
	ListDoneAfter(ctx context.Context, afterID int64, limit int) ([]StoredDocument, error)
	// MarkEvicted records that a done document's file was deleted, and
	// clears its stored path.
	MarkEvicted(ctx context.Context, id int64) error
	// FailDone gives up on a done document whose stored path is unusable
	// (NULL or not a path the file store builds), and clears the path.
	FailDone(ctx context.Context, id int64, reason FailReason) error
	// SumDoneBytes returns the total size of the done documents.
	SumDoneBytes(ctx context.Context) (int64, error)
}

// SkipReason is why a document is not downloaded. The values are stored in
// documents.skip_reason (64 characters at most).
type SkipReason string

// Skip reasons.
const (
	SkipNoforwardsChannel SkipReason = "noforwards_channel"
	SkipNoforwardsMessage SkipReason = "noforwards_message"
	SkipMessageDeleted    SkipReason = "message_deleted"
	SkipNoDocument        SkipReason = "no_document"
	SkipDocumentChanged   SkipReason = "document_changed"
)

// FailReason is why a document was given up on. It starts
// documents.last_error.
type FailReason string

// Fail reasons.
const (
	// FailTooLarge: above the maximum file size, or larger than the space
	// the eviction threshold allows on an empty mount. Never retried.
	FailTooLarge FailReason = "too_large"
	// FailMaxAttempts: the retries ran out.
	FailMaxAttempts FailReason = "max_attempts"
	// FailChannelNotReadable: Telegram says the account cannot read the
	// channel.
	FailChannelNotReadable FailReason = "channel_not_readable"
	// FailInvalidSize: Telegram reports a size that is not positive.
	FailInvalidSize FailReason = "invalid_size"
	// FailBadPath: a done document's stored path is NULL or invalid.
	FailBadPath FailReason = "bad_path"
)

// DiskUsage is the usage of the file system holding the storage root, as
// df reports it.
type DiskUsage struct {
	// UsedBytes is space in use, by anyone.
	UsedBytes int64
	// AvailableBytes is space this unprivileged process may still use.
	AvailableBytes int64
}

// CapacityBytes is the space usable without privileges: used plus
// available.
func (u DiskUsage) CapacityBytes() int64 { return satAdd(u.UsedBytes, u.AvailableBytes) }

// UsedPercent is the used share of the capacity, rounded down.
func (u DiskUsage) UsedPercent() int64 {
	c := u.CapacityBytes()
	if c <= 0 {
		return 100
	}
	return mulDiv(u.UsedBytes, 100, c)
}

// FileSpec describes a file to store. The store builds the path from the
// IDs only; MimeType and OriginalName only pick a sanitized extension.
type FileSpec struct {
	ChannelID  int64
	MessageID  int64
	DocumentID int64
	MimeType   string
	// OriginalName is untrusted.
	OriginalName string
	// Size is the exact size the file must have.
	Size int64
	// SHA256, when set, is the hash the file must have.
	SHA256 []byte
}

// StoredFile is a file renamed into place.
type StoredFile struct {
	// Path is relative to the storage root.
	Path   string
	SHA256 [32]byte
	Size   int64
}

// FillFunc writes the file content through w, at offsets below the size.
type FillFunc func(ctx context.Context, w io.WriterAt) error

// FileStore stores downloaded files under the storage root.
type FileStore interface {
	// Save writes a file of exactly spec.Size bytes through fill into a
	// temporary file, fsyncs and verifies it, then renames it into place.
	// Readers never see a partial file. On any error nothing is left
	// behind. It returns *FileTooLargeError above the maximum file size,
	// *NoSpaceError when the file would cut into the minimum free space,
	// *SizeMismatchError when fill wrote a different size and
	// ErrContentHashMismatch when spec.SHA256 does not match.
	Save(ctx context.Context, spec FileSpec, fill FillFunc) (StoredFile, error)
	// Delete removes a stored file by its relative path. A missing file is
	// not an error. A path the store could not have built returns an error
	// matching ErrInvalidStoredPath.
	Delete(ctx context.Context, path string) error
	// DeleteFinal removes the final file Save would write for spec, if it
	// exists, so a document that ends skipped or failed leaves nothing on
	// disk.
	DeleteFinal(ctx context.Context, spec FileSpec) error
	// Exists reports whether a stored file is present.
	Exists(ctx context.Context, path string) (bool, error)
	// CleanStaleTemps removes the temporary files this service left behind
	// and returns how many.
	CleanStaleTemps(ctx context.Context) (int, error)
	// Usage reports the file system usage of the root.
	Usage(ctx context.Context) (DiskUsage, error)
}

// ErrInvalidStoredPath means a stored path is empty or does not have the
// shape the file store builds.
var ErrInvalidStoredPath = errors.New("invalid stored path")

// ErrFenced means the instance lock was lost: from then on nothing is
// written or deleted, since another instance may own the queue.
var ErrFenced = errors.New("the instance lock was lost")

// FileTooLargeError means a file exceeds the maximum file size.
type FileTooLargeError struct {
	Size, Max int64
}

func (e *FileTooLargeError) Error() string {
	return fmt.Sprintf("file of %d bytes exceeds the maximum of %d bytes", e.Size, e.Max)
}

// Is makes errors.Is(err, ErrTooLarge) match.
func (e *FileTooLargeError) Is(target error) bool { return target == ErrTooLarge }

// SizeMismatchError means a written file does not have the expected size.
type SizeMismatchError struct {
	Written, Want int64
}

func (e *SizeMismatchError) Error() string {
	return fmt.Sprintf("file has %d of %d bytes", e.Written, e.Want)
}

// ErrContentHashMismatch means a stored file does not have the expected
// SHA-256.
var ErrContentHashMismatch = errors.New("file content does not match the expected SHA-256")

// DocumentRef locates a document in Telegram.
type DocumentRef struct {
	ChannelID int64
	// AccessHash is the account's access hash for the channel.
	AccessHash int64
	MessageID  int64
	DocumentID int64
}

// RemoteVerdict classifies a freshly fetched message.
type RemoteVerdict string

// Remote verdicts.
const (
	VerdictDownloadable      RemoteVerdict = "downloadable"
	VerdictMessageDeleted    RemoteVerdict = "message_deleted"
	VerdictNoDocument        RemoteVerdict = "no_document"
	VerdictNoforwardsChannel RemoteVerdict = "noforwards_channel"
	VerdictNoforwardsMessage RemoteVerdict = "noforwards_message"
	VerdictDocumentChanged   RemoteVerdict = "document_changed"
)

// SkipReason returns the skip reason of a verdict that is not
// downloadable.
func (v RemoteVerdict) SkipReason() SkipReason { return SkipReason(v) }

// RemoteFile is a downloadable document, fetched fresh.
type RemoteFile interface {
	// Size is the document's size in bytes.
	Size() int64
	// MimeType is the document's MIME type.
	MimeType() string
	// Download writes the whole document through w with hash
	// verification. It returns an error matching ErrHashMismatch on a
	// hash mismatch, *IncompleteDownloadError when fewer bytes than the
	// size arrived, and *VerdictError when a refetch for an expired file
	// reference found the document no longer downloadable.
	Download(ctx context.Context, w io.WriterAt) error
}

// FetchResult is a classified message.
type FetchResult struct {
	Verdict RemoteVerdict
	// File is set when Verdict is VerdictDownloadable.
	File RemoteFile
}

// TelegramFiles fetches and downloads documents. Errors are *RPCError,
// *ClientError, *FloodWaitError, context errors or the typed errors below;
// they carry no text from Telegram.
type TelegramFiles interface {
	// FetchDocument fetches the message fresh and classifies it, so no
	// stored file reference is ever used.
	FetchDocument(ctx context.Context, ref DocumentRef) (FetchResult, error)
}

// ChannelAccessHashes looks up the account's access hash for a channel.
type ChannelAccessHashes interface {
	GetChannelAccessHash(ctx context.Context, userID, channelID int64) (accessHash int64, found bool, err error)
}

// Errors of TelegramFiles.
var (
	// ErrHashMismatch means a downloaded part does not match Telegram's
	// hash.
	ErrHashMismatch = errors.New("telegram: downloaded data does not match its hash")
	// ErrChannelNotReadable means the account cannot read the channel
	// (private, banned or invalid).
	ErrChannelNotReadable = errors.New("telegram: the account cannot read the channel")
)

// IncompleteDownloadError means a download ended without an error but with
// fewer bytes than the document size; gotd does this when Telegram returns
// no hashes.
type IncompleteDownloadError struct {
	Written, Want int64
}

func (e *IncompleteDownloadError) Error() string {
	return fmt.Sprintf("telegram: download ended after %d of %d bytes", e.Written, e.Want)
}

// VerdictError means a document stopped being downloadable during a
// download, found by the refetch after an expired file reference.
type VerdictError struct {
	Verdict RemoteVerdict
}

func (e *VerdictError) Error() string {
	return "telegram: document no longer downloadable: " + string(e.Verdict)
}

// satAdd returns a+b, capped at the int64 range instead of wrapping.
func satAdd(a, b int64) int64 {
	switch {
	case b > 0 && a > math.MaxInt64-b:
		return math.MaxInt64
	case b < 0 && a < math.MinInt64-b:
		return math.MinInt64
	}
	return a + b
}

// satSub returns a-b, capped at the int64 range instead of wrapping.
func satSub(a, b int64) int64 {
	if b == math.MinInt64 {
		return satAdd(satAdd(a, math.MaxInt64), 1)
	}
	return satAdd(a, -b)
}

// mulDiv returns a*b/c, rounded down, for non-negative a and b and positive
// c, without overflowing in a*b. A result that does not fit is capped at
// math.MaxInt64; invalid arguments return 0.
func mulDiv(a, b, c int64) int64 {
	if a < 0 || b < 0 || c <= 0 {
		return 0
	}
	hi, lo := bits.Mul64(uint64(a), uint64(b))
	if hi >= uint64(c) {
		return math.MaxInt64
	}
	q, _ := bits.Div64(hi, lo, uint64(c))
	if q > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(q)
}
