package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

const hashWindow = 128 << 10

// fakeFiles is a downloader.Client serving one file from memory.
type fakeFiles struct {
	data   []byte
	hashes func(offset int64) ([]tg.FileHash, error)
	getErr error
}

func (f *fakeFiles) UploadGetFile(_ context.Context, req *tg.UploadGetFileRequest) (tg.UploadFileClass, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	off := min(req.Offset, int64(len(f.data)))
	end := min(off+int64(req.Limit), int64(len(f.data)))
	return &tg.UploadFile{Type: &tg.StorageFileUnknown{}, Bytes: slices.Clone(f.data[off:end])}, nil
}

func (f *fakeFiles) UploadGetFileHashes(_ context.Context, req *tg.UploadGetFileHashesRequest) ([]tg.FileHash, error) {
	return f.hashes(req.Offset)
}

func (f *fakeFiles) UploadReuploadCDNFile(context.Context, *tg.UploadReuploadCDNFileRequest) ([]tg.FileHash, error) {
	return nil, errors.New("unsupported")
}

func (f *fakeFiles) UploadGetCDNFileHashes(context.Context, *tg.UploadGetCDNFileHashesRequest) ([]tg.FileHash, error) {
	return nil, errors.New("unsupported")
}

func (f *fakeFiles) UploadGetWebFile(context.Context, *tg.UploadGetWebFileRequest) (*tg.UploadWebFile, error) {
	return nil, errors.New("unsupported")
}

// correctHashes returns hashes like Telegram: all windows from offset, and
// VOLUME_LOC_NOT_FOUND past the end.
func correctHashes(data []byte, corrupt bool) func(int64) ([]tg.FileHash, error) {
	return func(offset int64) ([]tg.FileHash, error) {
		if offset >= int64(len(data)) {
			return nil, tgerr.New(400, "VOLUME_LOC_NOT_FOUND")
		}
		var res []tg.FileHash
		for off := offset; off < int64(len(data)); off += hashWindow {
			end := min(off+hashWindow, int64(len(data)))
			sum := sha256.Sum256(data[off:end])
			if corrupt {
				sum[0] ^= 0xff
			}
			res = append(res, tg.FileHash{Offset: off, Limit: hashWindow, Hash: sum[:]})
		}
		return res, nil
	}
}

func testData() []byte {
	data := make([]byte, 300_000)
	for i := range data {
		data[i] = byte(i * 7)
	}
	return data
}

// memWriterAt is an in-memory io.WriterAt.
type memWriterAt struct {
	mu  sync.Mutex
	buf []byte
}

func (m *memWriterAt) WriteAt(p []byte, off int64) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if end := int(off) + len(p); end > len(m.buf) {
		m.buf = append(m.buf, make([]byte, end-len(m.buf))...)
	}
	copy(m.buf[off:], p)
	return len(p), nil
}

// TestGotdEmptyHashesEndDownload pins gotd v0.166.1 behavior that
// classifyDownload relies on: with WithVerify(true), an empty
// upload.getFileHashes result ends the download early without an error. If a
// gotd upgrade changes this, revisit classifyDownload.
func TestGotdEmptyHashesEndDownload(t *testing.T) {
	data := testData()
	fake := &fakeFiles{data: data, hashes: func(int64) ([]tg.FileHash, error) { return nil, nil }}
	var out memWriterAt
	_, err := downloader.NewDownloader().Download(fake, &tg.InputDocumentFileLocation{}).
		WithVerify(true).WithThreads(2).WithSize(int64(len(data))).Parallel(context.Background(), &out)
	if err != nil {
		t.Fatalf("gotd now returns an error for empty hashes: %v", err)
	}
	if len(out.buf) >= len(data) {
		t.Fatalf("gotd wrote %d of %d bytes without hashes; expected a short file", len(out.buf), len(data))
	}
}

