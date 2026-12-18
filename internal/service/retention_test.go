package service_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// retentionFake is a file store and document list in memory. Usage is
// computed from a fixed capacity, the files present and other data.
type retentionFake struct {
	mu       sync.Mutex
	capacity int64
	other    int64
	files    map[string]int64
	done     []service.StoredDocument // ordered oldest first
	evicted  []int64
	failed   []int64
	// metas holds the sidecars written, by path; metaErr fails EnsureMeta
	// for the paths in it.
	metas     map[string]string
	metaErr   map[string]bool
	deleteErr error
	// usageCalls counts Usage calls.
	usageCalls int
	// invalid holds paths Delete and Exists refuse as invalid.
	invalid map[string]bool
	// deleteHook runs after each successful Delete.
	deleteHook func(path string)
	// staleUsage makes Usage ignore deletions, like a file system that
	// reports freed space late.
	staleUsage bool
	frozen     *service.DiskUsage
}

func newRetentionFake(capacity int64) *retentionFake {
	return &retentionFake{capacity: capacity, files: map[string]int64{}, invalid: map[string]bool{},
		metas: map[string]string{}, metaErr: map[string]bool{}}
}

func (f *retentionFake) addDone(id int64, path string, size int64, present bool) {
	f.done = append(f.done, service.StoredDocument{ID: id, StoredPath: path, SizeBytes: size})
	if present {
		f.files[path] = size
	}
}

func (f *retentionFake) Usage(context.Context) (service.DiskUsage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.usageCalls++
	if f.frozen != nil {
		return *f.frozen, nil
	}
	used := f.other
	for _, s := range f.files {
		used += s
	}
	u := service.DiskUsage{UsedBytes: used, AvailableBytes: f.capacity - used}
	if f.staleUsage {
		f.frozen = &u
	}
	return u, nil
}

func (f *retentionFake) Delete(_ context.Context, path string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.invalid[path] {
		return service.ErrInvalidStoredPath
	}
	if f.deleteErr != nil {
		return f.deleteErr
	}
	delete(f.files, path)
	if f.deleteHook != nil {
		f.deleteHook(path)
	}
	return nil
}

func (f *retentionFake) Exists(_ context.Context, path string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.invalid[path] {
		return false, service.ErrInvalidStoredPath
	}
	_, ok := f.files[path]
	return ok, nil
}

func (f *retentionFake) EnsureMeta(_ context.Context, path, originalName string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.metaErr[path] {
		return false, errors.New("disk error")
	}
	if _, ok := f.metas[path]; ok {
		return false, nil
	}
	f.metas[path] = originalName
	return true, nil
}

func (f *retentionFake) FailDone(_ context.Context, id int64, reason service.FailReason) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := slices.IndexFunc(f.done, func(d service.StoredDocument) bool { return d.ID == id })
	if i < 0 || reason != service.FailBadPath {
		return service.ErrDocumentStateConflict
	}
	f.done = slices.Delete(f.done, i, i+1)
	f.failed = append(f.failed, id)
	return nil
}

func (f *retentionFake) SumDoneBytes(context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var sum int64
	for _, d := range f.done {
		sum += d.SizeBytes
	}
	return sum, nil
}

func (f *retentionFake) ListOldestDone(_ context.Context, limit int, exclude int64) ([]service.StoredDocument, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []service.StoredDocument
	for _, d := range f.done {
		if d.ID != exclude && len(out) < limit {
			out = append(out, d)
		}
	}
	return out, nil
}

func (f *retentionFake) ListDoneAfter(_ context.Context, after int64, limit int) ([]service.StoredDocument, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sorted := slices.Clone(f.done)
	slices.SortFunc(sorted, func(a, b service.StoredDocument) int { return int(a.ID - b.ID) })
	var out []service.StoredDocument
	for _, d := range sorted {
		if d.ID > after && len(out) < limit {
			out = append(out, d)
		}
	}
	return out, nil
}

func (f *retentionFake) MarkEvicted(_ context.Context, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := slices.IndexFunc(f.done, func(d service.StoredDocument) bool { return d.ID == id })
	if i < 0 {
		return service.ErrDocumentStateConflict
	}
	f.done = slices.Delete(f.done, i, i+1)
	f.evicted = append(f.evicted, id)
	return nil
}

