package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"sync"
	"time"

	"github.com/gotd/contrib/middleware/floodwait"
	"github.com/gotd/contrib/middleware/ratelimit"
	"github.com/gotd/td/session"
	td "github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
	"go.opentelemetry.io/otel/metric"
	"golang.org/x/time/rate"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// Metadata rate limit: one request every 500ms with a burst of 3, the
// conservative pace the spike used. It applies to metadata requests only,
// never to file downloads.
const (
	metadataEvery = 500 * time.Millisecond
	metadataBurst = 3
)

// deviceModel is sent in initConnection. It names this program; it does
// not imitate an official Telegram application.
const deviceModel = "telegram-download-golang"

// ErrSessionNotFound is returned by SessionStore.Load when no session is
// stored for the account.
var ErrSessionNotFound = errors.New("telegram: no stored session")

// SessionStore persists the session. It holds the account's auth key:
// implementations must encrypt it at rest and never log it.
type SessionStore interface {
	// Load returns the stored session, or an error matching
	// ErrSessionNotFound.
	Load(ctx context.Context) ([]byte, error)
	Store(ctx context.Context, data []byte) error
}

// Config configures New.
type Config struct {
	// APIID and APIHash are the owner's application credentials.
	APIID   int
	APIHash string
	// Phone is the account's phone number, used only for login requests.
	Phone string
	// Session persists the session.
	Session SessionStore
	// AppVersion is sent as the application version; empty means "dev".
	AppVersion string
	// MeterProvider receives gotd's client metrics (connection states,
	// reconnects, lost authorization); nil disables them.
	MeterProvider metric.MeterProvider
	// Now is the clock for flood wait deadlines; nil means time.Now.
	Now func() time.Time
	// Log receives lifecycle events; nil discards them.
	Log *slog.Logger
	// DownloadThreads is the number of parallel part requests per
	// download, 1 to MaxDownloadThreads; zero means
	// DefaultDownloadThreads.
	DownloadThreads int
	// AccessHashes stores the channel access hashes the client sees; the
	// channel operations and the update stream fail without it.
	AccessHashes service.ChannelAccessHashStore
	// Updates, when set, subscribes to the account's updates for
	// WatchUpdates; nil runs without updates.
	Updates *UpdatesConfig
	// Metrics counts the flood waits the client honours; nil records
	// nothing.
	Metrics service.TelegramMetrics

	// options lets tests point the client at an in-process server.
	options func(*td.Options)
}

// Client is the Telegram client of the single account. Use Start once,
// then Shutdown; a Client cannot be restarted.
type Client struct {
	*authOps
	*fileOps
	*channelOps
	*updateOps

	client *td.Client
	waiter *floodwait.Waiter
	state  *connState
	log    *slog.Logger

	mu      sync.Mutex
	started bool
	cancel  context.CancelFunc
	done    chan struct{}
	err     error
}

var (
	_ service.TelegramAuth       = (*Client)(nil)
	_ service.TelegramConnection = (*Client)(nil)
	_ service.TelegramFiles      = (*Client)(nil)
	_ service.TelegramChannels   = (*Client)(nil)
	_ service.TelegramUpdates    = (*Client)(nil)
)

