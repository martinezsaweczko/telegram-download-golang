package telegram

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/log"
	td "github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

const liveChannelID = 1001

// memState is a service.UpdateStateStore in memory, with gotd's semantics.
type memState struct {
	mu       sync.Mutex
	state    map[int64]service.UpdateState
	channels map[int64]map[int64]int
}

func newMemState() *memState {
	return &memState{state: map[int64]service.UpdateState{}, channels: map[int64]map[int64]int{}}
}

var errNoState = errors.New("no state")

func (m *memState) GetState(_ context.Context, userID int64) (service.UpdateState, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.state[userID]
	return st, ok, nil
}

func (m *memState) SetState(_ context.Context, userID int64, st service.UpdateState) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state[userID] = st
	m.channels[userID] = map[int64]int{}
	return nil
}

func (m *memState) set(userID int64, f func(*service.UpdateState)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.state[userID]
	if !ok {
		return errNoState
	}
	f(&st)
	m.state[userID] = st
	return nil
}

func (m *memState) SetPts(_ context.Context, userID int64, pts int) error {
	return m.set(userID, func(s *service.UpdateState) { s.Pts = pts })
}

func (m *memState) SetQts(_ context.Context, userID int64, qts int) error {
	return m.set(userID, func(s *service.UpdateState) { s.Qts = qts })
}

func (m *memState) SetDate(_ context.Context, userID int64, date int) error {
	return m.set(userID, func(s *service.UpdateState) { s.Date = date })
}

func (m *memState) SetSeq(_ context.Context, userID int64, seq int) error {
	return m.set(userID, func(s *service.UpdateState) { s.Seq = seq })
}

func (m *memState) SetDateSeq(_ context.Context, userID int64, date, seq int) error {
	return m.set(userID, func(s *service.UpdateState) { s.Date, s.Seq = date, seq })
}

func (m *memState) GetChannelPts(_ context.Context, userID, channelID int64) (int, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pts, ok := m.channels[userID][channelID]
	return pts, ok, nil
}

func (m *memState) SetChannelPts(_ context.Context, userID, channelID int64, pts int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.state[userID]; !ok {
		return errNoState
	}
	m.channels[userID][channelID] = pts
	return nil
}

func (m *memState) ForEachChannels(ctx context.Context, userID int64, f func(context.Context, int64, int) error) error {
	m.mu.Lock()
	if _, ok := m.state[userID]; !ok {
		m.mu.Unlock()
		return errNoState
	}
	chans := make(map[int64]int, len(m.channels[userID]))
	for id, pts := range m.channels[userID] {
		chans[id] = pts
	}
	m.mu.Unlock()
	for id, pts := range chans {
		if err := f(ctx, id, pts); err != nil {
			return err
		}
	}
	return nil
}

func (m *memState) channelPts(channelID int64) (int, bool) {
	pts, ok, _ := m.GetChannelPts(context.Background(), testUserID, channelID)
	return pts, ok
}

// memUsers is a service.UserAccessHashStore in memory.
type memUsers struct {
	mu sync.Mutex
	m  map[int64]int64
}

func (u *memUsers) GetUserAccessHash(_ context.Context, _, target int64) (int64, bool, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	h, ok := u.m[target]
	return h, ok, nil
}

func (u *memUsers) SetUserAccessHash(_ context.Context, _, target, hash int64) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.m == nil {
		u.m = map[int64]int64{}
	}
	u.m[target] = hash
	return nil
}

// fakeUpdatesAPI serves the manager's three requests. started is closed
// at the first updates.getDifference, once the manager has loaded its
// state and receives updates.
type fakeUpdatesAPI struct {
	mu          sync.Mutex
	channelDiff func(req *tg.UpdatesGetChannelDifferenceRequest) (tg.UpdatesChannelDifferenceClass, error)
	started     chan struct{}
	startOnce   sync.Once
}

func newFakeUpdatesAPI() *fakeUpdatesAPI {
	return &fakeUpdatesAPI{started: make(chan struct{})}
}

func (f *fakeUpdatesAPI) UpdatesGetState(context.Context) (*tg.UpdatesState, error) {
	return &tg.UpdatesState{Pts: 100, Qts: 0, Date: 1700000000, Seq: 1}, nil
}

