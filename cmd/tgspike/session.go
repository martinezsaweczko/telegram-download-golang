package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sync"

	"github.com/gotd/td/session"
)

const (
	sessionDirMode  fs.FileMode = 0o700
	sessionFileMode fs.FileMode = 0o600
)

// fileSession implements session.Storage over one file in a private
// directory. gotd's session.FileStorage writes with os.WriteFile(0600), which
// neither fixes the mode of an existing file nor writes atomically, so this
// type writes a temporary file, fsyncs it and renames it into place.
//
// Errors carry only paths, never session bytes.
type fileSession struct {
	dir  string
	name string
	mu   sync.Mutex
	// tightened is set when an existing session file had a mode other than
	// 0600 and was changed.
	tightened bool
}

var _ session.Storage = (*fileSession)(nil)

// newFileSession prepares the directory of path. A missing directory is
// created with mode 0700; an existing one must not be accessible by group or
// others, so a session never lands in a shared directory. An existing session
// file is tightened to 0600.
func newFileSession(path string) (*fileSession, error) {
	dir, name := filepath.Split(filepath.Clean(path))
	if dir == "" {
		dir = "."
	}
	if name == "" || name == "." || name == ".." {
		return nil, fmt.Errorf("session path %q is not a file", path)
	}
	info, err := os.Stat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.MkdirAll(dir, sessionDirMode); err != nil {
			return nil, fmt.Errorf("creating session directory: %w", err)
		}
		// MkdirAll applies the umask; set the mode explicitly.
		if err := os.Chmod(dir, sessionDirMode); err != nil {
			return nil, fmt.Errorf("setting session directory mode: %w", err)
		}
	case err != nil:
		return nil, fmt.Errorf("checking session directory: %w", err)
	case !info.IsDir():
		return nil, fmt.Errorf("session directory %q is not a directory", dir)
	case info.Mode().Perm()&0o077 != 0:
		return nil, fmt.Errorf("session directory %q has mode %v; use a private directory (chmod 700 or a new path)", dir, info.Mode().Perm())
	}

	s := &fileSession{dir: dir, name: name}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("opening session directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	fi, err := root.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("checking session file: %w", err)
	case !fi.Mode().IsRegular():
		return nil, fmt.Errorf("session file %q is not a regular file", path)
	case fi.Mode().Perm() != sessionFileMode:
		if err := root.Chmod(name, sessionFileMode); err != nil {
			return nil, fmt.Errorf("setting session file mode: %w", err)
		}
		s.tightened = true
	}
	return s, nil
}

// tempPattern matches the temporary files StoreSession creates.
func (s *fileSession) tempPattern() *regexp.Regexp {
	return regexp.MustCompile(`^\.` + regexp.QuoteMeta(s.name) + `\.[0-9a-f]{16}\.tmp$`)
}

// exists reports whether a session file is present.
func (s *fileSession) exists() bool {
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	_, err = root.Lstat(s.name)
	return err == nil
}

// LoadSession implements session.Storage.
func (s *fileSession) LoadSession(_ context.Context) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return nil, fmt.Errorf("opening session directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	data, err := root.ReadFile(s.name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, session.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("reading session file: %w", err)
	}
	return data, nil
}

// StoreSession implements session.Storage.
func (s *fileSession) StoreSession(_ context.Context, data []byte) (err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return fmt.Errorf("opening session directory: %w", err)
	}
	defer func() { _ = root.Close() }()

	tmp, err := tempName("." + s.name)
	if err != nil {
		return err
	}
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, sessionFileMode)
	if err != nil {
		return fmt.Errorf("creating temporary session file: %w", err)
	}
	renamed := false
	defer func() {
		if !renamed {
			_ = f.Close()
			if rmErr := root.Remove(tmp); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
				err = errors.Join(err, fmt.Errorf("removing temporary session file: %w", rmErr))
			}
		}
	}()
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("writing session file: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("syncing session file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("closing session file: %w", err)
	}
	if err := root.Rename(tmp, s.name); err != nil {
		return fmt.Errorf("renaming session file: %w", err)
	}
	renamed = true
	return syncDir(root)
}

// tempName returns prefix plus a random suffix and ".tmp".
func tempName(prefix string) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generating temporary name: %w", err)
	}
	return prefix + "." + hex.EncodeToString(b[:]) + ".tmp", nil
}

// syncDir fsyncs the directory of root so a rename survives a crash.
func syncDir(root *os.Root) error {
	d, err := root.Open(".")
	if err != nil {
		return fmt.Errorf("opening directory to sync: %w", err)
	}
	defer func() { _ = d.Close() }()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("syncing directory: %w", err)
	}
	return nil
}