// New builds a client. It does not connect: call Start.
func New(cfg Config) (*Client, error) {
	switch {
	case cfg.APIID <= 0 || cfg.APIHash == "":
		return nil, errors.New("telegram client: api_id and api_hash are required")
	case cfg.Phone == "":
		return nil, errors.New("telegram client: phone number is required")
	case cfg.Session == nil:
		return nil, errors.New("telegram client: session store is required")
	case cfg.Updates != nil && (cfg.Updates.State == nil || cfg.Updates.UserAccessHashes == nil || cfg.AccessHashes == nil):
		return nil, errors.New("telegram client: updates need state, user and channel access hash stores")
	case cfg.DownloadThreads < 0 || cfg.DownloadThreads > MaxDownloadThreads:
		return nil, fmt.Errorf("telegram client: download threads must be between 1 and %d", MaxDownloadThreads)
	}
	if cfg.DownloadThreads == 0 {
		cfg.DownloadThreads = DefaultDownloadThreads
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.AppVersion == "" {
		cfg.AppVersion = "dev"
	}
	if cfg.Metrics == nil {
		cfg.Metrics = service.NopMetrics{}
	}
	metrics := cfg.Metrics
	log := cfg.Log
	state := newConnState(cfg.Now)

	waiter := floodwait.NewWaiter().WithCallback(func(ctx context.Context, w floodwait.FloodWait) {
		state.onFloodWait(w.Duration)
		metrics.FloodWait(ctx, w.Duration)
		log.WarnContext(ctx, "Telegram flood wait", "method", w.Name, "wait", w.Duration, "per_method", w.PerType)
	})

	// The client passes updates to the hub, which forwards them to the
	// update manager WatchUpdates runs; the manager calls Telegram through
	// the client, so it gets its API once the client exists.
	ups := newUpdateOps(cfg.Updates, cfg.AccessHashes, log)
	opts := td.Options{
		SessionStorage: sessionStorage{store: cfg.Session},
		// Without updates the client does not subscribe to them.
		UpdateHandler: ups.handler(),
		NoUpdates:     ups.handler() == nil,
		// Every request, file requests included, honours flood waits.
		Middlewares: []td.Middleware{waiter},
		Device: td.DeviceConfig{
			DeviceModel:    deviceModel,
			SystemVersion:  runtime.GOOS + "/" + runtime.GOARCH,
			AppVersion:     cfg.AppVersion,
			SystemLangCode: "en",
			LangCode:       "en",
		},
		MeterProvider: cfg.MeterProvider,
		OnConnectionState: func(st td.ConnectionState) {
			// Called synchronously by gotd: record and log, never block.
			if mapped, changed := state.onConnectionState(st); changed {
				log.Info("Telegram connection state changed", "state", mapped)
			}
		},
		OnAuthLost: func(ctx context.Context, err error) error {
			// Runs inside the client: never Shutdown or Close here. Keep
			// running so the owner can log in again through the API.
			state.onAuthLost()
			log.WarnContext(ctx, "Telegram authorization lost; a new login is required", service.LogError(sanitize(err)))
			return nil
		},
		OnFrozen: func(ctx context.Context, fs td.FreezeState) {
			state.onFrozen()
			log.ErrorContext(ctx, "Telegram account is frozen", "since", fs.Since, "until", fs.Until, "appeal_url", fs.AppealURL)
		},
	}
	if cfg.options != nil {
		cfg.options(&opts)
	}
	client := td.NewClient(cfg.APIID, cfg.APIHash, opts)

	// Login requests go through the Waiter only; metadata requests also
	// through the rate limiter, which wraps the client (and so the Waiter).
	// File requests go through FileDC, whose invokers gotd wraps with
	// Options.Middlewares (the Waiter) but never with the rate limiter.
	meta := ratelimit.New(rate.Every(metadataEvery), metadataBurst).Handle(client)
	// The update manager's difference requests are metadata requests.
	ups.api = func() updates.API { return tg.NewClient(meta) }
	return &Client{
		authOps: newAuthOps(client, meta, cfg.APIID, cfg.APIHash, cfg.Phone, state),
		fileOps: newFileOps(meta, client.FileDC, cfg.DownloadThreads),
		// Channel listing, resolution and history are metadata requests.
		channelOps: newChannelOps(meta, cfg.AccessHashes),
		updateOps:  ups,
		client:     client,
		waiter:     waiter,
		state:      state,
		log:        log,
		done:       make(chan struct{}),
	}, nil
}

// Start connects and returns once the client is ready for requests, or
// fails. ctx bounds the startup only: the client then runs until Stop or
// Shutdown.
//
// The flood wait Waiter must run for the client's whole lifetime, and gotd
// requires Waiter.Run to wrap the client. Client.Run would block for the
// lifetime and only report readiness through its callback, so instead the
// Waiter's Run hosts gotd's Start/Wait: Start inside the Waiter, with the
// Waiter's context as the client's lifetime, then Wait until the client
// stops. The Waiter therefore starts before the client and stops after it.
func (c *Client) Start(ctx context.Context) error {
	c.mu.Lock()
	if c.started {
		c.mu.Unlock()
		return errors.New("telegram client: already started")
	}
	c.started = true
	// The lifetime outlives the startup ctx; Stop and Shutdown end it.
	life, cancel := context.WithCancel(context.WithoutCancel(ctx))
	c.cancel = cancel
	c.mu.Unlock()

	c.state.setConnection(service.ConnectionConnecting)
	ready := make(chan error, 1)
	go func() {
		defer close(c.done)
		defer cancel()
		err := c.waiter.Run(life, func(wctx context.Context) error {
			if err := c.client.Start(ctx, td.WithLifetime(wctx)); err != nil {
				ready <- err
				return err
			}
			ready <- nil
			// Returns nil once the lifetime ends or Stop is called, or
			// the error that stopped the client.
			return c.client.Wait(context.WithoutCancel(wctx))
		})
		c.mu.Lock()
		c.err = err
		c.mu.Unlock()
	}()

	if err := <-ready; err != nil {
		<-c.done
		c.state.setConnection(service.ConnectionDisconnected)
		return fmt.Errorf("starting the Telegram client: %w", sanitize(err))
	}
	c.log.InfoContext(ctx, "Telegram client started")
	return nil
}

// Stop stops the client without waiting. It is safe from any goroutine,
// including gotd callbacks; use Shutdown to wait.
func (c *Client) Stop() {
	c.client.Stop()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancel != nil {
		c.cancel()
	}
}

// Shutdown stops the client and waits until it and the Waiter have stopped,
// or ctx ends. It returns the error that had stopped the client before, if
// any. Never call it from a gotd callback: use Stop.
func (c *Client) Shutdown(ctx context.Context) error {
	c.mu.Lock()
	started, cancel := c.started, c.cancel
	c.mu.Unlock()
	if !started {
		// Prevent a later Start.
		c.client.Stop()
		return nil
	}

	err := c.client.Shutdown(ctx)
	cancel()
	select {
	case <-c.done:
	case <-ctx.Done():
		return fmt.Errorf("waiting for the Telegram client to stop: %w", ctx.Err())
	}
	c.state.setConnection(service.ConnectionDisconnected)
	if err != nil {
		return fmt.Errorf("telegram client: %w", sanitize(err))
	}
	return nil
}

// Done is closed when the client has stopped for any reason. It is never
// closed for a client that was not started.
func (c *Client) Done() <-chan struct{} { return c.done }

// Err returns the error that stopped the client, or nil. Like every error
// of this package it carries no text from gotd or Telegram.
func (c *Client) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return sanitize(c.err)
}

// ConnectionStatus implements service.TelegramConnection.
func (c *Client) ConnectionStatus() service.ConnectionStatus { return c.state.status() }

// sessionStorage adapts SessionStore to gotd's session.Storage.
type sessionStorage struct{ store SessionStore }

func (s sessionStorage) LoadSession(ctx context.Context) ([]byte, error) {
	data, err := s.store.Load(ctx)
	if errors.Is(err, ErrSessionNotFound) {
		return nil, session.ErrNotFound
	}
	if err != nil {
		return nil, &storageError{op: "loading", err: err}
	}
	return data, nil
}

func (s sessionStorage) StoreSession(ctx context.Context, data []byte) error {
	if err := s.store.Store(ctx, data); err != nil {
		return &storageError{op: "storing", err: err}
	}
	return nil
}

// storageError marks a session storage failure. Its text comes from this
// program's store, not from Telegram, so sanitize keeps it.
type storageError struct {
	op  string
	err error
}

func (e *storageError) Error() string { return e.op + " the Telegram session: " + e.err.Error() }
func (e *storageError) Unwrap() error { return e.err }