func (f *fakeUpdatesAPI) UpdatesGetDifference(_ context.Context, req *tg.UpdatesGetDifferenceRequest) (tg.UpdatesDifferenceClass, error) {
	f.startOnce.Do(func() { close(f.started) })
	return &tg.UpdatesDifferenceEmpty{Date: req.Date, Seq: 1}, nil
}

func (f *fakeUpdatesAPI) UpdatesGetChannelDifference(_ context.Context, req *tg.UpdatesGetChannelDifferenceRequest) (tg.UpdatesChannelDifferenceClass, error) {
	f.mu.Lock()
	fn := f.channelDiff
	f.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return &tg.UpdatesChannelDifferenceEmpty{Final: true, Pts: req.Pts}, nil
}

// recordingSink is a LiveSink that sends what it receives on channels.
type recordingSink struct {
	messages chan service.LiveMessage
	gaps     chan service.LiveGap
	err      error
	// gapErrs fail that many HandleGap calls first.
	gapErrs atomic.Int32
}

func newRecordingSink() *recordingSink {
	return &recordingSink{messages: make(chan service.LiveMessage, 16), gaps: make(chan service.LiveGap, 4)}
}

func (s *recordingSink) HandleMessage(_ context.Context, m service.LiveMessage) error {
	s.messages <- m
	return s.err
}

func (s *recordingSink) HandleGap(_ context.Context, g service.LiveGap) error {
	s.gaps <- g
	if s.gapErrs.Add(-1) >= 0 {
		return errors.New("db down")
	}
	return nil
}

type updatesHarness struct {
	client *Client
	api    *fakeUpdatesAPI
	state  *memState
	hashes *memHashes
}

func newUpdatesHarness(t *testing.T, logs io.Writer) *updatesHarness {
	t.Helper()
	h := &updatesHarness{api: newFakeUpdatesAPI(), state: newMemState(), hashes: newMemHashes()}
	if logs == nil {
		logs = io.Discard
	}
	client, err := New(Config{
		APIID: testAPIID, APIHash: testAPIHash, Phone: testPhone, Session: &lockedStore{},
		Log:          slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		AccessHashes: h.hashes,
		Updates:      &UpdatesConfig{State: h.state, UserAccessHashes: &memUsers{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	client.api = func() updates.API { return h.api }
	h.client = client
	return h
}

// watch runs WatchUpdates until the test ends and waits until the manager
// receives updates. The returned channel yields its error.
func (h *updatesHarness) watch(t *testing.T, sink service.LiveSink) (context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done, finished := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(finished)
		done <- h.client.WatchUpdates(ctx, testUserID, sink, nil)
	}()
	t.Cleanup(func() {
		cancel()
		<-finished
	})
	select {
	case <-h.api.started:
	case err := <-done:
		t.Fatalf("WatchUpdates() returned early: %v", err)
	}
	return cancel, done
}

func liveChannel(noforwards bool) *tg.Channel {
	ch := &tg.Channel{ID: liveChannelID, Title: "secret title", Broadcast: true, Noforwards: noforwards, Photo: &tg.ChatPhotoEmpty{}}
	ch.SetAccessHash(4242)
	return ch
}

func pdfMedia(id int64) *tg.MessageMediaDocument {
	return &tg.MessageMediaDocument{Document: &tg.Document{
		ID: id, MimeType: "application/pdf", Size: 1234,
		Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "report.pdf"}},
	}}
}

func channelMessage(id int, media tg.MessageMediaClass, noforwards bool) *tg.Message {
	m := &tg.Message{ID: id, PeerID: &tg.PeerChannel{ChannelID: liveChannelID}, Date: 1700000100, Message: "secret text", Noforwards: noforwards}
	if media != nil {
		m.SetMedia(media)
	}
	return m
}

func TestWatchUpdatesDeliversNewChannelMessages(t *testing.T) {
	var logs bytes.Buffer
	h := newUpdatesHarness(t, &syncWriter{w: &logs})
	sink := newRecordingSink()
	cancel, done := h.watch(t, sink)

	err := h.client.hub.Handle(t.Context(), &tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdateNewChannelMessage{Message: channelMessage(10, pdfMedia(500), false), Pts: 11, PtsCount: 1}},
		Chats:   []tg.ChatClass{liveChannel(false)},
		Date:    1700000100,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := <-sink.messages
	want := service.LiveMessage{
		ChannelID: liveChannelID, MessageID: 10, Date: time.Unix(1700000100, 0).UTC(), Channel: service.ProtectionNone,
		Document: &service.HistoryDocument{ID: 500, MimeType: "application/pdf", Size: 1234, FileName: "report.pdf"},
	}
	if got.Document == nil || *got.Document != *want.Document {
		t.Fatalf("document = %+v, want %+v", got.Document, want.Document)
	}
	got.Document, want.Document = nil, nil
	if got != want {
		t.Fatalf("message = %+v, want %+v", got, want)
	}

	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("WatchUpdates() = %v, want context.Canceled", err)
	}
	if pts, ok := h.state.channelPts(liveChannelID); !ok || pts != 11 {
		t.Errorf("stored channel pts = %d (%v), want 11", pts, ok)
	}
	if hash, ok, _ := h.hashes.GetChannelAccessHash(t.Context(), testUserID, liveChannelID); !ok || hash != 4242 {
		t.Errorf("stored access hash = %d (%v), want 4242", hash, ok)
	}
	// Updates arriving with no manager are dropped, not an error.
	if err := h.client.hub.Handle(t.Context(), &tg.Updates{}); err != nil {
		t.Errorf("Handle() without a manager = %v", err)
	}
	if strings.Contains(logs.String(), "secret") {
		t.Errorf("message text or a title was logged:\n%s", logs.String())
	}
}

