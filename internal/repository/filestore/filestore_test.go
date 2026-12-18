package filestore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

const (
	testMax = 1 << 20
	// plenty is the available space reported by fakeUsage.
	plenty = 1 << 40
)

func fakeUsage(avail int64) UsageFunc {
	return func(*os.File) (service.DiskUsage, error) {
		return service.DiskUsage{UsedBytes: 1000, AvailableBytes: avail}, nil
	}
}

const testRootID = "00112233445566778899aabbccddeeff"

// newRoot returns an initialized storage root directory.
func newRoot(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, MarkerName), []byte(markerText+markerIDPrefix+testRootID+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func openStore(t *testing.T, dir string, minFree, avail int64) *Store {
	t.Helper()
	s, err := Open(Config{Root: dir, MaxFileBytes: testMax, MinFreeBytes: minFree, Usage: fakeUsage(avail)})
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// tree lists every path under dir, relative, sorted.
func tree(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == dir {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		if d.IsDir() {
			rel += "/"
		}
		out = append(out, rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

func writeAll(data []byte) service.FillFunc {
	return func(_ context.Context, w io.WriterAt) error {
		// Out of order, like a parallel download.
		half := len(data) / 2
		if _, err := w.WriteAt(data[half:], int64(half)); err != nil {
			return err
		}
		_, err := w.WriteAt(data[:half], 0)
		return err
	}
}

func spec(size int) service.FileSpec {
	return service.FileSpec{ChannelID: 1001, MessageID: 42, DocumentID: 777, MimeType: "application/pdf", OriginalName: "../../etc/passwd", Size: int64(size)}
}

func TestOpenChecksTheRoot(t *testing.T) {
	notDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	markerDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(markerDir, MarkerName), 0o700); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		root string
		want error
	}{
		{name: "missing", root: filepath.Join(t.TempDir(), "absent"), want: ErrRootMissing},
		{name: "not a directory", root: notDir, want: ErrRootMissing},
		{name: "no marker", root: t.TempDir(), want: ErrNotInitialized},
		{name: "marker is a directory", root: markerDir, want: ErrNotInitialized},
		{name: "marker without a root ID", root: rootWithMarker(t, markerText), want: ErrNotInitialized},
		{name: "marker with an invalid root ID", root: rootWithMarker(t, markerIDPrefix+"../../xyz\n"), want: ErrNotInitialized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Open(Config{Root: tt.root, MaxFileBytes: testMax, Usage: fakeUsage(plenty)})
			if !errors.Is(err, tt.want) {
				t.Fatalf("Open() error = %v, want %v", err, tt.want)
			}
		})
	}
	t.Run("no marker leaves the directory untouched", func(t *testing.T) {
		dir := t.TempDir()
		_, _ = Open(Config{Root: dir, MaxFileBytes: testMax, Usage: fakeUsage(plenty)})
		if got := tree(t, dir); len(got) != 0 {
			t.Errorf("Open() without marker created %v", got)
		}
	})
	t.Run("relative root", func(t *testing.T) {
		if _, err := Open(Config{Root: "data", MaxFileBytes: testMax}); err == nil {
			t.Fatal("Open() with a relative root succeeded")
		}
	})
}

func rootWithMarker(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, MarkerName), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestOpenReadsTheRootID(t *testing.T) {
	s := openStore(t, newRoot(t), 0, plenty)
	if s.RootID() != testRootID {
		t.Errorf("RootID() = %q, want %q", s.RootID(), testRootID)
	}
	// Windows line endings and other lines around it.
	dir := rootWithMarker(t, "hello\r\n"+markerIDPrefix+testRootID+"\r\nmore\r\n")
	if s := openStore(t, dir, 0, plenty); s.RootID() != testRootID {
		t.Errorf("RootID() = %q, want %q", s.RootID(), testRootID)
	}
}

func TestOpenInitRootCreatesTheMarker(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(Config{Root: dir, InitRoot: true, MaxFileBytes: testMax, Usage: fakeUsage(plenty)})
	if err != nil {
		t.Fatalf("Open(InitRoot) error = %v", err)
	}
	id := s.RootID()
	_ = s.Close()
	if !rootIDRe.MatchString(id) {
		t.Fatalf("RootID() = %q, want 32 hex digits", id)
	}
	if got, want := tree(t, dir), []string{MarkerName, ".tmp/"}; !slices.Equal(got, want) {
		t.Errorf("root = %v, want %v", got, want)
	}
	// Later starts need no flag and read the same ID.
	if got := openStore(t, dir, 0, plenty).RootID(); got != id {
		t.Errorf("RootID() after a restart = %q, want %q", got, id)
	}
	// An interrupted first start can be repeated with the flag.
	s, err = Open(Config{Root: dir, InitRoot: true, MaxFileBytes: testMax, Usage: fakeUsage(plenty)})
	if err != nil {
		t.Fatalf("second Open(InitRoot) on an unused root error = %v", err)
	}
	if s.RootID() != id {
		t.Errorf("second Open(InitRoot) replaced the root ID")
	}
	_ = s.Close()
}

func TestOpenInitRootRefusesANonEmptyRoot(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, dir string)
	}{
		{name: "a file", setup: func(t *testing.T, dir string) { writeFile(t, filepath.Join(dir, "notes.txt")) }},
		{name: "a directory", setup: func(t *testing.T, dir string) { mkdir(t, filepath.Join(dir, "1001")) }},
		{name: "a file in .tmp", setup: func(t *testing.T, dir string) {
			mkdir(t, filepath.Join(dir, tmpDir))
			writeFile(t, filepath.Join(dir, tmpDir, "x"))
		}},
		{name: "a stored file next to the marker", setup: func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, MarkerName))
			mkdir(t, filepath.Join(dir, "1001"))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			tt.setup(t, dir)
			before := tree(t, dir)
			_, err := Open(Config{Root: dir, InitRoot: true, MaxFileBytes: testMax, Usage: fakeUsage(plenty)})
			if !errors.Is(err, ErrRootNotEmpty) {
				t.Fatalf("Open(InitRoot) error = %v, want ErrRootNotEmpty", err)
			}
			if got := tree(t, dir); !slices.Equal(got, before) {
				t.Errorf("Open(InitRoot) changed the root: %v, was %v", got, before)
			}
		})
	}
}

