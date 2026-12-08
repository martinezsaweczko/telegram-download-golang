package service

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultMimeType is the MIME filter of a channel registered without one.
const DefaultMimeType = "application/pdf"

// MIME filter limits: the filter is stored comma-joined in a 1024-character
// column.
const (
	maxMimeTypes     = 32
	maxMimeFilterLen = 1024
)

// mimeTypeRE is an exact type/subtype (RFC 6838 restricted names), lower
// case, with no wildcard and no parameters.
var mimeTypeRE = regexp.MustCompile(`^[a-z0-9][a-z0-9!#$&^_.+-]{0,126}/[a-z0-9][a-z0-9!#$&^_.+-]{0,126}$`)

// usernameRE is a Telegram username: 4 to 32 letters, digits and
// underscores, starting with a letter.
var usernameRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{3,31}$`)

// ParseMimeTypes validates a MIME filter: exact type/subtype values,
// compared case-insensitively, so they are lower-cased and deduplicated in
// order. An empty list means DefaultMimeType.
func ParseMimeTypes(in []string) ([]string, error) {
	if len(in) == 0 {
		return []string{DefaultMimeType}, nil
	}
	if len(in) > maxMimeTypes {
		return nil, fmt.Errorf("%w: at most %d MIME types", ErrInvalidArgument, maxMimeTypes)
	}
	out := make([]string, 0, len(in))
	total := 0
	for _, m := range in {
		m = strings.ToLower(strings.TrimSpace(m))
		if !mimeTypeRE.MatchString(m) {
			return nil, fmt.Errorf("%w: MIME types must be exact type/subtype values such as application/pdf", ErrInvalidArgument)
		}
		if slices.Contains(out, m) {
			continue
		}
		total += len(m) + 1
		if total-1 > maxMimeFilterLen {
			return nil, fmt.Errorf("%w: the MIME types are longer than %d characters together", ErrInvalidArgument, maxMimeFilterLen)
		}
		out = append(out, m)
	}
	return out, nil
}

// MatchesMime reports whether mime is one of filter, ignoring case.
func MatchesMime(filter []string, mime string) bool {
	mime = strings.ToLower(strings.TrimSpace(mime))
	return slices.Contains(filter, mime)
}

// LoginReader reports the login status.
type LoginReader interface {
	Status(ctx context.Context) LoginStatus
}

// readyUser returns the authorized user's ID when Telegram can be called
// now: authorized, connected and no flood wait being honoured. A request
// during a flood wait would block in the client until it ends.
func readyUser(ctx context.Context, login LoginReader) (int64, error) {
	st := login.Status(ctx)
	if st.State != StateAuthorized || st.User == nil || st.Connection.State != ConnectionConnected {
		return 0, ErrTelegramUnavailable
	}
	if st.FloodWait > 0 {
		return 0, &FloodWaitError{Wait: st.FloodWait}
	}
	return st.User.ID, nil
}

// Channel service defaults: the service itself caps the Telegram traffic
// the API can cause.
const (
	// DefaultDialogsCacheTTL is how long a dialog listing is served from
	// memory.
	DefaultDialogsCacheTTL = time.Minute
	// DefaultResolvesPerHour caps channel resolutions in any hour.
	DefaultResolvesPerHour = 20
	// DefaultMaxChannels caps the enabled channels.
	DefaultMaxChannels = 100
)

// resolveWindow is the rolling window of the resolution cap.
const resolveWindow = time.Hour

// ChannelServiceConfig configures NewChannelService.
type ChannelServiceConfig struct {
	Channels ChannelRepository
	Telegram TelegramChannels
	Login    LoginReader
	// DialogsCacheTTL is how long a dialog listing is reused; zero means
	// DefaultDialogsCacheTTL.
	DialogsCacheTTL time.Duration
	// ResolvesPerHour caps channel resolutions (registrations) in any
	// rolling hour; zero means DefaultResolvesPerHour.
	ResolvesPerHour int
	// MaxChannels caps the enabled channels; zero means DefaultMaxChannels.
	MaxChannels int
	// Changed, when set, is called after a channel was registered or
	// changed, so caches of the registered channels refresh.
	Changed func()
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// ChannelService registers channels the account can already read. It never
// joins a channel. It caps the Telegram requests it makes: dialog listings
// are cached and shared, and resolutions are limited per hour.
type ChannelService struct {
	channels    ChannelRepository
	tg          TelegramChannels
	login       LoginReader
	dialogsTTL  time.Duration
	resolveCap  int
	maxChannels int
	changed     func()
	now         func() time.Time

	mu       sync.Mutex
	dialogs  *dialogFetch
	resolves []time.Time

	// enableMu serializes the channel cap check with the write it allows.
	enableMu sync.Mutex
}

// dialogFetch is one dialog listing, in progress until done is closed.
type dialogFetch struct {
	userID  int64
	done    chan struct{}
	list    DialogList
	err     error
	fetched time.Time
}

// NewChannelService validates cfg.
func NewChannelService(cfg ChannelServiceConfig) (*ChannelService, error) {
	switch {
	case cfg.Channels == nil || cfg.Telegram == nil || cfg.Login == nil:
		return nil, errors.New("channel service: channels, telegram and login are required")
	case cfg.DialogsCacheTTL < 0 || cfg.ResolvesPerHour < 0 || cfg.MaxChannels < 0:
		return nil, errors.New("channel service: limits cannot be negative")
	}
	if cfg.DialogsCacheTTL == 0 {
		cfg.DialogsCacheTTL = DefaultDialogsCacheTTL
	}
	if cfg.ResolvesPerHour == 0 {
		cfg.ResolvesPerHour = DefaultResolvesPerHour
	}
	if cfg.MaxChannels == 0 {
		cfg.MaxChannels = DefaultMaxChannels
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Changed == nil {
		cfg.Changed = func() {}
	}
	return &ChannelService{
		channels: cfg.Channels, tg: cfg.Telegram, login: cfg.Login,
		dialogsTTL: cfg.DialogsCacheTTL, resolveCap: cfg.ResolvesPerHour, maxChannels: cfg.MaxChannels,
		changed: cfg.Changed, now: cfg.Now,
	}, nil
}

// RegisteredChannel is the result of a registration.
type RegisteredChannel struct {
	Channel Channel
	Kind    ChannelKind
	// Protected is true when the channel forbids forwarding: every document
	// found in it is recorded as skipped and never downloaded.
	Protected bool
}

// ListDialogs returns the readable channels. A listing is reused for the
// cache TTL, and concurrent calls share one fetch; a failed fetch is not
// cached.
func (s *ChannelService) ListDialogs(ctx context.Context) (DialogList, error) {
	userID, err := readyUser(ctx, s.login)
	if err != nil {
		return DialogList{}, err
	}
	s.mu.Lock()
	f := s.dialogs
	switch {
	case f == nil || f.userID != userID:
	case !isClosed(f.done):
		// A fetch is in progress: share it.
		s.mu.Unlock()
		return waitDialogs(ctx, f)
	case f.err == nil && s.now().Sub(f.fetched) < s.dialogsTTL:
		s.mu.Unlock()
		return cloneDialogs(f.list), nil
	}
	f = &dialogFetch{userID: userID, done: make(chan struct{})}
	s.dialogs = f
	s.mu.Unlock()

	list, err := s.tg.ListChannels(ctx, userID)
	s.mu.Lock()
	f.list, f.fetched = list, s.now()
	if err != nil {
		f.err = fmt.Errorf("listing Telegram channels: %w", err)
	}
	close(f.done)
	s.mu.Unlock()
	if f.err != nil {
		return DialogList{}, f.err
	}
	return cloneDialogs(list), nil
}

func waitDialogs(ctx context.Context, f *dialogFetch) (DialogList, error) {
	select {
	case <-f.done:
	case <-ctx.Done():
		return DialogList{}, ctx.Err()
	}
	if f.err != nil {
		return DialogList{}, f.err
	}
	return cloneDialogs(f.list), nil
}

func cloneDialogs(l DialogList) DialogList {
	l.Channels = slices.Clone(l.Channels)
	return l
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// allowResolve counts a channel resolution against the rolling hourly cap,
// or returns *ThrottledError with the time until the oldest one expires.
func (s *ChannelService) allowResolve() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.resolves = slices.DeleteFunc(s.resolves, func(t time.Time) bool { return now.Sub(t) >= resolveWindow })
	if len(s.resolves) >= s.resolveCap {
		return &ThrottledError{What: "channel lookups", RetryAfter: s.resolves[0].Add(resolveWindow).Sub(now)}
	}
	s.resolves = append(s.resolves, now)
	return nil
}

// checkChannelCap refuses one more enabled channel at the cap. Call it
// with enableMu held, before the write.
func (s *ChannelService) checkChannelCap(ctx context.Context) error {
	n, err := s.channels.CountEnabledChannels(ctx)
	if err != nil {
		return err
	}
	if n >= s.maxChannels {
		return fmt.Errorf("%w (%d)", ErrChannelLimit, s.maxChannels)
	}
	return nil
}

// Register resolves ref ("@username", "username" or a numeric channel ID)
// and registers the channel with the MIME filter (default PDF). The account
// must already be a member; a protected channel is registered, and the
// result says its documents will be skipped.
func (s *ChannelService) Register(ctx context.Context, ref string, mimeTypes []string) (RegisteredChannel, error) {
	mimes, err := ParseMimeTypes(mimeTypes)
	if err != nil {
		return RegisteredChannel{}, err
	}
	username, id, err := parseChannelRef(ref)
	if err != nil {
		return RegisteredChannel{}, err
	}
	userID, err := readyUser(ctx, s.login)
	if err != nil {
		return RegisteredChannel{}, err
	}
	s.enableMu.Lock()
	defer s.enableMu.Unlock()
	if err := s.checkChannelCap(ctx); err != nil {
		return RegisteredChannel{}, err
	}
	if err := s.allowResolve(); err != nil {
		return RegisteredChannel{}, err
	}
	var ch TelegramChannel
	if username != "" {
		ch, err = s.tg.ResolveUsername(ctx, userID, username)
	} else {
		ch, err = s.tg.ResolveChannelID(ctx, userID, id)
	}
	if err != nil {
		return RegisteredChannel{}, fmt.Errorf("resolving the channel: %w", err)
	}
	if ch.Left {
		return RegisteredChannel{}, ErrChannelNotJoined
	}
	row := Channel{ID: ch.ID, Username: ch.Username, Title: ch.Title, MimeTypes: mimes, Enabled: true}
	if err := s.channels.CreateChannel(ctx, row); err != nil {
		return RegisteredChannel{}, fmt.Errorf("registering channel %d: %w", ch.ID, err)
	}
	s.changed()
	stored, err := s.channels.GetChannel(ctx, ch.ID)
	if err != nil {
		return RegisteredChannel{}, fmt.Errorf("reading channel %d: %w", ch.ID, err)
	}
	return RegisteredChannel{Channel: stored, Kind: ch.Kind, Protected: ch.Protected}, nil
}

// parseChannelRef splits a reference into a username or a positive ID.
func parseChannelRef(ref string) (username string, id int64, err error) {
	ref = strings.TrimSpace(ref)
	if ref != "" && ref[0] >= '0' && ref[0] <= '9' {
		id, err := strconv.ParseInt(ref, 10, 64)
		if err != nil || id <= 0 {
			return "", 0, fmt.Errorf("%w: channel must be @username or a positive channel ID", ErrInvalidArgument)
		}
		return "", id, nil
	}
	name := strings.TrimPrefix(ref, "@")
	if !usernameRE.MatchString(name) {
		return "", 0, fmt.Errorf("%w: channel must be @username or a positive channel ID", ErrInvalidArgument)
	}
	return name, 0, nil
}

// List returns the registered channels.
func (s *ChannelService) List(ctx context.Context) ([]Channel, error) {
	return s.channels.ListChannels(ctx)
}

// Get returns a registered channel.
func (s *ChannelService) Get(ctx context.Context, id int64) (Channel, error) {
	return s.channels.GetChannel(ctx, id)
}

// Update changes a channel's enabled flag and MIME filter; nil leaves a
// field as it is, and an empty, non-nil MIME list restores the default.
// Disabling a channel cancels its active backfill.
func (s *ChannelService) Update(ctx context.Context, id int64, enabled *bool, mimeTypes []string) (Channel, error) {
	if enabled == nil && mimeTypes == nil {
		return Channel{}, fmt.Errorf("%w: nothing to update; set enabled or mime_types", ErrInvalidArgument)
	}
	u := ChannelUpdate{Enabled: enabled}
	if mimeTypes != nil {
		mimes, err := ParseMimeTypes(mimeTypes)
		if err != nil {
			return Channel{}, err
		}
		u.MimeTypes = mimes
	}
	if enabled != nil && *enabled {
		// Enabling a disabled channel counts against the cap.
		s.enableMu.Lock()
		defer s.enableMu.Unlock()
		ch, err := s.channels.GetChannel(ctx, id)
		if err != nil {
			return Channel{}, err
		}
		if !ch.Enabled {
			if err := s.checkChannelCap(ctx); err != nil {
				return Channel{}, err
			}
		}
	}
	ch, err := s.channels.UpdateChannel(ctx, id, u)
	if err != nil {
		return Channel{}, err
	}
	s.changed()
	return ch, nil
}

// Unregister disables a channel and cancels its active backfill. Its rows
// stay: documents and jobs reference them.
func (s *ChannelService) Unregister(ctx context.Context, id int64) error {
	disabled := false
	if _, err := s.channels.UpdateChannel(ctx, id, ChannelUpdate{Enabled: &disabled}); err != nil {
		return err
	}
	s.changed()
	return nil
}