// With StopOnApplyError a sink error stops the manager before the channel
// pts advances, so the update is delivered again after a restart.
func TestWatchUpdatesStopsOnASinkError(t *testing.T) {
	h := newUpdatesHarness(t, nil)
	sink := newRecordingSink()
	sink.err = errors.New("db down")
	_, done := h.watch(t, sink)

	if err := h.client.hub.Handle(t.Context(), &tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdateNewChannelMessage{Message: channelMessage(10, pdfMedia(500), false), Pts: 11, PtsCount: 1}},
		Chats:   []tg.ChatClass{liveChannel(false)},
	}); err != nil {
		t.Fatal(err)
	}
	<-sink.messages
	err := <-done
	if err == nil || errors.Is(err, context.Canceled) {
		t.Fatalf("WatchUpdates() = %v, want the apply error", err)
	}
	if strings.Contains(err.Error(), "db down") {
		t.Errorf("error %q carries the sink's text", err)
	}
	if pts, _ := h.state.channelPts(liveChannelID); pts != 10 {
		t.Errorf("stored channel pts = %d, want 10 (not advanced)", pts)
	}
}

// A sink refusing writes after the lock was lost stops the manager with
// ErrFenced.
func TestWatchUpdatesReportsTheFence(t *testing.T) {
	h := newUpdatesHarness(t, nil)
	sink := newRecordingSink()
	sink.err = service.ErrFenced
	_, done := h.watch(t, sink)
	if err := h.client.hub.Handle(t.Context(), &tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdateNewChannelMessage{Message: channelMessage(10, nil, false), Pts: 11, PtsCount: 1}},
		Chats:   []tg.ChatClass{liveChannel(false)},
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, service.ErrFenced) {
		t.Fatalf("WatchUpdates() = %v, want ErrFenced", err)
	}
}

// A stored channel catches up at start; a difference too long becomes a
// gap with the latest messages, never passed as new messages.
func TestWatchUpdatesReportsChannelGaps(t *testing.T) {
	h := newUpdatesHarness(t, nil)
	ctx := t.Context()
	if err := h.state.SetState(ctx, testUserID, service.UpdateState{Pts: 100, Date: 1700000000, Seq: 1}); err != nil {
		t.Fatal(err)
	}
	if err := h.state.SetChannelPts(ctx, testUserID, liveChannelID, 5); err != nil {
		t.Fatal(err)
	}
	if err := h.hashes.SetChannelAccessHash(ctx, testUserID, liveChannelID, 4242); err != nil {
		t.Fatal(err)
	}
	var calls int
	h.api.channelDiff = func(req *tg.UpdatesGetChannelDifferenceRequest) (tg.UpdatesChannelDifferenceClass, error) {
		calls++
		if calls > 1 {
			return &tg.UpdatesChannelDifferenceEmpty{Final: true, Pts: req.Pts}, nil
		}
		dialog := &tg.Dialog{Peer: &tg.PeerChannel{ChannelID: liveChannelID}, TopMessage: 40}
		dialog.SetPts(50)
		return &tg.UpdatesChannelDifferenceTooLong{
			Final:  true,
			Dialog: dialog,
			Messages: []tg.MessageClass{
				channelMessage(40, pdfMedia(900), false),
				channelMessage(39, nil, false),
			},
			Chats: []tg.ChatClass{liveChannel(true)},
		}, nil
	}
	sink := newRecordingSink()
	h.watch(t, sink)

	gap := <-sink.gaps
	if gap.ChannelID != liveChannelID || gap.TopMessageID != 40 || len(gap.Latest) != 2 {
		t.Fatalf("gap = %+v", gap)
	}
	if m := gap.Latest[0]; m.MessageID != 40 || m.Document == nil || m.Document.ID != 900 || m.Channel != service.ProtectionProtected {
		t.Errorf("latest[0] = %+v, want message 40 with document 900 in a protected channel", m)
	}
	select {
	case m := <-sink.messages:
		t.Errorf("a gap message was passed as new: %+v", m)
	default:
	}
}

