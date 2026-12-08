package telegram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"sync/atomic"

	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// Download threads: 2 by default, 4 at most (AGENTS.md, Downloads).
const (
	DefaultDownloadThreads = 2
	MaxDownloadThreads     = 4
)

// notReadableErrors mean the account cannot read the channel.
var notReadableErrors = []string{
	"CHANNEL_PRIVATE", "CHANNEL_INVALID", "CHANNEL_PUBLIC_GROUP_NA", "USER_BANNED_IN_CHANNEL",
}

// errRefreshLimit stops a second refresh in one download: a file reference
// is refetched once, then the download fails and is retried later.
var errRefreshLimit = errors.New("file reference expired again after a refetch")

// fileInvoker returns the invoker for file requests to a DC.
type fileInvoker func(ctx context.Context, dc int) (tg.Invoker, error)

// fileOps fetches messages through the rate-limited metadata client and
// downloads documents through the FileDC pools, which the rate limiter
// never wraps.
type fileOps struct {
	meta    *tg.Client
	files   fileInvoker
	threads int
}

var _ service.TelegramFiles = (*fileOps)(nil)

func newFileOps(meta tg.Invoker, files fileInvoker, threads int) *fileOps {
	return &fileOps{meta: tg.NewClient(meta), files: files, threads: threads}
}

// FetchDocument implements service.TelegramFiles. The message is fetched
// fresh with channels.getMessages, so the file reference is never a stored
// one. Protection is checked on both the channel and the message; a
// response that does not include the channel is an error, never a
// download.
func (f *fileOps) FetchDocument(ctx context.Context, ref service.DocumentRef) (service.FetchResult, error) {
	verdict, doc, err := f.fetch(ctx, ref)
	if err != nil {
		return service.FetchResult{}, err
	}
	if verdict != service.VerdictDownloadable {
		return service.FetchResult{Verdict: verdict}, nil
	}
	return service.FetchResult{
		Verdict: verdict,
		File:    &remoteFile{ops: f, ref: ref, doc: doc},
	}, nil
}

func (f *fileOps) fetch(ctx context.Context, ref service.DocumentRef) (service.RemoteVerdict, *tg.Document, error) {
	if ref.MessageID <= 0 || ref.MessageID > math.MaxInt32 {
		return "", nil, fmt.Errorf("fetching a message: invalid message ID %d", ref.MessageID)
	}
	msgID := int(ref.MessageID)
	res, err := f.meta.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
		Channel: &tg.InputChannel{ChannelID: ref.ChannelID, AccessHash: ref.AccessHash},
		ID:      []tg.InputMessageClass{&tg.InputMessageID{ID: msgID}},
	})
	if err != nil {
		if tgerr.Is(err, notReadableErrors...) {
			return "", nil, fmt.Errorf("fetching a message: %w: %w", service.ErrChannelNotReadable, sanitize(err))
		}
		return "", nil, mapError("fetching a message", err)
	}
	mod, ok := res.AsModified()
	if !ok {
		return "", nil, fmt.Errorf("fetching a message: unexpected response %T", res)
	}

	var channel *tg.Channel
	for _, c := range mod.GetChats() {
		switch c := c.(type) {
		case *tg.Channel:
			if c.ID == ref.ChannelID {
				channel = c
			}
		case *tg.ChannelForbidden:
			if c.ID == ref.ChannelID {
				return "", nil, fmt.Errorf("fetching a message: %w", service.ErrChannelNotReadable)
			}
		}
	}
	var (
		msg       *tg.Message
		noContent bool
	)
	for _, m := range mod.GetMessages() {
		if m.GetID() != msgID {
			continue
		}
		switch m := m.(type) {
		case *tg.Message:
			msg = m
		case *tg.MessageService:
			noContent = true
		}
	}

	switch {
	case msg == nil && !noContent:
		// Telegram answers a deleted message with messageEmpty.
		return service.VerdictMessageDeleted, nil, nil
	case channel == nil:
		// Without the channel its protection cannot be checked.
		return "", nil, errors.New("fetching a message: the response does not include the channel")
	case channel.Min:
		// A min channel's flags, noforwards included, are not reliable.
		return "", nil, errors.New("fetching a message: the response includes only a min channel")
	case channel.Noforwards:
		return service.VerdictNoforwardsChannel, nil, nil
	case msg != nil && msg.Noforwards:
		return service.VerdictNoforwardsMessage, nil, nil
	case msg == nil:
		return service.VerdictNoDocument, nil, nil
	}
	media, ok := msg.Media.(*tg.MessageMediaDocument)
	if !ok {
		return service.VerdictNoDocument, nil, nil
	}
	doc, ok := media.Document.(*tg.Document)
	if !ok {
		return service.VerdictNoDocument, nil, nil
	}
	if doc.ID != ref.DocumentID {
		return service.VerdictDocumentChanged, nil, nil
	}
	return service.VerdictDownloadable, doc, nil
}