// newTestRetention has no practical per-run limits; tests of the limits
// set them.
func newTestRetention(t *testing.T, f *retentionFake, threshold int, minFree, maxFile int64) *service.Retention {
	t.Helper()
	return newRetentionWith(t, service.RetentionConfig{
		Store: f, Documents: f, ThresholdPercent: threshold, MinFreeBytes: minFree, MaxFileBytes: maxFile, Batch: 2,
		MaxEvictBytesPerRun: 1 << 40,
	})
}

func newRetentionWith(t *testing.T, cfg service.RetentionConfig) *service.Retention {
	t.Helper()
	r, err := service.NewRetention(cfg)
	if err != nil {
		t.Fatalf("NewRetention() error = %v", err)
	}
	return r
}

func TestRetentionPrepare(t *testing.T) {
	tests := []struct {
		name        string
		other       int64
		docs        []int64 // sizes, oldest first, ids 1..n
		size        int64
		minFree     int64
		wantEvicted []int64
		wantErr     func(error) bool
	}{
		{name: "fits without eviction", docs: []int64{100, 100}, size: 100},
		{name: "evicts the oldest until it fits", docs: []int64{300, 300, 250}, size: 400, wantEvicted: []int64{1, 2}},
		{name: "exactly at the threshold fits", docs: []int64{600}, size: 300},
		{name: "minimum free space evicts too", docs: []int64{300, 300}, size: 100, minFree: 450, wantEvicted: []int64{1}},
		{name: "nothing left to evict", other: 820, docs: []int64{50}, size: 100, wantEvicted: []int64{1}, wantErr: func(err error) bool {
			var ns *service.NoSpaceError
			return errors.As(err, &ns) && ns.Need == 100
		}},
		{name: "larger than the threshold allows", size: 901, wantErr: func(err error) bool { return errors.Is(err, service.ErrTooLarge) }},
		{name: "larger than the maximum file size", size: 501, docs: []int64{}, wantErr: func(err error) bool { return errors.Is(err, service.ErrTooLarge) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newRetentionFake(1000)
			f.other = tt.other
			for i, s := range tt.docs {
				f.addDone(int64(i+1), pathOf(i+1), s, true)
			}
			maxFile := int64(1000)
			if tt.name == "larger than the maximum file size" {
				maxFile = 500
			}
			r := newTestRetention(t, f, 90, tt.minFree, maxFile)
			_, err := r.Prepare(t.Context(), tt.size)
			switch {
			case tt.wantErr == nil && err != nil:
				t.Fatalf("Prepare() error = %v", err)
			case tt.wantErr != nil && !tt.wantErr(err):
				t.Fatalf("Prepare() error = %v", err)
			}
			if !reflect.DeepEqual(f.evicted, tt.wantEvicted) {
				t.Errorf("evicted = %v, want %v", f.evicted, tt.wantEvicted)
			}
			for _, id := range tt.wantEvicted {
				if _, ok := f.files[pathOf(int(id))]; ok {
					t.Errorf("file of evicted document %d still present", id)
				}
			}
		})
	}
}

// download stands for a completed download between Prepare and
// AfterDownload: the file appears and its row becomes done, first in
// order, to prove the exclusion does not depend on order.
func (f *retentionFake) download(id int64, size int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.done = append([]service.StoredDocument{{ID: id, StoredPath: pathOf(int(id)), SizeBytes: size}}, f.done...)
	f.files[pathOf(int(id))] = size
}

func TestRetentionAfterDownloadNeverEvictsTheNewFile(t *testing.T) {
	f := newRetentionFake(1000)
	f.addDone(1, pathOf(1), 400, true)
	f.addDone(2, pathOf(2), 100, true)
	prepared, err := newTestRetention(t, f, 90, 0, 1000).Prepare(t.Context(), 250)
	if err != nil || prepared.Evicted != 0 {
		t.Fatalf("Prepare() = %+v, %v", prepared, err)
	}
	f.download(9, 250)
	// A stricter threshold stands for usage that grew meanwhile.
	res, err := newTestRetention(t, f, 50, 0, 1000).AfterDownload(t.Context(), 9, 250, prepared)
	if err != nil {
		t.Fatalf("AfterDownload() error = %v", err)
	}
	if want := []int64{1}; !reflect.DeepEqual(f.evicted, want) {
		t.Errorf("evicted = %v, want %v", f.evicted, want)
	}
	if res.Evicted != 1 || res.Bytes != 400 || res.Usage.UsedBytes != 350 {
		t.Errorf("result = %+v", res)
	}
	// The estimate carries over: AfterDownload does not measure again.
	if f.usageCalls != 1 {
		t.Errorf("Usage called %d times, want once (by Prepare)", f.usageCalls)
	}
	if _, ok := f.files[pathOf(9)]; !ok {
		t.Error("the new download was deleted")
	}
}