func TestWatchUpdatesRunsOnce(t *testing.T) {
	h := newUpdatesHarness(t, nil)
	h.watch(t, newRecordingSink())
	if err := h.client.WatchUpdates(t.Context(), testUserID, newRecordingSink(), nil); !errors.Is(err, errAlreadyWatching) {
		t.Fatalf("second WatchUpdates() = %v, want errAlreadyWatching", err)
	}
}

func TestWatchUpdatesDisabled(t *testing.T) {
	var captured td.Options
	client, err := New(Config{
		APIID: testAPIID, APIHash: testAPIHash, Phone: testPhone, Session: &lockedStore{},
		options: func(o *td.Options) { captured = *o },
	})
	if err != nil {
		t.Fatal(err)
	}
	if !captured.NoUpdates || captured.UpdateHandler != nil {
		t.Errorf("without updates: NoUpdates %v, handler %v; want no subscription", captured.NoUpdates, captured.UpdateHandler)
	}
	if err := client.WatchUpdates(t.Context(), testUserID, newRecordingSink(), nil); !errors.Is(err, errUpdatesDisabled) {
		t.Errorf("WatchUpdates() = %v, want errUpdatesDisabled", err)
	}

	_, err = New(Config{
		APIID: testAPIID, APIHash: testAPIHash, Phone: testPhone, Session: &lockedStore{}, AccessHashes: newMemHashes(),
		Updates: &UpdatesConfig{State: newMemState(), UserAccessHashes: &memUsers{}},
		options: func(o *td.Options) { captured = *o },
	})
	if err != nil {
		t.Fatal(err)
	}
	if captured.NoUpdates || captured.UpdateHandler == nil {
		t.Errorf("with updates: NoUpdates %v, handler %v; want a subscription", captured.NoUpdates, captured.UpdateHandler)
	}
	if _, err := New(Config{
		APIID: testAPIID, APIHash: testAPIHash, Phone: testPhone, Session: &lockedStore{},
		Updates: &UpdatesConfig{State: newMemState(), UserAccessHashes: &memUsers{}},
	}); err == nil {
		t.Error("New() with updates and no access hash store succeeded")
	}
}

// recordingDispatch runs the dispatcher on updates and returns what the
// sink got.
func recordingDispatch(t *testing.T, u tg.UpdatesClass) []service.LiveMessage {
	t.Helper()
	sink := newRecordingSink()
	if err := newLiveDispatcher(sink).Handle(t.Context(), u); err != nil {
		t.Fatalf("Handle() error = %v", err)
	}
	close(sink.messages)
	var out []service.LiveMessage
	for m := range sink.messages {
		out = append(out, m)
	}
	return out
}

