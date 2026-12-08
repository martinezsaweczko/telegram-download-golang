package app_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/martinezsaweczko/telegram-download-golang/internal/app"
	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
	"github.com/martinezsaweczko/telegram-download-golang/internal/worker"
)

// events records the order of lifecycle steps across fakes.
type events struct {
	mu   sync.Mutex
	list []string
}

func (e *events) add(name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.list = append(e.list, name)
}

func (e *events) get() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.list)
}

type fakeLock struct {
	ev       *events
	lost     chan struct{}
	lostOnce sync.Once
}

func (l *fakeLock) Lost() <-chan struct{} { return l.lost }
func (l *fakeLock) Err() error            { return errors.New("connection killed") }

func (l *fakeLock) Release(context.Context) error {
	l.ev.add("lock.release")
	select {
	case <-l.lost:
		return errors.New("instance lock is no longer held by this session")
	default:
		return nil
	}
}

func (l *fakeLock) lose() { l.lostOnce.Do(func() { close(l.lost) }) }

// fakeClient is a TelegramClient that never connects anywhere.
type fakeClient struct {
	ev       *events
	startErr error
	status   service.AuthStatus
	// startHook runs inside Start, for tests that act mid-startup.
	startHook func(ctx context.Context) error
	// authHook runs inside AuthStatus, for tests that act while the login
	// service starts.
	authHook func(ctx context.Context)
	// watching receives the user ID of each WatchUpdates run.
	watching chan int64

	done             chan struct{}
	doneOnce         sync.Once
	mu               sync.Mutex
	err              error
	shutdownDeadline time.Time
}

func (c *fakeClient) Start(ctx context.Context) error {
	c.ev.add("telegram.start")
	if c.startHook != nil {
		if err := c.startHook(ctx); err != nil {
			c.finish(err)
			return err
		}
	}
	if c.startErr != nil {
		c.finish(c.startErr)
		return c.startErr
	}
	return nil
}

func (c *fakeClient) finish(err error) {
	c.mu.Lock()
	c.err = err
	c.mu.Unlock()
	c.doneOnce.Do(func() { close(c.done) })
}

func (c *fakeClient) Stop() {
	c.ev.add("telegram.stop")
	c.finish(nil)
}

func (c *fakeClient) Shutdown(ctx context.Context) error {
	c.ev.add("telegram.shutdown")
	c.mu.Lock()
	c.shutdownDeadline, _ = ctx.Deadline()
	c.mu.Unlock()
	c.finish(nil)
	return nil
}

func (c *fakeClient) Done() <-chan struct{} { return c.done }

func (c *fakeClient) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *fakeClient) SendCode(context.Context) (service.SentCode, error) {
	return service.SentCode{}, errors.New("fake: not implemented")
}

func (c *fakeClient) SignIn(context.Context, service.CodeHandle, string) (service.TelegramUser, error) {
	return service.TelegramUser{}, errors.New("fake: not implemented")
}

func (c *fakeClient) CheckPassword(context.Context, string) (service.TelegramUser, error) {
	return service.TelegramUser{}, errors.New("fake: not implemented")
}

func (c *fakeClient) FetchDocument(context.Context, service.DocumentRef) (service.FetchResult, error) {
	return service.FetchResult{}, errors.New("fake: not implemented")
}

func (c *fakeClient) ListChannels(context.Context, int64) (service.DialogList, error) {
	return service.DialogList{}, errors.New("fake: not implemented")
}

func (c *fakeClient) ResolveUsername(context.Context, int64, string) (service.TelegramChannel, error) {
	return service.TelegramChannel{}, errors.New("fake: not implemented")
}

func (c *fakeClient) ResolveChannelID(context.Context, int64, int64) (service.TelegramChannel, error) {
	return service.TelegramChannel{}, errors.New("fake: not implemented")
}

func (c *fakeClient) History(context.Context, service.HistoryRequest) (service.HistoryPage, error) {
	return service.HistoryPage{}, errors.New("fake: not implemented")
}