func writeFile(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func mkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteFinal(t *testing.T) {
	dir := newRoot(t)
	s := openStore(t, dir, 0, plenty)
	data := []byte("protected")
	sp := spec(len(data))
	stored, err := s.Save(t.Context(), sp, writeAll(data))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteFinal(t.Context(), sp); err != nil {
		t.Fatalf("DeleteFinal() error = %v", err)
	}
	if ok, _ := s.Exists(t.Context(), stored.Path); ok {
		t.Error("DeleteFinal() left the file")
	}
	if _, err := os.Lstat(filepath.Join(dir, stored.Path+MetaSuffix)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("DeleteFinal() left the sidecar (%v)", err)
	}
	if err := s.DeleteFinal(t.Context(), sp); err != nil {
		t.Errorf("DeleteFinal() of a missing file error = %v", err)
	}
	if err := s.DeleteFinal(t.Context(), service.FileSpec{ChannelID: 1, MessageID: 0}); err == nil {
		t.Error("DeleteFinal() of an invalid spec error = nil")
	}
}

func TestOpenRefusesANonWritableRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permissions")
	}
	dir := newRoot(t)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	_, err := Open(Config{Root: dir, MaxFileBytes: testMax, Usage: fakeUsage(plenty)})
	if !errors.Is(err, ErrNotWritable) {
		t.Fatalf("Open() error = %v, want ErrNotWritable", err)
	}
}

func TestOpenRefusesTmpSymlink(t *testing.T) {
	dir := newRoot(t)
	if err := os.Symlink(t.TempDir(), filepath.Join(dir, tmpDir)); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(Config{Root: dir, MaxFileBytes: testMax, Usage: fakeUsage(plenty)}); !errors.Is(err, ErrNotWritable) {
		t.Fatalf("Open() error = %v, want ErrNotWritable", err)
	}
}