func TestRetentionAfterDownloadNeedsPrepare(t *testing.T) {
	f := newRetentionFake(1000)
	if _, err := newTestRetention(t, f, 50, 0, 1000).AfterDownload(t.Context(), 9, 10, service.EvictionResult{}); err == nil {
		t.Fatal("AfterDownload() without Prepare error = nil")
	}
}

func TestRetentionAfterDownloadReportsNoSpace(t *testing.T) {
	f := newRetentionFake(1000)
	f.other = 950
	prepared, err := newTestRetention(t, f, 99, 0, 1000).Prepare(t.Context(), 10)
	if err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	f.download(9, 10)
	_, err = newTestRetention(t, f, 90, 0, 1000).AfterDownload(t.Context(), 9, 10, prepared)
	var ns *service.NoSpaceError
	if !errors.As(err, &ns) {
		t.Fatalf("AfterDownload() error = %v, want *NoSpaceError", err)
	}
	if len(f.evicted) != 0 {
		t.Errorf("evicted %v, want nothing", f.evicted)
	}
}

// A stale statfs must not make eviction delete everything.
func TestRetentionEstimatesUsageDuringARun(t *testing.T) {
	f := newRetentionFake(1000)
	for i := 1; i <= 5; i++ {
		f.addDone(int64(i), pathOf(i), 190, true)
	}
	f.staleUsage = true
	r := newTestRetention(t, f, 90, 0, 1000)
	if _, err := r.Prepare(t.Context(), 200); err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	// 950 used + 200 > 900: evicting 1 and 2 gets to 570 + 200.
	if want := []int64{1, 2}; !reflect.DeepEqual(f.evicted, want) {
		t.Errorf("evicted = %v, want %v", f.evicted, want)
	}
}

func TestRetentionStopsOnDeleteError(t *testing.T) {
	f := newRetentionFake(1000)
	f.addDone(1, pathOf(1), 900, true)
	f.deleteErr = errors.New("permission denied")
	r := newTestRetention(t, f, 50, 0, 1000)
	if _, err := r.Prepare(t.Context(), 10); err == nil {
		t.Fatal("Prepare() error = nil")
	}
	if len(f.evicted) != 0 {
		t.Errorf("a document whose file was not deleted was marked evicted: %v", f.evicted)
	}
}

func TestRetentionReconcileMarksMissingFiles(t *testing.T) {
	f := newRetentionFake(1000)
	f.addDone(1, pathOf(1), 10, true)
	f.addDone(2, pathOf(2), 10, false)
	f.addDone(3, pathOf(3), 10, true)
	f.addDone(4, pathOf(4), 10, false)
	f.addDone(5, pathOf(5), 10, false)
	r := newRetentionWith(t, service.RetentionConfig{
		Store: f, Documents: f, ThresholdPercent: 90, MaxFileBytes: 1000, Batch: 2, ReconcileMaxMissingPercent: 100,
	})
	n, err := r.Reconcile(t.Context())
	if err != nil || n != 3 {
		t.Fatalf("Reconcile() = %d, %v; want 3", n, err)
	}
	if want := []int64{2, 4, 5}; !reflect.DeepEqual(f.evicted, want) {
		t.Errorf("evicted = %v, want %v", f.evicted, want)
	}
}