// WatchUpdates runs until ctx ends, recording its start and stop.
func (c *fakeClient) WatchUpdates(ctx context.Context, userID int64, _ service.LiveSink, started func()) error {
	c.ev.add("updates.run")
	if started != nil {
		started()
	}
	c.watching <- userID
	<-ctx.Done()
	c.ev.add("updates.stop")
	return ctx.Err()
}

func (c *fakeClient) AuthStatus(ctx context.Context) (service.AuthStatus, error) {
	c.ev.add("telegram.auth_status")
	if c.authHook != nil {
		c.authHook(ctx)
	}
	return c.status, nil
}

// stopped reports whether Stop or Shutdown has ended the client.
func (c *fakeClient) stopped() <-chan struct{} { return c.done }

func (c *fakeClient) ConnectionStatus() service.ConnectionStatus {
	return service.ConnectionStatus{State: service.ConnectionConnected}
}

// fakeTelegram wires a fake lock and client into an app and records the
// lifecycle.
type fakeTelegram struct {
	ev        *events
	lock      *fakeLock
	client    *fakeClient
	lockErr   error
	factories int
}

func newFakeTelegram() *fakeTelegram {
	ev := &events{}
	return &fakeTelegram{
		ev:     ev,
		lock:   &fakeLock{ev: ev, lost: make(chan struct{})},
		client: &fakeClient{ev: ev, done: make(chan struct{}), watching: make(chan int64, 10)},
	}
}

func (f *fakeTelegram) install(a *app.App) *app.App {
	return a.
		WithInstanceLock(func(context.Context) (app.InstanceLock, error) {
			f.ev.add("lock.acquire")
			if f.lockErr != nil {
				return nil, f.lockErr
			}
			return f.lock, nil
		}).
		WithTelegram(func(app.InstanceLock) (app.TelegramClient, error) {
			f.ev.add("telegram.new")
			f.factories++
			return f.client, nil
		})
}

// fakeWorker is a DownloadWorker that records its lifecycle.
type fakeWorker struct {
	ev       *events
	startErr error
	lock     app.InstanceLock
	login    *service.LoginService
}

func (w *fakeWorker) Start(context.Context) error {
	w.ev.add("downloads.start")
	return w.startErr
}

func (w *fakeWorker) Shutdown(context.Context) error {
	w.ev.add("downloads.shutdown")
	return nil
}

func (w *fakeWorker) Wake() {}

// fakeBackfill is a BackfillRunner that records its lifecycle.
type fakeBackfill struct {
	ev       *events
	startErr error
}

func (b *fakeBackfill) Start(context.Context) error {
	b.ev.add("backfill.start")
	return b.startErr
}

func (b *fakeBackfill) Shutdown(context.Context) error {
	b.ev.add("backfill.shutdown")
	return nil
}

// recordingWatch wraps the real watch runner and records its lifecycle.
type recordingWatch struct {
	ev    *events
	watch *worker.Watch
}

func (w *recordingWatch) Start(ctx context.Context) error {
	w.ev.add("watch.start")
	return w.watch.Start(ctx)
}

func (w *recordingWatch) Shutdown(ctx context.Context) error {
	w.ev.add("watch.shutdown")
	return w.watch.Shutdown(ctx)
}

// nopSink is a watch sink that records nothing.
type nopSink struct{}

func (nopSink) HandleMessage(context.Context, service.LiveMessage) error { return nil }
func (nopSink) HandleGap(context.Context, service.LiveGap) error         { return nil }
func (nopSink) SetRunning(bool)                                          {}
func (nopSink) QueuePendingGaps(context.Context) error                   { return nil }

