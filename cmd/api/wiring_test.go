package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/martinezsaweczko/telegram-download-golang/internal/config"
	"github.com/martinezsaweczko/telegram-download-golang/internal/observability"
	"github.com/martinezsaweczko/telegram-download-golang/internal/repository/filestore"
	"github.com/martinezsaweczko/telegram-download-golang/internal/service"

	mysqlrepo "github.com/martinezsaweczko/telegram-download-golang/internal/repository/mysql"
	tgclient "github.com/martinezsaweczko/telegram-download-golang/internal/telegram"
)

type stubStore struct {
	data []byte
	err  error
}

func (s *stubStore) Load(context.Context) ([]byte, error) { return s.data, s.err }
func (s *stubStore) Store(_ context.Context, data []byte) error {
	s.data = data
	return s.err
}

func TestSessionStoreMapsNotFound(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		wantErr error
	}{
		{name: "not found", err: mysqlrepo.ErrSessionNotFound, wantErr: tgclient.ErrSessionNotFound},
		{name: "other error passes through", err: errors.New("decrypting telegram session: authentication failed")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := sessionStore{store: &stubStore{err: tt.err}, lost: make(chan struct{})}.Load(t.Context())
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Errorf("Load() error = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr == nil && (errors.Is(err, tgclient.ErrSessionNotFound) || !errors.Is(err, tt.err)) {
				t.Errorf("Load() error = %v, want %v unchanged", err, tt.err)
			}
		})
	}
	store := &stubStore{}
	s := sessionStore{store: store, lost: make(chan struct{})}
	if err := s.Store(t.Context(), []byte("x")); err != nil || string(store.data) != "x" {
		t.Errorf("Store() = %v, data %q", err, store.data)
	}
	if data, err := s.Load(t.Context()); err != nil || string(data) != "x" {
		t.Errorf("Load() = %q, %v", data, err)
	}
}

func TestSessionStoreRefusesWritesAfterTheLockIsLost(t *testing.T) {
	store := &stubStore{data: []byte("current owner's session")}
	lost := make(chan struct{})
	s := sessionStore{store: store, lost: lost}
	close(lost)
	if err := s.Store(t.Context(), []byte("stale")); !errors.Is(err, errSessionWriteRefused) {
		t.Errorf("Store() after the loss error = %v, want errSessionWriteRefused", err)
	}
	if string(store.data) != "current owner's session" {
		t.Errorf("stored %q after the loss", store.data)
	}
	// Reads still work.
	if data, err := s.Load(t.Context()); err != nil || len(data) == 0 {
		t.Errorf("Load() = %q, %v", data, err)
	}
}

