package service

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// memLive is a LiveRepository and GapJobRepository in memory. Documents
// deduplicate on (channel, message, document) like the MySQL insert, and
// a skip turns a queued or failed row skipped.
type memLive struct {
	mu      sync.Mutex
	marks   map[int64]int64
	docs    map[[3]int64]*memLiveDoc
	order   [][3]int64
	cursor  map[int64]int64
	gapJobs []Job
	active  map[int64]int64 // channel -> active job ID
	lastGap map[int64]time.Time
	pending map[int64]GapRange
	now     func() time.Time
	err     error
	// gapErrs fail the next AddPendingGap calls; queueErrs the next
	// QueuePendingGap calls.
	gapErrs, queueErrs int
	// onRecord runs inside RecordLive, after the write.
	onRecord func()
	writes   int
}

type memLiveDoc struct {
	doc    NewDocument
	status string
}

func newMemLive() *memLive {
	return &memLive{
		marks: map[int64]int64{}, docs: map[[3]int64]*memLiveDoc{}, cursor: map[int64]int64{},
		active: map[int64]int64{}, lastGap: map[int64]time.Time{}, pending: map[int64]GapRange{},
		now: time.Now,
	}
}

func (m *memLive) RecordLive(_ context.Context, r LiveRecord) (LiveResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return LiveResult{}, m.err
	}
	m.writes++
	res := LiveResult{PreviousMark: m.marks[r.ChannelID]}
	if r.MarkMessageID > m.marks[r.ChannelID] {
		m.marks[r.ChannelID] = r.MarkMessageID
	}
	if d := r.Document; d != nil {
		key := [3]int64{r.ChannelID, d.MessageID, d.DocumentID}
		row, ok := m.docs[key]
		switch {
		case !ok:
			status := "queued"
			if d.SkipReason != "" {
				status = "skipped"
			}
			m.docs[key] = &memLiveDoc{doc: *d, status: status}
			m.order = append(m.order, key)
			res.Inserted = true
		case d.SkipReason != "" && (row.status == "queued" || row.status == "failed"):
			row.status, row.doc.SkipReason = "skipped", d.SkipReason
			res.Inserted = true
		}
	}
	if m.onRecord != nil {
		m.onRecord()
	}
	return res, nil
}

func (m *memLive) LastKnownMessageID(_ context.Context, channelID int64) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return 0, m.err
	}
	known := max(m.marks[channelID], m.cursor[channelID])
	for k := range m.docs {
		if k[0] == channelID {
			known = max(known, k[1])
		}
	}
	return known, nil
}

var errGapStore = errors.New("db down")

func (m *memLive) AddPendingGap(_ context.Context, channelID int64, r GapRange) (GapRange, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.gapErrs > 0 {
		m.gapErrs--
		return GapRange{}, errGapStore
	}
	if cur, ok := m.pending[channelID]; ok {
		r = GapRange{From: min(cur.From, r.From), To: max(cur.To, r.To)}
	}
	m.writes++
	m.pending[channelID] = r
	return r, nil
}

func (m *memLive) QueuePendingGap(_ context.Context, channelID, maxMessages int64) (QueuedGap, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.queueErrs > 0 {
		m.queueErrs--
		return QueuedGap{}, errGapStore
	}
	r, ok := m.pending[channelID]
	if !ok {
		return QueuedGap{}, nil
	}
	if id, ok := m.active[channelID]; ok {
		return QueuedGap{}, &ActiveJobError{JobID: id}
	}
	var res QueuedGap
	chunk := r
	if r.Len() > maxMessages {
		chunk.From = r.To - maxMessages + 1
		res.Remaining = GapRange{From: r.From, To: chunk.From - 1}
	}
	if res.Remaining.IsZero() {
		delete(m.pending, channelID)
	} else {
		m.pending[channelID] = res.Remaining
	}
	j := Job{ID: int64(len(m.gapJobs) + 100), Kind: JobKindBackfill, Origin: JobOriginGap, ChannelID: channelID, Status: JobQueued,
		FromMessageID: chunk.From, ToMessageID: chunk.To, CreatedAt: m.now()}
	m.gapJobs = append(m.gapJobs, j)
	m.lastGap[channelID] = j.CreatedAt
	m.active[channelID] = j.ID
	m.writes++
	res.Job = &j
	return res, nil
}

// finish ends the channel's active job.
func (m *memLive) finish(channelID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.active, channelID)
}

