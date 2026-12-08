package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gotd/log"
	td "github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// maxChannelDifferences bounds the updates.getChannelDifference requests in
// flight across channels, so a restart after downtime catches up slowly.
const maxChannelDifferences = 2

// gapAttempts and gapRetryBase bound the retries of a gap the sink failed
// to record: 3 attempts, 1s then 2s apart.
const (
	gapAttempts  = 3
	gapRetryBase = time.Second
)

// UpdatesConfig enables the account's update stream. The channel access
// hashes come from Config.AccessHashes.
type UpdatesConfig struct {
	// State persists the common and per-channel update state, so a restart
	// resumes from it and fetches what was missed.
	State service.UpdateStateStore
	// UserAccessHashes keeps the access hashes of users the updates
	// mention.
	UserAccessHashes service.UserAccessHashStore
}

// errUpdatesDisabled is returned by WatchUpdates on a client built without
// UpdatesConfig.
var errUpdatesDisabled = errors.New("telegram: updates are disabled")

// errAlreadyWatching is returned by a second concurrent WatchUpdates.
var errAlreadyWatching = errors.New("telegram: the update manager is already running")

// updateHub is the client's update handler. It forwards updates to the
// running update manager and drops them while none runs: the next manager
// fetches what was missed from the stored state.
type updateHub struct {
	mu      sync.Mutex
	manager *updates.Manager
}

// Handle implements td.UpdateHandler.
func (h *updateHub) Handle(ctx context.Context, u tg.UpdatesClass) error {
	h.mu.Lock()
	m := h.manager
	h.mu.Unlock()
	if m == nil {
		return nil
	}
	if err := m.Handle(ctx, u); err != nil && !errors.Is(err, updates.ErrStopped) {
		return err
	}
	return nil
}

func (h *updateHub) set(m *updates.Manager) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.manager = m
}

// updateOps runs the update manager.
type updateOps struct {
	cfg    *UpdatesConfig
	hashes service.ChannelAccessHashStore
	hub    *updateHub
	log    *slog.Logger
	// api returns the API the manager calls: the rate-limited metadata
	// client.
	api func() updates.API
	// after waits between gap retries, like time.After.
	after func(time.Duration) <-chan time.Time

	mu       sync.Mutex
	watching bool
}

var _ service.TelegramUpdates = (*updateOps)(nil)

func newUpdateOps(cfg *UpdatesConfig, hashes service.ChannelAccessHashStore, log *slog.Logger) *updateOps {
	u := &updateOps{cfg: cfg, hashes: hashes, log: log, after: time.After}
	if cfg != nil {
		u.hub = &updateHub{}
	}
	return u
}

// handler returns the client's update handler, nil when updates are
// disabled.
func (u *updateOps) handler() td.UpdateHandler {
	if u.hub == nil {
		return nil
	}
	return u.hub
}

// WatchUpdates implements service.TelegramUpdates with a new
// updates.Manager for each call: it loads the stored state (or the
// server's, the first time), fetches the difference since then, and
// passes new and edited channel messages to sink. Handlers only record;
// they never call Telegram. StopOnApplyError makes a sink or storage error
// stop the manager before the state advances, so the update is delivered
// again by the next call; the caller retries. A channel gap Telegram
// cannot fill (channelDifferenceTooLong) goes to sink.HandleGap with the
// latest messages; it is retried a few times, then logged. started, when
// set, is called once the manager has loaded its state.
func (u *updateOps) WatchUpdates(ctx context.Context, userID int64, sink service.LiveSink, started func()) error {
	switch {
	case u.cfg == nil:
		return errUpdatesDisabled
	case u.cfg.State == nil || u.cfg.UserAccessHashes == nil || u.hashes == nil:
		return errors.New("telegram: updates need state, user and channel access hash stores")
	case sink == nil || userID <= 0:
		return errors.New("telegram: updates need a sink and the authorized user")
	}
	u.mu.Lock()
	if u.watching {
		u.mu.Unlock()
		return errAlreadyWatching
	}
	u.watching = true
	u.mu.Unlock()
	defer func() {
		u.mu.Lock()
		u.watching = false
		u.mu.Unlock()
	}()

	storage := &stateStorage{store: u.cfg.State}
	m := updates.New(u.managerConfig(ctx, sink, storage))
	u.hub.set(m)
	defer u.hub.set(nil)
	u.log.InfoContext(ctx, "Telegram update manager starting")
	err := m.Run(ctx, u.api(), userID, updates.AuthOptions{
		OnStart: func(ctx context.Context) {
			// The stored channels each catch up with getChannelDifference,
			// at most maxChannelDifferences at a time.
			u.log.InfoContext(ctx, "Telegram update manager started", "stored_channels", storage.channels.Load(),
				"concurrent_catch_ups", maxChannelDifferences)
			if started != nil {
				started()
			}
		},
	})
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err == nil:
		return errors.New("telegram: the update manager stopped")
	case errors.Is(err, service.ErrFenced):
		return fmt.Errorf("running the update manager: %w", service.ErrFenced)
	}
	return mapError("running the update manager", err)
}