func TestLiveDispatcher(t *testing.T) {
	minChannel := liveChannel(true)
	minChannel.Min = true
	edit := func(m tg.MessageClass) tg.UpdateClass {
		return &tg.UpdateEditChannelMessage{Message: m, Pts: 2, PtsCount: 1}
	}
	newMsg := func(m tg.MessageClass) tg.UpdateClass {
		return &tg.UpdateNewChannelMessage{Message: m, Pts: 2, PtsCount: 1}
	}
	tests := []struct {
		name   string
		update tg.UpdateClass
		chats  []tg.ChatClass
		want   []service.LiveMessage
	}{
		{name: "new PDF", update: newMsg(channelMessage(10, pdfMedia(5), false)), chats: []tg.ChatClass{liveChannel(false)},
			want: []service.LiveMessage{{MessageID: 10, Channel: service.ProtectionNone, Document: &service.HistoryDocument{ID: 5}}}},
		{name: "no document", update: newMsg(channelMessage(10, nil, false)), chats: []tg.ChatClass{liveChannel(false)},
			want: []service.LiveMessage{{MessageID: 10, Channel: service.ProtectionNone}}},
		{name: "photo is no document", update: newMsg(channelMessage(10, &tg.MessageMediaPhoto{}, false)), chats: []tg.ChatClass{liveChannel(false)},
			want: []service.LiveMessage{{MessageID: 10, Channel: service.ProtectionNone}}},
		{name: "message noforwards", update: newMsg(channelMessage(10, pdfMedia(5), true)), chats: []tg.ChatClass{liveChannel(false)},
			want: []service.LiveMessage{{MessageID: 10, Noforwards: true, Channel: service.ProtectionNone, Document: &service.HistoryDocument{ID: 5}}}},
		{name: "channel noforwards from entities", update: newMsg(channelMessage(10, pdfMedia(5), false)), chats: []tg.ChatClass{liveChannel(true)},
			want: []service.LiveMessage{{MessageID: 10, Channel: service.ProtectionProtected, Document: &service.HistoryDocument{ID: 5}}}},
		{name: "missing channel entity", update: newMsg(channelMessage(10, pdfMedia(5), false)),
			want: []service.LiveMessage{{MessageID: 10, Channel: service.ProtectionUnknown, Document: &service.HistoryDocument{ID: 5}}}},
		{name: "min channel entity", update: newMsg(channelMessage(10, pdfMedia(5), false)), chats: []tg.ChatClass{minChannel},
			want: []service.LiveMessage{{MessageID: 10, Channel: service.ProtectionUnknown, Document: &service.HistoryDocument{ID: 5}}}},
		{name: "edit adding a document", update: edit(channelMessage(10, pdfMedia(5), false)), chats: []tg.ChatClass{liveChannel(false)},
			want: []service.LiveMessage{{MessageID: 10, Edit: true, Channel: service.ProtectionNone, Document: &service.HistoryDocument{ID: 5}}}},
		{name: "service message", update: newMsg(&tg.MessageService{ID: 11, PeerID: &tg.PeerChannel{ChannelID: liveChannelID}, Action: &tg.MessageActionPinMessage{}}),
			chats: []tg.ChatClass{liveChannel(false)}, want: []service.LiveMessage{{MessageID: 11, Channel: service.ProtectionNone}}},
		{name: "edited service message", update: edit(&tg.MessageService{ID: 11, PeerID: &tg.PeerChannel{ChannelID: liveChannelID}, Action: &tg.MessageActionPinMessage{}})},
		{name: "empty message", update: newMsg(&tg.MessageEmpty{ID: 12})},
		{name: "message outside a channel", update: newMsg(&tg.Message{ID: 13, PeerID: &tg.PeerUser{UserID: 5}})},
		{name: "deletion", update: &tg.UpdateDeleteChannelMessages{ChannelID: liveChannelID, Messages: []int{10}, Pts: 2, PtsCount: 1}},
		{name: "other update", update: &tg.UpdateNewMessage{Message: channelMessage(10, pdfMedia(5), false), Pts: 2, PtsCount: 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := recordingDispatch(t, &tg.Updates{Updates: []tg.UpdateClass{tt.update}, Chats: tt.chats})
			if len(got) != len(tt.want) {
				t.Fatalf("got %d messages %+v, want %d", len(got), got, len(tt.want))
			}
			for i, w := range tt.want {
				g := got[i]
				if (g.Document == nil) != (w.Document == nil) || (g.Document != nil && g.Document.ID != w.Document.ID) {
					t.Errorf("document = %+v, want %+v", g.Document, w.Document)
				}
				if g.ChannelID != liveChannelID || g.MessageID != w.MessageID || g.Edit != w.Edit || g.Noforwards != w.Noforwards || g.Channel != w.Channel {
					t.Errorf("message = %+v, want %+v", g, w)
				}
			}
		})
	}
}