func TestSaveWritesAtomically(t *testing.T) {
	dir := newRoot(t)
	s := openStore(t, dir, 0, plenty)
	data := bytes.Repeat([]byte("telegram"), 1000)
	sum := sha256.Sum256(data)
	sp := spec(len(data))
	sp.SHA256 = sum[:]

	got, err := s.Save(t.Context(), sp, writeAll(data))
	if err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	if got.Path != "1001/42-777.pdf" || got.SHA256 != sum || got.Size != int64(len(data)) {
		t.Errorf("Save() = %+v", got)
	}
	content, err := os.ReadFile(filepath.Join(dir, "1001", "42-777.pdf"))
	if err != nil || !bytes.Equal(content, data) {
		t.Fatalf("stored content differs (%v)", err)
	}
	if want := []string{MarkerName, ".tmp/", "1001/", "1001/42-777.pdf", "1001/42-777.pdf.meta.json"}; !slices.Equal(tree(t, dir), want) {
		t.Errorf("root = %v, want %v", tree(t, dir), want)
	}
	if ok, err := s.Exists(t.Context(), got.Path); !ok || err != nil {
		t.Errorf("Exists() = %v, %v", ok, err)
	}
}

func TestSaveFailuresLeaveNothing(t *testing.T) {
	data := []byte("0123456789")
	wrong := sha256.Sum256([]byte("other"))
	ctxCanceled, cancel := context.WithCancel(context.Background())
	cancel()
	tests := []struct {
		name    string
		ctx     context.Context
		spec    func() service.FileSpec
		minFree int64
		fill    service.FillFunc
		want    func(error) bool
	}{
		{name: "short write", spec: func() service.FileSpec { return spec(len(data)) }, fill: writeAll(data[:4]),
			want: func(err error) bool {
				var sm *service.SizeMismatchError
				return errors.As(err, &sm) && sm.Written == 4 && sm.Want == 10
			}},
		{name: "write past the size", spec: func() service.FileSpec { return spec(5) }, fill: writeAll(data),
			want: func(err error) bool { return errors.Is(err, errOverflow) }},
		{name: "hash mismatch", spec: func() service.FileSpec { s := spec(len(data)); s.SHA256 = wrong[:]; return s }, fill: writeAll(data),
			want: func(err error) bool { return errors.Is(err, service.ErrContentHashMismatch) }},
		{name: "fill error", spec: func() service.FileSpec { return spec(len(data)) },
			fill: func(_ context.Context, w io.WriterAt) error {
				_, _ = w.WriteAt(data[:3], 0)
				return errors.New("network down")
			},
			want: func(err error) bool { return err != nil && err.Error() == "network down" }},
		{name: "cancelled", ctx: ctxCanceled, spec: func() service.FileSpec { return spec(len(data)) }, fill: writeAll(data),
			want: func(err error) bool { return errors.Is(err, context.Canceled) }},
		{name: "too large", spec: func() service.FileSpec { return spec(testMax + 1) }, fill: writeAll(data),
			want: func(err error) bool { return errors.Is(err, service.ErrTooLarge) }},
		{name: "minimum free space", minFree: plenty - 5, spec: func() service.FileSpec { return spec(len(data)) }, fill: writeAll(data),
			want: func(err error) bool {
				var ns *service.NoSpaceError
				return errors.As(err, &ns)
			}},
		{name: "empty", spec: func() service.FileSpec { return spec(0) }, fill: writeAll(nil),
			want: func(err error) bool { return err != nil }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := newRoot(t)
			s := openStore(t, dir, tt.minFree, plenty)
			ctx := tt.ctx
			if ctx == nil {
				ctx = t.Context()
			}
			_, err := s.Save(ctx, tt.spec(), tt.fill)
			if !tt.want(err) {
				t.Fatalf("Save() error = %v", err)
			}
			for _, p := range tree(t, dir) {
				if (strings.HasPrefix(p, ".tmp/") && p != ".tmp/") || strings.HasSuffix(p, ".pdf") {
					t.Errorf("left %s behind", p)
				}
			}
		})
	}
}

