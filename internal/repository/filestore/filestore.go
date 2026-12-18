// Package filestore stores downloaded files under a root directory, the
// CephFS mount in production. It implements service.FileStore.
//
// Every file operation goes through an os.Root, so no path, symlink or ".."
// can reach outside the root. Final paths are built from IDs only
// (<channel_id>/<message_id>-<document_id>.<ext>); names from Telegram never
// reach the file system. Files are written to a temporary file under .tmp/
// on the same mount, fsynced, checked for size and hash, then renamed into
// place, so readers never see a partial file.
//
// Next to each stored file is its sidecar, <stored path>.meta.json, written
// before the file is renamed into place and deleted with it: a small JSON
// object with the file's original name from Telegram, for readers of the
// mount (such as a newsstand that mounts it read-only) who cannot reach
// MySQL. Stored paths have exactly one extension, so no stored file ends
// in the sidecar suffix.
//
// The root must hold the marker file .telegram-download-golang-root: a
// missing marker means the mount is missing, and the store refuses to
// start rather than fill the directory under it. The marker carries a
// random root ID, which the caller compares with the one recorded in MySQL
// (service.VerifyStorageRoot), so another storage mounted in its place is
// refused too.
package filestore

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

const (
	// MarkerName is the file that proves the root is the intended mount.
	MarkerName = ".telegram-download-golang-root"
	// tmpDir holds temporary files, on the same mount as the final ones so
	// the rename is atomic.
	tmpDir = ".tmp"
	// tempPrefix starts every temporary file this service creates; stale
	// temp cleanup removes nothing else.
	tempPrefix = "telegram-download-golang-"

	dirMode  fs.FileMode = 0o750
	fileMode fs.FileMode = 0o640

	// MetaSuffix ends the name of a stored file's sidecar.
	MetaSuffix = ".meta.json"
	// metaVersion is the sidecar format's version.
	metaVersion = 1
	// maxMetaName bounds the original name in a sidecar, in runes.
	maxMetaName = 1024
)

// fileMeta is the content of a sidecar. Its fields are a contract with
// readers outside this service: add fields, never rename or remove one.
type fileMeta struct {
	Version int `json:"version"`
	// OriginalFileName is the untrusted name from Telegram.
	OriginalFileName string `json:"original_file_name"`
}

// markerText starts a marker created by -storage-init-root; a line
// markerIDPrefix + the root ID follows.
const (
	markerText     = "This directory is the storage root of telegram-download-golang. Do not delete this file.\n"
	markerIDPrefix = "root-id: "
	// maxMarkerBytes bounds how much of a marker is read.
	maxMarkerBytes = 4096
)

// rootIDRe is the shape of a root ID: 16 random bytes in hex.
var rootIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// tempRe matches the temporary files this service creates: downloads and
// writability probes.
var tempRe = regexp.MustCompile(`^` + regexp.QuoteMeta(tempPrefix) + `(?:probe-)?[0-9a-f]{16}\.part$`)

// Errors of Open and of path checks.
var (
	// ErrRootMissing means the storage root does not exist or is not a
	// directory.
	ErrRootMissing = errors.New("storage root is missing")
	// ErrNotInitialized means the root lacks the marker file.
	ErrNotInitialized = errors.New("storage root has no " + MarkerName + " marker file")
	// ErrNotWritable means the service cannot create files in the root.
	ErrNotWritable = errors.New("storage root is not writable")
	// ErrInvalidPath means a stored path does not have the shape this
	// store builds. It is service.ErrInvalidStoredPath.
	ErrInvalidPath = service.ErrInvalidStoredPath
	// ErrRootNotEmpty means -storage-init-root was given a root that
	// holds more than the marker.
	ErrRootNotEmpty = errors.New("storage root is not empty")
)

// UsageFunc measures the file system holding dir, an open directory.
type UsageFunc func(dir *os.File) (service.DiskUsage, error)