// A redelivered update reaches the sink again unchanged; the service
// deduplicates it.
func TestLiveDispatcherDuplicateDelivery(t *testing.T) {
	u := &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateNewChannelMessage{Message: channelMessage(10, pdfMedia(5), false), Pts: 2, PtsCount: 1}}, Chats: []tg.ChatClass{liveChannel(false)}}
	first, second := recordingDispatch(t, u), recordingDispatch(t, u)
	if len(first) != 1 || len(second) != 1 || first[0].MessageID != second[0].MessageID || first[0].Document.ID != second[0].Document.ID {
		t.Errorf("deliveries differ: %+v, %+v", first, second)
	}
}

func TestSafeLoggerDropsContent(t *testing.T) {
	var buf bytes.Buffer
	l := safeLogger{log: slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	l.Log(context.Background(), log.LevelWarn, "Handle update error",
		log.Int64("channel_id", 7),
		log.String("title", "secret title"),
		log.String("reason", "channel-too-long"),
		log.Any("update", &tg.Message{Message: "secret text"}),
		log.Error(errors.New("secret error text")),
		log.Bool("final", true),
	)
	out := buf.String()
	for _, bad := range []string{"secret", "update="} {
		if strings.Contains(out, bad) {
			t.Errorf("log contains %q: %s", bad, out)
		}
	}
	for _, good := range []string{"channel_id=7", "reason=channel-too-long", "final=true", "client_error="} {
		if !strings.Contains(out, good) {
			t.Errorf("log lacks %q: %s", good, out)
		}
	}
	if l.Enabled(context.Background(), log.LevelDebug) != true {
		t.Error("debug not enabled")
	}
}

// syncWriter serializes writes from the manager's goroutines.
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// tooLongOnce answers the first channel difference with
// channelDifferenceTooLong (top message 40, latest message 40) and the
// rest with an empty difference.
func tooLongOnce() func(req *tg.UpdatesGetChannelDifferenceRequest) (tg.UpdatesChannelDifferenceClass, error) {
	var calls atomic.Int32
	return func(req *tg.UpdatesGetChannelDifferenceRequest) (tg.UpdatesChannelDifferenceClass, error) {
		if calls.Add(1) > 1 {
			return &tg.UpdatesChannelDifferenceEmpty{Final: true, Pts: req.Pts}, nil
		}
		dialog := &tg.Dialog{Peer: &tg.PeerChannel{ChannelID: liveChannelID}, TopMessage: 40}
		dialog.SetPts(50)
		return &tg.UpdatesChannelDifferenceTooLong{
			Final: true, Dialog: dialog,
			Messages: []tg.MessageClass{channelMessage(40, pdfMedia(900), false)},
			Chats:    []tg.ChatClass{liveChannel(false)},
		}, nil
	}
}

// storeChannel stores the test channel's state, so the manager catches it
// up at start.
func (h *updatesHarness) storeChannel(t *testing.T, pts int) {
	t.Helper()
	ctx := t.Context()
	if err := h.state.SetState(ctx, testUserID, service.UpdateState{Pts: 100, Date: 1700000000, Seq: 1}); err != nil {
		t.Fatal(err)
	}
	if err := h.state.SetChannelPts(ctx, testUserID, liveChannelID, pts); err != nil {
		t.Fatal(err)
	}
	if err := h.hashes.SetChannelAccessHash(ctx, testUserID, liveChannelID, 4242); err != nil {
		t.Fatal(err)
	}
}

// A gap the sink fails to record is retried with backoff; one that still
// fails is logged loudly with its extent.
func TestWatchUpdatesRetriesAFailedGap(t *testing.T) {
	tests := []struct {
		name      string
		failures  int32
		wantCalls int
		wantLoud  bool
		wantWaits []time.Duration
	}{
		{name: "recovers on the third attempt", failures: 2, wantCalls: 3, wantWaits: []time.Duration{time.Second, 2 * time.Second}},
		{name: "fails every attempt", failures: 3, wantCalls: 3, wantLoud: true, wantWaits: []time.Duration{time.Second, 2 * time.Second}},
		{name: "first attempt", failures: 0, wantCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			h := newUpdatesHarness(t, &syncWriter{w: &logs})
			var (
				mu    sync.Mutex
				waits []time.Duration
			)
			h.client.after = func(d time.Duration) <-chan time.Time {
				mu.Lock()
				waits = append(waits, d)
				mu.Unlock()
				c := make(chan time.Time, 1)
				c <- time.Time{}
				return c
			}
			h.storeChannel(t, 5)
			h.api.channelDiff = tooLongOnce()
			sink := newRecordingSink()
			sink.gapErrs.Store(tt.failures)
			cancel, done := h.watch(t, sink)
			for range tt.wantCalls {
				if g := <-sink.gaps; g.ChannelID != liveChannelID || g.TopMessageID != 40 {
					t.Fatalf("gap = %+v", g)
				}
			}
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Errorf("WatchUpdates() = %v, want context.Canceled", err)
			}
			func() {
				if n := len(sink.gaps); n != 0 {
					t.Errorf("%d more gap calls, want %d in all", n, tt.wantCalls)
				}
				mu.Lock()
				defer mu.Unlock()
				if !slices.Equal(waits, tt.wantWaits) {
					t.Errorf("waits = %v, want %v", waits, tt.wantWaits)
				}
				if got := strings.Contains(logs.String(), "MISSED CHANNEL UPDATES NOT RECORDED"); got != tt.wantLoud {
					t.Errorf("loud log = %v, want %v:\n%s", got, tt.wantLoud, logs.String())
				}
				if tt.wantLoud && !strings.Contains(logs.String(), "top_message_id=40") {
					t.Errorf("the loud log does not name the extent:\n%s", logs.String())
				}
			}()
		})
	}
}