func (m *memLive) PendingGapChannels(context.Context) ([]int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := make([]int64, 0, len(m.pending))
	for id := range m.pending {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, nil
}

func (m *memLive) pendingOf(channelID int64) GapRange {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pending[channelID]
}

func (m *memLive) jobs() []Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.gapJobs)
}

func (m *memLive) LastGapJobCreated(_ context.Context, channelID int64) (time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastGap[channelID], nil
}

func (m *memLive) LastAnyGapJobCreated(context.Context) (time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var last time.Time
	for _, t := range m.lastGap {
		if t.After(last) {
			last = t
		}
	}
	return last, nil
}

func (m *memLive) ListChannels(context.Context) ([]Channel, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return nil, nil
}

func (m *memLive) doc(channelID, messageID, documentID int64) (memLiveDoc, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.docs[[3]int64{channelID, messageID, documentID}]
	if !ok {
		return memLiveDoc{}, false
	}
	return *d, true
}

// listChannels is a ChannelLister over a fixed list that counts calls.
type listChannels struct {
	mu    sync.Mutex
	list  []Channel
	calls int
}

func (l *listChannels) ListChannels(context.Context) ([]Channel, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	return append([]Channel(nil), l.list...), nil
}

func (l *listChannels) set(list ...Channel) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.list = list
}

const (
	watchedChannel  = 1001
	disabledChannel = 1002
	unknownChannel  = 1003
)

