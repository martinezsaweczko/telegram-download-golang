package app_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/martinezsaweczko/telegram-download-golang/internal/app"
	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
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
		client: &fakeClient{ev: ev, done: make(chan struct{})},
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
