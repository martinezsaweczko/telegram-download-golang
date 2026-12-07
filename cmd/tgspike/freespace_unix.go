//go:build unix

package main

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// freeBytes returns the bytes available to unprivileged users in dir.
func freeBytes(dir string) (free int64, known bool, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, false, fmt.Errorf("checking free space: %w", err)
	}
	return int64(st.Bavail) * int64(st.Bsize), true, nil //nolint:gosec,unconvert // Field types differ per platform; values fit in int64.
}
