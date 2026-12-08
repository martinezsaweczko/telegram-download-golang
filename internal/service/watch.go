package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"
)

// Live watch defaults.
const (
	// DefaultGapCooldown is the minimum time between two gap jobs of a
	// channel.
	DefaultGapCooldown = 10 * time.Minute
	// DefaultGapGlobalInterval is the minimum time between two gap jobs of
	// any channels.
	DefaultGapGlobalInterval = time.Minute
	// DefaultGapMaxMessages caps the messages one gap job covers; the
	// older rest of a larger gap stays pending for later jobs.
	DefaultGapMaxMessages = 5000
	// DefaultChannelCacheTTL is how long the registered channels are
	// served from memory.
	DefaultChannelCacheTTL = 30 * time.Second
	// DefaultChannelDocsPerHour caps the live documents queued per channel
	// in an hour.
	DefaultChannelDocsPerHour = 200
	// liveWindow is the period of the per-channel cap.
	liveWindow = time.Hour
)

// ChannelLister lists the registered channels.
type ChannelLister interface {
	ListChannels(ctx context.Context) ([]Channel, error)
}

// WatchServiceConfig configures NewWatchService.
type WatchServiceConfig struct {
	// Enabled is reported in the status; a disabled watch never receives
	// updates.
	Enabled  bool
	Channels ChannelLister
	Live     LiveRepository
	Jobs     GapJobRepository
	// WakeDownloads, when set, is called after a document was queued.
	WakeDownloads func()
	// WakeBackfill, when set, is called after a gap job was queued.
	WakeBackfill func()
	// Fence is closed when the instance lock is lost: from then on the
	// service writes nothing and refuses every update with ErrFenced.
	Fence <-chan struct{}
	// GapCooldown is the minimum time between two gap jobs of a channel;
	// zero means DefaultGapCooldown.
	GapCooldown time.Duration
	// GapGlobalInterval is the minimum time between two gap jobs of any
	// channels; zero means DefaultGapGlobalInterval.
	GapGlobalInterval time.Duration
	// GapMaxMessages caps one gap job; zero means DefaultGapMaxMessages.
	GapMaxMessages int
	// ChannelCacheTTL is how long the registered channels are reused;
	// zero means DefaultChannelCacheTTL.
	ChannelCacheTTL time.Duration
	// ChannelDocsPerHour caps the live documents queued per channel and
	// hour; zero means DefaultChannelDocsPerHour.
	ChannelDocsPerHour int
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Log receives IDs and counts only, never titles, file names or
	// message text.
	Log *slog.Logger
}

// WatchStatus is the live watch's state since the process started.
type WatchStatus struct {
	Enabled bool
	// Running is true while the update manager runs.
	Running bool
	// LastUpdateAt is when the latest channel message or gap arrived; zero
	// when none has.
	LastUpdateAt time.Time
	// Recorded counts documents queued for download.
	Recorded int64
	// Skipped counts documents recorded as skipped (protected content).
	Skipped int64
	// Ignored counts messages that recorded nothing: channels not
	// registered or disabled, no document, or a MIME type outside the
	// channel's filter.
	Ignored int64
	// Duplicates counts documents that were already known.
	Duplicates int64
	// OverCap counts documents not queued because their channel reached
	// its hourly cap.
	OverCap int64
	// GapsReported counts missed ranges stored as pending.
	GapsReported int64
	// GapJobs counts the backfill jobs queued to recover missed messages.
	GapJobs int64
	// GapsDropped counts gaps of unknown extent: no message of the
	// channel known yet, or its newest message unknown.
	GapsDropped int64
	// GapsTruncated counts gap jobs that left the older part of their
	// range pending, because it was larger than the cap.
	GapsTruncated int64
}

// WatchService records what the live update stream carries: documents of
// registered, enabled channels that match their MIME filter, through the
// same deduplicating insert as a backfill. It never calls Telegram.
//
// A gap Telegram reports is stored as the channel's pending range, merged
// with any range already pending, and turned into gap backfill jobs: the
// newest GapMaxMessages at a time, at most one per channel per
// GapCooldown, one across channels per GapGlobalInterval, and never beside
// an active job. What cannot be queued at once stays pending until a job
// of the channel finishes (JobFinished) or the next sweep
// (QueuePendingGaps). It writes nothing once the instance lock is lost.
type WatchService struct {
	channels          ChannelLister
	live              LiveRepository
	jobs              GapJobRepository
	wakeDownloads     func()
	wakeBackfill      func()
	fence             <-chan struct{}
	gapCooldown       time.Duration
	gapGlobalInterval time.Duration
	gapMaxMessages    int64
	cacheTTL          time.Duration
	docsPerHour       int
	now               func() time.Time
	log               *slog.Logger

	// cacheMu guards the cache fields; it is never held during a listing.
	cacheMu  sync.Mutex
	cache    map[int64]Channel
	cacheAt  time.Time
	cacheGen uint64
	refresh  *channelRefresh

	// gapMu serializes the cooldown and budget checks with the job they
	// allow.
	gapMu sync.Mutex

	liveMu  sync.Mutex
	windows map[int64]*liveCount

	statMu sync.Mutex
	stat   WatchStatus
}