type watchHarness struct {
	svc       *WatchService
	live      *memLive
	channels  *listChannels
	clock     *fakeClock
	fence     chan struct{}
	mu        sync.Mutex // guards the wake counts
	downloads int
	backfills int
	logs      *bytes.Buffer
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newWatchHarness(t *testing.T, opts ...func(*WatchServiceConfig)) *watchHarness {
	t.Helper()
	h := &watchHarness{
		live:     newMemLive(),
		channels: &listChannels{},
		clock:    &fakeClock{t: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)},
		fence:    make(chan struct{}),
		logs:     &bytes.Buffer{},
	}
	h.channels.set(
		Channel{ID: watchedChannel, MimeTypes: []string{"application/pdf"}, Enabled: true},
		Channel{ID: disabledChannel, MimeTypes: []string{"application/pdf"}, Enabled: false},
	)
	h.live.now = h.clock.now
	cfg := WatchServiceConfig{
		Enabled: true, Channels: h.channels, Live: h.live, Jobs: h.live,
		WakeDownloads: func() { h.mu.Lock(); h.downloads++; h.mu.Unlock() },
		WakeBackfill:  func() { h.mu.Lock(); h.backfills++; h.mu.Unlock() },
		Fence:         h.fence, GapMaxMessages: 50, Now: h.clock.now,
		Log: slog.New(slog.NewTextHandler(&syncBuffer{b: h.logs}, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	for _, o := range opts {
		o(&cfg)
	}
	svc, err := NewWatchService(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h.svc = svc
	return h
}

func pdf(id int64) *HistoryDocument {
	return &HistoryDocument{ID: id, MimeType: "application/pdf", Size: 10, FileName: "secret-title.pdf"}
}

func msg(channelID, messageID int64, doc *HistoryDocument) LiveMessage {
	return LiveMessage{ChannelID: channelID, MessageID: messageID, Document: doc, Channel: ProtectionNone}
}

func TestWatchRecordsMatchingDocuments(t *testing.T) {
	tests := []struct {
		name       string
		msg        LiveMessage
		wantStatus string // "" when nothing is recorded
		wantReason SkipReason
		wantStat   WatchStatus
	}{
		{name: "pdf", msg: msg(watchedChannel, 10, pdf(500)), wantStatus: "queued", wantStat: WatchStatus{Recorded: 1}},
		{name: "upper-case MIME", msg: msg(watchedChannel, 10, &HistoryDocument{ID: 500, MimeType: "Application/PDF"}), wantStatus: "queued", wantStat: WatchStatus{Recorded: 1}},
		{name: "no document", msg: msg(watchedChannel, 10, nil), wantStat: WatchStatus{Ignored: 1}},
		{name: "MIME outside the filter", msg: msg(watchedChannel, 10, &HistoryDocument{ID: 500, MimeType: "image/png"}), wantStat: WatchStatus{Ignored: 1}},
		{name: "message noforwards", msg: func() LiveMessage { m := msg(watchedChannel, 10, pdf(500)); m.Noforwards = true; return m }(),
			wantStatus: "skipped", wantReason: SkipNoforwardsMessage, wantStat: WatchStatus{Skipped: 1}},
		{name: "channel noforwards", msg: func() LiveMessage { m := msg(watchedChannel, 10, pdf(500)); m.Channel = ProtectionProtected; return m }(),
			wantStatus: "skipped", wantReason: SkipNoforwardsChannel, wantStat: WatchStatus{Skipped: 1}},
		{name: "both protected: channel wins", msg: func() LiveMessage {
			m := msg(watchedChannel, 10, pdf(500))
			m.Channel, m.Noforwards = ProtectionProtected, true
			return m
		}(), wantStatus: "skipped", wantReason: SkipNoforwardsChannel, wantStat: WatchStatus{Skipped: 1}},
		// Unknown protection (missing or min channel entity) queues: the
		// download worker refetches the message and checks both flags.
		{name: "unknown channel protection", msg: func() LiveMessage { m := msg(watchedChannel, 10, pdf(500)); m.Channel = ProtectionUnknown; return m }(),
			wantStatus: "queued", wantStat: WatchStatus{Recorded: 1}},
		{name: "unregistered channel", msg: msg(unknownChannel, 10, pdf(500)), wantStat: WatchStatus{Ignored: 1}},
		{name: "disabled channel", msg: msg(disabledChannel, 10, pdf(500)), wantStat: WatchStatus{Ignored: 1}},
		{name: "edit adding a document", msg: func() LiveMessage { m := msg(watchedChannel, 10, pdf(500)); m.Edit = true; return m }(),
			wantStatus: "queued", wantStat: WatchStatus{Recorded: 1}},
		{name: "edit without a document", msg: func() LiveMessage { m := msg(watchedChannel, 10, nil); m.Edit = true; return m }(),
			wantStat: WatchStatus{Ignored: 1}},
		{name: "invalid message ID", msg: msg(watchedChannel, 0, pdf(500)), wantStat: WatchStatus{Ignored: 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newWatchHarness(t)
			if err := h.svc.HandleMessage(context.Background(), tt.msg); err != nil {
				t.Fatalf("HandleMessage() error = %v", err)
			}
			d, ok := h.live.doc(tt.msg.ChannelID, tt.msg.MessageID, 500)
			switch {
			case tt.wantStatus == "" && ok:
				t.Fatalf("recorded %+v, want nothing", d)
			case tt.wantStatus != "" && !ok:
				t.Fatal("nothing recorded")
			case ok && (d.status != tt.wantStatus || d.doc.SkipReason != tt.wantReason):
				t.Fatalf("recorded %s (%s), want %s (%s)", d.status, d.doc.SkipReason, tt.wantStatus, tt.wantReason)
			}
			if want := tt.wantStatus == "queued"; (h.downloads == 1) != want {
				t.Errorf("download worker woken %d times, want woken: %v", h.downloads, want)
			}
			got := h.svc.Status(context.Background())
			tt.wantStat.Enabled = true
			tt.wantStat.LastUpdateAt = h.clock.now()
			if got != tt.wantStat {
				t.Errorf("Status() = %+v, want %+v", got, tt.wantStat)
			}
			if strings.Contains(h.logs.String(), "secret-title") {
				t.Error("a file name was logged")
			}
		})
	}
}

func TestWatchDuplicateDeliveryRecordsOneRow(t *testing.T) {
	h := newWatchHarness(t)
	ctx := context.Background()
	m := msg(watchedChannel, 10, pdf(500))
	for range 3 {
		if err := h.svc.HandleMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	// An edit of the same message is the same document.
	m.Edit = true
	if err := h.svc.HandleMessage(ctx, m); err != nil {
		t.Fatal(err)
	}
	if len(h.live.order) != 1 {
		t.Fatalf("%d rows, want 1", len(h.live.order))
	}
	st := h.svc.Status(ctx)
	if st.Recorded != 1 || st.Duplicates != 3 || h.downloads != 1 {
		t.Errorf("recorded %d, duplicates %d, woken %d; want 1, 3, 1", st.Recorded, st.Duplicates, h.downloads)
	}
}

// A protected edit of a queued document turns it skipped.
func TestWatchProtectionUpgradesAQueuedDocument(t *testing.T) {
	h := newWatchHarness(t)
	ctx := context.Background()
	m := msg(watchedChannel, 10, pdf(500))
	if err := h.svc.HandleMessage(ctx, m); err != nil {
		t.Fatal(err)
	}
	m.Edit, m.Noforwards = true, true
	if err := h.svc.HandleMessage(ctx, m); err != nil {
		t.Fatal(err)
	}
	d, _ := h.live.doc(watchedChannel, 10, 500)
	if d.status != "skipped" || d.doc.SkipReason != SkipNoforwardsMessage || len(h.live.order) != 1 {
		t.Errorf("row %s (%s), %d rows; want one skipped noforwards_message", d.status, d.doc.SkipReason, len(h.live.order))
	}
}

func TestWatchMovesTheLiveMark(t *testing.T) {
	h := newWatchHarness(t)
	ctx := context.Background()
	for _, m := range []LiveMessage{
		msg(watchedChannel, 10, nil),
		msg(disabledChannel, 20, pdf(1)),
		func() LiveMessage { m := msg(watchedChannel, 30, nil); m.Edit = true; return m }(),
		msg(unknownChannel, 40, nil),
	} {
		if err := h.svc.HandleMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	want := map[int64]int64{watchedChannel: 10, disabledChannel: 20}
	if len(h.live.marks) != len(want) || h.live.marks[watchedChannel] != 10 || h.live.marks[disabledChannel] != 20 {
		t.Errorf("marks = %v, want %v (edits and unregistered channels move none)", h.live.marks, want)
	}
}

func TestWatchCachesTheRegisteredChannels(t *testing.T) {
	h := newWatchHarness(t)
	ctx := context.Background()
	for i := range 5 {
		if err := h.svc.HandleMessage(ctx, msg(unknownChannel, int64(i+1), nil)); err != nil {
			t.Fatal(err)
		}
	}
	if h.channels.calls != 1 {
		t.Fatalf("%d listings for 5 updates, want 1", h.channels.calls)
	}
	// A channel registered meanwhile is seen once the TTL passes.
	h.channels.set(Channel{ID: unknownChannel, MimeTypes: []string{"application/pdf"}, Enabled: true})
	h.clock.advance(DefaultChannelCacheTTL)
	if err := h.svc.HandleMessage(ctx, msg(unknownChannel, 9, pdf(7))); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.live.doc(unknownChannel, 9, 7); !ok || h.channels.calls != 2 {
		t.Fatalf("recorded %v after %d listings; want recorded after 2", ok, h.channels.calls)
	}
	// Invalidation reloads at once.
	h.channels.set()
	h.svc.InvalidateChannels()
	if err := h.svc.HandleMessage(ctx, msg(unknownChannel, 10, pdf(8))); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.live.doc(unknownChannel, 10, 8); ok || h.channels.calls != 3 {
		t.Fatalf("recorded %v after %d listings; want ignored after 3", ok, h.channels.calls)
	}
}

func TestWatchWritesNothingOnceFenced(t *testing.T) {
	h := newWatchHarness(t)
	close(h.fence)
	ctx := context.Background()
	if err := h.svc.HandleMessage(ctx, msg(watchedChannel, 10, pdf(1))); !errors.Is(err, ErrFenced) {
		t.Fatalf("HandleMessage() error = %v, want ErrFenced", err)
	}
	if err := h.svc.HandleGap(ctx, LiveGap{ChannelID: watchedChannel, TopMessageID: 99}); !errors.Is(err, ErrFenced) {
		t.Fatalf("HandleGap() error = %v, want ErrFenced", err)
	}
	if h.live.writes != 0 || len(h.live.gapJobs) != 0 {
		t.Errorf("%d writes, %d jobs after the fence", h.live.writes, len(h.live.gapJobs))
	}
}

func TestWatchReturnsRepositoryErrors(t *testing.T) {
	h := newWatchHarness(t)
	h.live.err = errors.New("db down")
	if err := h.svc.HandleMessage(context.Background(), msg(watchedChannel, 10, pdf(1))); err == nil {
		t.Fatal("HandleMessage() error = nil, want the repository error so the update is delivered again")
	}
}

// syncBuffer serializes writes to a buffer shared by goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  *bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

// A message further ahead than the live mark is no gap: deleted and
// service messages leave holes too, and gotd fetches what the stream
// missed itself. It is only logged.
func TestWatchLiveJumpQueuesNoGap(t *testing.T) {
	h := newWatchHarness(t)
	ctx := context.Background()
	for _, id := range []int64{10, 11, 15} {
		if err := h.svc.HandleMessage(ctx, msg(watchedChannel, id, nil)); err != nil {
			t.Fatal(err)
		}
	}
	if jobs := h.live.jobs(); len(jobs) != 0 || len(h.live.pending) != 0 {
		t.Fatalf("gap jobs %+v, pending %+v; want none", jobs, h.live.pending)
	}
	if !strings.Contains(h.logs.String(), "skipped_messages=3") {
		t.Errorf("the jump is not logged with its count: %s", h.logs.String())
	}
}

func TestWatchGapFromTelegram(t *testing.T) {
	latest := func(ids ...int64) []LiveMessage {
		var out []LiveMessage
		for _, id := range ids {
			out = append(out, msg(watchedChannel, id, pdf(id*10)))
		}
		return out
	}
	tests := []struct {
		name               string
		mark, cursor       int64
		gap                LiveGap
		wantJob            GapRange
		wantPending        GapRange
		wantRecordedLatest int
		wantDropped        bool
	}{
		{name: "from the live mark to below the latest", mark: 100, gap: LiveGap{TopMessageID: 130, Latest: latest(130, 129, 128)},
			wantJob: GapRange{From: 101, To: 127}, wantRecordedLatest: 3},
		{name: "to the top without latest messages", mark: 100, gap: LiveGap{TopMessageID: 130},
			wantJob: GapRange{From: 101, To: 130}},
		{name: "from the backfill cursor", cursor: 90, gap: LiveGap{TopMessageID: 120},
			wantJob: GapRange{From: 91, To: 120}},
		// The newest 50 first; the rest stays pending for later jobs.
		{name: "larger than the cap", mark: 100, gap: LiveGap{TopMessageID: 1000, Latest: latest(1000)},
			wantJob: GapRange{From: 950, To: 999}, wantPending: GapRange{From: 101, To: 949}, wantRecordedLatest: 1},
		{name: "nothing known", gap: LiveGap{TopMessageID: 1000}, wantDropped: true},
		{name: "top unknown", mark: 100, gap: LiveGap{}, wantDropped: true},
		{name: "nothing missing", mark: 100, gap: LiveGap{TopMessageID: 101, Latest: latest(101)}, wantRecordedLatest: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newWatchHarness(t)
			if tt.mark > 0 {
				h.live.marks[watchedChannel] = tt.mark
			}
			if tt.cursor > 0 {
				h.live.cursor[watchedChannel] = tt.cursor
			}
			tt.gap.ChannelID = watchedChannel
			if err := h.svc.HandleGap(context.Background(), tt.gap); err != nil {
				t.Fatalf("HandleGap() error = %v", err)
			}
			if got := len(h.live.order); got != tt.wantRecordedLatest {
				t.Errorf("%d latest documents recorded, want %d", got, tt.wantRecordedLatest)
			}
			st := h.svc.Status(context.Background())
			if (st.GapsTruncated == 1) != !tt.wantPending.IsZero() || (st.GapsDropped == 1) != tt.wantDropped {
				t.Errorf("truncated %d, dropped %d", st.GapsTruncated, st.GapsDropped)
			}
			if got := h.live.pendingOf(watchedChannel); got != tt.wantPending {
				t.Errorf("pending = %+v, want %+v", got, tt.wantPending)
			}
			jobs := h.live.jobs()
			if tt.wantJob.IsZero() {
				if len(jobs) != 0 {
					t.Fatalf("gap jobs %+v, want none", jobs)
				}
				return
			}
			if len(jobs) != 1 || st.GapJobs != 1 || h.backfills != 1 {
				t.Fatalf("%d gap jobs (%d counted, %d wakes), want 1", len(jobs), st.GapJobs, h.backfills)
			}
			if j := jobs[0]; (GapRange{From: j.FromMessageID, To: j.ToMessageID}) != tt.wantJob || j.Origin != JobOriginGap {
				t.Errorf("gap job %+v, want %+v of origin gap", j, tt.wantJob)
			}
		})
	}
}

func TestWatchGapOfAChannelNotWatched(t *testing.T) {
	h := newWatchHarness(t)
	for _, id := range []int64{disabledChannel, unknownChannel} {
		if err := h.svc.HandleGap(context.Background(), LiveGap{ChannelID: id, TopMessageID: 50, Latest: []LiveMessage{msg(id, 50, pdf(1))}}); err != nil {
			t.Fatal(err)
		}
	}
	if len(h.live.jobs()) != 0 || h.live.writes != 0 {
		t.Errorf("%d jobs, %d writes; want none", len(h.live.jobs()), h.live.writes)
	}
}

// A gap that cannot be queued at once stays pending, merged with later
// ones, and is queued once the cooldown ends and the active job finishes.
func TestWatchPendingGapWaitsForTheCooldownAndTheActiveJob(t *testing.T) {
	h := newWatchHarness(t)
	ctx := context.Background()
	h.live.marks[watchedChannel] = 100
	h.live.lastGap[watchedChannel] = h.clock.now().Add(-5 * time.Minute)
	if err := h.svc.HandleGap(ctx, LiveGap{ChannelID: watchedChannel, TopMessageID: 120}); err != nil {
		t.Fatal(err)
	}
	// Another gap of the channel, further on, merges with the first.
	h.live.marks[watchedChannel] = 100
	if err := h.svc.HandleGap(ctx, LiveGap{ChannelID: watchedChannel, TopMessageID: 130}); err != nil {
		t.Fatal(err)
	}
	if len(h.live.jobs()) != 0 {
		t.Fatal("a gap job was created within the cooldown")
	}
	if got := h.live.pendingOf(watchedChannel); got != (GapRange{From: 101, To: 130}) {
		t.Fatalf("pending = %+v, want the merged 101-130", got)
	}
	// After the cooldown, an active job keeps it pending, without an error.
	h.clock.advance(5 * time.Minute)
	h.live.active[watchedChannel] = 7
	if err := h.svc.QueuePendingGaps(ctx); err != nil {
		t.Fatal(err)
	}
	if len(h.live.jobs()) != 0 || h.live.pendingOf(watchedChannel).IsZero() {
		t.Fatal("the gap left pending beside an active job")
	}
	if !strings.Contains(h.logs.String(), "active_job=7") {
		t.Errorf("the deferral does not name the active job: %s", h.logs.String())
	}
	// The job finishing queues it.
	h.live.finish(watchedChannel)
	h.svc.JobFinished(ctx, watchedChannel)
	jobs := h.live.jobs()
	if len(jobs) != 1 || jobs[0].FromMessageID != 101 || jobs[0].ToMessageID != 130 || !h.live.pendingOf(watchedChannel).IsZero() {
		t.Fatalf("jobs %+v, pending %+v; want one job for 101-130 and nothing pending", jobs, h.live.pendingOf(watchedChannel))
	}
	if st := h.svc.Status(ctx); st.GapsReported != 2 || st.GapJobs != 1 || st.GapsDropped != 0 {
		t.Errorf("reported %d, jobs %d, dropped %d; want 2, 1, 0", st.GapsReported, st.GapJobs, st.GapsDropped)
	}
}

// A gap larger than the cap drains in chunks, each after the cooldown.
func TestWatchLargeGapDrainsInChunks(t *testing.T) {
	h := newWatchHarness(t)
	ctx := context.Background()
	h.live.marks[watchedChannel] = 100
	if err := h.svc.HandleGap(ctx, LiveGap{ChannelID: watchedChannel, TopMessageID: 220}); err != nil {
		t.Fatal(err)
	}
	var got []GapRange
	for range 4 {
		h.live.finish(watchedChannel)
		h.svc.JobFinished(ctx, watchedChannel) // within the cooldown: nothing
		h.clock.advance(DefaultGapCooldown)
		if err := h.svc.QueuePendingGaps(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, j := range h.live.jobs() {
		got = append(got, GapRange{From: j.FromMessageID, To: j.ToMessageID})
	}
	want := []GapRange{{171, 220}, {121, 170}, {101, 120}}
	if !slices.Equal(got, want) {
		t.Errorf("jobs %v, want %v", got, want)
	}
}

// At most one gap job per global interval, across channels; the rest stays
// pending.
func TestWatchGlobalGapBudget(t *testing.T) {
	second := int64(1004)
	h := newWatchHarness(t, func(c *WatchServiceConfig) { c.GapGlobalInterval = 2 * time.Minute })
	h.channels.set(
		Channel{ID: watchedChannel, MimeTypes: []string{"application/pdf"}, Enabled: true},
		Channel{ID: second, MimeTypes: []string{"application/pdf"}, Enabled: true},
	)
	ctx := context.Background()
	h.live.marks[watchedChannel], h.live.marks[second] = 100, 100
	for _, id := range []int64{watchedChannel, second} {
		if err := h.svc.HandleGap(ctx, LiveGap{ChannelID: id, TopMessageID: 110}); err != nil {
			t.Fatal(err)
		}
	}
	if jobs := h.live.jobs(); len(jobs) != 1 || jobs[0].ChannelID != watchedChannel || h.live.pendingOf(second).IsZero() {
		t.Fatalf("jobs %+v; want only the first channel's, the second pending", jobs)
	}
	h.clock.advance(time.Minute)
	if err := h.svc.QueuePendingGaps(ctx); err != nil {
		t.Fatal(err)
	}
	if len(h.live.jobs()) != 1 {
		t.Fatal("a second gap job within the global interval")
	}
	h.clock.advance(time.Minute)
	if err := h.svc.QueuePendingGaps(ctx); err != nil {
		t.Fatal(err)
	}
	if jobs := h.live.jobs(); len(jobs) != 2 || jobs[1].ChannelID != second || !h.live.pendingOf(second).IsZero() {
		t.Fatalf("jobs %+v; want the second channel's after the interval", jobs)
	}
}

// Storing the missed range fails: HandleGap returns the error before
// recording anything, so a retry computes the same range and stores it.
func TestWatchGapRetriedAfterAStorageError(t *testing.T) {
	h := newWatchHarness(t)
	ctx := context.Background()
	h.live.marks[watchedChannel] = 100
	h.live.gapErrs = 1
	gap := LiveGap{ChannelID: watchedChannel, TopMessageID: 130, Latest: []LiveMessage{msg(watchedChannel, 130, pdf(1))}}
	if err := h.svc.HandleGap(ctx, gap); !errors.Is(err, errGapStore) {
		t.Fatalf("HandleGap() error = %v, want the storage error", err)
	}
	if len(h.live.order) != 0 || h.live.marks[watchedChannel] != 100 {
		t.Fatal("the latest messages were recorded before the range was stored")
	}
	// Queueing fails transiently: the range stays pending, no error.
	h.live.queueErrs = 1
	if err := h.svc.HandleGap(ctx, gap); err != nil {
		t.Fatalf("retried HandleGap() error = %v", err)
	}
	if got := h.live.pendingOf(watchedChannel); got != (GapRange{From: 101, To: 129}) || len(h.live.jobs()) != 0 {
		t.Fatalf("pending %+v, jobs %+v; want 101-129 pending", got, h.live.jobs())
	}
	if err := h.svc.QueuePendingGaps(ctx); err != nil {
		t.Fatal(err)
	}
	if len(h.live.jobs()) != 1 || !h.live.pendingOf(watchedChannel).IsZero() {
		t.Fatalf("jobs %+v after the sweep, want 1", h.live.jobs())
	}
}

// Past the per-channel hourly cap, live documents are ignored and counted,
// not queued; the cap applies again in the next window.
func TestWatchLiveDocumentCap(t *testing.T) {
	h := newWatchHarness(t, func(c *WatchServiceConfig) { c.ChannelDocsPerHour = 3 })
	ctx := context.Background()
	for i := range int64(5) {
		if err := h.svc.HandleMessage(ctx, msg(watchedChannel, 10+i, pdf(100+i))); err != nil {
			t.Fatal(err)
		}
	}
	// Skipped (protected) documents and duplicates do not count.
	p := msg(watchedChannel, 20, pdf(200))
	p.Noforwards = true
	if err := h.svc.HandleMessage(ctx, p); err != nil {
		t.Fatal(err)
	}
	st := h.svc.Status(ctx)
	if st.Recorded != 3 || st.OverCap != 2 || st.Skipped != 1 || len(h.live.order) != 4 || h.live.marks[watchedChannel] != 20 {
		t.Fatalf("recorded %d, over cap %d, skipped %d, rows %d, mark %d; want 3, 2, 1, 4, 20",
			st.Recorded, st.OverCap, st.Skipped, len(h.live.order), h.live.marks[watchedChannel])
	}
	if n := strings.Count(h.logs.String(), "hourly cap"); n != 1 {
		t.Errorf("cap logged %d times in one window, want once:\n%s", n, h.logs.String())
	}
	h.clock.advance(time.Hour)
	if err := h.svc.HandleMessage(ctx, msg(watchedChannel, 30, pdf(300))); err != nil {
		t.Fatal(err)
	}
	if st := h.svc.Status(ctx); st.Recorded != 4 {
		t.Errorf("recorded %d in the next window, want 4", st.Recorded)
	}
	if !strings.Contains(h.logs.String(), "ignored=2") {
		t.Errorf("the window's count is not logged: %s", h.logs.String())
	}
}

// The lock is lost while a message is written: the write may land, but
// nothing more happens and the update is refused, so the next instance
// delivers it again.
func TestWatchLockLostDuringRecordLive(t *testing.T) {
	h := newWatchHarness(t)
	h.live.onRecord = func() { close(h.fence) }
	err := h.svc.HandleMessage(context.Background(), msg(watchedChannel, 10, pdf(1)))
	if !errors.Is(err, ErrFenced) {
		t.Fatalf("HandleMessage() error = %v, want ErrFenced", err)
	}
	if st := h.svc.Status(context.Background()); h.downloads != 0 || st.Recorded != 0 {
		t.Errorf("woken %d, recorded %d after the loss", h.downloads, st.Recorded)
	}
}

// blockingLister blocks ListChannels until release is closed.
type blockingLister struct {
	calls   chan struct{}
	release chan struct{}
	list    []Channel
}

func (b *blockingLister) ListChannels(ctx context.Context) ([]Channel, error) {
	b.calls <- struct{}{}
	select {
	case <-b.release:
		return b.list, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func newBlockingLister() *blockingLister {
	return &blockingLister{calls: make(chan struct{}, 4), release: make(chan struct{}),
		list: []Channel{{ID: watchedChannel, MimeTypes: []string{"application/pdf"}, Enabled: true}}}
}

// One listing serves concurrent lookups.
func TestWatchChannelCacheRefreshesOnce(t *testing.T) {
	lister := newBlockingLister()
	h := newWatchHarness(t, func(c *WatchServiceConfig) { c.Channels = lister })
	ctx := context.Background()
	errs := make(chan error, 2)
	for i := range int64(2) {
		go func() { errs <- h.svc.HandleMessage(ctx, msg(watchedChannel, 10+i, pdf(100+i))) }()
	}
	<-lister.calls
	close(lister.release)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if n := len(lister.calls); n != 0 {
		t.Fatalf("%d more listings for two concurrent lookups, want none", n)
	}
	if st := h.svc.Status(ctx); st.Recorded != 2 {
		t.Errorf("recorded %d, want 2", st.Recorded)
	}
}

// The cache lock is not held while the listing runs, and an invalidation
// during it makes the next lookup list again.
func TestWatchChannelCacheInvalidatedDuringARefresh(t *testing.T) {
	lister := newBlockingLister()
	h := newWatchHarness(t, func(c *WatchServiceConfig) { c.Channels = lister })
	ctx := context.Background()
	errs := make(chan error, 1)
	go func() { errs <- h.svc.HandleMessage(ctx, msg(watchedChannel, 10, pdf(100))) }()
	<-lister.calls
	h.svc.InvalidateChannels() // would block if the listing held the lock
	close(lister.release)
	if err := <-errs; err != nil {
		t.Fatal(err)
	}
	if err := h.svc.HandleMessage(ctx, msg(watchedChannel, 11, pdf(101))); err != nil {
		t.Fatal(err)
	}
	if n := len(lister.calls); n != 1 {
		t.Errorf("%d listings after the invalidation, want 1", n)
	}
}

func TestWatchStatusRunning(t *testing.T) {
	h := newWatchHarness(t)
	h.svc.SetRunning(true)
	if !h.svc.Status(context.Background()).Running {
		t.Fatal("not running after SetRunning(true)")
	}
	h.svc.SetRunning(false)
	if h.svc.Status(context.Background()).Running {
		t.Fatal("running after SetRunning(false)")
	}
}

func TestNewWatchServiceValidates(t *testing.T) {
	live := newMemLive()
	for _, cfg := range []WatchServiceConfig{
		{Live: live, Jobs: live},
		{Channels: live, Jobs: live},
		{Channels: live, Live: live},
		{Channels: live, Live: live, Jobs: live, GapCooldown: -1},
	} {
		if _, err := NewWatchService(cfg); err == nil {
			t.Errorf("NewWatchService(%+v) succeeded", cfg)
		}
	}
}