func (u *updateOps) managerConfig(ctx context.Context, sink service.LiveSink, storage *stateStorage) updates.Config {
	log := u.log
	return updates.Config{
		Handler:          newLiveDispatcher(sink),
		StopOnApplyError: true,
		OnChannelTooLong: func(channelID int64) {
			log.WarnContext(ctx, "Telegram cannot send a channel's missed updates; recovering the gap", "channel_id", channelID)
		},
		OnChannelGap: func(gap updates.ChannelGap) { u.handleGap(ctx, sink, gap) },
		OnChannelInaccessible: func(channelID int64) {
			log.WarnContext(ctx, "A channel became inaccessible; its updates stop", "channel_id", channelID)
		},
		OnTooLong: func() {
			log.WarnContext(ctx, "Telegram cannot send the account's missed updates; channels catch up on their own")
		},
		OnLoadUserStateFailed: func() {
			log.InfoContext(ctx, "No stored update state; starting from Telegram's current state")
		},
		OnLoadChannelStateFailed: func(channelID int64) {
			log.WarnContext(ctx, "A channel's stored update state has no access hash; it is tracked again from its next update", "channel_id", channelID)
		},
		Storage:                         storage,
		AccessHasher:                    u.hashes,
		UserAccessHasher:                u.cfg.UserAccessHashes,
		Logger:                          safeLogger{log: log},
		MaxChannelDifferenceConcurrency: maxChannelDifferences,
		// Updates that arrive while the manager loads its state go through
		// gap recovery once it runs.
		BeforeRun: updates.BeforeRunBuffer,
	}
}

// handleGap passes a channel gap to the sink, retrying a failure twice
// with backoff: the callback has no error to return, and the sink stores
// the range before anything else, so a retry stores the same range. A gap
// still failing is logged with its extent for a manual backfill.
func (u *updateOps) handleGap(ctx context.Context, sink service.LiveSink, gap updates.ChannelGap) {
	g := liveGap(gap)
	var err error
attempts:
	for attempt := range gapAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				err = ctx.Err()
				break attempts
			case <-u.after(gapRetryBase << (attempt - 1)):
			}
		}
		if err = sink.HandleGap(ctx, g); err == nil || errors.Is(err, service.ErrFenced) || ctx.Err() != nil {
			break
		}
		u.log.WarnContext(ctx, "Recording a channel gap failed; retrying", "channel_id", gap.ChannelID,
			"attempt", attempt+1, "error_class", service.ErrorClass(err))
	}
	if err != nil {
		// The manager moves past the gap whatever happens here: the range
		// is lost unless backfilled by hand.
		u.log.ErrorContext(ctx, "MISSED CHANNEL UPDATES NOT RECORDED: run a manual backfill of the channel up to the top message",
			"channel_id", gap.ChannelID, "top_message_id", gap.TopMessage, "local_pts", gap.LocalPts, "remote_pts", gap.RemotePts,
			"latest_messages", len(g.Latest), "error_class", service.ErrorClass(err))
	}
}

// newLiveDispatcher passes new and edited channel messages to sink and
// ignores every other update, deletions included.
func newLiveDispatcher(sink service.LiveSink) tg.UpdateDispatcher {
	d := tg.NewUpdateDispatcher()
	d.OnNewChannelMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateNewChannelMessage) error {
		return dispatchLive(ctx, sink, e, u.Message, false)
	})
	d.OnEditChannelMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateEditChannelMessage) error {
		return dispatchLive(ctx, sink, e, u.Message, true)
	})
	return d
}

func dispatchLive(ctx context.Context, sink service.LiveSink, e tg.Entities, m tg.MessageClass, edit bool) error {
	lm, ok := liveMessage(e.Channels, m, edit)
	if !ok {
		return nil
	}
	return sink.HandleMessage(ctx, lm)
}

// liveMessage maps a channel message: the same fields the history walk
// reads. A service message has no document but still moves the channel's
// live mark; an edit of one, an empty message and a message outside a
// channel are ignored.
func liveMessage(channels map[int64]*tg.Channel, m tg.MessageClass, edit bool) (service.LiveMessage, bool) {
	var (
		peer tg.PeerClass
		out  = service.LiveMessage{Edit: edit}
	)
	switch m := m.(type) {
	case *tg.Message:
		peer = m.PeerID
		out.MessageID, out.Date, out.Noforwards, out.Document = int64(m.ID), unixTime(m.Date), m.Noforwards, historyDocument(m.Media)
	case *tg.MessageService:
		if edit {
			return service.LiveMessage{}, false
		}
		peer = m.PeerID
		out.MessageID, out.Date = int64(m.ID), unixTime(m.Date)
	default:
		return service.LiveMessage{}, false
	}
	p, ok := peer.(*tg.PeerChannel)
	if !ok {
		return service.LiveMessage{}, false
	}
	out.ChannelID = p.ChannelID
	out.Channel = channelProtection(channels, p.ChannelID)
	return out, true
}

