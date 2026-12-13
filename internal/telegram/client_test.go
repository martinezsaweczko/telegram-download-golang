package telegram

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	td "github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/tgtest"
	"github.com/gotd/td/tgtest/cluster"
	"github.com/gotd/td/transport"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

const testDC = 2

// lockedStore is a concurrency-safe in-memory SessionStore.
type lockedStore struct {
	mu   sync.Mutex
	data []byte
}

func (s *lockedStore) Load(context.Context) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data == nil {
		return nil, ErrSessionNotFound
	}
	return append([]byte(nil), s.data...), nil
}

func (s *lockedStore) Store(_ context.Context, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data = append([]byte(nil), data...)
	return nil
}

// startCluster runs an in-process MTProto server on loopback (gotd's
// tgtest), so the client is exercised end to end without contacting
// Telegram. setup registers the RPC handlers of the DC.
//
// Tests that use it must not run in parallel: under load (coverage, the
// integration tests, other packages) concurrent MTProto key exchanges
// starved each other and Start missed its one-minute deadline.
func startCluster(t *testing.T, setup func(d *tgtest.Dispatcher)) *cluster.Cluster {
	t.Helper()
	c := cluster.NewCluster(cluster.Options{Protocol: transport.Intermediate})
	setup(c.Dispatch(testDC, "dc"))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Up(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("cluster stopped with: %v", err)
		}
	})
	select {
	case <-c.Ready():
	case err := <-done:
		t.Fatalf("cluster: %v", err)
	}
	return c
}

func newClusterClient(t *testing.T, c *cluster.Cluster, store SessionStore) *Client {
	t.Helper()
	return newClusterClientWith(t, c, store, nil)
}

// floodCounter records the flood waits the client reports.
type floodCounter struct {
	mu    sync.Mutex
	waits []time.Duration
}

func (f *floodCounter) FloodWait(_ context.Context, d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.waits = append(f.waits, d)
}

func (f *floodCounter) got() []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.waits)
}

