package config

import (
	"errors"
	"fmt"
	"path/filepath"
)

// Storage and download defaults.
const (
	// DefaultStorageRoot is where the storage (the CephFS mount) is
	// mounted.
	DefaultStorageRoot = "/data/downloads"
	// DefaultStorageMaxFileBytes is 2 GiB, a little above the 2000 MiB a
	// Telegram account without Premium can upload. Larger documents are
	// marked failed with reason too_large.
	DefaultStorageMaxFileBytes int64 = 2 << 30
	// DefaultStorageMinFreeBytes (1 GiB) is always left available on the
	// file system.
	DefaultStorageMinFreeBytes int64 = 1 << 30
	// DefaultStorageEvictThresholdPercent is the usage above which the
	// oldest downloads are evicted.
	DefaultStorageEvictThresholdPercent = 90
	// DefaultDownloadThreads is the number of parallel part requests per
	// download.
	DefaultDownloadThreads = 2
	// MaxDownloadThreads caps it.
	MaxDownloadThreads = 4
	// DefaultDownloadMaxAttempts is how many tries a document gets.
	DefaultDownloadMaxAttempts = 5
	// maxDownloadMaxAttempts keeps retries bounded.
	maxDownloadMaxAttempts = 100
	// DefaultStorageEvictMaxFilesPerRun bounds the files one eviction run
	// deletes.
	DefaultStorageEvictMaxFilesPerRun = 1000
	// DefaultStorageReconcileMaxMissingPercent is the share of done
	// documents whose file may be missing at startup before it is refused.
	DefaultStorageReconcileMaxMissingPercent = 20
	// DefaultStorageReconcileMinMissing is how many missing files are
	// always accepted at startup.
	DefaultStorageReconcileMinMissing = 10
	// DefaultDownloadBreakerFailures is how many consecutive failures
	// pause the download worker.
	DefaultDownloadBreakerFailures = 5
	// maxDownloadBreakerFailures keeps the breaker meaningful.
	maxDownloadBreakerFailures = 1000
)

// StorageConfig configures the file storage and retention.
type StorageConfig struct {
	// Root is the absolute path of the storage root.
	Root string
	// InitRoot creates the root's marker file when missing.
	InitRoot bool
	// MaxFileBytes is the largest document stored.
	MaxFileBytes int64
	// MinFreeBytes is always left available.
	MinFreeBytes int64
	// EvictThresholdPercent is the usage, in percent, above which the
	// oldest downloads are evicted (1 to 99).
	EvictThresholdPercent int
	// CapacityBytes, when positive, is the storage's own capacity: usage
	// is then the smaller of statfs and the size of the done documents.
	// Zero uses statfs alone.
	CapacityBytes int64
	// EvictMaxBytesPerRun bounds the bytes one eviction run deletes; zero
	// means 10% of the capacity.
	EvictMaxBytesPerRun int64
	// EvictMaxFilesPerRun bounds the files one eviction run deletes.
	EvictMaxFilesPerRun int
	// ReconcileMaxMissingPercent is the share (1 to 100) of done documents
	// whose file may be missing at startup.
	ReconcileMaxMissingPercent int
	// ReconcileMinMissing is how many missing files are always accepted:
	// startup is refused only above both limits.
	ReconcileMinMissing int
	// AllowMassReconcile marks missing files evicted whatever their share.
	AllowMassReconcile bool
}

// DownloadConfig configures the download worker.
type DownloadConfig struct {
	// Threads is the number of parallel part requests per download.
	Threads int
	// MaxAttempts is how many tries a document gets.
	MaxAttempts int
	// BreakerFailures is how many consecutive failures pause the worker.
	BreakerFailures int
}

func (s *StorageConfig) validate() error {
	var errs []error
	if s.Root == "" || !filepath.IsAbs(s.Root) || filepath.Clean(s.Root) != s.Root || s.Root == "/" {
		errs = append(errs, errors.New("storage root must be a clean absolute path other than /"))
	}
	if s.MaxFileBytes <= 0 {
		errs = append(errs, errors.New("storage max file bytes must be positive"))
	}
	if s.MinFreeBytes < 0 {
		errs = append(errs, errors.New("storage min free bytes cannot be negative"))
	}
	if s.EvictThresholdPercent < 1 || s.EvictThresholdPercent > 99 {
		errs = append(errs, errors.New("storage evict threshold percent must be between 1 and 99"))
	}
	if s.CapacityBytes < 0 {
		errs = append(errs, errors.New("storage capacity bytes cannot be negative"))
	}
	if s.EvictMaxBytesPerRun < 0 {
		errs = append(errs, errors.New("storage evict max bytes per run cannot be negative"))
	}
	if s.EvictMaxFilesPerRun < 1 {
		errs = append(errs, errors.New("storage evict max files per run must be positive"))
	}
	if s.ReconcileMinMissing < 1 {
		errs = append(errs, errors.New("storage reconcile min missing must be positive"))
	}
	if s.ReconcileMaxMissingPercent < 1 || s.ReconcileMaxMissingPercent > 100 {
		errs = append(errs, errors.New("storage reconcile max missing percent must be between 1 and 100"))
	}
	return errors.Join(errs...)
}

func (d *DownloadConfig) validate() error {
	var errs []error
	if d.Threads < 1 || d.Threads > MaxDownloadThreads {
		errs = append(errs, fmt.Errorf("download threads must be between 1 and %d", MaxDownloadThreads))
	}
	if d.MaxAttempts < 1 || d.MaxAttempts > maxDownloadMaxAttempts {
		errs = append(errs, fmt.Errorf("download max attempts must be between 1 and %d", maxDownloadMaxAttempts))
	}
	if d.BreakerFailures < 1 || d.BreakerFailures > maxDownloadBreakerFailures {
		errs = append(errs, fmt.Errorf("download breaker failures must be between 1 and %d", maxDownloadBreakerFailures))
	}
	return errors.Join(errs...)
}
