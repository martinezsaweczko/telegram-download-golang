package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
)

// Retention defaults.
const (
	// DefaultEvictBatch is how many done documents one query lists.
	DefaultEvictBatch = 50
	// DefaultEvictMaxPercentPerRun is the share of the capacity one
	// eviction run may delete when no byte limit is configured.
	DefaultEvictMaxPercentPerRun = 10
	// DefaultEvictMaxFilesPerRun is how many files one eviction run may
	// delete when no limit is configured.
	DefaultEvictMaxFilesPerRun = 1000
	// DefaultReconcileMaxMissingPercent is the share of done documents
	// whose file may be missing before Reconcile refuses to mark them.
	DefaultReconcileMaxMissingPercent = 20
	// DefaultReconcileMinMissing is how many done documents may always
	// lack their file, whatever their share, so a file lost to a crash
	// never blocks a small storage.
	DefaultReconcileMinMissing = 10
)

// ErrTooLarge means a document can never be stored: it is above the maximum
// file size, or larger than the space the eviction threshold allows on an
// empty mount.
var ErrTooLarge = errors.New("document too large for the storage")

// NoSpaceError means eviction could not make room: nothing evictable is
// left and usage is still above the threshold.
type NoSpaceError struct {
	Usage DiskUsage
	// Need is the size of the document that did not fit; zero after a
	// download.
	Need int64
}

func (e *NoSpaceError) Error() string {
	return fmt.Sprintf("storage full: %d%% used (%d bytes used, %d available), %d bytes needed, nothing left to evict",
		e.Usage.UsedPercent(), e.Usage.UsedBytes, e.Usage.AvailableBytes, e.Need)
}

// ErrMassReconcile means Reconcile found too many done documents without
// their file, which points at a wrong or damaged mount rather than a crash.
var ErrMassReconcile = errors.New("too many stored files are missing")

// RetentionStore is the part of the file store retention needs.
type RetentionStore interface {
	Usage(ctx context.Context) (DiskUsage, error)
	Delete(ctx context.Context, path string) error
	Exists(ctx context.Context, path string) (bool, error)
	// EnsureMeta writes the sidecar of a stored file that lacks one and
	// reports whether it wrote one.
	EnsureMeta(ctx context.Context, path, originalName string) (bool, error)
}

// RetentionDocuments is the part of the document queue retention needs.
type RetentionDocuments interface {
	ListOldestDone(ctx context.Context, limit int, exclude int64) ([]StoredDocument, error)
	ListDoneAfter(ctx context.Context, afterID int64, limit int) ([]StoredDocument, error)
	MarkEvicted(ctx context.Context, id int64) error
	FailDone(ctx context.Context, id int64, reason FailReason) error
	SumDoneBytes(ctx context.Context) (int64, error)
}

// RetentionConfig configures NewRetention.
type RetentionConfig struct {
	Store     RetentionStore
	Documents RetentionDocuments
	// ThresholdPercent is the usage, in percent of the capacity, above
	// which the oldest downloads are evicted (1 to 99).
	ThresholdPercent int
	// MinFreeBytes is the space always left available.
	MinFreeBytes int64
	// MaxFileBytes is the largest document stored.
	MaxFileBytes int64
	// Batch is how many documents one query lists; zero means
	// DefaultEvictBatch.
	Batch int
	// CapacityBytes, when positive, is the capacity the threshold applies
	// to, for a storage that is a share of a larger file system. Usage is
	// then the smaller of the file system's used bytes and the size of the
	// done documents, and available space never exceeds the capacity left.
	// Zero measures the file system alone.
	CapacityBytes int64
	// MaxEvictBytesPerRun stops an eviction run once it deleted that many
	// bytes; zero means DefaultEvictMaxPercentPerRun percent of the
	// capacity. A run is a Prepare and the AfterDownload of the same
	// document.
	MaxEvictBytesPerRun int64
	// MaxEvictFilesPerRun stops an eviction run after that many files;
	// zero means DefaultEvictMaxFilesPerRun.
	MaxEvictFilesPerRun int
	// ReconcileMaxMissingPercent is the share (1 to 100) of done documents
	// whose file may be missing before Reconcile fails with
	// ErrMassReconcile; zero means DefaultReconcileMaxMissingPercent.
	ReconcileMaxMissingPercent int
	// ReconcileMinMissing is how many missing files are always accepted:
	// Reconcile refuses only above both limits. Zero means
	// DefaultReconcileMinMissing.
	ReconcileMinMissing int
	// AllowMassReconcile marks missing files evicted whatever their share.
	AllowMassReconcile bool
	// Fence is closed when the instance lock is lost: from then on nothing
	// is deleted or marked.
	Fence <-chan struct{}
	// Log receives eviction summaries: counts and bytes, never file names.
	Log *slog.Logger
	// Metrics receives each eviction; nil records nothing.
	Metrics RetentionMetrics
}