// newClusterClientWith is newClusterClient with metrics.
func newClusterClientWith(t *testing.T, c *cluster.Cluster, store SessionStore, metrics service.TelegramMetrics) *Client {
	t.Helper()
	client, err := New(Config{
		Metrics: metrics,
		APIID:   testAPIID,
		APIHash: testAPIHash,
		Phone:   testPhone,
		Session: store,
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		options: func(o *td.Options) {
			o.PublicKeys = c.Keys()
			o.Resolver = c.Resolver()
			o.DCList = c.List()
			o.DC = testDC
		},
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return client
}

// TestClientLifecycleAndLogin starts the client, logs in through the real
// gotd client, the flood wait Waiter and the rate limiter, and shuts down.
// The first sign in gets FLOOD_WAIT_1: the Waiter must be running to wait
// it out and retry, and its callback must report the wait.
func TestClientLifecycleAndLogin(t *testing.T) {
	if testing.Short() {
		t.Skip("runs an in-process MTProto server")
	}
	var signIns atomic.Int32
	c := startCluster(t, func(d *tgtest.Dispatcher) {
		d.HandleFunc(tg.AuthSendCodeRequestTypeID, func(s *tgtest.Server, req *tgtest.Request) error {
			return s.SendResult(req, &tg.AuthSentCode{Type: &tg.AuthSentCodeTypeApp{}, PhoneCodeHash: testCodeHash})
		})
		d.HandleFunc(tg.AuthSignInRequestTypeID, func(s *tgtest.Server, req *tgtest.Request) error {
			if signIns.Add(1) == 1 {
				return s.SendErr(req, tgerr.New(420, "FLOOD_WAIT_1"))
			}
			return s.SendResult(req, &tg.AuthAuthorization{User: &tg.User{ID: 42, Username: "owner"}})
		})
		d.HandleFunc(tg.UsersGetUsersRequestTypeID, func(s *tgtest.Server, req *tgtest.Request) error {
			return s.SendVector(req, &tg.User{ID: 42, Username: "owner", Self: true})
		})
	})
	store := &lockedStore{}
	floods := &floodCounter{}
	client := newClusterClientWith(t, c, store, floods)

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if err := client.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if err := client.Start(ctx); err == nil {
		t.Error("second Start() = nil, want an error")
	}
	// gotd reports the connection state through a callback that can run just
	// after Start returns, so poll on a deadline instead of reading once.
	if st := waitConnectionState(t, client, service.ConnectionConnected, 10*time.Second); st != service.ConnectionConnected {
		t.Errorf("connection state after Start = %s, want connected", st)
	}

	sent, err := client.SendCode(ctx)
	if err != nil {
		t.Fatalf("SendCode() error = %v", err)
	}
	user, err := client.SignIn(ctx, sent.Handle, testCode)
	if err != nil {
		t.Fatalf("SignIn() error = %v", err)
	}
	if user.ID != 42 || signIns.Load() != 2 {
		t.Errorf("SignIn() = %+v after %d attempts, want user 42 after a flood wait retry", user, signIns.Load())
	}
	if until := client.ConnectionStatus().FloodWaitUntil; until.IsZero() {
		t.Error("the flood wait was not reported")
	}
	if got := floods.got(); !slices.Equal(got, []time.Duration{time.Second}) {
		t.Errorf("flood waits counted = %v, want one of 1s", got)
	}
	if st, err := client.AuthStatus(ctx); err != nil || !st.Authorized {
		t.Errorf("AuthStatus() = %+v, %v", st, err)
	}
	if data, _ := store.Load(ctx); len(data) == 0 {
		t.Error("no session was stored")
	}

	if err := client.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	select {
	case <-client.Done():
	default:
		t.Error("Done() not closed after Shutdown")
	}
	if err := client.Err(); err != nil {
		t.Errorf("Err() after a clean Shutdown = %v", err)
	}
	if _, err := client.SendCode(ctx); err == nil {
		t.Error("SendCode() after Shutdown = nil error")
	}
}

// TestClientLongFloodWaitIsTyped: a flood wait above the Waiter's maximum
// is returned through the real Waiter, not waited out, and still maps to
// the typed error with its duration.
func TestClientLongFloodWaitIsTyped(t *testing.T) {
	if testing.Short() {
		t.Skip("runs an in-process MTProto server")
	}
	var signIns atomic.Int32
	c := startCluster(t, func(d *tgtest.Dispatcher) {
		d.HandleFunc(tg.AuthSignInRequestTypeID, func(s *tgtest.Server, req *tgtest.Request) error {
			signIns.Add(1)
			return s.SendErr(req, tgerr.New(420, "FLOOD_WAIT_3600"))
		})
	})
	client := newClusterClient(t, c, &lockedStore{})
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if err := client.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	t.Cleanup(func() { _ = client.Shutdown(context.Background()) })

	_, err := client.SignIn(ctx, service.NewCodeHandle(testCodeHash), testCode)
	var flood *service.FloodWaitError
	if !errors.As(err, &flood) || flood.Wait != time.Hour {
		t.Fatalf("SignIn() error = %v, want a FloodWaitError of 1h", err)
	}
	var rpc *service.RPCError
	if !errors.As(err, &rpc) || rpc.Code != 420 || rpc.Type != "FLOOD_WAIT" {
		t.Errorf("SignIn() error = %v, want the RPC code and type kept", err)
	}
	if n := signIns.Load(); n != 1 {
		t.Errorf("sign in sent %d times, want 1 (no retry past the maximum wait)", n)
	}
	if until := client.ConnectionStatus().FloodWaitUntil; time.Until(until) < 59*time.Minute {
		t.Errorf("FloodWaitUntil = %v, want about an hour ahead", until)
	}
}

func TestClientStopEndsTheClient(t *testing.T) {
	if testing.Short() {
		t.Skip("runs an in-process MTProto server")
	}
	c := startCluster(t, func(*tgtest.Dispatcher) {})
	client := newClusterClient(t, c, &lockedStore{})
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if err := client.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	client.Stop()
	select {
	case <-client.Done():
	case <-ctx.Done():
		t.Fatal("Done() not closed after Stop")
	}
	if err := client.Shutdown(ctx); err != nil {
		t.Errorf("Shutdown() after Stop error = %v", err)
	}
}

func TestClientStartFailsWithinItsContext(t *testing.T) {
	if testing.Short() {
		t.Skip("runs an in-process MTProto server")
	}
	c := startCluster(t, func(*tgtest.Dispatcher) {})
	client := newClusterClient(t, c, &lockedStore{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := client.Start(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Start() with a cancelled context error = %v, want context.Canceled", err)
	}
	select {
	case <-client.Done():
	default:
		t.Error("Done() not closed after a failed Start")
	}
	if err := client.Shutdown(t.Context()); err != nil {
		t.Errorf("Shutdown() after a failed Start error = %v", err)
	}
}

// waitConnectionState polls the client's connection state until it equals
// want or the timeout passes, and returns the last state seen.
func waitConnectionState(t *testing.T, c *Client, want service.ConnectionState, timeout time.Duration) service.ConnectionState {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		st := c.ConnectionStatus().State
		if st == want {
			return st
		}
		select {
		case <-deadline.C:
			return st
		case <-tick.C:
		}
	}
}
