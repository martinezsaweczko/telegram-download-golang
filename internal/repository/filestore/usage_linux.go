//go:build linux

package filestore

import (
	"fmt"
	"math"
	"os"

	"golang.org/x/sys/unix"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// statfsUsage measures the file system of dir with fstatfs, as df does:
// used is total minus free blocks, available is what unprivileged users
// may still use. On CephFS with a quota on the directory, statfs reports
// the quota.
func statfsUsage(dir *os.File) (service.DiskUsage, error) {
	var st unix.Statfs_t
	if err := unix.Fstatfs(int(dir.Fd()), &st); err != nil { //nolint:gosec // A file descriptor fits in int.
		return service.DiskUsage{}, fmt.Errorf("statfs: %w", err)
	}
	unit := uint64(st.Frsize) //nolint:gosec // The fragment size is positive.
	if unit == 0 {
		unit = uint64(st.Bsize) //nolint:gosec // The block size is positive.
	}
	var used uint64
	if st.Blocks > st.Bfree {
		used = st.Blocks - st.Bfree
	}
	return service.DiskUsage{
		UsedBytes:      clampBytes(used, unit),
		AvailableBytes: clampBytes(st.Bavail, unit),
	}, nil
}

// clampBytes returns blocks*unit, capped at math.MaxInt64.
func clampBytes(blocks, unit uint64) int64 {
	if unit != 0 && blocks > math.MaxInt64/unit {
		return math.MaxInt64
	}
	return int64(blocks * unit) //nolint:gosec // Bounded above.
}
