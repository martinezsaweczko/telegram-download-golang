package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"sync"

	"go.opentelemetry.io/otel/metric"

	"github.com/martinezsaweczko/telegram-download-golang/internal/app"
	"github.com/martinezsaweczko/telegram-download-golang/internal/config"
	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

type eventLog struct {
	mu   sync.Mutex
	list []string
}

func (e *eventLog) add(s string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.list = append(e.list, s)
}

func (e *eventLog) get() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.list)
}

// fakeDeps replaces MySQL, the lock and Telegram. The pool never connects:
// its connector is only closed.
type fakeDeps struct {
	ev      *eventLog
	lockErr error
	// started is closed once the application serves.
	started chan struct{}
}

func newFakeDeps() *fakeDeps { return &fakeDeps{ev: &eventLog{}, started: make(chan struct{})} }

func (f *fakeDeps) deps() deps {
	return deps{
		openMySQL: func(context.Context, *config.Config, *slog.Logger) (*sql.DB, error) {
			f.ev.add("mysql.open")
			release := make(chan struct{})
			close(release)
			return sql.OpenDB(blockingConnector{release: release}), nil
		},
		acquireLock: func(context.Context, *sql.DB, *config.Config, string, *slog.Logger) (app.InstanceLock, error) {
			f.ev.add("lock.acquire")
			if f.lockErr != nil {
				return nil, f.lockErr
			}
			return &fakeLock{ev: f.ev, lost: make(chan struct{})}, nil
		},
		newTelegram: func(*sql.DB, *config.Config, *slog.Logger, metric.MeterProvider, app.InstanceLock) (app.TelegramClient, error) {
			f.ev.add("telegram.new")
			return newFakeClient(f.ev), nil
		},
		newDownloads: func(*sql.DB, *config.Config, *slog.Logger, app.InstanceLock, app.TelegramClient, *service.LoginService) (app.DownloadWorker, error) {
			f.ev.add("downloads.new")
			return fakeWorker{ev: f.ev}, nil
		},
		started: func() { close(f.started) },
	}
}

type fakeWorker struct{ ev *eventLog }

func (w fakeWorker) Start(context.Context) error {
	w.ev.add("downloads.start")
	return nil
}

func (w fakeWorker) Shutdown(context.Context) error {
	w.ev.add("downloads.shutdown")
	return nil
}

type fakeLock struct {
	ev   *eventLog
	lost chan struct{}
}

func (l *fakeLock) Lost() <-chan struct{} { return l.lost }
func (l *fakeLock) Err() error            { return nil }
func (l *fakeLock) Release(context.Context) error {
	l.ev.add("lock.release")
	return nil
}

// fakeClient is an app.TelegramClient that never connects anywhere.
type fakeClient struct {
	ev       *eventLog
	done     chan struct{}
	doneOnce sync.Once
}

func newFakeClient(ev *eventLog) *fakeClient {
	return &fakeClient{ev: ev, done: make(chan struct{})}
}

func (c *fakeClient) Start(context.Context) error {
	c.ev.add("telegram.start")
	return nil
}

func (c *fakeClient) Stop() { c.doneOnce.Do(func() { close(c.done) }) }

func (c *fakeClient) Shutdown(context.Context) error {
	c.ev.add("telegram.shutdown")
	c.Stop()
	return nil
}

func (c *fakeClient) Done() <-chan struct{} { return c.done }
func (c *fakeClient) Err() error            { return nil }

func (c *fakeClient) SendCode(context.Context) (service.SentCode, error) {
	return service.SentCode{}, errors.New("fake")
}

func (c *fakeClient) SignIn(context.Context, service.CodeHandle, string) (service.TelegramUser, error) {
	return service.TelegramUser{}, errors.New("fake")
}

func (c *fakeClient) CheckPassword(context.Context, string) (service.TelegramUser, error) {
	return service.TelegramUser{}, errors.New("fake")
}

func (c *fakeClient) FetchDocument(context.Context, service.DocumentRef) (service.FetchResult, error) {
	return service.FetchResult{}, errors.New("fake: not implemented")
}

func (c *fakeClient) AuthStatus(context.Context) (service.AuthStatus, error) {
	return service.AuthStatus{}, nil
}

func (c *fakeClient) ConnectionStatus() service.ConnectionStatus {
	return service.ConnectionStatus{State: service.ConnectionConnected}
}