func TestVerifiedDownload(t *testing.T) {
	data := testData()
	size := int64(len(data))
	tests := []struct {
		name     string
		fake     *fakeFiles
		size     int64
		keep     bool
		contains string
	}{
		{name: "verified", fake: &fakeFiles{data: data, hashes: correctHashes(data, false)}, size: size, keep: true, contains: "verified against 3 server hashes"},
		{name: "empty hashes", fake: &fakeFiles{data: data, hashes: func(int64) ([]tg.FileHash, error) { return nil, nil }}, size: size, contains: "hashes unavailable (empty"},
		{name: "hash mismatch", fake: &fakeFiles{data: data, hashes: correctHashes(data, true)}, size: size, contains: "hash mismatch"},
		{name: "hashes error", fake: &fakeFiles{data: data, hashes: func(int64) ([]tg.FileHash, error) {
			return nil, tgerr.New(400, "FILE_ID_INVALID")
		}}, size: size, contains: "hashes unavailable (getFileHashes error)"},
		{name: "getFile error", fake: &fakeFiles{data: data, hashes: correctHashes(data, false), getErr: tgerr.New(400, "FILE_REFERENCE_EXPIRED")}, size: size, contains: "download error"},
		{name: "more data than size", fake: &fakeFiles{data: data, hashes: correctHashes(data, false)}, size: 1000, contains: "more data than the document size"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			root := openRoot(t, dir)
			tracker := &hashTracker{Client: tt.fake}
			err := writeAtomically(context.Background(), root, "final.pdf", tt.size, func(ctx context.Context, w io.WriterAt) error {
				_, err := downloader.NewDownloader().Download(tracker, &tg.InputDocumentFileLocation{}).
					WithVerify(true).WithThreads(2).WithSize(tt.size).Parallel(ctx, w)
				return err
			})
			got, keep := classifyDownload(err, tracker.stats())
			assertEqual(t, keep, tt.keep)
			if !strings.Contains(got, tt.contains) {
				t.Errorf("classification %q (err %v), want containing %q", got, err, tt.contains)
			}
			if tt.keep {
				assertEqual(t, strings.Join(dirNames(t, dir), ","), "final.pdf")
				content, err := os.ReadFile(filepath.Join(dir, "final.pdf"))
				if err != nil || !bytes.Equal(content, data) {
					t.Errorf("content differs (err %v)", err)
				}
			} else {
				assertEqual(t, len(dirNames(t, dir)), 0)
			}
		})
	}
}

func TestWriteAtomically(t *testing.T) {
	payload := []byte("hello world")
	size := int64(len(payload))
	write := func(p []byte) func(context.Context, io.WriterAt) error {
		return func(_ context.Context, w io.WriterAt) error {
			_, err := w.WriteAt(p, 0)
			return err
		}
	}
	tests := []struct {
		name      string
		existing  bool
		cancel    bool
		fill      func(context.Context, io.WriterAt) error
		wantErr   func(error) bool
		wantFiles []string
	}{
		{name: "ok", fill: write(payload), wantFiles: []string{"final"}},
		{name: "fill error", fill: func(context.Context, io.WriterAt) error { return errors.New("boom") },
			wantErr: func(err error) bool { return err != nil && err.Error() == "boom" }},
		{name: "cancelled", cancel: true, fill: func(ctx context.Context, w io.WriterAt) error {
			_, _ = w.WriteAt(payload[:3], 0)
			<-ctx.Done()
			return ctx.Err()
		}, wantErr: func(err error) bool { return errors.Is(err, context.Canceled) }},
		{name: "cancelled after full write", cancel: true, fill: write(payload),
			wantErr: func(err error) bool { return errors.Is(err, context.Canceled) }},
		{name: "short", fill: write(payload[:4]), wantErr: func(err error) bool {
			var s *shortFileError
			return errors.As(err, &s) && s.Written == 4 && s.Want == size
		}},
		{name: "overflow", fill: write(append(slices.Clone(payload), '!')),
			wantErr: func(err error) bool { return errors.Is(err, errOverflow) }},
		{name: "existing final not clobbered", existing: true, fill: write(payload),
			wantErr: func(err error) bool { return err != nil && strings.Contains(err.Error(), "already exists") }, wantFiles: []string{"final"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.existing {
				if err := os.WriteFile(filepath.Join(dir, "final"), []byte("old"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.cancel {
				cancel()
			}
			err := writeAtomically(ctx, openRoot(t, dir), "final", size, tt.fill)
			if tt.wantErr == nil && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantErr != nil && !tt.wantErr(err) {
				t.Fatalf("unexpected error: %v", err)
			}
			assertEqual(t, strings.Join(dirNames(t, dir), ","), strings.Join(tt.wantFiles, ","))
			if tt.existing {
				b, _ := os.ReadFile(filepath.Join(dir, "final"))
				assertEqual(t, string(b), "old")
			}
		})
	}
}

func TestBoundedWriterAt(t *testing.T) {
	tests := []struct {
		name    string
		off     int64
		n       int
		wantErr bool
	}{
		{name: "inside", off: 0, n: 10},
		{name: "exact end", off: 5, n: 5},
		{name: "past end", off: 5, n: 6, wantErr: true},
		{name: "offset past end", off: 11, n: 0, wantErr: true},
		{name: "negative offset", off: -1, n: 1, wantErr: true},
		{name: "huge offset", off: 1 << 62, n: 1, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var m memWriterAt
			_, err := boundedWriterAt{w: &m, limit: 10}.WriteAt(make([]byte, tt.n), tt.off)
			assertEqual(t, err != nil, tt.wantErr)
			if tt.wantErr && !errors.Is(err, errOverflow) {
				t.Errorf("err = %v, want errOverflow", err)
			}
		})
	}
}

func TestCheckDocSize(t *testing.T) {
	tests := []struct {
		size, max int64
		ok        bool
	}{
		{size: 1, max: 10, ok: true},
		{size: 10, max: 10, ok: true},
		{size: 11, max: 10},
		{size: 0, max: 10},
		{size: -1, max: 10},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%d_of_%d", tt.size, tt.max), func(t *testing.T) {
			assertEqual(t, checkDocSize(tt.size, tt.max) == nil, tt.ok)
		})
	}
}