// Config configures Open.
type Config struct {
	// Root is the absolute path of the storage root.
	Root string
	// InitRoot creates the marker file, with a new root ID, when it is
	// missing. Use it once, on the first start with a freshly mounted,
	// empty root: with it, Open refuses a root that holds anything but
	// the marker and an empty .tmp directory.
	InitRoot bool
	// MaxFileBytes is the largest file stored.
	MaxFileBytes int64
	// MinFreeBytes is left available on the file system after each file.
	MinFreeBytes int64
	// Usage measures the file system; nil means statfs.
	Usage UsageFunc
	// Log receives startup events; nil discards them.
	Log *slog.Logger
}

// Store is the file store. It is safe for concurrent use.
type Store struct {
	root    *os.Root
	rootID  string
	maxFile int64
	minFree int64
	usage   UsageFunc
	log     *slog.Logger
}

var _ service.FileStore = (*Store)(nil)

// Open checks the root and returns a store on it. It fails when the root
// is missing or not a directory, lacks the marker (unless InitRoot creates
// it), or is not writable. It removes nothing: call CleanStaleTemps once
// the single-instance lock is held.
func Open(cfg Config) (_ *Store, err error) {
	switch {
	case !filepath.IsAbs(cfg.Root):
		return nil, fmt.Errorf("storage root %q must be an absolute path", cfg.Root)
	case cfg.MaxFileBytes <= 0:
		return nil, errors.New("storage: maximum file bytes must be positive")
	case cfg.MinFreeBytes < 0:
		return nil, errors.New("storage: minimum free bytes cannot be negative")
	}
	if cfg.Usage == nil {
		cfg.Usage = statfsUsage
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	fi, err := os.Stat(cfg.Root)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("%w: %s does not exist; mount the storage there", ErrRootMissing, cfg.Root)
	case err != nil:
		return nil, fmt.Errorf("%w: %w", ErrRootMissing, err)
	case !fi.IsDir():
		return nil, fmt.Errorf("%w: %s is not a directory", ErrRootMissing, cfg.Root)
	}
	root, err := os.OpenRoot(cfg.Root)
	if err != nil {
		return nil, fmt.Errorf("opening the storage root: %w", err)
	}
	defer func() {
		if err != nil {
			_ = root.Close()
		}
	}()
	s := &Store{root: root, maxFile: cfg.MaxFileBytes, minFree: cfg.MinFreeBytes, usage: cfg.Usage, log: cfg.Log}
	if cfg.InitRoot {
		if err := s.checkEmpty(cfg.Root); err != nil {
			return nil, err
		}
	}
	if s.rootID, err = s.checkMarker(cfg.Root, cfg.InitRoot); err != nil {
		return nil, err
	}
	if err := s.ensureDir(tmpDir); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotWritable, err)
	}
	if err := s.probe(); err != nil {
		return nil, fmt.Errorf("%w: %w (the mount must be writable by this process's user)", ErrNotWritable, err)
	}
	return s, nil
}

// Close releases the root.
func (s *Store) Close() error { return s.root.Close() }

// RootID returns the root ID from the marker file.
func (s *Store) RootID() string { return s.rootID }

// checkEmpty refuses a root that holds anything but the marker and an
// empty .tmp directory (what an interrupted first start leaves).
func (s *Store) checkEmpty(path string) error {
	entries, err := s.readDir(".")
	if err != nil {
		return fmt.Errorf("listing the storage root: %w", err)
	}
	others := 0
	for _, e := range entries {
		switch {
		case e.Name() == MarkerName:
		case e.Name() == tmpDir && e.IsDir():
			inner, err := s.readDir(tmpDir)
			if err != nil {
				return fmt.Errorf("listing %s: %w", tmpDir, err)
			}
			others += len(inner)
		default:
			others++
		}
	}
	if others > 0 {
		return fmt.Errorf("%w: -storage-init-root needs an empty storage, but %s holds %d other entries; turn -storage-init-root off to use this storage",
			ErrRootNotEmpty, path, others)
	}
	return nil
}

func (s *Store) readDir(name string) ([]fs.DirEntry, error) {
	d, err := s.root.Open(name)
	if err != nil {
		return nil, err
	}
	entries, err := d.ReadDir(-1)
	return entries, errors.Join(err, d.Close())
}