// channelProtection reads the channel's noforwards flag from the update's
// entities. A missing or min channel says nothing reliable about it.
func channelProtection(channels map[int64]*tg.Channel, id int64) service.Protection {
	ch, ok := channels[id]
	switch {
	case !ok || ch == nil || ch.Min:
		return service.ProtectionUnknown
	case ch.Noforwards:
		return service.ProtectionProtected
	default:
		return service.ProtectionNone
	}
}

// liveGap maps a channel gap with its latest messages.
func liveGap(gap updates.ChannelGap) service.LiveGap {
	channels := tg.ChatClassArray(gap.Chats).ChannelToMap()
	out := service.LiveGap{ChannelID: gap.ChannelID, TopMessageID: int64(gap.TopMessage)}
	for _, m := range gap.Messages {
		if lm, ok := liveMessage(channels, m, false); ok && lm.ChannelID == gap.ChannelID {
			out.Latest = append(out.Latest, lm)
		}
	}
	return out
}

// stateStorage adapts service.UpdateStateStore to updates.StateStorage.
// It counts the stored channels the manager loads.
type stateStorage struct {
	store    service.UpdateStateStore
	channels atomic.Int64
}

var _ updates.StateStorage = (*stateStorage)(nil)

func (s *stateStorage) GetState(ctx context.Context, userID int64) (updates.State, bool, error) {
	st, found, err := s.store.GetState(ctx, userID)
	return updates.State{Pts: st.Pts, Qts: st.Qts, Date: st.Date, Seq: st.Seq}, found, err
}

func (s *stateStorage) SetState(ctx context.Context, userID int64, st updates.State) error {
	return s.store.SetState(ctx, userID, service.UpdateState{Pts: st.Pts, Qts: st.Qts, Date: st.Date, Seq: st.Seq})
}

func (s *stateStorage) SetPts(ctx context.Context, userID int64, pts int) error {
	return s.store.SetPts(ctx, userID, pts)
}

func (s *stateStorage) SetQts(ctx context.Context, userID int64, qts int) error {
	return s.store.SetQts(ctx, userID, qts)
}

func (s *stateStorage) SetDate(ctx context.Context, userID int64, date int) error {
	return s.store.SetDate(ctx, userID, date)
}

func (s *stateStorage) SetSeq(ctx context.Context, userID int64, seq int) error {
	return s.store.SetSeq(ctx, userID, seq)
}

func (s *stateStorage) SetDateSeq(ctx context.Context, userID int64, date, seq int) error {
	return s.store.SetDateSeq(ctx, userID, date, seq)
}

func (s *stateStorage) GetChannelPts(ctx context.Context, userID, channelID int64) (int, bool, error) {
	return s.store.GetChannelPts(ctx, userID, channelID)
}

func (s *stateStorage) SetChannelPts(ctx context.Context, userID, channelID int64, pts int) error {
	return s.store.SetChannelPts(ctx, userID, channelID, pts)
}

func (s *stateStorage) ForEachChannels(ctx context.Context, userID int64, f func(ctx context.Context, channelID int64, pts int) error) error {
	return s.store.ForEachChannels(ctx, userID, func(ctx context.Context, channelID int64, pts int) error {
		s.channels.Add(1)
		return f(ctx, channelID, pts)
	})
}

// safeLogKeys are the string attributes of gotd's update manager that hold
// no Telegram content: reasons, results and Go type names. Others, such as
// channel titles, are dropped.
var safeLogKeys = map[string]bool{"action": true, "dialog": true, "diff": true, "name": true, "reason": true, "result": true}

// safeLogger adapts slog to gotd's logger for the update manager. It
// passes numbers, flags, durations and times, the string attributes in
// safeLogKeys, and errors reduced by sanitize; it drops every other
// attribute, so no message text, update content or title is logged.
type safeLogger struct{ log *slog.Logger }

var _ log.Logger = safeLogger{}

func (l safeLogger) Enabled(ctx context.Context, level log.Level) bool {
	return l.log.Enabled(ctx, slog.Level(level))
}

func (l safeLogger) Log(ctx context.Context, level log.Level, msg string, attrs ...log.Attr) {
	out := make([]slog.Attr, 0, len(attrs))
	for _, a := range attrs {
		if sa, ok := safeAttr(a); ok {
			out = append(out, sa)
		}
	}
	l.log.LogAttrs(ctx, slog.Level(level), "Telegram updates: "+msg, out...)
}

func safeAttr(a log.Attr) (slog.Attr, bool) {
	v := a.Value
	switch v.Kind() {
	case log.KindInt64:
		return slog.Int64(a.Key, v.Int64()), true
	case log.KindUint64:
		return slog.Uint64(a.Key, v.Uint64()), true
	case log.KindFloat64:
		return slog.Float64(a.Key, v.Float64()), true
	case log.KindBool:
		return slog.Bool(a.Key, v.Bool()), true
	case log.KindDuration:
		return slog.Duration(a.Key, v.Duration()), true
	case log.KindTime:
		return slog.Time(a.Key, v.Time()), true
	case log.KindString:
		if safeLogKeys[a.Key] {
			return slog.String(a.Key, v.String()), true
		}
	case log.KindError:
		return service.LogError(sanitize(v.Error())), true
	}
	return slog.Attr{}, false
}