// started is called once the manager has loaded its state, and the start
// is logged with the number of stored channels it catches up.
func TestWatchUpdatesReportsTheStart(t *testing.T) {
	var logs bytes.Buffer
	h := newUpdatesHarness(t, &syncWriter{w: &logs})
	h.storeChannel(t, 5)
	started := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- h.client.WatchUpdates(ctx, testUserID, newRecordingSink(), func() { close(started) })
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("WatchUpdates() returned before starting: %v", err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("WatchUpdates() = %v", err)
	}
	if !strings.Contains(logs.String(), "stored_channels=1") {
		t.Errorf("the start does not log the stored channels:\n%s", logs.String())
	}
}

// An apply error leaves the channel's pts behind; the next run fetches the
// difference from it and the update is handled again, exactly once.
func TestWatchUpdatesRedeliversAfterAnApplyError(t *testing.T) {
	h := newUpdatesHarness(t, nil)
	failing := newRecordingSink()
	failing.err = errors.New("db down")
	_, done := h.watch(t, failing)
	if err := h.client.hub.Handle(t.Context(), &tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdateNewChannelMessage{Message: channelMessage(10, pdfMedia(500), false), Pts: 11, PtsCount: 1}},
		Chats:   []tg.ChatClass{liveChannel(false)},
	}); err != nil {
		t.Fatal(err)
	}
	<-failing.messages
	if err := <-done; err == nil {
		t.Fatal("the first run did not stop on the apply error")
	}
	if pts, _ := h.state.channelPts(liveChannelID); pts != 10 {
		t.Fatalf("stored pts = %d, want 10", pts)
	}

	var diffs atomic.Int32
	h.api.mu.Lock()
	h.api.channelDiff = func(req *tg.UpdatesGetChannelDifferenceRequest) (tg.UpdatesChannelDifferenceClass, error) {
		if diffs.Add(1) > 1 || req.Pts != 10 {
			return &tg.UpdatesChannelDifferenceEmpty{Final: true, Pts: max(req.Pts, 11)}, nil
		}
		return &tg.UpdatesChannelDifference{
			Final: true, Pts: 11,
			NewMessages: []tg.MessageClass{channelMessage(10, pdfMedia(500), false)},
			Chats:       []tg.ChatClass{liveChannel(false)},
		}, nil
	}
	h.api.mu.Unlock()
	sink := newRecordingSink()
	ctx, cancel := context.WithCancel(t.Context())
	second := make(chan error, 1)
	go func() { second <- h.client.WatchUpdates(ctx, testUserID, sink, nil) }()
	if m := <-sink.messages; m.MessageID != 10 || m.Document == nil || m.Document.ID != 500 {
		t.Fatalf("redelivered %+v", m)
	}
	cancel()
	if err := <-second; !errors.Is(err, context.Canceled) {
		t.Fatalf("second run = %v", err)
	}
	if n := len(sink.messages); n != 0 {
		t.Errorf("%d more deliveries, want exactly one", n)
	}
	if pts, _ := h.state.channelPts(liveChannelID); pts != 11 {
		t.Errorf("stored pts = %d, want 11 after the redelivery", pts)
	}
}
