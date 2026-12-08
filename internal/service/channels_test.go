package service

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// memChannels is a ChannelRepository in memory.
type memChannels struct {
	mu        sync.Mutex
	rows      map[int64]Channel
	cancelled []int64
}

func newMemChannels() *memChannels { return &memChannels{rows: map[int64]Channel{}} }

func (m *memChannels) CreateChannel(_ context.Context, ch Channel) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.rows[ch.ID]; ok {
		return ErrChannelExists
	}
	m.rows[ch.ID] = ch
	return nil
}

func (m *memChannels) GetChannel(_ context.Context, id int64) (Channel, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ch, ok := m.rows[id]
	if !ok {
		return Channel{}, ErrChannelNotFound
	}
	return ch, nil
}

func (m *memChannels) CountEnabledChannels(context.Context) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, ch := range m.rows {
		if ch.Enabled {
			n++
		}
	}
	return n, nil
}

func (m *memChannels) ListChannels(context.Context) ([]Channel, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Channel
	for _, ch := range m.rows {
		out = append(out, ch)
	}
	slices.SortFunc(out, func(a, b Channel) int { return int(a.ID - b.ID) })
	return out, nil
}

func (m *memChannels) UpdateChannel(_ context.Context, id int64, u ChannelUpdate) (Channel, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ch, ok := m.rows[id]
	if !ok {
		return Channel{}, ErrChannelNotFound
	}
	if u.Enabled != nil {
		ch.Enabled = *u.Enabled
		if !*u.Enabled {
			m.cancelled = append(m.cancelled, id)
		}
	}
	if u.MimeTypes != nil {
		ch.MimeTypes = u.MimeTypes
	}
	m.rows[id] = ch
	return ch, nil
}

// fakeTGChannels answers channel lookups from a fixed set.
type fakeTGChannels struct {
	byName map[string]TelegramChannel
	byID   map[int64]TelegramChannel
	err    error
	calls  []string
	users  []int64
}

func (f *fakeTGChannels) ListChannels(_ context.Context, userID int64) (DialogList, error) {
	f.calls = append(f.calls, "list")
	f.users = append(f.users, userID)
	if f.err != nil {
		return DialogList{}, f.err
	}
	var out []TelegramChannel
	for _, ch := range f.byID {
		out = append(out, ch)
	}
	return DialogList{Channels: out}, nil
}

func (f *fakeTGChannels) ResolveUsername(_ context.Context, userID int64, name string) (TelegramChannel, error) {
	f.calls = append(f.calls, "name:"+name)
	f.users = append(f.users, userID)
	if f.err != nil {
		return TelegramChannel{}, f.err
	}
	ch, ok := f.byName[name]
	if !ok {
		return TelegramChannel{}, ErrTelegramChannelNotFound
	}
	return ch, nil
}

func (f *fakeTGChannels) ResolveChannelID(_ context.Context, userID, id int64) (TelegramChannel, error) {
	f.calls = append(f.calls, "id")
	f.users = append(f.users, userID)
	if f.err != nil {
		return TelegramChannel{}, f.err
	}
	ch, ok := f.byID[id]
	if !ok {
		return TelegramChannel{}, ErrChannelNotJoined
	}
	return ch, nil
}

func (f *fakeTGChannels) History(context.Context, HistoryRequest) (HistoryPage, error) {
	return HistoryPage{}, errors.New("not used")
}

// fixedLogin reports a fixed login status.
type fixedLogin struct{ st LoginStatus }

func (l fixedLogin) Status(context.Context) LoginStatus { return l.st }

func readyStatus() LoginStatus {
	return LoginStatus{State: StateAuthorized, User: &TelegramUser{ID: 42}, Connection: ConnectionStatus{State: ConnectionConnected}}
}

func newChannelService(t *testing.T, tg *fakeTGChannels, st LoginStatus) (*ChannelService, *memChannels) {
	t.Helper()
	repo := newMemChannels()
	svc, err := NewChannelService(ChannelServiceConfig{Channels: repo, Telegram: tg, Login: fixedLogin{st}})
	if err != nil {
		t.Fatal(err)
	}
	return svc, repo
}