func TestSaveReplacesALeftoverFinalFile(t *testing.T) {
	dir := newRoot(t)
	s := openStore(t, dir, 0, plenty)
	if err := os.MkdirAll(filepath.Join(dir, "1001"), 0o700); err != nil {
		t.Fatal(err)
	}
	// A crash after the rename but before MySQL recorded it.
	if err := os.WriteFile(filepath.Join(dir, "1001", "42-777.pdf"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	data := []byte("new content")
	if _, err := s.Save(t.Context(), spec(len(data)), writeAll(data)); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "1001", "42-777.pdf")); !bytes.Equal(b, data) {
		t.Errorf("content = %q", b)
	}
}

func TestSymlinksOutsideTheRootAreRefused(t *testing.T) {
	outside := t.TempDir()
	victim := filepath.Join(outside, "42-777.pdf")
	if err := os.WriteFile(victim, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := newRoot(t)
	if err := os.Symlink(outside, filepath.Join(dir, "1001")); err != nil {
		t.Fatal(err)
	}
	s := openStore(t, dir, 0, plenty)
	ctx := t.Context()

	data := []byte("payload")
	if _, err := s.Save(ctx, spec(len(data)), writeAll(data)); err == nil {
		t.Error("Save() through a symlink to outside the root succeeded")
	}
	if err := s.Delete(ctx, "1001/42-777.pdf"); err == nil {
		t.Error("Delete() through a symlink to outside the root succeeded")
	}
	if _, err := s.Exists(ctx, "1001/42-777.pdf"); err == nil {
		t.Error("Exists() through a symlink to outside the root succeeded")
	}
	if b, err := os.ReadFile(victim); err != nil || string(b) != "keep me" {
		t.Errorf("file outside the root changed: %q, %v", b, err)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 1 {
		t.Errorf("outside directory has %d entries, want 1", len(entries))
	}

	// An absolute symlink in place of a stored file is refused too.
	if err := os.Mkdir(filepath.Join(dir, "7"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(dir, "7", "1-2.pdf")); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "7/1-2.pdf"); err == nil {
		t.Error("Delete() of a symlink succeeded")
	}
	if _, err := os.Stat(victim); err != nil {
		t.Errorf("symlink target removed: %v", err)
	}
}

func TestDeleteOnlyStoredPaths(t *testing.T) {
	dir := newRoot(t)
	s := openStore(t, dir, 0, plenty)
	ctx := t.Context()
	data := []byte("abc")
	stored, err := s.Save(ctx, spec(len(data)), writeAll(data))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		"", "../x", "/etc/passwd", MarkerName, ".tmp", ".tmp/" + tempPrefix + "0123456789abcdef.part",
		"1001", "1001/../" + MarkerName, "1001/42-777.pdf/..", "1001\\42-777.pdf", "1001/42-777.pdf\x00",
		"1001/42-777.PDF", "1001/42-777.verylongextension", "./1001/42-777.pdf", "1001//42-777.pdf",
		"1001/42-777.pdf" + MetaSuffix,
	} {
		if err := s.Delete(ctx, p); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("Delete(%q) error = %v, want ErrInvalidPath", p, err)
		}
	}
	if got := tree(t, dir); !slices.Contains(got, MarkerName) || !slices.Contains(got, stored.Path) {
		t.Fatalf("an invalid delete removed something: %v", got)
	}
	if err := s.Delete(ctx, stored.Path); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	if err := s.Delete(ctx, stored.Path); err != nil {
		t.Errorf("Delete() of a missing file error = %v", err)
	}
	if ok, err := s.Exists(ctx, stored.Path); ok || err != nil {
		t.Errorf("Exists() after delete = %v, %v", ok, err)
	}
}