func TestNewRetentionValidates(t *testing.T) {
	f := newRetentionFake(1)
	for _, cfg := range []service.RetentionConfig{
		{Documents: f, ThresholdPercent: 90, MaxFileBytes: 1},
		{Store: f, Documents: f, ThresholdPercent: 0, MaxFileBytes: 1},
		{Store: f, Documents: f, ThresholdPercent: 100, MaxFileBytes: 1},
		{Store: f, Documents: f, ThresholdPercent: 90, MaxFileBytes: 0},
		{Store: f, Documents: f, ThresholdPercent: 90, MaxFileBytes: 1, MinFreeBytes: -1},
		{Store: f, Documents: f, ThresholdPercent: 90, MaxFileBytes: 1, CapacityBytes: -1},
		{Store: f, Documents: f, ThresholdPercent: 90, MaxFileBytes: 1, MaxEvictBytesPerRun: -1},
		{Store: f, Documents: f, ThresholdPercent: 90, MaxFileBytes: 1, MaxEvictFilesPerRun: -1},
		{Store: f, Documents: f, ThresholdPercent: 90, MaxFileBytes: 1, ReconcileMaxMissingPercent: 101},
		{Store: f, Documents: f, ThresholdPercent: 90, MaxFileBytes: 1, ReconcileMinMissing: -1},
	} {
		if _, err := service.NewRetention(cfg); err == nil {
			t.Errorf("NewRetention(%+v) error = nil", cfg)
		}
	}
}

func TestDiskUsagePercent(t *testing.T) {
	tests := []struct {
		u    service.DiskUsage
		want int64
	}{
		{service.DiskUsage{UsedBytes: 90, AvailableBytes: 10}, 90},
		{service.DiskUsage{UsedBytes: 0, AvailableBytes: 10}, 0},
		{service.DiskUsage{}, 100},
		{service.DiskUsage{UsedBytes: 1 << 61, AvailableBytes: 1 << 61}, 50},
	}
	for _, tt := range tests {
		if got := tt.u.UsedPercent(); got != tt.want {
			t.Errorf("%+v.UsedPercent() = %d, want %d", tt.u, got, tt.want)
		}
	}
}

func pathOf(id int) string { return "100/" + string(rune('0'+id)) + "-1.pdf" }

func TestRetentionStopsWhenFencedOrCancelled(t *testing.T) {
	for _, tt := range []struct {
		name  string
		fence bool
		want  error
	}{
		{name: "fence", fence: true, want: service.ErrFenced},
		{name: "context", want: context.Canceled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newRetentionFake(1000)
			f.addDone(1, pathOf(1), 600, true)
			f.addDone(2, pathOf(2), 10, false)
			fence := make(chan struct{})
			r := newRetentionWith(t, service.RetentionConfig{
				Store: f, Documents: f, ThresholdPercent: 50, MaxFileBytes: 1000, Fence: fence, AllowMassReconcile: true,
			})
			ctx, cancel := context.WithCancel(t.Context())
			if tt.fence {
				close(fence)
			} else {
				cancel()
			}
			defer cancel()
			if _, err := r.Prepare(ctx, 10); !errors.Is(err, tt.want) {
				t.Errorf("Prepare() error = %v, want %v", err, tt.want)
			}
			if _, err := r.Reconcile(ctx); !errors.Is(err, tt.want) {
				t.Errorf("Reconcile() error = %v, want %v", err, tt.want)
			}
			if len(f.evicted) != 0 || len(f.files) != 1 {
				t.Errorf("evicted %v, files %v: nothing may change", f.evicted, f.files)
			}
		})
	}
}

// The fence can close in the middle of a run.
func TestRetentionStopsWhenFencedMidRun(t *testing.T) {
	f := newRetentionFake(1000)
	for i := 1; i <= 4; i++ {
		f.addDone(int64(i), pathOf(i), 200, true)
	}
	fence := make(chan struct{})
	f.deleteHook = func(path string) {
		if path == pathOf(1) {
			close(fence)
		}
	}
	r := newRetentionWith(t, service.RetentionConfig{
		Store: f, Documents: f, ThresholdPercent: 10, MaxFileBytes: 1000, Fence: fence, MaxEvictBytesPerRun: 1 << 40,
	})
	if _, err := r.Prepare(t.Context(), 10); !errors.Is(err, service.ErrFenced) {
		t.Fatalf("Prepare() error = %v, want ErrFenced", err)
	}
	if want := []int64{1}; !reflect.DeepEqual(f.evicted, want) {
		t.Errorf("evicted = %v, want only %v", f.evicted, want)
	}
}