func TestParseMimeTypes(t *testing.T) {
	tests := []struct {
		name    string
		in      []string
		want    []string
		wantErr bool
	}{
		{name: "default", in: nil, want: []string{"application/pdf"}},
		{name: "empty list", in: []string{}, want: []string{"application/pdf"}},
		{name: "normalized and deduplicated", in: []string{" Application/PDF ", "application/pdf", "application/epub+zip"}, want: []string{"application/pdf", "application/epub+zip"}},
		{name: "vendor type", in: []string{"application/vnd.openxmlformats-officedocument.wordprocessingml.document"}, want: []string{"application/vnd.openxmlformats-officedocument.wordprocessingml.document"}},
		{name: "wildcard", in: []string{"application/*"}, wantErr: true},
		{name: "no subtype", in: []string{"application"}, wantErr: true},
		{name: "parameters", in: []string{"text/plain; charset=utf-8"}, wantErr: true},
		{name: "comma", in: []string{"application/pdf,text/plain"}, wantErr: true},
		{name: "empty item", in: []string{""}, wantErr: true},
		{name: "two slashes", in: []string{"a/b/c"}, wantErr: true},
	}
	many := make([]string, maxMimeTypes+1)
	for i := range many {
		many[i] = "application/x-" + strings.Repeat("a", i+1)
	}
	tests = append(tests, struct {
		name    string
		in      []string
		want    []string
		wantErr bool
	}{name: "over the count limit", in: many, wantErr: true})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseMimeTypes(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ParseMimeTypes() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				if !errors.Is(err, ErrInvalidArgument) {
					t.Errorf("error %v does not match ErrInvalidArgument", err)
				}
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ParseMimeTypes() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRegisterChannel(t *testing.T) {
	pub := TelegramChannel{ID: 1001, Title: "Papers", Username: "papers", Kind: ChannelBroadcast}
	prot := TelegramChannel{ID: 1002, Title: "Locked", Kind: ChannelSupergroup, Protected: true}
	tg := &fakeTGChannels{byName: map[string]TelegramChannel{"papers": pub}, byID: map[int64]TelegramChannel{1002: prot}}

	tests := []struct {
		name       string
		ref        string
		mime       []string
		wantID     int64
		wantMime   []string
		wantProt   bool
		wantErr    error
		wantLookup string
	}{
		{name: "by username", ref: "@papers", wantID: 1001, wantMime: []string{"application/pdf"}, wantLookup: "name:papers"},
		{name: "by username without at", ref: "papers", wantID: 1001, wantMime: []string{"application/pdf"}, wantLookup: "name:papers"},
		{name: "by ID, protected", ref: "1002", mime: []string{"application/epub+zip"}, wantID: 1002, wantMime: []string{"application/epub+zip"}, wantProt: true, wantLookup: "id"},
		{name: "unknown username", ref: "@nobody", wantErr: ErrTelegramChannelNotFound},
		{name: "not joined", ref: "999", wantErr: ErrChannelNotJoined},
		{name: "empty", ref: "", wantErr: ErrInvalidArgument},
		{name: "bad username", ref: "@a-b", wantErr: ErrInvalidArgument},
		{name: "link", ref: "https://t.me/papers", wantErr: ErrInvalidArgument},
		{name: "zero ID", ref: "0", wantErr: ErrInvalidArgument},
		{name: "negative ID", ref: "-1001", wantErr: ErrInvalidArgument},
		{name: "bad MIME", ref: "@papers", mime: []string{"pdf"}, wantErr: ErrInvalidArgument},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tg.calls, tg.users = nil, nil
			svc, repo := newChannelService(t, tg, readyStatus())
			got, err := svc.Register(t.Context(), tt.ref, tt.mime)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Register() error = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr != nil {
				if len(repo.rows) != 0 {
					t.Error("a refused channel was stored")
				}
				return
			}
			if got.Channel.ID != tt.wantID || !reflect.DeepEqual(got.Channel.MimeTypes, tt.wantMime) || got.Protected != tt.wantProt || !got.Channel.Enabled {
				t.Errorf("Register() = %+v", got)
			}
			if stored := repo.rows[tt.wantID]; !reflect.DeepEqual(stored, got.Channel) {
				t.Errorf("stored %+v, returned %+v", stored, got.Channel)
			}
			if len(tg.calls) != 1 || tg.calls[0] != tt.wantLookup || tg.users[0] != 42 {
				t.Errorf("Telegram calls = %v for users %v", tg.calls, tg.users)
			}
		})
	}

	t.Run("already registered", func(t *testing.T) {
		svc, _ := newChannelService(t, tg, readyStatus())
		if _, err := svc.Register(t.Context(), "@papers", nil); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Register(t.Context(), "@papers", nil); !errors.Is(err, ErrChannelExists) {
			t.Fatalf("second Register() error = %v, want ErrChannelExists", err)
		}
	})
}