// Retention keeps the storage below its threshold by evicting the oldest
// downloaded files. It only ever deletes files referenced by a done
// document, oldest download first, and never the document it is told to
// protect.
//
// Usage is measured once per run, by Prepare; during the run, and in the
// AfterDownload of the same document, it is estimated by subtracting the
// sizes evicted and adding the size downloaded, because a file system such
// as CephFS may report freed space late, and trusting a stale statfs would
// evict more than needed. A run deletes at most a bounded number of files
// and bytes, so a wrong measure cannot empty the storage.
type Retention struct {
	store      RetentionStore
	docs       RetentionDocuments
	threshold  int64
	minFree    int64
	maxFile    int64
	batch      int
	capacity   int64
	maxBytes   int64
	maxFiles   int
	maxMissing int64
	minMissing int64
	allowMass  bool
	fence      <-chan struct{}
	log        *slog.Logger
	metrics    RetentionMetrics
}

// NewRetention validates cfg.
func NewRetention(cfg RetentionConfig) (*Retention, error) {
	switch {
	case cfg.Store == nil || cfg.Documents == nil:
		return nil, errors.New("retention: store and documents are required")
	case cfg.ThresholdPercent < 1 || cfg.ThresholdPercent > 99:
		return nil, errors.New("retention: threshold percent must be between 1 and 99")
	case cfg.MinFreeBytes < 0:
		return nil, errors.New("retention: minimum free bytes cannot be negative")
	case cfg.MaxFileBytes <= 0:
		return nil, errors.New("retention: maximum file bytes must be positive")
	case cfg.Batch < 0:
		return nil, errors.New("retention: batch cannot be negative")
	case cfg.CapacityBytes < 0 || cfg.MaxEvictBytesPerRun < 0 || cfg.MaxEvictFilesPerRun < 0:
		return nil, errors.New("retention: capacity and eviction limits cannot be negative")
	case cfg.ReconcileMinMissing < 0:
		return nil, errors.New("retention: reconcile min missing cannot be negative")
	case cfg.ReconcileMaxMissingPercent < 0 || cfg.ReconcileMaxMissingPercent > 100:
		return nil, errors.New("retention: reconcile max missing percent must be between 1 and 100")
	}
	if cfg.Batch == 0 {
		cfg.Batch = DefaultEvictBatch
	}
	if cfg.MaxEvictFilesPerRun == 0 {
		cfg.MaxEvictFilesPerRun = DefaultEvictMaxFilesPerRun
	}
	if cfg.ReconcileMinMissing == 0 {
		cfg.ReconcileMinMissing = DefaultReconcileMinMissing
	}
	if cfg.ReconcileMaxMissingPercent == 0 {
		cfg.ReconcileMaxMissingPercent = DefaultReconcileMaxMissingPercent
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.Metrics == nil {
		cfg.Metrics = NopMetrics{}
	}
	return &Retention{
		store:      cfg.Store,
		docs:       cfg.Documents,
		threshold:  int64(cfg.ThresholdPercent),
		minFree:    cfg.MinFreeBytes,
		maxFile:    cfg.MaxFileBytes,
		batch:      cfg.Batch,
		capacity:   cfg.CapacityBytes,
		maxBytes:   cfg.MaxEvictBytesPerRun,
		maxFiles:   cfg.MaxEvictFilesPerRun,
		maxMissing: int64(cfg.ReconcileMaxMissingPercent),
		minMissing: int64(cfg.ReconcileMinMissing),
		allowMass:  cfg.AllowMassReconcile,
		fence:      cfg.Fence,
		log:        cfg.Log,
		metrics:    cfg.Metrics,
	}, nil
}

// limit is the usage allowed by the threshold.
func (r *Retention) limit(u DiskUsage) int64 {
	return mulDiv(u.CapacityBytes(), r.threshold, 100)
}

// fits reports whether extra more bytes keep usage within the threshold and
// leave the minimum free space. It saturates instead of overflowing.
func (r *Retention) fits(u DiskUsage, extra int64) bool {
	return satAdd(u.UsedBytes, extra) <= r.limit(u) && satSub(u.AvailableBytes, extra) >= r.minFree
}

// tooLarge reports whether a document of size bytes can never be stored:
// above the maximum file size, or above what the threshold and the
// minimum free space allow on an otherwise empty file system.
func (r *Retention) tooLarge(u DiskUsage, size int64) bool {
	return size > r.maxFile || size > r.limit(u) || size > satSub(u.CapacityBytes(), r.minFree)
}

// measure returns the usage the threshold applies to: statfs, or with a
// configured capacity the smaller of statfs and the done documents' size,
// against that capacity.
func (r *Retention) measure(ctx context.Context) (DiskUsage, error) {
	u, err := r.store.Usage(ctx)
	if err != nil {
		return DiskUsage{}, fmt.Errorf("measuring storage usage: %w", WithClass(ClassStorageIO, err))
	}
	if r.capacity <= 0 {
		return u, nil
	}
	sum, err := r.docs.SumDoneBytes(ctx)
	if err != nil {
		return DiskUsage{}, fmt.Errorf("measuring storage usage: %w", WithClass(ClassDB, err))
	}
	used := max(min(u.UsedBytes, sum), 0)
	return DiskUsage{UsedBytes: used, AvailableBytes: max(min(u.AvailableBytes, satSub(r.capacity, used)), 0)}, nil
}

// Usage returns the usage the eviction threshold applies to: the file
// system's, or with a configured capacity the smaller of its used bytes and
// the done documents' size, against that capacity. It deletes nothing.
func (r *Retention) Usage(ctx context.Context) (DiskUsage, error) {
	return r.measure(ctx)
}

// EvictionResult summarizes an eviction run.
type EvictionResult struct {
	Evicted int
	Bytes   int64
	// Usage is the estimated usage after the run.
	Usage DiskUsage
	// maxBytes is the run's byte limit, fixed when Prepare measured.
	maxBytes int64
}

// Prepare makes room for a document of size bytes before its download. It
// returns an error matching ErrTooLarge when the document can never fit,
// and *NoSpaceError when eviction could not make room. Pass its result to
// AfterDownload.
func (r *Retention) Prepare(ctx context.Context, size int64) (EvictionResult, error) {
	if err := r.halted(ctx); err != nil {
		return EvictionResult{}, err
	}
	u, err := r.measure(ctx)
	if err != nil {
		return EvictionResult{}, err
	}
	res := EvictionResult{Usage: u, maxBytes: r.maxBytes}
	if res.maxBytes == 0 {
		res.maxBytes = max(mulDiv(u.CapacityBytes(), DefaultEvictMaxPercentPerRun, 100), 1)
	}
	if r.tooLarge(u, size) {
		return res, fmt.Errorf("%w: %d bytes, at most %d per file and %d by the threshold",
			ErrTooLarge, size, r.maxFile, min(r.limit(u), satSub(u.CapacityBytes(), r.minFree)))
	}
	res, err = r.evict(ctx, res, size, 0)
	if err != nil {
		return res, err
	}
	if !r.fits(res.Usage, size) {
		return res, &NoSpaceError{Usage: res.Usage, Need: size}
	}
	return res, nil
}

// AfterDownload evicts the oldest downloads, never protect, until usage is
// within the threshold. It continues the run of prepared, the result of
// the Prepare for the same document of size bytes: usage is not measured
// again, and the run's limits are shared. It returns *NoSpaceError when it
// could not get within the threshold.
func (r *Retention) AfterDownload(ctx context.Context, protect, size int64, prepared EvictionResult) (EvictionResult, error) {
	res := prepared
	res.Usage.UsedBytes = satAdd(res.Usage.UsedBytes, size)
	res.Usage.AvailableBytes = max(satSub(res.Usage.AvailableBytes, size), 0)
	if res.maxBytes == 0 {
		return res, errors.New("eviction after a download needs the result of Prepare")
	}
	res, err := r.evict(ctx, res, 0, protect)
	if err != nil {
		return res, err
	}
	if !r.fits(res.Usage, 0) {
		return res, &NoSpaceError{Usage: res.Usage}
	}
	return res, nil
}

// halted returns an error once the context ended or the lock was lost:
// nothing is deleted or marked after that.
func (r *Retention) halted(ctx context.Context) error {
	select {
	case <-r.fence:
		return ErrFenced
	default:
	}
	return ctx.Err()
}

// spent reports whether the run reached its limits.
func (r *Retention) spent(res EvictionResult) bool {
	return res.Evicted >= r.maxFiles || res.Bytes >= res.maxBytes
}

// evict deletes the oldest done files until extra more bytes fit, nothing
// evictable is left or the run reached its limits. Each file is deleted
// before its row is marked evicted: a crash in between leaves a done row
// without a file, which Reconcile repairs. A row with an unusable stored
// path is marked failed(bad_path) and skipped.
func (r *Retention) evict(ctx context.Context, res EvictionResult, extra, protect int64) (EvictionResult, error) {
	startEvicted, startBytes := res.Evicted, res.Bytes
	defer func() {
		if n := res.Evicted - startEvicted; n > 0 {
			r.log.InfoContext(ctx, "Evicted the oldest downloads",
				"evicted", n, "bytes", res.Bytes-startBytes, "used_percent", res.Usage.UsedPercent(), "threshold_percent", r.threshold)
		}
	}()
	for !r.fits(res.Usage, extra) {
		if r.spent(res) {
			r.log.WarnContext(ctx, "Eviction stopped at its per-run limit",
				"evicted", res.Evicted, "bytes", res.Bytes, "max_files", r.maxFiles, "max_bytes", res.maxBytes)
			return res, nil
		}
		batch, err := r.docs.ListOldestDone(ctx, r.batch, protect)
		if err != nil {
			return res, fmt.Errorf("listing documents to evict: %w", WithClass(ClassDB, err))
		}
		progress := false
		for _, d := range batch {
			if r.fits(res.Usage, extra) || r.spent(res) {
				break
			}
			if d.ID == protect {
				// The repository excludes it; never trust that alone.
				continue
			}
			if err := r.halted(ctx); err != nil {
				return res, err
			}
			err := ErrInvalidStoredPath
			if d.StoredPath != "" {
				err = r.store.Delete(ctx, d.StoredPath)
			}
			if errors.Is(err, ErrInvalidStoredPath) {
				if err := r.failBadPath(ctx, d.ID); err != nil {
					return res, err
				}
				progress = true
				continue
			}
			if err != nil {
				return res, fmt.Errorf("evicting document %d: %w", d.ID, WithClass(ClassStorageIO, err))
			}
			if err := r.docs.MarkEvicted(ctx, d.ID); err != nil {
				return res, fmt.Errorf("marking document %d evicted: %w", d.ID, WithClass(ClassDB, err))
			}
			progress = true
			r.metrics.Evicted(ctx, d.SizeBytes)
			res.Evicted++
			res.Bytes = satAdd(res.Bytes, d.SizeBytes)
			res.Usage.UsedBytes = max(satSub(res.Usage.UsedBytes, d.SizeBytes), 0)
			res.Usage.AvailableBytes = satAdd(res.Usage.AvailableBytes, d.SizeBytes)
		}
		if !progress {
			return res, nil
		}
	}
	return res, nil
}

// failBadPath marks a done row with an unusable stored path failed, so it
// never blocks eviction, Reconcile or startup.
func (r *Retention) failBadPath(ctx context.Context, id int64) error {
	r.log.WarnContext(ctx, "Done document has an unusable stored path; marking it failed", "document", id, "reason", FailBadPath)
	if err := r.docs.FailDone(ctx, id, FailBadPath); err != nil {
		return fmt.Errorf("marking document %d failed: %w", id, WithClass(ClassDB, err))
	}
	return nil
}

// Reconcile marks evicted every done document whose file is missing, as
// after a crash between deleting a file and recording it, and returns how
// many it marked. It also writes the sidecar of every present file that
// lacks one (files stored before sidecars existed); a sidecar it cannot
// write is logged and retried on the next start, never fatal. When more than the configured share of done documents,
// and more than the configured minimum count, lacks its file, it marks
// nothing and fails with ErrMassReconcile, unless
// mass reconciling is allowed: that many missing files point at a wrong or
// damaged mount. Rows with an unusable stored path are marked
// failed(bad_path).
func (r *Retention) Reconcile(ctx context.Context) (int, error) {
	var (
		after   int64
		total   int64
		missing []int64
		// sidecars written and failed
		metaWritten, metaFailed int
	)
	for {
		batch, err := r.docs.ListDoneAfter(ctx, after, r.batch)
		if err != nil {
			return 0, fmt.Errorf("listing done documents: %w", WithClass(ClassDB, err))
		}
		if len(batch) == 0 {
			break
		}
		for _, d := range batch {
			after = d.ID
			if err := r.halted(ctx); err != nil {
				return 0, err
			}
			ok, err := false, ErrInvalidStoredPath
			if d.StoredPath != "" {
				ok, err = r.store.Exists(ctx, d.StoredPath)
			}
			if errors.Is(err, ErrInvalidStoredPath) {
				if err := r.failBadPath(ctx, d.ID); err != nil {
					return 0, err
				}
				continue
			}
			if err != nil {
				return 0, fmt.Errorf("checking the file of document %d: %w", d.ID, WithClass(ClassStorageIO, err))
			}
			total++
			if !ok {
				missing = append(missing, d.ID)
				continue
			}
			wrote, err := r.store.EnsureMeta(ctx, d.StoredPath, d.OriginalFileName)
			switch {
			case err != nil:
				metaFailed++
			case wrote:
				metaWritten++
			}
		}
	}
	if metaWritten > 0 {
		r.log.InfoContext(ctx, "Wrote the sidecars of stored files", "files", metaWritten)
	}
	if metaFailed > 0 {
		r.log.WarnContext(ctx, "Could not write the sidecars of some stored files; retrying on the next start",
			"files", metaFailed, "class", ClassStorageIO)
	}
	n := int64(len(missing))
	if !r.allowMass && n > r.minMissing && n*100 > total*r.maxMissing {
		return 0, fmt.Errorf("%w: %d of %d done documents have no file, more than %d%% and more than %d; check that the storage is mounted and intact, or start once with -storage-allow-mass-reconcile to mark them evicted",
			ErrMassReconcile, n, total, r.maxMissing, r.minMissing)
	}
	for i, id := range missing {
		if err := r.halted(ctx); err != nil {
			return i, err
		}
		if err := r.docs.MarkEvicted(ctx, id); err != nil {
			return i, fmt.Errorf("marking document %d evicted: %w", id, WithClass(ClassDB, err))
		}
	}
	return len(missing), nil
}
