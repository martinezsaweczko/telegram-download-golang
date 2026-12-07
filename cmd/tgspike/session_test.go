package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gotd/td/session"
)

func TestFileSessionRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "dir", "s.session")
	s, err := newFileSession(path)
	if err != nil {
		t.Fatalf("newFileSession: %v", err)
	}
	assertMode(t, filepath.Dir(path), sessionDirMode)
	if s.exists() {
		t.Fatal("exists before store")
	}

	ctx := context.Background()
	if _, err := s.LoadSession(ctx); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("LoadSession on empty = %v, want session.ErrNotFound", err)
	}
	for _, data := range []string{"first", "second, longer"} {
		if err := s.StoreSession(ctx, []byte(data)); err != nil {
			t.Fatalf("StoreSession: %v", err)
		}
		got, err := s.LoadSession(ctx)
		if err != nil {
			t.Fatalf("LoadSession: %v", err)
		}
		assertEqual(t, string(got), data)
		assertMode(t, path, sessionFileMode)
	}
	if !s.exists() {
		t.Error("exists after store = false")
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("directory has %d entries, want only the session (no temp files left)", len(entries))
	}
}

func TestNewFileSession(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(t *testing.T, dir string) string // returns the session path
		wantErr string
		check   func(t *testing.T, path string)
	}{
		{
			name: "existing private dir",
			setup: func(_ *testing.T, dir string) string {
				return filepath.Join(dir, "s.session")
			},
		},
		{
			name: "shared dir refused",
			setup: func(t *testing.T, dir string) string {
				d := filepath.Join(dir, "shared")
				if err := os.Mkdir(d, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(d, 0o755); err != nil {
					t.Fatal(err)
				}
				return filepath.Join(d, "s.session")
			},
			wantErr: "private directory",
		},
		{
			name: "loose file tightened",
			setup: func(t *testing.T, dir string) string {
				p := filepath.Join(dir, "s.session")
				if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(p, 0o644); err != nil {
					t.Fatal(err)
				}
				return p
			},
			check: func(t *testing.T, path string) { assertMode(t, path, sessionFileMode) },
		},
		{
			name: "session is a directory",
			setup: func(t *testing.T, dir string) string {
				p := filepath.Join(dir, "s.session")
				if err := os.Mkdir(p, 0o700); err != nil {
					t.Fatal(err)
				}
				return p
			},
			wantErr: "not a regular file",
		},
		{
			name: "session is a symlink",
			setup: func(t *testing.T, dir string) string {
				p := filepath.Join(dir, "s.session")
				if err := os.Symlink(filepath.Join(dir, "elsewhere"), p); err != nil {
					t.Fatal(err)
				}
				return p
			},
			wantErr: "not a regular file",
		},
		{
			name: "parent is a file",
			setup: func(t *testing.T, dir string) string {
				p := filepath.Join(dir, "file")
				if err := os.WriteFile(p, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				return filepath.Join(p, "s.session")
			},
			wantErr: "not a directory",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			path := tt.setup(t, dir)
			s, err := newFileSession(path)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.check != nil {
				tt.check(t, path)
			}
			assertEqual(t, s.tightened, tt.name == "loose file tightened")
		})
	}
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := fi.Mode().Perm(); got != want {
		t.Errorf("mode of %s = %v, want %v", path, got, want)
	}
}