func TestTelegramEndpointsNeedAReadyClient(t *testing.T) {
	tests := []struct {
		name    string
		st      LoginStatus
		wantErr error
	}{
		{name: "unauthorized", st: LoginStatus{State: StateUnauthorized, Connection: ConnectionStatus{State: ConnectionConnected}}, wantErr: ErrTelegramUnavailable},
		{name: "disconnected", st: LoginStatus{State: StateAuthorized, User: &TelegramUser{ID: 1}, Connection: ConnectionStatus{State: ConnectionDisconnected}}, wantErr: ErrTelegramUnavailable},
		{name: "flood wait", st: func() LoginStatus { s := readyStatus(); s.FloodWait = 3 * time.Second; return s }()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tg := &fakeTGChannels{}
			svc, _ := newChannelService(t, tg, tt.st)
			_, err1 := svc.ListDialogs(t.Context())
			_, err2 := svc.Register(t.Context(), "@papers", nil)
			for _, err := range []error{err1, err2} {
				if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
					t.Errorf("error = %v, want %v", err, tt.wantErr)
				}
				var flood *FloodWaitError
				if tt.wantErr == nil && (!errors.As(err, &flood) || flood.Wait != 3*time.Second) {
					t.Errorf("error = %v, want a flood wait of 3s", err)
				}
			}
			if len(tg.calls) != 0 {
				t.Errorf("Telegram was called: %v", tg.calls)
			}
		})
	}
}

func TestListDialogsPassesTelegramErrors(t *testing.T) {
	flood := &FloodWaitError{Wait: time.Minute}
	svc, _ := newChannelService(t, &fakeTGChannels{err: flood}, readyStatus())
	if _, err := svc.ListDialogs(t.Context()); !errors.Is(err, flood) {
		t.Fatalf("ListDialogs() error = %v", err)
	}
}

func TestUpdateAndUnregisterChannel(t *testing.T) {
	svc, repo := newChannelService(t, &fakeTGChannels{}, readyStatus())
	repo.rows[5] = Channel{ID: 5, Title: "t", MimeTypes: []string{"application/pdf"}, Enabled: true}

	if _, err := svc.Update(t.Context(), 5, nil, nil); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("empty update error = %v", err)
	}
	if _, err := svc.Update(t.Context(), 5, nil, []string{"bad"}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("bad MIME update error = %v", err)
	}
	if _, err := svc.Update(t.Context(), 6, new(true), nil); !errors.Is(err, ErrChannelNotFound) {
		t.Errorf("unknown channel error = %v", err)
	}
	ch, err := svc.Update(t.Context(), 5, nil, []string{"Text/Plain"})
	if err != nil || !reflect.DeepEqual(ch.MimeTypes, []string{"text/plain"}) || !ch.Enabled {
		t.Fatalf("Update() = %+v, %v", ch, err)
	}
	// An empty list restores the default.
	if ch, err = svc.Update(t.Context(), 5, nil, []string{}); err != nil || !reflect.DeepEqual(ch.MimeTypes, []string{"application/pdf"}) {
		t.Fatalf("Update(empty) = %+v, %v", ch, err)
	}
	if err := svc.Unregister(t.Context(), 5); err != nil {
		t.Fatal(err)
	}
	if repo.rows[5].Enabled || !slices.Equal(repo.cancelled, []int64{5}) {
		t.Errorf("after Unregister: %+v, cancelled %v", repo.rows[5], repo.cancelled)
	}
	if _, ok := repo.rows[5]; !ok {
		t.Error("Unregister deleted the row")
	}
	if err := svc.Unregister(t.Context(), 9); !errors.Is(err, ErrChannelNotFound) {
		t.Errorf("Unregister(unknown) error = %v", err)
	}
}