// installWatchCatalog adds a catalog with the fake backfill runner and the
// real watch runner over the client and the login service.
func (f *fakeTelegram) installWatchCatalog(a *app.App, b *fakeBackfill, fence <-chan struct{}, got **worker.Watch) *app.App {
	return a.WithCatalog(func(_ app.InstanceLock, client app.TelegramClient, login *service.LoginService, _ app.DownloadWorker) (*app.Catalog, error) {
		f.ev.add("catalog.new")
		w, err := worker.NewWatch(worker.WatchConfig{Updates: client, Sink: nopSink{}, Login: login, Fence: fence})
		if err != nil {
			return nil, err
		}
		*got = w
		return &app.Catalog{Backfill: b, Watch: &recordingWatch{ev: f.ev, watch: w}}, nil
	})
}

// installCatalog adds a catalog with the fake runner to an app.
func (f *fakeTelegram) installCatalog(a *app.App, b *fakeBackfill, gotDownloads *app.DownloadWorker) *app.App {
	return a.WithCatalog(func(_ app.InstanceLock, _ app.TelegramClient, login *service.LoginService, downloads app.DownloadWorker) (*app.Catalog, error) {
		f.ev.add("catalog.new")
		if login == nil {
			return nil, errors.New("catalog got no login service")
		}
		*gotDownloads = downloads
		return &app.Catalog{Backfill: b}, nil
	})
}

// installWorker adds the fake download worker to an app.
func (f *fakeTelegram) installWorker(a *app.App, w *fakeWorker) *app.App {
	return a.WithDownloads(func(lock app.InstanceLock, client app.TelegramClient, login *service.LoginService) (app.DownloadWorker, error) {
		f.ev.add("downloads.new")
		w.lock, w.login = lock, login
		if client != app.TelegramClient(f.client) {
			return nil, errors.New("worker got another client")
		}
		return w, nil
	})
}

// Empty catalog services: every listing is empty.
type emptyChannels struct{}

func (emptyChannels) ListDialogs(context.Context) (service.DialogList, error) {
	return service.DialogList{}, nil
}

func (emptyChannels) Register(context.Context, string, []string) (service.RegisteredChannel, error) {
	return service.RegisteredChannel{}, service.ErrTelegramUnavailable
}
func (emptyChannels) List(context.Context) ([]service.Channel, error) { return nil, nil }
func (emptyChannels) Get(context.Context, int64) (service.Channel, error) {
	return service.Channel{}, service.ErrChannelNotFound
}

func (emptyChannels) Update(context.Context, int64, *bool, []string) (service.Channel, error) {
	return service.Channel{}, service.ErrChannelNotFound
}
func (emptyChannels) Unregister(context.Context, int64) error { return service.ErrChannelNotFound }

type emptyJobs struct{}

func (emptyJobs) CreateBackfill(context.Context, int64, *int64, *int64) (service.Job, error) {
	return service.Job{}, service.ErrChannelNotFound
}
func (emptyJobs) Get(context.Context, int64) (service.Job, error) {
	return service.Job{}, service.ErrJobNotFound
}
func (emptyJobs) List(context.Context, service.JobFilter) (service.JobList, error) {
	return service.JobList{}, nil
}

func (emptyJobs) Cancel(context.Context, int64) (service.Job, error) {
	return service.Job{}, service.ErrJobNotFound
}

type emptyDocuments struct{}

func (emptyDocuments) List(context.Context, service.DocumentFilter) (service.DocumentList, error) {
	return service.DocumentList{}, nil
}

func (emptyDocuments) Get(context.Context, int64) (service.DocumentInfo, error) {
	return service.DocumentInfo{}, service.ErrDocumentNotFound
}

// installEmptyCatalog serves the catalog endpoints from empty services.
func (f *fakeTelegram) installEmptyCatalog(a *app.App) *app.App {
	return a.WithCatalog(func(app.InstanceLock, app.TelegramClient, *service.LoginService, app.DownloadWorker) (*app.Catalog, error) {
		return &app.Catalog{Channels: emptyChannels{}, Jobs: emptyJobs{}, Documents: emptyDocuments{}, Backfill: &fakeBackfill{ev: &events{}}}, nil
	})
}