// channelRefresh is one listing of the registered channels, shared by the
// lookups that arrive while it runs.
type channelRefresh struct {
	done     chan struct{}
	channels map[int64]Channel
	err      error
}

// liveCount is a channel's live documents in the current window.
type liveCount struct {
	start   time.Time
	queued  int
	overCap int
}

var _ LiveSink = (*WatchService)(nil)

// NewWatchService validates cfg.
func NewWatchService(cfg WatchServiceConfig) (*WatchService, error) {
	switch {
	case cfg.Channels == nil || cfg.Live == nil || cfg.Jobs == nil:
		return nil, errors.New("watch service: channels, live and jobs are required")
	case cfg.GapCooldown < 0 || cfg.GapGlobalInterval < 0 || cfg.GapMaxMessages < 0 || cfg.ChannelCacheTTL < 0 || cfg.ChannelDocsPerHour < 0:
		return nil, errors.New("watch service: gap cooldown and interval, gap size, cache TTL and document cap cannot be negative")
	}
	nop := func() {}
	if cfg.WakeDownloads == nil {
		cfg.WakeDownloads = nop
	}
	if cfg.WakeBackfill == nil {
		cfg.WakeBackfill = nop
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &WatchService{
		channels: cfg.Channels, live: cfg.Live, jobs: cfg.Jobs,
		wakeDownloads: cfg.WakeDownloads, wakeBackfill: cfg.WakeBackfill,
		fence:             cfg.Fence,
		gapCooldown:       cmp.Or(cfg.GapCooldown, DefaultGapCooldown),
		gapGlobalInterval: cmp.Or(cfg.GapGlobalInterval, DefaultGapGlobalInterval),
		gapMaxMessages:    int64(cmp.Or(cfg.GapMaxMessages, DefaultGapMaxMessages)),
		cacheTTL:          cmp.Or(cfg.ChannelCacheTTL, DefaultChannelCacheTTL),
		docsPerHour:       cmp.Or(cfg.ChannelDocsPerHour, DefaultChannelDocsPerHour),
		now:               cfg.Now,
		log:               cmp.Or(cfg.Log, slog.New(slog.DiscardHandler)),
		windows:           map[int64]*liveCount{},
		stat:              WatchStatus{Enabled: cfg.Enabled},
	}, nil
}

// Status returns the watch's state and counters.
func (s *WatchService) Status(context.Context) WatchStatus {
	s.statMu.Lock()
	defer s.statMu.Unlock()
	return s.stat
}

// SetRunning records whether the update manager runs.
func (s *WatchService) SetRunning(running bool) {
	s.statMu.Lock()
	defer s.statMu.Unlock()
	s.stat.Running = running
}

// InvalidateChannels drops the cached registered channels, after one was
// registered or changed. A listing that runs meanwhile is used once, then
// listed again.
func (s *WatchService) InvalidateChannels() {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	s.cache = nil
	s.cacheGen++
}

// HandleMessage implements LiveSink. A new message raises its channel's
// live mark. A document is recorded when the channel is enabled and the
// MIME type matches: as skipped when the update shows the channel or the
// message protected, otherwise as queued, leaving an unknown channel
// protection to the download worker's refetch. Past the channel's hourly
// cap a document is not queued. Errors are database errors or ErrFenced.
func (s *WatchService) HandleMessage(ctx context.Context, m LiveMessage) error {
	if s.fenced() {
		return ErrFenced
	}
	s.touch()
	if m.ChannelID <= 0 || m.MessageID <= 0 || m.MessageID > MaxMessageID {
		s.count(func(st *WatchStatus) { st.Ignored++ })
		return nil
	}
	ch, ok, err := s.channel(ctx, m.ChannelID)
	if err != nil {
		return err
	}
	if !ok {
		s.count(func(st *WatchStatus) { st.Ignored++ })
		return nil
	}
	return s.record(ctx, ch, m)
}

// record records one message of a registered channel.
func (s *WatchService) record(ctx context.Context, ch Channel, m LiveMessage) error {
	rec := LiveRecord{ChannelID: ch.ID, Document: liveDocument(ch, m)}
	if !m.Edit {
		// The mark of a disabled channel moves too, so enabling it again
		// does not read the disabled period as missed.
		rec.MarkMessageID = m.MessageID
	}
	overCap := false
	if d := rec.Document; d != nil && d.SkipReason == "" && !s.liveAllowed(ch.ID) {
		rec.Document, overCap = nil, true
	}
	if rec.Document == nil && rec.MarkMessageID == 0 {
		s.countIgnored(ctx, ch.ID, overCap)
		return nil
	}
	if s.fenced() {
		return ErrFenced
	}
	res, err := s.live.RecordLive(ctx, rec)
	if err != nil {
		return fmt.Errorf("recording message %d of channel %d: %w", m.MessageID, ch.ID, err)
	}
	if s.fenced() {
		// The lock was lost during the write: refuse the update, so its
		// state is not stored and the next instance delivers it again.
		return ErrFenced
	}
	d := rec.Document
	switch {
	case d == nil:
		s.countIgnored(ctx, ch.ID, overCap)
	case !res.Inserted:
		s.count(func(st *WatchStatus) { st.Duplicates++ })
	case d.SkipReason != "":
		s.count(func(st *WatchStatus) { st.Skipped++ })
		s.log.InfoContext(ctx, "Live document skipped", "channel_id", ch.ID, "message_id", m.MessageID, "reason", d.SkipReason)
	default:
		s.liveQueued(ch.ID)
		s.count(func(st *WatchStatus) { st.Recorded++ })
		s.log.InfoContext(ctx, "Live document queued", "channel_id", ch.ID, "message_id", m.MessageID, "document_id", d.DocumentID)
		s.wakeDownloads()
	}
	if !m.Edit && res.PreviousMark > 0 && m.MessageID > res.PreviousMark+1 {
		// Deleted and service messages leave holes too, and gotd fetches
		// what the stream missed itself: only Telegram's gap reports
		// become jobs.
		s.log.DebugContext(ctx, "Live message past the mark", "channel_id", ch.ID,
			"previous_message_id", res.PreviousMark, "message_id", m.MessageID, "skipped_messages", m.MessageID-res.PreviousMark-1)
	}
	return nil
}

func (s *WatchService) countIgnored(ctx context.Context, channelID int64, overCap bool) {
	if overCap {
		s.liveOverCap(ctx, channelID)
		s.count(func(st *WatchStatus) { st.OverCap++ })
		return
	}
	s.count(func(st *WatchStatus) { st.Ignored++ })
}

// liveDocument returns the document to record for m, or nil when the
// channel is disabled or the message has no document matching the filter.
func liveDocument(ch Channel, m LiveMessage) *NewDocument {
	d := m.Document
	if !ch.Enabled || d == nil || !MatchesMime(ch.MimeTypes, d.MimeType) {
		return nil
	}
	doc := &NewDocument{MessageID: m.MessageID, DocumentID: d.ID, FileName: d.FileName, MimeType: d.MimeType, Size: max(d.Size, 0)}
	switch {
	case m.Channel == ProtectionProtected:
		doc.SkipReason = SkipNoforwardsChannel
	case m.Noforwards:
		doc.SkipReason = SkipNoforwardsMessage
	}
	return doc
}

// window returns the channel's current cap window; liveMu is held.
func (s *WatchService) window(ctx context.Context, channelID int64) *liveCount {
	now := s.now()
	w, ok := s.windows[channelID]
	if ok && now.Sub(w.start) < liveWindow {
		return w
	}
	if ok && w.overCap > 0 {
		s.log.WarnContext(ctx, "Live documents ignored over the channel's hourly cap in the last window",
			"channel_id", channelID, "ignored", w.overCap, "cap", s.docsPerHour)
	}
	w = &liveCount{start: now}
	s.windows[channelID] = w
	return w
}

func (s *WatchService) liveAllowed(channelID int64) bool {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	return s.window(context.Background(), channelID).queued < s.docsPerHour
}

func (s *WatchService) liveQueued(channelID int64) {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	s.window(context.Background(), channelID).queued++
}

// liveOverCap counts a document over the cap and logs the first of each
// window; the window's total is logged when it ends.
func (s *WatchService) liveOverCap(ctx context.Context, channelID int64) {
	s.liveMu.Lock()
	w := s.window(ctx, channelID)
	w.overCap++
	first := w.overCap == 1
	s.liveMu.Unlock()
	if first {
		s.log.WarnContext(ctx, "Channel reached its hourly cap of live documents; further documents in this hour are not queued, backfill them later",
			"channel_id", channelID, "cap", s.docsPerHour)
	}
}

// HandleGap implements LiveSink. It stores the messages between the newest
// one known in MySQL and the latest messages Telegram returned as the
// channel's pending range, then records those latest messages, then tries
// to queue the range. The range is stored first, so a failure returns
// before anything moved the newest known message, and a retry computes
// the same range.
func (s *WatchService) HandleGap(ctx context.Context, g LiveGap) error {
	if s.fenced() {
		return ErrFenced
	}
	s.touch()
	ch, ok, err := s.channel(ctx, g.ChannelID)
	if err != nil {
		return err
	}
	if !ok || !ch.Enabled {
		s.log.DebugContext(ctx, "Gap of a channel not watched ignored", "channel_id", g.ChannelID)
		return nil
	}
	known, err := s.live.LastKnownMessageID(ctx, ch.ID)
	if err != nil {
		return fmt.Errorf("reading the newest known message of channel %d: %w", ch.ID, err)
	}
	upper := g.TopMessageID
	var latest []LiveMessage
	for _, m := range g.Latest {
		if m.ChannelID != ch.ID || m.MessageID <= 0 || m.MessageID > MaxMessageID {
			continue
		}
		latest = append(latest, m)
		if upper == 0 || m.MessageID-1 < upper {
			upper = m.MessageID - 1
		}
	}
	slices.SortFunc(latest, func(a, b LiveMessage) int { return cmp.Compare(a.MessageID, b.MessageID) })
	s.log.WarnContext(ctx, "Telegram reported missed channel updates", "channel_id", ch.ID,
		"newest_known_message_id", known, "top_message_id", g.TopMessageID, "latest_messages", len(latest))
	stored := false
	switch {
	case known == 0:
		s.count(func(st *WatchStatus) { st.GapsDropped++ })
		s.log.WarnContext(ctx, "Gap not backfilled: no message of the channel is known yet; run a manual backfill if needed", "channel_id", ch.ID)
	case upper <= 0:
		s.count(func(st *WatchStatus) { st.GapsDropped++ })
		s.log.WarnContext(ctx, "Gap not backfilled: the channel's newest message is unknown; run a manual backfill if needed", "channel_id", ch.ID)
	case upper > known:
		if s.fenced() {
			return ErrFenced
		}
		r := GapRange{From: known + 1, To: upper}
		pending, err := s.jobs.AddPendingGap(ctx, ch.ID, r)
		if err != nil {
			return fmt.Errorf("storing the missed messages %d-%d of channel %d: %w", r.From, r.To, ch.ID, err)
		}
		stored = true
		s.count(func(st *WatchStatus) { st.GapsReported++ })
		s.log.InfoContext(ctx, "Missed messages stored as pending", "channel_id", ch.ID,
			"from_message_id", r.From, "to_message_id", r.To, "pending_from_message_id", pending.From, "pending_to_message_id", pending.To)
	}
	var errs []error
	for _, m := range latest {
		if err := s.record(ctx, ch, m); err != nil {
			errs = append(errs, err)
		}
	}
	if stored {
		s.queueGap(ctx, ch.ID)
	}
	return errors.Join(errs...)
}

// JobFinished queues the channel's pending range, if any, after one of its
// backfill jobs ended. Failures are logged; the next sweep retries.
func (s *WatchService) JobFinished(ctx context.Context, channelID int64) {
	s.queueGap(ctx, channelID)
}

// QueuePendingGaps queues the pending ranges of the enabled channels, in
// channel order, until the global budget is spent. The watch worker calls
// it periodically.
func (s *WatchService) QueuePendingGaps(ctx context.Context) error {
	if s.fenced() {
		return ErrFenced
	}
	ids, err := s.jobs.PendingGapChannels(ctx)
	if err != nil {
		return fmt.Errorf("listing the pending gaps: %w", err)
	}
	for _, id := range ids {
		if !s.queueGap(ctx, id) {
			break
		}
	}
	return nil
}

// queueGap creates a gap job for the newest part of the channel's pending
// range unless the channel's cooldown or the global interval has not
// passed, or the channel has an active job; the range then stays pending.
// It reports whether another channel may still be queued now: false once
// a job was created or the global budget is spent. Failures are logged;
// the range stays pending.
func (s *WatchService) queueGap(ctx context.Context, channelID int64) bool {
	s.gapMu.Lock()
	defer s.gapMu.Unlock()
	log := s.log.With("channel_id", channelID)
	if s.fenced() {
		return false
	}
	last, err := s.jobs.LastGapJobCreated(ctx, channelID)
	if err != nil {
		log.ErrorContext(ctx, "Pending gap not queued: reading the last gap job failed", "error_class", ErrorClass(err))
		return true
	}
	if wait := last.Add(s.gapCooldown).Sub(s.now()); !last.IsZero() && wait > 0 {
		log.DebugContext(ctx, "Pending gap waits for the channel's gap cooldown", "retry_in", wait.Round(time.Second))
		return true
	}
	newest, err := s.jobs.LastAnyGapJobCreated(ctx)
	if err != nil {
		log.ErrorContext(ctx, "Pending gap not queued: reading the last gap job failed", "error_class", ErrorClass(err))
		return false
	}
	if wait := newest.Add(s.gapGlobalInterval).Sub(s.now()); !newest.IsZero() && wait > 0 {
		log.DebugContext(ctx, "Pending gap waits for the global gap budget", "retry_in", wait.Round(time.Second))
		return false
	}
	if s.fenced() {
		return false
	}
	q, err := s.jobs.QueuePendingGap(ctx, channelID, s.gapMaxMessages)
	var active *ActiveJobError
	switch {
	case errors.As(err, &active):
		log.InfoContext(ctx, "Pending gap waits for the channel's active job", "active_job", active.JobID)
		return true
	case errors.Is(err, ErrJobActive), errors.Is(err, ErrChannelDisabled), errors.Is(err, ErrChannelNotFound):
		log.InfoContext(ctx, "Pending gap not queued now", "error_class", ErrorClass(err))
		return true
	case err != nil:
		log.ErrorContext(ctx, "Pending gap not queued; retrying later", "error_class", ErrorClass(err))
		return true
	case q.Job == nil:
		return true
	}
	s.count(func(st *WatchStatus) { st.GapJobs++ })
	log.InfoContext(ctx, "Gap backfill queued", "job", q.Job.ID, "from_message_id", q.Job.FromMessageID, "to_message_id", q.Job.ToMessageID)
	if !q.Remaining.IsZero() {
		s.count(func(st *WatchStatus) { st.GapsTruncated++ })
		log.WarnContext(ctx, "Gap larger than the cap; its older part stays pending for later jobs",
			"cap", s.gapMaxMessages, "pending_from_message_id", q.Remaining.From, "pending_to_message_id", q.Remaining.To)
	}
	s.wakeBackfill()
	return false
}

// channel returns a registered channel from the cache, refreshing it when
// older than the TTL. One listing runs at a time, without the cache lock;
// lookups that arrive meanwhile share its result.
func (s *WatchService) channel(ctx context.Context, id int64) (Channel, bool, error) {
	s.cacheMu.Lock()
	if s.cache != nil && s.now().Sub(s.cacheAt) < s.cacheTTL {
		ch, ok := s.cache[id]
		s.cacheMu.Unlock()
		return ch, ok, nil
	}
	if r := s.refresh; r != nil {
		s.cacheMu.Unlock()
		select {
		case <-r.done:
		case <-ctx.Done():
			return Channel{}, false, ctx.Err()
		}
		if r.err != nil {
			return Channel{}, false, r.err
		}
		ch, ok := r.channels[id]
		return ch, ok, nil
	}
	r := &channelRefresh{done: make(chan struct{})}
	s.refresh = r
	gen := s.cacheGen
	s.cacheMu.Unlock()

	list, err := s.channels.ListChannels(ctx)
	if err != nil {
		r.err = fmt.Errorf("listing the registered channels: %w", err)
	} else {
		r.channels = make(map[int64]Channel, len(list))
		for _, ch := range list {
			r.channels[ch.ID] = ch
		}
	}
	s.cacheMu.Lock()
	s.refresh = nil
	if err == nil && gen == s.cacheGen {
		s.cache, s.cacheAt = r.channels, s.now()
	}
	s.cacheMu.Unlock()
	close(r.done)
	if r.err != nil {
		return Channel{}, false, r.err
	}
	ch, ok := r.channels[id]
	return ch, ok, nil
}

func (s *WatchService) touch() {
	now := s.now()
	s.count(func(st *WatchStatus) { st.LastUpdateAt = now })
}

func (s *WatchService) count(f func(*WatchStatus)) {
	s.statMu.Lock()
	defer s.statMu.Unlock()
	f(&s.stat)
}

func (s *WatchService) fenced() bool {
	select {
	case <-s.fence:
		return true
	default:
		return false
	}
}
