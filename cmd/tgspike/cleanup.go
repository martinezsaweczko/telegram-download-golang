package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
)

// removeStaleTemps removes regular files in dir whose names match re, i.e.
// temporary files this tool left behind after a crash. A missing dir is not
// an error. It returns the number of files removed.
func removeStaleTemps(dir string, re *regexp.Regexp) (int, error) {
	root, err := os.OpenRoot(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("opening %q: %w", dir, err)
	}
	defer func() { _ = root.Close() }()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return 0, fmt.Errorf("listing %q: %w", dir, err)
	}
	removed := 0
	for _, e := range entries {
		if !e.Type().IsRegular() || !re.MatchString(e.Name()) {
			continue
		}
		if err := root.Remove(e.Name()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return removed, fmt.Errorf("removing stale temporary file: %w", err)
		}
		removed++
	}
	return removed, nil
}
