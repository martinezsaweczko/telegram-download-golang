package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"sync"
	"time"

	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

const (
	// freeSpaceMargin is kept free on the output file system beyond the
	// document itself.
	freeSpaceMargin int64 = 64 << 20
	// downloadTempPrefix starts every temporary download file name.
	downloadTempPrefix = ".tgspike"
)

// downloadTempRe matches the temporary files created by tempName(downloadTempPrefix).
var downloadTempRe = regexp.MustCompile(`^\.tgspike\.[0-9a-f]{16}\.tmp$`)

// checkDocSize refuses documents with an unknown or empty size, or larger
// than maxBytes.
func checkDocSize(size, maxBytes int64) error {
	switch {
	case size <= 0:
		return fmt.Errorf("document size %d is not positive; refusing to download", size)
	case size > maxBytes:
		return fmt.Errorf("document has %d bytes, more than -max-bytes %d", size, maxBytes)
	}
	return nil
}

// checkSpace refuses when size plus freeSpaceMargin does not fit in free.
func checkSpace(free, size int64) error {
	if free < size+freeSpaceMargin {
		return fmt.Errorf("not enough free space: %d bytes free, need %d plus a %d byte margin", free, size, freeSpaceMargin)
	}
	return nil
}

// errOverflow means the server sent data past the expected size.
var errOverflow = errors.New("write past the document size")

// boundedWriterAt fails any write that would end past limit, so a server
// cannot make the file grow beyond Document.Size.
type boundedWriterAt struct {
	w     io.WriterAt
	limit int64
}

func (b boundedWriterAt) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 || off > b.limit || int64(len(p)) > b.limit-off {
		return 0, fmt.Errorf("%w: offset %d + %d bytes > %d", errOverflow, off, len(p), b.limit)
	}
	return b.w.WriteAt(p, off)
}

// shortFileError means the download finished without error but the file is
// smaller than the document.
type shortFileError struct {
	Written, Want int64
}

func (e *shortFileError) Error() string {
	return fmt.Sprintf("file has %d of %d bytes", e.Written, e.Want)
}

// writeAtomically creates a temporary file in root, lets fill write at most
// size bytes into it, checks that exactly size bytes were written, fsyncs it
// and links it to final without ever replacing an existing file. On any
// error, including cancellation, the temporary file is removed and nothing
// is kept.
func writeAtomically(ctx context.Context, root *os.Root, final string, size int64, fill func(ctx context.Context, w io.WriterAt) error) (err error) {
	switch _, err := root.Lstat(final); {
	case err == nil:
		return fmt.Errorf("%q already exists; remove it to download again", final)
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("checking %q: %w", final, err)
	}
	tmp, err := tempName(downloadTempPrefix)
	if err != nil {
		return err
	}
	f, err := root.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_EXCL, downloadFileMode)
	if err != nil {
		return fmt.Errorf("creating temporary file: %w", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
		if rmErr := root.Remove(tmp); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("removing temporary file: %w", rmErr))
		}
	}()

	if err := fill(ctx, boundedWriterAt{w: f, limit: size}); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("syncing temporary file: %w", err)
	}
	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("checking temporary file: %w", err)
	}
	if fi.Size() != size {
		return &shortFileError{Written: fi.Size(), Want: size}
	}
	closed = true
	if err := f.Close(); err != nil {
		return fmt.Errorf("closing temporary file: %w", err)
	}
	// Link fails if final exists, so a file that appeared meanwhile is never
	// overwritten. The deferred Remove drops the temporary name.
	if err := root.Link(tmp, final); err != nil {
		return fmt.Errorf("linking into place: %w", err)
	}
	return syncDir(root)
}

// hashTracker wraps a downloader.Client and records the outcome of
// upload.getFileHashes, so verification problems are detected from typed
// results instead of error text.
type hashTracker struct {
	downloader.Client

	mu      sync.Mutex
	calls   int
	hashes  int
	empty   int
	hashErr error
}

// UploadGetFileHashes implements downloader.Client.
func (h *hashTracker) UploadGetFileHashes(ctx context.Context, req *tg.UploadGetFileHashesRequest) ([]tg.FileHash, error) {
	res, err := h.Client.UploadGetFileHashes(ctx, req)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls++
	h.hashes += len(res)
	switch {
	case err != nil && h.hashes > 0 && tgerr.Is(err, "VOLUME_LOC_NOT_FOUND"):
		// Past the last hash window; gotd treats this as the end of hashes.
	case err != nil:
		h.hashErr = err
	case len(res) == 0:
		h.empty++
	}
	return res, err
}

// hashStats is a snapshot of a hashTracker.
type hashStats struct {
	Calls, Hashes, Empty int
	Err                  error
}

func (h *hashTracker) stats() hashStats {
	h.mu.Lock()
	defer h.mu.Unlock()
	return hashStats{Calls: h.calls, Hashes: h.hashes, Empty: h.empty, Err: h.hashErr}
}

// classifyDownload interprets the result of a download with WithVerify(true)
// and returns a description and whether the file was kept.
//
// gotd v0.166.1 ends a verified download early, without an error, when
// upload.getFileHashes returns no hashes (see TestGotdEmptyHashesEndDownload);
// writeAtomically reports that as a *shortFileError.
func classifyDownload(err error, hs hashStats) (string, bool) {
	var short *shortFileError
	switch {
	case err == nil && hs.Hashes > 0:
		return fmt.Sprintf("verified against %d server hashes", hs.Hashes), true
	case err == nil:
		// Not reachable with WithVerify(true) and a positive size.
		return "kept, but no server hashes were checked", true
	case errors.Is(err, context.Canceled):
		return "interrupted", false
	case errors.Is(err, downloader.ErrHashMismatch):
		return "verification failed: hash mismatch", false
	case hs.Err != nil:
		return "verification failed: hashes unavailable (getFileHashes error)", false
	case errors.As(err, &short) && hs.Empty > 0:
		return fmt.Sprintf("verification failed: hashes unavailable (empty getFileHashes result, %d of %d bytes)", short.Written, short.Want), false
	case errors.As(err, &short):
		return fmt.Sprintf("incomplete: %d of %d bytes", short.Written, short.Want), false
	case errors.Is(err, errOverflow):
		return "server sent more data than the document size", false
	default:
		return "download error", false
	}
}

// formatThroughput returns bytes per second in MB/s (10^6 bytes).
func formatThroughput(n int64, d time.Duration) string {
	if d <= 0 {
		return "n/a"
	}
	return fmt.Sprintf("%.2f MB/s (%d bytes in %s)", float64(n)/1e6/d.Seconds(), n, d.Round(time.Millisecond))
}

// newProgress prints progress in 10% steps. The downloader may call it from
// several goroutines.
func newProgress(w io.Writer) downloader.ProgressFunc {
	var (
		mu   sync.Mutex
		last int64 = -1
	)
	return func(done, total int64) {
		if total <= 0 {
			return
		}
		step := done * 10 / total
		mu.Lock()
		defer mu.Unlock()
		if step > last {
			last = step
			_, _ = fmt.Fprintf(w, "  %3d%% (%d/%d bytes)\n", step*10, done, total)
		}
	}
}