// checkMarker requires the marker and returns its root ID, creating it
// with a new ID when init is set.
func (s *Store) checkMarker(path string, init bool) (string, error) {
	fi, err := s.root.Lstat(MarkerName)
	switch {
	case err == nil && fi.Mode().IsRegular():
		return s.readMarker(path)
	case err == nil:
		return "", fmt.Errorf("%w: %s in %s is not a regular file", ErrNotInitialized, MarkerName, path)
	case !errors.Is(err, fs.ErrNotExist):
		return "", fmt.Errorf("checking the storage marker: %w", err)
	case !init:
		return "", fmt.Errorf("%w: %s is not the mounted storage, or was never initialized; mount it, or start once with -storage-init-root on a new, empty storage", ErrNotInitialized, path)
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generating the storage root ID: %w", err)
	}
	id := hex.EncodeToString(b[:])
	f, err := s.root.OpenFile(MarkerName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		return "", fmt.Errorf("%w: creating the marker: %w", ErrNotWritable, err)
	}
	_, err = f.WriteString(markerText + markerIDPrefix + id + "\n")
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err == nil {
		err = s.syncDir(".")
	}
	if err != nil {
		return "", fmt.Errorf("%w: writing the marker: %w", ErrNotWritable, err)
	}
	s.log.Warn("Created the storage marker file; disable -storage-init-root now, so an unmounted storage is refused", "root", path, "root_id", id)
	return id, nil
}

// readMarker returns the root ID of an existing marker.
func (s *Store) readMarker(path string) (string, error) {
	f, err := s.root.Open(MarkerName)
	if err != nil {
		return "", fmt.Errorf("reading the storage marker: %w", err)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxMarkerBytes))
	err = errors.Join(err, f.Close())
	if err != nil {
		return "", fmt.Errorf("reading the storage marker: %w", err)
	}
	for line := range strings.Lines(string(b)) {
		if id, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), markerIDPrefix); ok && rootIDRe.MatchString(id) {
			return id, nil
		}
	}
	return "", fmt.Errorf("%w: the marker in %s has no root ID; it predates root IDs or is damaged. On a new, empty storage, delete it and start once with -storage-init-root",
		ErrNotInitialized, path)
}

// ensureDir creates a directory in the root if missing, and refuses a
// symlink or a non-directory in its place.
func (s *Store) ensureDir(name string) error {
	if err := s.root.Mkdir(name, dirMode); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("creating %s: %w", name, err)
	}
	fi, err := s.root.Lstat(name)
	if err != nil {
		return fmt.Errorf("checking %s: %w", name, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", name)
	}
	return nil
}

// probe creates, writes and removes a temporary file.
func (s *Store) probe() error {
	name, err := tempName("probe-")
	if err != nil {
		return err
	}
	f, err := s.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		return err
	}
	_, err = f.Write([]byte{0})
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close(), s.root.Remove(name))
	return err
}

// tempName returns a fresh temporary file path under tmpDir.
func tempName(kind string) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("naming a temporary file: %w", err)
	}
	return tmpDir + "/" + tempPrefix + kind + hex.EncodeToString(b[:]) + ".part", nil
}