func TestRetentionPerRunLimits(t *testing.T) {
	tests := []struct {
		name        string
		cfg         service.RetentionConfig
		wantEvicted []int64
	}{
		// Default: 10% of 1000 bytes. Deleting stops once 100 bytes are
		// reached, so at most one file over.
		{name: "default byte limit", wantEvicted: []int64{1, 2}},
		{name: "byte limit", cfg: service.RetentionConfig{MaxEvictBytesPerRun: 150}, wantEvicted: []int64{1, 2, 3}},
		{name: "file limit", cfg: service.RetentionConfig{MaxEvictBytesPerRun: 1 << 40, MaxEvictFilesPerRun: 1}, wantEvicted: []int64{1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newRetentionFake(1000)
			for i := 1; i <= 9; i++ {
				f.addDone(int64(i), pathOf(i), 60, true) // 540 used
			}
			cfg := tt.cfg
			cfg.Store, cfg.Documents, cfg.ThresholdPercent, cfg.MaxFileBytes = f, f, 10, 1000
			r := newRetentionWith(t, cfg)
			prepared, err := r.Prepare(t.Context(), 10)
			var ns *service.NoSpaceError
			if !errors.As(err, &ns) {
				t.Fatalf("Prepare() error = %v, want *NoSpaceError once the run is spent", err)
			}
			if !reflect.DeepEqual(f.evicted, tt.wantEvicted) {
				t.Fatalf("evicted = %v, want %v", f.evicted, tt.wantEvicted)
			}
			// AfterDownload shares the run: it evicts nothing more.
			f.evicted = nil
			if _, err := r.AfterDownload(t.Context(), 99, 10, prepared); !errors.As(err, &ns) || len(f.evicted) != 0 {
				t.Errorf("AfterDownload() = %v, evicted %v; want no eviction past the limit", err, f.evicted)
			}
		})
	}
}

func TestRetentionCapacityMode(t *testing.T) {
	tests := []struct {
		name        string
		capacity    int64
		other       int64
		size        int64
		wantEvicted []int64
		wantUsage   service.DiskUsage
	}{
		// The file system is mostly other data; only the 500 bytes of
		// documents count against a capacity of 1000 (limit 900).
		{name: "other data does not count", capacity: 1000, other: 5000, size: 300, wantUsage: service.DiskUsage{UsedBytes: 500, AvailableBytes: 500}},
		// Limit 540 and 300 bytes to keep free: three files go.
		{name: "evicts against the capacity", capacity: 600, other: 5000, size: 300, wantEvicted: []int64{1, 2, 3}},
		// statfs reports less than the rows (a file deleted by hand).
		{name: "statfs below the rows wins", capacity: 100_000, size: 10, wantUsage: service.DiskUsage{UsedBytes: 400, AvailableBytes: 9600}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newRetentionFake(10_000)
			f.other = tt.other
			for i := 1; i <= 5; i++ {
				f.addDone(int64(i), pathOf(i), 100, i != 5)
			}
			if tt.other != 0 {
				f.files[pathOf(5)] = 100
			}
			r := newRetentionWith(t, service.RetentionConfig{
				Store: f, Documents: f, ThresholdPercent: 90, MaxFileBytes: 1000, CapacityBytes: tt.capacity, MaxEvictBytesPerRun: 1 << 40,
			})
			res, err := r.Prepare(t.Context(), tt.size)
			if err != nil {
				t.Fatalf("Prepare() error = %v", err)
			}
			if !reflect.DeepEqual(f.evicted, tt.wantEvicted) {
				t.Errorf("evicted = %v, want %v", f.evicted, tt.wantEvicted)
			}
			if tt.wantEvicted == nil && res.Usage != tt.wantUsage {
				t.Errorf("usage = %+v, want %+v", res.Usage, tt.wantUsage)
			}
		})
	}
}