// blockingDialogs is a TelegramChannels whose listings block until
// release is closed, and count calls.
type blockingDialogs struct {
	fakeTGChannels
	mu      sync.Mutex
	n       int
	started chan struct{}
	release chan struct{}
	err     error
}

func (b *blockingDialogs) ListChannels(context.Context, int64) (DialogList, error) {
	b.mu.Lock()
	b.n++
	n := b.n
	b.mu.Unlock()
	if n == 1 {
		close(b.started)
	}
	<-b.release
	if b.err != nil {
		return DialogList{}, b.err
	}
	return DialogList{Channels: []TelegramChannel{{ID: int64(n)}}}, nil
}

func (b *blockingDialogs) calls() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.n
}

func TestListDialogsIsCachedAndShared(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	clock := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }
	tg := &blockingDialogs{started: make(chan struct{}), release: make(chan struct{})}
	svc, err := NewChannelService(ChannelServiceConfig{Channels: newMemChannels(), Telegram: tg, Login: fixedLogin{readyStatus()}, Now: clock})
	if err != nil {
		t.Fatal(err)
	}

	const callers = 5
	results := make(chan DialogList, callers)
	go func() {
		l, err := svc.ListDialogs(t.Context())
		if err != nil {
			t.Error(err)
		}
		results <- l
	}()
	<-tg.started
	var wg sync.WaitGroup
	for range callers - 1 {
		wg.Go(func() {
			l, err := svc.ListDialogs(t.Context())
			if err != nil {
				t.Error(err)
			}
			results <- l
		})
	}
	// The followers find the fetch in progress before it is released only
	// if they have entered; either way the cache serves them afterwards.
	close(tg.release)
	wg.Wait()
	for range callers {
		if l := <-results; len(l.Channels) != 1 || l.Channels[0].ID != 1 {
			t.Errorf("listing = %+v, want the first fetch", l)
		}
	}
	if n := tg.calls(); n != 1 {
		t.Fatalf("Telegram listings = %d, want 1 for %d concurrent calls", n, callers)
	}

	clockMu.Lock()
	now = now.Add(DefaultDialogsCacheTTL - time.Second)
	clockMu.Unlock()
	if _, err := svc.ListDialogs(t.Context()); err != nil || tg.calls() != 1 {
		t.Fatalf("within the TTL: %v, %d listings", err, tg.calls())
	}
	clockMu.Lock()
	now = now.Add(time.Second)
	clockMu.Unlock()
	if l, err := svc.ListDialogs(t.Context()); err != nil || tg.calls() != 2 || l.Channels[0].ID != 2 {
		t.Fatalf("after the TTL: %+v, %v, %d listings", l, err, tg.calls())
	}
}

func TestListDialogsDoesNotCacheErrors(t *testing.T) {
	tg := &blockingDialogs{started: make(chan struct{}), release: make(chan struct{}), err: &RPCError{Code: 500, Type: "INTERNAL"}}
	close(tg.release)
	svc, _ := NewChannelService(ChannelServiceConfig{Channels: newMemChannels(), Telegram: tg, Login: fixedLogin{readyStatus()}})
	for range 2 {
		if _, err := svc.ListDialogs(t.Context()); err == nil {
			t.Fatal("ListDialogs() succeeded")
		}
	}
	if tg.calls() != 2 {
		t.Errorf("listings = %d, want 2: a failure is not cached", tg.calls())
	}
}