// Save implements service.FileStore.
func (s *Store) Save(ctx context.Context, spec service.FileSpec, fill service.FillFunc) (_ service.StoredFile, err error) {
	switch {
	case spec.Size <= 0:
		return service.StoredFile{}, fmt.Errorf("storing a file of %d bytes: size must be positive", spec.Size)
	case spec.Size > s.maxFile:
		return service.StoredFile{}, &service.FileTooLargeError{Size: spec.Size, Max: s.maxFile}
	}
	final, err := FinalPath(spec.ChannelID, spec.MessageID, spec.DocumentID, spec.MimeType, spec.OriginalName)
	if err != nil {
		return service.StoredFile{}, err
	}
	u, err := s.Usage(ctx)
	if err != nil {
		return service.StoredFile{}, err
	}
	if u.AvailableBytes-spec.Size < s.minFree {
		return service.StoredFile{}, &service.NoSpaceError{Usage: u, Need: spec.Size}
	}
	dir := strconv.FormatInt(spec.ChannelID, 10)
	if err := s.ensureDir(dir); err != nil {
		return service.StoredFile{}, err
	}

	tmp, err := tempName("")
	if err != nil {
		return service.StoredFile{}, err
	}
	f, err := s.root.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		return service.StoredFile{}, fmt.Errorf("creating a temporary file: %w", err)
	}
	closed, renamed := false, false
	defer func() {
		if !closed {
			_ = f.Close()
		}
		if !renamed {
			if rmErr := s.root.Remove(tmp); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
				err = errors.Join(err, fmt.Errorf("removing the temporary file: %w", rmErr))
			}
		}
	}()

	if err := fill(ctx, &boundedWriterAt{w: f, limit: spec.Size}); err != nil {
		return service.StoredFile{}, err
	}
	if err := ctx.Err(); err != nil {
		return service.StoredFile{}, err
	}
	if err := f.Sync(); err != nil {
		return service.StoredFile{}, fmt.Errorf("syncing the temporary file: %w", err)
	}
	fi, err := f.Stat()
	if err != nil {
		return service.StoredFile{}, fmt.Errorf("checking the temporary file: %w", err)
	}
	if fi.Size() != spec.Size {
		return service.StoredFile{}, &service.SizeMismatchError{Written: fi.Size(), Want: spec.Size}
	}
	// Hash what is on disk, streaming it back through SHA-256: parallel
	// downloads write out of order, and this also checks what was synced.
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(f, 0, spec.Size)); err != nil {
		return service.StoredFile{}, fmt.Errorf("hashing the temporary file: %w", err)
	}
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	if spec.SHA256 != nil && !bytes.Equal(spec.SHA256, sum[:]) {
		return service.StoredFile{}, service.ErrContentHashMismatch
	}
	closed = true
	if err := f.Close(); err != nil {
		return service.StoredFile{}, fmt.Errorf("closing the temporary file: %w", err)
	}
	// The sidecar goes first, so a reader that sees the file sees its name.
	if err := s.writeMeta(final, spec.OriginalName); err != nil {
		return service.StoredFile{}, err
	}
	if err := s.root.Rename(tmp, final); err != nil {
		err = fmt.Errorf("renaming into place: %w", err)
		return service.StoredFile{}, errors.Join(err, s.removeMeta(final))
	}
	renamed = true
	if err := s.syncDir(dir); err != nil {
		return service.StoredFile{}, err
	}
	return service.StoredFile{Path: final, SHA256: sum, Size: spec.Size}, nil
}

// syncDir fsyncs a directory of the root, making a rename in it durable.
func (s *Store) syncDir(name string) error {
	d, err := s.root.Open(name)
	if err != nil {
		return fmt.Errorf("opening directory for sync: %w", err)
	}
	err = d.Sync()
	return errors.Join(err, d.Close())
}

// Delete implements service.FileStore. It only removes a regular file at a
// path FinalPath can build, and its sidecar.
func (s *Store) Delete(_ context.Context, path string) error {
	if err := checkStoredPath(path); err != nil {
		return err
	}
	fi, err := s.root.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return s.removeMeta(path)
	case err != nil:
		return fmt.Errorf("checking a stored file: %w", err)
	case !fi.Mode().IsRegular():
		return fmt.Errorf("%w: not a regular file", ErrInvalidPath)
	}
	if err := s.removeMeta(path); err != nil {
		return err
	}
	if err := s.root.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("deleting a stored file: %w", err)
	}
	return nil
}

// DeleteFinal implements service.FileStore.
func (s *Store) DeleteFinal(ctx context.Context, spec service.FileSpec) error {
	final, err := FinalPath(spec.ChannelID, spec.MessageID, spec.DocumentID, spec.MimeType, spec.OriginalName)
	if err != nil {
		return err
	}
	return s.Delete(ctx, final)
}

// EnsureMeta implements service.RetentionStore: it writes the sidecar of a
// stored file that lacks one, as for files stored before sidecars existed,
// and reports whether it wrote one.
func (s *Store) EnsureMeta(_ context.Context, path, originalName string) (bool, error) {
	if err := checkStoredPath(path); err != nil {
		return false, err
	}
	_, err := s.root.Lstat(path + MetaSuffix)
	switch {
	case err == nil:
		return false, nil
	case !errors.Is(err, fs.ErrNotExist):
		return false, fmt.Errorf("checking a sidecar: %w", err)
	}
	if err := s.writeMeta(path, originalName); err != nil {
		return false, err
	}
	dir, _, _ := strings.Cut(path, "/")
	if err := s.syncDir(dir); err != nil {
		return false, err
	}
	return true, nil
}