func TestCleanStaleTempsRemovesOnlyOurs(t *testing.T) {
	dir := newRoot(t)
	tmp := filepath.Join(dir, tmpDir)
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	ours := []string{
		tempPrefix + "0123456789abcdef.part",
		tempPrefix + "probe-fedcba9876543210.part",
	}
	others := []string{
		tempPrefix + "0123456789abcdef.partx",
		tempPrefix + "0123456789ABCDEF.part",
		tempPrefix + "short.part",
		"other-0123456789abcdef.part",
		"notes.txt",
	}
	for _, name := range append(slices.Clone(ours), others...) {
		if err := os.WriteFile(filepath.Join(tmp, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A directory with our name pattern is not ours to remove.
	dirName := tempPrefix + "aaaaaaaaaaaaaaaa.part"
	if err := os.Mkdir(filepath.Join(tmp, dirName), 0o700); err != nil {
		t.Fatal(err)
	}
	// A crash leftover outside .tmp is not touched either.
	if err := os.WriteFile(filepath.Join(dir, tempPrefix+"0123456789abcdef.part"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	s := openStore(t, dir, 0, plenty)
	n, err := s.CleanStaleTemps(t.Context())
	if err != nil || n != len(ours) {
		t.Fatalf("CleanStaleTemps() = %d, %v; want %d", n, err, len(ours))
	}
	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	want := append(slices.Clone(others), dirName)
	slices.Sort(want)
	if !slices.Equal(left, want) {
		t.Errorf(".tmp = %v, want %v", left, want)
	}
	if _, err := os.Stat(filepath.Join(dir, tempPrefix+"0123456789abcdef.part")); err != nil {
		t.Errorf("file outside .tmp removed: %v", err)
	}
}

func TestUsageUsesTheInjectedMeasure(t *testing.T) {
	s := openStore(t, newRoot(t), 0, 12345)
	u, err := s.Usage(t.Context())
	if err != nil || u.AvailableBytes != 12345 || u.UsedBytes != 1000 {
		t.Errorf("Usage() = %+v, %v", u, err)
	}
}

func TestStatfsUsage(t *testing.T) {
	d, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	u, err := statfsUsage(d)
	if err != nil {
		t.Fatalf("statfsUsage() error = %v", err)
	}
	if u.CapacityBytes() <= 0 || u.UsedBytes < 0 || u.AvailableBytes < 0 {
		t.Errorf("statfsUsage() = %+v", u)
	}
}

// readMeta decodes the sidecar of a stored path.
func readMeta(t *testing.T, dir, path string) fileMeta {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, path+MetaSuffix))
	if err != nil {
		t.Fatalf("reading the sidecar: %v", err)
	}
	var m fileMeta
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("decoding the sidecar %q: %v", b, err)
	}
	return m
}

func TestSaveWritesTheSidecar(t *testing.T) {
	long := strings.Repeat("é", maxMetaName+10)
	tests := []struct {
		name, original, want string
	}{
		{name: "plain", original: "The Economist 12, Dec 2026.pdf", want: "The Economist 12, Dec 2026.pdf"},
		{name: "empty", original: "", want: ""},
		{name: "path and markup", original: `../"x"</script>.pdf`, want: `../"x"</script>.pdf`},
		{name: "control characters", original: "a\nb\x00c", want: "a\nb\x00c"},
		{name: "invalid UTF-8", original: "a\xffb", want: "a\uFFFDb"},
		{name: "too long", original: long, want: strings.Repeat("é", maxMetaName)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := newRoot(t)
			s := openStore(t, dir, 0, plenty)
			data := []byte("pdf")
			sp := spec(len(data))
			sp.OriginalName = tt.original
			stored, err := s.Save(t.Context(), sp, writeAll(data))
			if err != nil {
				t.Fatalf("Save() error = %v", err)
			}
			if got := readMeta(t, dir, stored.Path); got != (fileMeta{Version: 1, OriginalFileName: tt.want}) {
				t.Errorf("sidecar = %+v, want the name %q", got, tt.want)
			}
			fi, err := os.Stat(filepath.Join(dir, stored.Path+MetaSuffix))
			if err != nil || fi.Mode().Perm() != fileMode {
				t.Errorf("sidecar mode = %v (%v), want %v", fi.Mode().Perm(), err, fileMode)
			}
		})
	}
}

func TestSaveRenameFailureRemovesTheSidecar(t *testing.T) {
	dir := newRoot(t)
	s := openStore(t, dir, 0, plenty)
	// A non-empty directory where the file goes: the rename fails.
	mkdir(t, filepath.Join(dir, "1001"))
	mkdir(t, filepath.Join(dir, "1001", "42-777.pdf"))
	writeFile(t, filepath.Join(dir, "1001", "42-777.pdf", "x"))
	data := []byte("pdf")
	if _, err := s.Save(t.Context(), spec(len(data)), writeAll(data)); err == nil {
		t.Fatal("Save() error = nil")
	}
	if want := []string{MarkerName, ".tmp/", "1001/", "1001/42-777.pdf/", "1001/42-777.pdf/x"}; !slices.Equal(tree(t, dir), want) {
		t.Errorf("root = %v, want %v", tree(t, dir), want)
	}
}

func TestDeleteRemovesTheSidecar(t *testing.T) {
	dir := newRoot(t)
	s := openStore(t, dir, 0, plenty)
	ctx := t.Context()
	data := []byte("abc")
	stored, err := s.Save(ctx, spec(len(data)), writeAll(data))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, stored.Path); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	if want := []string{MarkerName, ".tmp/", "1001/"}; !slices.Equal(tree(t, dir), want) {
		t.Errorf("root = %v, want %v", tree(t, dir), want)
	}

	// A sidecar left without its file goes too.
	writeFile(t, filepath.Join(dir, stored.Path+MetaSuffix))
	if err := s.Delete(ctx, stored.Path); err != nil {
		t.Fatalf("Delete() of a lone sidecar error = %v", err)
	}
	if want := []string{MarkerName, ".tmp/", "1001/"}; !slices.Equal(tree(t, dir), want) {
		t.Errorf("root = %v, want %v", tree(t, dir), want)
	}

	// Anything but a regular file in the sidecar's place is not ours.
	mkdir(t, filepath.Join(dir, stored.Path+MetaSuffix))
	if err := s.Delete(ctx, stored.Path); !errors.Is(err, ErrInvalidPath) {
		t.Errorf("Delete() with a directory as sidecar error = %v, want ErrInvalidPath", err)
	}
}