func TestRegisterCapsResolutionsPerHour(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	tg := &fakeTGChannels{byName: map[string]TelegramChannel{}}
	repo := newMemChannels()
	svc, err := NewChannelService(ChannelServiceConfig{Channels: repo, Telegram: tg, Login: fixedLogin{readyStatus()},
		ResolvesPerHour: 3, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		// Unknown usernames still count: each one is a Telegram request.
		if _, err := svc.Register(t.Context(), "@nobody"+strconv.Itoa(i), nil); !errors.Is(err, ErrTelegramChannelNotFound) {
			t.Fatalf("lookup %d error = %v", i, err)
		}
		now = now.Add(10 * time.Minute)
	}
	_, err = svc.Register(t.Context(), "@another", nil)
	var throttled *ThrottledError
	if !errors.As(err, &throttled) || throttled.RetryAfter != 30*time.Minute {
		t.Fatalf("fourth lookup error = %v, want a retry after 30m", err)
	}
	if len(tg.calls) != 3 {
		t.Errorf("Telegram calls = %v, want 3", tg.calls)
	}
	now = now.Add(30 * time.Minute)
	if _, err := svc.Register(t.Context(), "@another", nil); !errors.Is(err, ErrTelegramChannelNotFound) {
		t.Fatalf("after the window error = %v", err)
	}
}

func TestChannelCap(t *testing.T) {
	tg := &fakeTGChannels{byID: map[int64]TelegramChannel{3: {ID: 3, Title: "c", Kind: ChannelBroadcast}}}
	repo := newMemChannels()
	repo.rows[1] = Channel{ID: 1, Enabled: true}
	repo.rows[2] = Channel{ID: 2, Enabled: false}
	svc, err := NewChannelService(ChannelServiceConfig{Channels: repo, Telegram: tg, Login: fixedLogin{readyStatus()}, MaxChannels: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Register(t.Context(), "3", nil); !errors.Is(err, ErrChannelLimit) {
		t.Errorf("Register() at the cap error = %v", err)
	}
	if len(tg.calls) != 0 {
		t.Errorf("Telegram called at the cap: %v", tg.calls)
	}
	if _, err := svc.Update(t.Context(), 2, new(true), nil); !errors.Is(err, ErrChannelLimit) {
		t.Errorf("enabling at the cap error = %v", err)
	}
	// Changing an enabled channel, or one already enabled, is allowed.
	if _, err := svc.Update(t.Context(), 1, new(true), []string{"text/plain"}); err != nil {
		t.Errorf("updating an enabled channel error = %v", err)
	}
	if err := svc.Unregister(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Register(t.Context(), "3", nil); err != nil {
		t.Errorf("Register() below the cap error = %v", err)
	}
}

func TestChannelChangesNotify(t *testing.T) {
	tg := &fakeTGChannels{}
	repo := newMemChannels()
	changes := 0
	svc, err := NewChannelService(ChannelServiceConfig{Channels: repo, Telegram: tg, Login: fixedLogin{readyStatus()}, Changed: func() { changes++ }})
	if err != nil {
		t.Fatal(err)
	}
	repo.rows[1001] = Channel{ID: 1001, Title: "Papers", MimeTypes: []string{"application/pdf"}, Enabled: true}
	disabled := false
	if _, err := svc.Update(t.Context(), 1001, &disabled, nil); err != nil {
		t.Fatal(err)
	}
	if err := svc.Unregister(t.Context(), 1001); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Update(t.Context(), 5, &disabled, nil); err == nil {
		t.Fatal("Update of an unknown channel succeeded")
	}
	if changes != 2 {
		t.Errorf("Changed called %d times, want 2 (not after a failed update)", changes)
	}
}