func TestAccountKeyPrefix(t *testing.T) {
	for in, want := range map[string]string{
		"acct-0123456789abcdef0123456789abcdef": "acct-0123...",
		"short":                                 "short",
	} {
		if got := accountKeyPrefix(in); got != want {
			t.Errorf("accountKeyPrefix(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStorageMarkerNamesMatch(t *testing.T) {
	// The flag help names the marker; the file store enforces it.
	var b strings.Builder
	config.Usage(&b)
	if !strings.Contains(b.String(), filestore.MarkerName) {
		t.Errorf("usage does not name the marker %s", filestore.MarkerName)
	}
}

func TestNewDownloadWorkerRefusesAnUninitializedRoot(t *testing.T) {
	release := make(chan struct{})
	close(release)
	db := sql.OpenDB(blockingConnector{release: release})
	t.Cleanup(func() { _ = db.Close() })
	ev := &eventLog{}
	lock := &fakeLock{ev: ev, lost: make(chan struct{})}
	client := newFakeClient(ev)
	login, err := service.NewLoginService(service.LoginServiceConfig{
		Telegram: client, CodeExpiry: time.Minute, CodeInterval: time.Minute, MaxAttempts: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Storage: config.StorageConfig{
			Root: t.TempDir(), MaxFileBytes: 1 << 20, EvictThresholdPercent: 90,
			EvictMaxFilesPerRun: 1000, ReconcileMaxMissingPercent: 20, ReconcileMinMissing: 10,
		},
		Download: config.DownloadConfig{Threads: 2, MaxAttempts: 5, BreakerFailures: 5},
	}
	log := slog.New(slog.DiscardHandler)

	// Without metrics nothing is recorded.
	if _, err := newDownloadWorker(db, cfg, log, nil, lock, client, login); !errors.Is(err, filestore.ErrNotInitialized) {
		t.Fatalf("newDownloadWorker() without marker error = %v, want ErrNotInitialized", err)
	}

	cfg.Storage.InitRoot = true
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	metrics, err := observability.NewMetrics(observability.MetricsConfig{MeterProvider: mp})
	if err != nil {
		t.Fatal(err)
	}
	w, err := newDownloadWorker(db, cfg, log, metrics, lock, client, login)
	if err != nil {
		t.Fatalf("newDownloadWorker(init) error = %v", err)
	}
	// The storage usage of the root is observed once refreshed.
	metrics.Refresh(t.Context())
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatal(err)
	}
	if err := w.Shutdown(t.Context()); err != nil {
		t.Errorf("Shutdown() of a worker never started error = %v", err)
	}
	found := false
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if g, ok := m.Data.(metricdata.Gauge[int64]); ok && m.Name == "tgdl.storage.capacity" && len(g.DataPoints) == 1 && g.DataPoints[0].Value > 0 {
				found = true
			}
		}
	}
	if !found {
		t.Error("the storage capacity of the root is not observed")
	}
}

type fakeRoots struct {
	id       string
	recorded []string
}

func (f *fakeRoots) RecordedRootID(context.Context) (string, bool, error) {
	return f.id, f.id != "", nil
}

func (f *fakeRoots) RecordRootID(_ context.Context, id string) error {
	if f.id != "" {
		return service.ErrStorageRootConflict
	}
	f.id = id
	f.recorded = append(f.recorded, id)
	return nil
}

type startRecorder struct {
	started bool
	woken   int
}

func (s *startRecorder) Start(context.Context) error    { s.started = true; return nil }
func (s *startRecorder) Shutdown(context.Context) error { return nil }
func (s *startRecorder) Wake()                          { s.woken++ }

func TestDownloadsForwardsWake(t *testing.T) {
	w := &startRecorder{}
	(&downloads{worker: w}).Wake()
	if w.woken != 1 {
		t.Errorf("woken %d times, want 1", w.woken)
	}
}

// The worker starts only on the storage root recorded in MySQL; the first
// start with -storage-init-root records it.
func TestDownloadsVerifiesTheStorageRootBeforeStarting(t *testing.T) {
	open := func(t *testing.T) *filestore.Store {
		t.Helper()
		s, err := filestore.Open(filestore.Config{Root: t.TempDir(), InitRoot: true, MaxFileBytes: 1 << 20})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	t.Run("init records the root", func(t *testing.T) {
		store := open(t)
		roots, w := &fakeRoots{}, &startRecorder{}
		d := &downloads{worker: w, store: store, roots: roots, initRoot: true}
		if err := d.Start(t.Context()); err != nil {
			t.Fatalf("Start() error = %v", err)
		}
		if !w.started || !slices.Equal(roots.recorded, []string{store.RootID()}) {
			t.Errorf("started %v, recorded %v", w.started, roots.recorded)
		}
		_ = d.Shutdown(t.Context())
	})
	t.Run("another root is refused", func(t *testing.T) {
		roots, w := &fakeRoots{id: "ffffffffffffffffffffffffffffffff"}, &startRecorder{}
		d := &downloads{worker: w, store: open(t), roots: roots, initRoot: true}
		if err := d.Start(t.Context()); !errors.Is(err, service.ErrStorageRootMismatch) {
			t.Fatalf("Start() error = %v, want ErrStorageRootMismatch", err)
		}
		if w.started {
			t.Error("the worker started on another storage")
		}
	})
}

// memAccessHashes is a ChannelAccessHashStore in memory.
type memAccessHashes struct{ m map[int64]int64 }

func (h *memAccessHashes) GetChannelAccessHash(_ context.Context, _, channelID int64) (int64, bool, error) {
	v, ok := h.m[channelID]
	return v, ok, nil
}

func (h *memAccessHashes) SetChannelAccessHash(_ context.Context, _, channelID, hash int64) error {
	h.m[channelID] = hash
	return nil
}

func TestAccessHashesRefuseWritesAfterTheLockIsLost(t *testing.T) {
	store := &memAccessHashes{m: map[int64]int64{}}
	lost := make(chan struct{})
	f := fencedAccessHashes{store: store, lost: lost}
	if err := f.SetChannelAccessHash(t.Context(), 1, 10, 100); err != nil {
		t.Fatal(err)
	}
	close(lost)
	if err := f.SetChannelAccessHash(t.Context(), 1, 10, 200); !errors.Is(err, errAccessHashWriteRefused) {
		t.Fatalf("Set after loss error = %v", err)
	}
	if v, ok, err := f.GetChannelAccessHash(t.Context(), 1, 10); err != nil || !ok || v != 100 {
		t.Errorf("Get = %d %v %v, want the hash stored before the loss", v, ok, err)
	}
}

// countingState is an UpdateStateStore that counts writes.
type countingState struct {
	service.UpdateStateStore // nil: reads are not called
	writes                   int
}

func (c *countingState) SetState(context.Context, int64, service.UpdateState) error {
	c.writes++
	return nil
}
func (c *countingState) SetPts(context.Context, int64, int) error          { c.writes++; return nil }
func (c *countingState) SetQts(context.Context, int64, int) error          { c.writes++; return nil }
func (c *countingState) SetDate(context.Context, int64, int) error         { c.writes++; return nil }
func (c *countingState) SetSeq(context.Context, int64, int) error          { c.writes++; return nil }
func (c *countingState) SetDateSeq(context.Context, int64, int, int) error { c.writes++; return nil }
func (c *countingState) SetChannelPts(context.Context, int64, int64, int) error {
	c.writes++
	return nil
}
func (c *countingState) SetUserAccessHash(context.Context, int64, int64, int64) error {
	c.writes++
	return nil
}
func (c *countingState) GetUserAccessHash(context.Context, int64, int64) (int64, bool, error) {
	return 0, false, nil
}

func TestUpdateStateRefusesWritesAfterTheLockIsLost(t *testing.T) {
	store := &countingState{}
	lost := make(chan struct{})
	state := fencedUpdateState{UpdateStateStore: store, lost: lost}
	users := fencedUserHashes{store: store, lost: lost}
	writes := map[string]func() error{
		"state":       func() error { return state.SetState(t.Context(), 1, service.UpdateState{Pts: 1}) },
		"pts":         func() error { return state.SetPts(t.Context(), 1, 2) },
		"qts":         func() error { return state.SetQts(t.Context(), 1, 2) },
		"date":        func() error { return state.SetDate(t.Context(), 1, 2) },
		"seq":         func() error { return state.SetSeq(t.Context(), 1, 2) },
		"date seq":    func() error { return state.SetDateSeq(t.Context(), 1, 2, 3) },
		"channel pts": func() error { return state.SetChannelPts(t.Context(), 1, 10, 2) },
		"user hash":   func() error { return users.SetUserAccessHash(t.Context(), 1, 7, 70) },
	}
	for name, write := range writes {
		if err := write(); err != nil {
			t.Fatalf("%s before the loss: %v", name, err)
		}
	}
	if store.writes != len(writes) {
		t.Fatalf("%d writes reached the store, want %d", store.writes, len(writes))
	}
	close(lost)
	for name, write := range writes {
		if err := write(); !errors.Is(err, service.ErrFenced) {
			t.Errorf("%s after the loss: error = %v, want ErrFenced", name, err)
		}
	}
	if store.writes != len(writes) {
		t.Errorf("%d writes reached the store after the loss", store.writes-len(writes))
	}
}