func TestRetentionSkipsBadPaths(t *testing.T) {
	f := newRetentionFake(1000)
	f.addDone(1, "", 300, false)          // NULL stored_path
	f.addDone(2, "../../etc", 300, false) // refused by the store
	f.invalid["../../etc"] = true
	f.addDone(3, pathOf(3), 300, true)
	f.other = 300
	r := newTestRetention(t, f, 50, 0, 1000)
	if _, err := r.Prepare(t.Context(), 100); err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	if want := []int64{1, 2}; !reflect.DeepEqual(f.failed, want) {
		t.Errorf("failed = %v, want %v", f.failed, want)
	}
	if want := []int64{3}; !reflect.DeepEqual(f.evicted, want) {
		t.Errorf("evicted = %v, want %v", f.evicted, want)
	}

	f = newRetentionFake(1000)
	f.addDone(1, "", 10, false)
	f.addDone(2, "../x", 10, false)
	f.invalid["../x"] = true
	f.addDone(3, pathOf(3), 10, true)
	n, err := newTestRetention(t, f, 50, 0, 1000).Reconcile(t.Context())
	if err != nil || n != 0 {
		t.Fatalf("Reconcile() = %d, %v", n, err)
	}
	if want := []int64{1, 2}; !reflect.DeepEqual(f.failed, want) {
		t.Errorf("failed = %v, want %v", f.failed, want)
	}
}

func TestRetentionReconcileRefusesMassMissing(t *testing.T) {
	tests := []struct {
		name       string
		missing    int
		total      int
		maxPercent int
		minMissing int
		allow      bool
		wantErr    bool
	}{
		{name: "a crash on a small storage", missing: 1, total: 3},
		{name: "above both limits", missing: 11, total: 20, wantErr: true},
		{name: "above the count, below the share", missing: 11, total: 1000},
		{name: "above the share, at the count", missing: 10, total: 10},
		{name: "allowed", missing: 20, total: 20, allow: true},
		{name: "configured limits", missing: 3, total: 10, maxPercent: 25, minMissing: 2, wantErr: true},
		{name: "configured share", missing: 3, total: 10, maxPercent: 30, minMissing: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newRetentionFake(1 << 40)
			for i := 1; i <= tt.total; i++ {
				f.addDone(int64(i), "100/"+strconv.Itoa(i)+"-1.pdf", 10, i > tt.missing)
			}
			r := newRetentionWith(t, service.RetentionConfig{
				Store: f, Documents: f, ThresholdPercent: 90, MaxFileBytes: 1000, Batch: 7,
				ReconcileMaxMissingPercent: tt.maxPercent, ReconcileMinMissing: tt.minMissing, AllowMassReconcile: tt.allow,
			})
			n, err := r.Reconcile(t.Context())
			if tt.wantErr {
				if !errors.Is(err, service.ErrMassReconcile) || n != 0 || len(f.evicted) != 0 {
					t.Fatalf("Reconcile() = %d, %v, evicted %d; want ErrMassReconcile and nothing marked", n, err, len(f.evicted))
				}
				return
			}
			if err != nil || n != tt.missing || len(f.evicted) != tt.missing {
				t.Fatalf("Reconcile() = %d, %v, evicted %d; want %d", n, err, len(f.evicted), tt.missing)
			}
		})
	}
}

func TestRetentionReconcileWritesMissingSidecars(t *testing.T) {
	f := newRetentionFake(1000)
	f.addDone(1, pathOf(1), 10, true)
	f.addDone(2, pathOf(2), 10, false)
	f.addDone(3, pathOf(3), 10, true)
	f.addDone(4, pathOf(4), 10, true)
	for i := range f.done {
		f.done[i].OriginalFileName = fmt.Sprintf("name-%d.pdf", f.done[i].ID)
	}
	f.metas[pathOf(3)] = "kept.pdf"
	f.metaErr[pathOf(4)] = true
	r := newRetentionWith(t, service.RetentionConfig{
		Store: f, Documents: f, ThresholdPercent: 90, MaxFileBytes: 1000, Batch: 2, ReconcileMaxMissingPercent: 100,
	})
	// A sidecar that cannot be written is not fatal.
	if n, err := r.Reconcile(t.Context()); err != nil || n != 1 {
		t.Fatalf("Reconcile() = %d, %v; want 1", n, err)
	}
	want := map[string]string{pathOf(1): "name-1.pdf", pathOf(3): "kept.pdf"}
	if !reflect.DeepEqual(f.metas, want) {
		t.Errorf("sidecars = %v, want %v", f.metas, want)
	}
}