func TestCheckSpace(t *testing.T) {
	assertEqual(t, checkSpace(freeSpaceMargin+100, 100) == nil, true)
	assertEqual(t, checkSpace(freeSpaceMargin+99, 100) == nil, false)
	assertEqual(t, checkSpace(0, 1) == nil, false)
}

func TestFreeBytes(t *testing.T) {
	free, known, err := freeBytes(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if known && free <= 0 {
		t.Errorf("free = %d", free)
	}
}

func TestClassifyDownload(t *testing.T) {
	hashErr := tgerr.New(400, "FILE_ID_INVALID")
	tests := []struct {
		name     string
		err      error
		hs       hashStats
		keep     bool
		contains string
	}{
		{name: "verified", hs: hashStats{Calls: 1, Hashes: 3}, keep: true, contains: "verified against 3"},
		{name: "canceled", err: fmt.Errorf("x: %w", context.Canceled), contains: "interrupted"},
		{name: "mismatch", err: fmt.Errorf("x: %w", downloader.ErrHashMismatch), hs: hashStats{Hashes: 3}, contains: "hash mismatch"},
		{name: "hash error", err: hashErr, hs: hashStats{Err: hashErr}, contains: "getFileHashes error"},
		{name: "empty hashes", err: &shortFileError{Written: 0, Want: 9}, hs: hashStats{Calls: 1, Empty: 1}, contains: "hashes unavailable (empty"},
		{name: "short", err: &shortFileError{Written: 4, Want: 9}, hs: hashStats{Hashes: 1}, contains: "incomplete: 4 of 9"},
		{name: "overflow", err: fmt.Errorf("w: %w", errOverflow), contains: "more data"},
		{name: "other", err: errors.New("boom"), contains: "download error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, keep := classifyDownload(tt.err, tt.hs)
			assertEqual(t, keep, tt.keep)
			if !strings.Contains(got, tt.contains) {
				t.Errorf("got %q, want containing %q", got, tt.contains)
			}
		})
	}
}

func TestFormatThroughput(t *testing.T) {
	assertEqual(t, formatThroughput(10_000_000, 2*time.Second), "5.00 MB/s (10000000 bytes in 2s)")
	assertEqual(t, formatThroughput(10, 0), "n/a")
}

func TestRemoveStaleTemps(t *testing.T) {
	dir := t.TempDir()
	s := &fileSession{dir: dir, name: "s.session"}
	files := []string{
		".tgspike.0123456789abcdef.tmp",   // download temp: removed
		".s.session.0123456789abcdef.tmp", // session temp: removed
		".tgspike.0123456789abcdef.tmpx",  // not ours
		".tgspike.xyz.tmp",                // not ours
		"s.session",
		"1_2_report.pdf",
	}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, ".tgspike.fedcba9876543210.tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	n, err := removeStaleTemps(dir, downloadTempRe)
	if err != nil {
		t.Fatal(err)
	}
	m, err := removeStaleTemps(dir, s.tempPattern())
	if err != nil {
		t.Fatal(err)
	}
	assertEqual(t, n, 1)
	assertEqual(t, m, 1)
	want := []string{".tgspike.0123456789abcdef.tmpx", ".tgspike.fedcba9876543210.tmp", ".tgspike.xyz.tmp", "1_2_report.pdf", "s.session"}
	assertEqual(t, strings.Join(dirNames(t, dir), ","), strings.Join(want, ","))

	n, err = removeStaleTemps(filepath.Join(dir, "missing"), downloadTempRe)
	assertEqual(t, n, 0)
	assertEqual(t, err, nil)
}

func TestRedaction(t *testing.T) {
	const (
		code     = "54321"
		password = "correct horse"
	)
	tests := []struct {
		name, secret, line string
	}{
		{name: "api hash", secret: testHash, line: "error: bad hash " + testHash},
		{name: "phone", secret: testPhone, line: "send code to " + testPhone},
		{name: "phone without plus", secret: testPhone, line: "send code to " + strings.TrimPrefix(testPhone, "+")},
		{name: "code", secret: code, line: "sign in with " + code + " failed"},
		{name: "password", secret: password, line: "password " + password + " rejected"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			red := &redactor{}
			red.add(testHash, testPhone, "")
			red.add(code, password)
			var b strings.Builder
			w := &redactWriter{r: red, w: &b}
			n, err := fmt.Fprintln(w, tt.line)
			if err != nil || n != len(tt.line)+1 {
				t.Fatalf("Write = %d, %v", n, err)
			}
			if strings.Contains(b.String(), strings.TrimPrefix(tt.secret, "+")) {
				t.Errorf("secret leaked: %q", b.String())
			}
			if !strings.Contains(b.String(), "[redacted]") {
				t.Errorf("no redaction marker: %q", b.String())
			}
			red.clear()
			assertEqual(t, red.apply(tt.line), tt.line)
		})
	}
}

func TestRedactOverlapping(t *testing.T) {
	got := redact("secret-long and secret", "secret", "secret-long")
	assertEqual(t, got, "[redacted] and [redacted]")
}

func openRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}