// remoteFile is a freshly fetched, downloadable document.
type remoteFile struct {
	ops *fileOps
	ref service.DocumentRef
	doc *tg.Document
}

func (r *remoteFile) Size() int64      { return r.doc.Size }
func (r *remoteFile) MimeType() string { return r.doc.MimeType }

// refreshError carries an error of the refetch out of gotd's downloader.
type refreshError struct{ err error }

func (e *refreshError) Error() string { return "refetching the message: " + e.err.Error() }
func (e *refreshError) Unwrap() error { return e.err }

// Download implements service.RemoteFile. It always goes through the
// FileDC pool of the document's DC, the home DC included, with hash
// verification and the known size. On an expired file reference it
// refetches the message once. gotd can end a verified download early
// without an error, so the bytes written are compared with the size.
func (r *remoteFile) Download(ctx context.Context, w io.WriterAt) error {
	size := r.doc.Size
	if size <= 0 {
		return fmt.Errorf("downloading a document: invalid size %d", size)
	}
	inv, err := r.ops.files(ctx, r.doc.DCID)
	if err != nil {
		return mapError("connecting to the file DC", err)
	}
	var refreshed atomic.Bool
	refresh := func(ctx context.Context) (tg.InputFileLocationClass, error) {
		if refreshed.Swap(true) {
			return nil, &refreshError{err: errRefreshLimit}
		}
		verdict, doc, err := r.ops.fetch(ctx, r.ref)
		switch {
		case err != nil:
			return nil, &refreshError{err: err}
		case verdict != service.VerdictDownloadable:
			return nil, &refreshError{err: &service.VerdictError{Verdict: verdict}}
		case doc.Size != size:
			return nil, &refreshError{err: &service.VerdictError{Verdict: service.VerdictDocumentChanged}}
		}
		return doc.AsInputDocumentFileLocation(""), nil
	}

	cw := &countingWriterAt{w: w}
	_, err = downloader.NewDownloader().
		Download(tg.NewClient(inv), r.doc.AsInputDocumentFileLocation("")).
		WithVerify(true).
		WithSize(size).
		WithThreads(r.ops.threads).
		WithRefresh(refresh).
		Parallel(ctx, cw)
	if err != nil {
		var re *refreshError
		switch {
		case errors.As(err, &re):
			// Already mapped by fetch, or ours.
			return fmt.Errorf("downloading a document: %w", re)
		case errors.Is(err, downloader.ErrHashMismatch):
			return fmt.Errorf("downloading a document: %w", service.ErrHashMismatch)
		case cw.err.Load() != nil:
			// The write failed on our side (file store); keep its error.
			return fmt.Errorf("downloading a document: %w", *cw.err.Load())
		}
		return mapError("downloading a document", err)
	}
	if n := cw.written.Load(); n != size {
		return &service.IncompleteDownloadError{Written: n, Want: size}
	}
	return nil
}

// countingWriterAt counts the bytes written and keeps the first write
// error, which comes from this program, not from Telegram.
type countingWriterAt struct {
	w       io.WriterAt
	written atomic.Int64
	err     atomic.Pointer[error]
}

func (c *countingWriterAt) WriteAt(p []byte, off int64) (int, error) {
	n, err := c.w.WriteAt(p, off)
	c.written.Add(int64(n))
	if err != nil {
		c.err.CompareAndSwap(nil, &err)
	}
	return n, err
}