func TestEnsureMeta(t *testing.T) {
	dir := newRoot(t)
	s := openStore(t, dir, 0, plenty)
	ctx := t.Context()
	// A file stored before sidecars existed.
	mkdir(t, filepath.Join(dir, "1001"))
	writeFile(t, filepath.Join(dir, "1001", "42-777.pdf"))

	wrote, err := s.EnsureMeta(ctx, "1001/42-777.pdf", "Newsweek 18, Dec 2026.pdf")
	if err != nil || !wrote {
		t.Fatalf("EnsureMeta() = %v, %v; want true", wrote, err)
	}
	if got := readMeta(t, dir, "1001/42-777.pdf"); got.OriginalFileName != "Newsweek 18, Dec 2026.pdf" {
		t.Errorf("sidecar = %+v", got)
	}
	// An existing sidecar is kept.
	wrote, err = s.EnsureMeta(ctx, "1001/42-777.pdf", "Other.pdf")
	if err != nil || wrote {
		t.Errorf("second EnsureMeta() = %v, %v; want false", wrote, err)
	}
	if got := readMeta(t, dir, "1001/42-777.pdf"); got.OriginalFileName != "Newsweek 18, Dec 2026.pdf" {
		t.Errorf("sidecar overwritten: %+v", got)
	}
	for _, p := range []string{"", "../x", MarkerName, "1001/42-777.pdf" + MetaSuffix} {
		if _, err := s.EnsureMeta(ctx, p, "x"); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("EnsureMeta(%q) error = %v, want ErrInvalidPath", p, err)
		}
	}
	if want := []string{MarkerName, ".tmp/", "1001/", "1001/42-777.pdf", "1001/42-777.pdf.meta.json"}; !slices.Equal(tree(t, dir), want) {
		t.Errorf("root = %v, want %v", tree(t, dir), want)
	}
}