// metaBytes encodes a sidecar. The name is untrusted: invalid UTF-8 is
// replaced and the length bounded; JSON escapes the rest.
func metaBytes(originalName string) ([]byte, error) {
	name := strings.ToValidUTF8(originalName, "\uFFFD")
	if r := []rune(name); len(r) > maxMetaName {
		name = string(r[:maxMetaName])
	}
	b, err := json.Marshal(fileMeta{Version: metaVersion, OriginalFileName: name})
	if err != nil {
		return nil, fmt.Errorf("encoding a sidecar: %w", err)
	}
	return append(b, '\n'), nil
}

// writeMeta writes the sidecar of the stored file at final atomically:
// a temporary file under .tmp/, fsynced, renamed into place. The caller
// syncs the directory.
func (s *Store) writeMeta(final, originalName string) error {
	b, err := metaBytes(originalName)
	if err != nil {
		return err
	}
	tmp, err := tempName("")
	if err != nil {
		return err
	}
	f, err := s.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		return fmt.Errorf("creating a temporary sidecar: %w", err)
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err == nil {
		err = s.root.Rename(tmp, final+MetaSuffix)
	}
	if err != nil {
		if rmErr := s.root.Remove(tmp); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
			err = errors.Join(err, rmErr)
		}
		return fmt.Errorf("writing a sidecar: %w", err)
	}
	return nil
}

// removeMeta removes the sidecar of a stored path, if any. Anything but a
// regular file there was not written by this store and is refused.
func (s *Store) removeMeta(path string) error {
	name := path + MetaSuffix
	fi, err := s.root.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("checking a sidecar: %w", err)
	case !fi.Mode().IsRegular():
		return fmt.Errorf("%w: the sidecar is not a regular file", ErrInvalidPath)
	}
	if err := s.root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("deleting a sidecar: %w", err)
	}
	return nil
}

// Exists implements service.FileStore.
func (s *Store) Exists(_ context.Context, path string) (bool, error) {
	if err := checkStoredPath(path); err != nil {
		return false, err
	}
	fi, err := s.root.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("checking a stored file: %w", err)
	case !fi.Mode().IsRegular():
		return false, fmt.Errorf("%w: not a regular file", ErrInvalidPath)
	}
	return true, nil
}

// CleanStaleTemps implements service.FileStore. It removes only regular
// files in .tmp/ whose names this service generates; with the instance
// lock held, none of them can be in use.
func (s *Store) CleanStaleTemps(_ context.Context) (int, error) {
	entries, err := s.readDir(tmpDir)
	if err != nil {
		return 0, fmt.Errorf("listing %s: %w", tmpDir, err)
	}
	n := 0
	for _, e := range entries {
		if !e.Type().IsRegular() || !tempRe.MatchString(e.Name()) {
			continue
		}
		if err := s.root.Remove(tmpDir + "/" + e.Name()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return n, fmt.Errorf("removing a stale temporary file: %w", err)
		}
		n++
	}
	return n, nil
}

// Usage implements service.FileStore.
func (s *Store) Usage(_ context.Context) (service.DiskUsage, error) {
	d, err := s.root.Open(".")
	if err != nil {
		return service.DiskUsage{}, fmt.Errorf("opening the storage root: %w", err)
	}
	defer func() { _ = d.Close() }()
	u, err := s.usage(d)
	if err != nil {
		return service.DiskUsage{}, fmt.Errorf("measuring storage usage: %w", err)
	}
	return u, nil
}

// errOverflow means a write would end past the expected size.
var errOverflow = errors.New("write past the expected file size")

// boundedWriterAt fails any write that would end past limit, so a server
// cannot make the file grow beyond the document size.
type boundedWriterAt struct {
	w     io.WriterAt
	limit int64
}

func (b *boundedWriterAt) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 || off > b.limit || int64(len(p)) > b.limit-off {
		return 0, fmt.Errorf("%w: offset %d + %d bytes > %d", errOverflow, off, len(p), b.limit)
	}
	return b.w.WriteAt(p, off)
}
