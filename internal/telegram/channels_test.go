package telegram

import (
	"context"
	"errors"
	"math"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

const testUserID = 77

// memHashes is a ChannelAccessHashStore in memory.
type memHashes struct {
	mu   sync.Mutex
	m    map[int64]int64
	sets int
}

func newMemHashes() *memHashes { return &memHashes{m: map[int64]int64{}} }

func (h *memHashes) GetChannelAccessHash(_ context.Context, userID, channelID int64) (int64, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if userID != testUserID {
		return 0, false, errors.New("wrong user")
	}
	v, ok := h.m[channelID]
	return v, ok, nil
}

func (h *memHashes) SetChannelAccessHash(_ context.Context, userID, channelID, hash int64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if userID != testUserID {
		return errors.New("wrong user")
	}
	h.m[channelID] = hash
	h.sets++
	return nil
}

func newTestChannelOps(f *fakeTelegram) (*channelOps, *memHashes) {
	h := newMemHashes()
	return newChannelOps(f.invoker(), h), h
}

func historyAnswer(channel tg.ChatClass, msgs ...tg.MessageClass) func(bin.Encoder) (bin.Encoder, error) {
	return func(bin.Encoder) (bin.Encoder, error) {
		chats := []tg.ChatClass{}
		if channel != nil {
			chats = append(chats, channel)
		}
		return &tg.MessagesChannelMessages{Messages: msgs, Chats: chats}, nil
	}
}

func testChannel(noforwards bool) *tg.Channel {
	return &tg.Channel{ID: testChannelID, AccessHash: testAccessHash, Title: "c", Broadcast: true, Noforwards: noforwards, Photo: &tg.ChatPhotoEmpty{}}
}

func msg(id int, media tg.MessageMediaClass, noforwards bool) *tg.Message {
	return &tg.Message{ID: id, Date: 1_700_000_000 + id, PeerID: &tg.PeerChannel{ChannelID: testChannelID}, Media: media, Noforwards: noforwards}
}

func docMedia(id int64, mime, name string) *tg.MessageMediaDocument {
	doc := &tg.Document{ID: id, AccessHash: 1, MimeType: mime, Size: 1234, DCID: 2}
	if name != "" {
		doc.Attributes = []tg.DocumentAttributeClass{&tg.DocumentAttributeImageSize{W: 1, H: 1}, &tg.DocumentAttributeFilename{FileName: name}}
	}
	return &tg.MessageMediaDocument{Document: doc}
}

func TestHistoryMapsAPage(t *testing.T) {
	f := newFakeTelegram(t)
	var got *tg.MessagesGetHistoryRequest
	f.on(&tg.MessagesGetHistoryRequest{}, func(req bin.Encoder) (bin.Encoder, error) {
		got = req.(*tg.MessagesGetHistoryRequest)
		return historyAnswer(testChannel(false),
			msg(60, nil, false), // outside the range: dropped
			msg(50, docMedia(9, "application/pdf", "../../x.pdf"), false),
			msg(49, docMedia(8, "application/zip", ""), true),
			msg(48, &tg.MessageMediaPhoto{}, false),
			&tg.MessageService{ID: 47, Date: 1_700_000_047, PeerID: &tg.PeerChannel{ChannelID: testChannelID}, Action: &tg.MessageActionEmpty{}},
			&tg.MessageEmpty{ID: 46},
			msg(45, &tg.MessageMediaDocument{Document: &tg.DocumentEmpty{ID: 3}}, false),
			msg(10, nil, false), // at MinID: dropped
		)(req)
	})
	ops, _ := newTestChannelOps(f)
	page, err := ops.History(t.Context(), service.HistoryRequest{ChannelID: testChannelID, AccessHash: testAccessHash, OffsetID: 51, MinID: 10, Limit: 100})
	if err != nil {
		t.Fatalf("History() error = %v", err)
	}
	peer, ok := got.Peer.(*tg.InputPeerChannel)
	if !ok || peer.ChannelID != testChannelID || peer.AccessHash != testAccessHash || got.OffsetID != 51 || got.MinID != 10 || got.Limit != 100 || got.AddOffset != 0 {
		t.Errorf("request = %+v", got)
	}
	want := []service.HistoryMessage{
		{ID: 50, Date: time.Unix(1_700_000_050, 0).UTC(), Document: &service.HistoryDocument{ID: 9, MimeType: "application/pdf", Size: 1234, FileName: "../../x.pdf"}},
		{ID: 49, Date: time.Unix(1_700_000_049, 0).UTC(), Noforwards: true, Document: &service.HistoryDocument{ID: 8, MimeType: "application/zip", Size: 1234}},
		{ID: 48, Date: time.Unix(1_700_000_048, 0).UTC()},
		{ID: 47, Date: time.Unix(1_700_000_047, 0).UTC()},
		{ID: 45, Date: time.Unix(1_700_000_045, 0).UTC()},
	}
	if page.ChannelProtected || len(page.Messages) != len(want) {
		t.Fatalf("page = %+v", page)
	}
	for i := range want {
		g, w := page.Messages[i], want[i]
		if g.ID != w.ID || !g.Date.Equal(w.Date) || g.Noforwards != w.Noforwards || (g.Document == nil) != (w.Document == nil) ||
			(g.Document != nil && *g.Document != *w.Document) {
			t.Errorf("message %d = %+v (doc %+v), want %+v (doc %+v)", i, g, g.Document, w, w.Document)
		}
	}
}

func TestHistoryReportsChannelProtection(t *testing.T) {
	f := newFakeTelegram(t)
	f.on(&tg.MessagesGetHistoryRequest{}, historyAnswer(testChannel(true), msg(5, docMedia(1, "application/pdf", "a.pdf"), false)))
	ops, _ := newTestChannelOps(f)
	page, err := ops.History(t.Context(), service.HistoryRequest{ChannelID: testChannelID, AccessHash: testAccessHash, Limit: 10})
	if err != nil || !page.ChannelProtected || len(page.Messages) != 1 || page.Messages[0].Noforwards {
		t.Fatalf("History() = %+v, %v", page, err)
	}
}

// historyServer answers messages.getHistory from messages 1..n like
// Telegram: below offset_id, above min_id, newest first, at most limit.
func historyServer(n int, calls *[]*tg.MessagesGetHistoryRequest) func(bin.Encoder) (bin.Encoder, error) {
	return func(req bin.Encoder) (bin.Encoder, error) {
		r := req.(*tg.MessagesGetHistoryRequest)
		*calls = append(*calls, r)
		var msgs []tg.MessageClass
		for id := n; id >= 1 && len(msgs) < r.Limit; id-- {
			if (r.OffsetID == 0 || id < r.OffsetID) && id > r.MinID {
				msgs = append(msgs, msg(id, docMedia(int64(id), "application/pdf", ""), false))
			}
		}
		return &tg.MessagesChannelMessages{Messages: msgs, Count: n, Chats: []tg.ChatClass{testChannel(false)}}, nil
	}
}

func TestHistoryPaginates(t *testing.T) {
	f := newFakeTelegram(t)
	var calls []*tg.MessagesGetHistoryRequest
	f.on(&tg.MessagesGetHistoryRequest{}, historyServer(250, &calls))
	ops, _ := newTestChannelOps(f)
	var (
		seen   []int64
		offset int64
	)
	for {
		page, err := ops.History(t.Context(), service.HistoryRequest{ChannelID: testChannelID, AccessHash: testAccessHash, OffsetID: offset, MinID: 20, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Messages) == 0 {
			break
		}
		for _, m := range page.Messages {
			seen = append(seen, m.ID)
		}
		offset = page.Messages[len(page.Messages)-1].ID
	}
	if len(seen) != 230 || seen[0] != 250 || seen[len(seen)-1] != 21 || !slices.IsSortedFunc(seen, func(a, b int64) int { return int(b - a) }) {
		t.Errorf("walked %d messages from %d to %d", len(seen), seen[0], seen[len(seen)-1])
	}
	if len(calls) != 4 {
		t.Errorf("requests = %d, want 4 (3 pages and an empty one)", len(calls))
	}
}

func TestHistoryErrors(t *testing.T) {
	tests := []struct {
		name   string
		answer func(bin.Encoder) (bin.Encoder, error)
		req    service.HistoryRequest
		check  func(error) bool
	}{
		{
			name:   "channel private",
			answer: rpcError(400, "CHANNEL_PRIVATE"),
			check:  func(err error) bool { return errors.Is(err, service.ErrChannelNotReadable) },
		},
		{
			name:   "flood wait",
			answer: rpcError(420, "FLOOD_WAIT_30"),
			check: func(err error) bool {
				var flood *service.FloodWaitError
				return errors.As(err, &flood) && flood.Wait == 30*time.Second
			},
		},
		{
			name:   "forbidden channel",
			answer: historyAnswer(&tg.ChannelForbidden{ID: testChannelID, Title: "x"}),
			check:  func(err error) bool { return errors.Is(err, service.ErrChannelNotReadable) },
		},
		{
			name:   "response without the channel",
			answer: historyAnswer(nil, msg(5, nil, false)),
			check:  func(err error) bool { return err != nil && !errors.Is(err, service.ErrChannelNotReadable) },
		},
		{
			name:   "other RPC error",
			answer: rpcError(500, "INTERNAL"),
			check: func(err error) bool {
				var rpc *service.RPCError
				return errors.As(err, &rpc) && rpc.Type == "INTERNAL"
			},
		},
		{
			name:  "page too large",
			req:   service.HistoryRequest{Limit: 101},
			check: func(err error) bool { return err != nil },
		},
		{
			name:  "offset out of range",
			req:   service.HistoryRequest{Limit: 10, OffsetID: 1 << 40},
			check: func(err error) bool { return err != nil },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeTelegram(t)
			if tt.answer != nil {
				f.on(&tg.MessagesGetHistoryRequest{}, tt.answer)
			}
			ops, _ := newTestChannelOps(f)
			req := tt.req
			if req.Limit == 0 {
				req.Limit = 100
			}
			req.ChannelID, req.AccessHash = testChannelID, testAccessHash
			_, err := ops.History(t.Context(), req)
			if !tt.check(err) {
				t.Fatalf("History() error = %v", err)
			}
		})
	}

	t.Run("empty response without the channel ends the history", func(t *testing.T) {
		f := newFakeTelegram(t)
		f.on(&tg.MessagesGetHistoryRequest{}, historyAnswer(nil))
		ops, _ := newTestChannelOps(f)
		page, err := ops.History(t.Context(), service.HistoryRequest{ChannelID: testChannelID, Limit: 10})
		if err != nil || len(page.Messages) != 0 {
			t.Fatalf("History() = %+v, %v", page, err)
		}
	})
}

// dialogServer answers messages.getDialogs from a fixed list, paginated by
// the top message ID, like Telegram's offset_id.
type dialogServer struct {
	dialogs []tg.DialogClass
	msgs    []tg.MessageClass
	chats   []tg.ChatClass
	users   []tg.UserClass
	calls   int
	// archive answers folder 1; nil is an empty archive.
	archive *dialogServer
	folders []int
}

// addChannel adds a channel dialog; top message IDs decrease in order.
func (s *dialogServer) add(peer tg.PeerClass, chat tg.ChatClass, user tg.UserClass) {
	top := 100_000 - len(s.dialogs)
	s.dialogs = append(s.dialogs, &tg.Dialog{Peer: peer, TopMessage: top, NotifySettings: tg.PeerNotifySettings{}})
	s.msgs = append(s.msgs, &tg.Message{ID: top, Date: 1_700_000_000 + top, PeerID: peer})
	if chat != nil {
		s.chats = append(s.chats, chat)
	}
	if user != nil {
		s.users = append(s.users, user)
	}
}

func (s *dialogServer) answer(req bin.Encoder) (bin.Encoder, error) {
	r := req.(*tg.MessagesGetDialogsRequest)
	folder, ok := r.GetFolderID()
	if !ok {
		return nil, errors.New("messages.getDialogs without folder_id")
	}
	s.folders = append(s.folders, folder)
	if folder == 1 {
		if s.archive == nil {
			return &tg.MessagesDialogs{}, nil
		}
		return s.archive.page(r), nil
	}
	return s.page(r), nil
}

// page answers one request from the server's own list.
func (s *dialogServer) page(r *tg.MessagesGetDialogsRequest) bin.Encoder {
	s.calls++
	out := &tg.MessagesDialogsSlice{Count: len(s.dialogs)}
	for i, d := range s.dialogs {
		top := d.(*tg.Dialog).TopMessage
		if r.OffsetID != 0 && top >= r.OffsetID {
			continue
		}
		if len(out.Dialogs) == r.Limit {
			break
		}
		out.Dialogs = append(out.Dialogs, d)
		out.Messages = append(out.Messages, s.msgs[i])
	}
	out.Chats, out.Users = s.chats, s.users
	return out
}

func newDialogServer() *dialogServer {
	s := &dialogServer{}
	s.add(&tg.PeerUser{UserID: 5}, nil, &tg.User{ID: 5, AccessHash: 55, FirstName: "u"})
	s.add(&tg.PeerChat{ChatID: 6}, &tg.Chat{ID: 6, Title: "basic group", Photo: &tg.ChatPhotoEmpty{}}, nil)
	for i := range 120 {
		id := int64(2000 + i)
		s.add(&tg.PeerChannel{ChannelID: id}, &tg.Channel{ID: id, AccessHash: id * 10, Title: "filler", Megagroup: true, Photo: &tg.ChatPhotoEmpty{}}, nil)
	}
	s.add(&tg.PeerChannel{ChannelID: 1001}, &tg.Channel{ID: 1001, AccessHash: -1, Title: "Papers", Username: "papers", Broadcast: true, Noforwards: true, Photo: &tg.ChatPhotoEmpty{}}, nil)
	s.add(&tg.PeerChannel{ChannelID: 1002}, &tg.Channel{ID: 1002, AccessHash: -2, Title: "Left", Megagroup: true, Left: true,
		Usernames: []tg.Username{{Username: "old"}, {Username: "current", Active: true}}, Photo: &tg.ChatPhotoEmpty{}}, nil)
	s.add(&tg.PeerChannel{ChannelID: 1003}, &tg.Channel{ID: 1003, AccessHash: -3, Title: "Min", Broadcast: true, Min: true, Photo: &tg.ChatPhotoEmpty{}}, nil)
	return s
}

func TestListChannelsPaginatesAndStoresHashes(t *testing.T) {
	srv := newDialogServer()
	f := newFakeTelegram(t)
	f.on(&tg.MessagesGetDialogsRequest{}, srv.answer)
	ops, hashes := newTestChannelOps(f)

	list, err := ops.ListChannels(t.Context(), testUserID)
	if err != nil {
		t.Fatalf("ListChannels() error = %v", err)
	}
	if list.Truncated || len(list.Channels) != 123 || srv.calls < 2 {
		t.Fatalf("ListChannels() = %d channels, truncated %v, %d requests", len(list.Channels), list.Truncated, srv.calls)
	}
	byID := map[int64]service.TelegramChannel{}
	for _, ch := range list.Channels {
		byID[ch.ID] = ch
	}
	if got := byID[1001]; got != (service.TelegramChannel{ID: 1001, Title: "Papers", Username: "papers", Kind: service.ChannelBroadcast, Protected: true}) {
		t.Errorf("channel 1001 = %+v", got)
	}
	if got := byID[1002]; got != (service.TelegramChannel{ID: 1002, Title: "Left", Username: "current", Kind: service.ChannelSupergroup, Left: true}) {
		t.Errorf("channel 1002 = %+v", got)
	}
	if hashes.m[1001] != -1 || hashes.m[2119] != 21190 {
		t.Errorf("stored hashes: 1001=%d 2119=%d", hashes.m[1001], hashes.m[2119])
	}
	if _, ok := hashes.m[1003]; ok {
		t.Error("the access hash of a min channel was stored")
	}
}

func TestListChannelsStopsAtTheDialogCap(t *testing.T) {
	srv := &dialogServer{}
	for i := range maxDialogs + 5 {
		id := int64(5000 + i)
		srv.add(&tg.PeerChannel{ChannelID: id}, &tg.Channel{ID: id, AccessHash: 1, Title: "x", Broadcast: true, Photo: &tg.ChatPhotoEmpty{}}, nil)
	}
	f := newFakeTelegram(t)
	f.on(&tg.MessagesGetDialogsRequest{}, srv.answer)
	ops, _ := newTestChannelOps(f)
	list, err := ops.ListChannels(t.Context(), testUserID)
	if err != nil || !list.Truncated || len(list.Channels) != maxDialogs {
		t.Fatalf("ListChannels() = %d channels, truncated %v, %v", len(list.Channels), list.Truncated, err)
	}
}

func TestListChannelsFloodWait(t *testing.T) {
	f := newFakeTelegram(t)
	f.on(&tg.MessagesGetDialogsRequest{}, rpcError(420, "FLOOD_WAIT_7"))
	ops, _ := newTestChannelOps(f)
	_, err := ops.ListChannels(t.Context(), testUserID)
	var flood *service.FloodWaitError
	if !errors.As(err, &flood) || flood.Wait != 7*time.Second {
		t.Fatalf("ListChannels() error = %v, want a flood wait of 7s", err)
	}
}

func TestResolveUsername(t *testing.T) {
	channel := func(left bool) *tg.Channel {
		return &tg.Channel{ID: 1001, AccessHash: -9, Title: "Papers", Username: "papers", Broadcast: true, Left: left, Photo: &tg.ChatPhotoEmpty{}}
	}
	tests := []struct {
		name     string
		answer   func(bin.Encoder) (bin.Encoder, error)
		wantErr  error
		wantHash bool
	}{
		{name: "member", answer: result(&tg.ContactsResolvedPeer{Peer: &tg.PeerChannel{ChannelID: 1001}, Chats: []tg.ChatClass{channel(false)}}), wantHash: true},
		{name: "not a member", answer: result(&tg.ContactsResolvedPeer{Peer: &tg.PeerChannel{ChannelID: 1001}, Chats: []tg.ChatClass{channel(true)}}), wantErr: service.ErrChannelNotJoined, wantHash: true},
		{name: "forbidden", answer: result(&tg.ContactsResolvedPeer{Peer: &tg.PeerChannel{ChannelID: 1001}, Chats: []tg.ChatClass{&tg.ChannelForbidden{ID: 1001}}}), wantErr: service.ErrChannelNotReadable},
		{name: "a user", answer: result(&tg.ContactsResolvedPeer{Peer: &tg.PeerUser{UserID: 5}, Users: []tg.UserClass{&tg.User{ID: 5}}}), wantErr: service.ErrNotAChannel},
		{name: "not occupied", answer: rpcError(400, "USERNAME_NOT_OCCUPIED"), wantErr: service.ErrTelegramChannelNotFound},
		{name: "invalid", answer: rpcError(400, "USERNAME_INVALID"), wantErr: service.ErrTelegramChannelNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeTelegram(t)
			var got *tg.ContactsResolveUsernameRequest
			f.on(&tg.ContactsResolveUsernameRequest{}, func(req bin.Encoder) (bin.Encoder, error) {
				got = req.(*tg.ContactsResolveUsernameRequest)
				return tt.answer(req)
			})
			ops, hashes := newTestChannelOps(f)
			ch, err := ops.ResolveUsername(t.Context(), testUserID, "papers")
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("ResolveUsername() error = %v, want %v", err, tt.wantErr)
			}
			if got.Username != "papers" {
				t.Errorf("request = %+v", got)
			}
			if _, stored := hashes.m[1001]; stored != tt.wantHash {
				t.Errorf("hash stored = %v, want %v", stored, tt.wantHash)
			}
			if tt.wantErr == nil && (ch.ID != 1001 || ch.Title != "Papers" || ch.Kind != service.ChannelBroadcast) {
				t.Errorf("ResolveUsername() = %+v", ch)
			}
		})
	}
	t.Run("flood wait", func(t *testing.T) {
		f := newFakeTelegram(t)
		f.on(&tg.ContactsResolveUsernameRequest{}, rpcError(420, "FLOOD_WAIT_60"))
		ops, _ := newTestChannelOps(f)
		_, err := ops.ResolveUsername(t.Context(), testUserID, "papers")
		var flood *service.FloodWaitError
		if !errors.As(err, &flood) || flood.Wait != time.Minute {
			t.Fatalf("ResolveUsername() error = %v", err)
		}
	})
}

func TestResolveChannelID(t *testing.T) {
	t.Run("stored access hash", func(t *testing.T) {
		f := newFakeTelegram(t)
		var got []tg.InputChannelClass
		f.on(&tg.ChannelsGetChannelsRequest{}, func(req bin.Encoder) (bin.Encoder, error) {
			got = req.(*tg.ChannelsGetChannelsRequest).ID
			return &tg.MessagesChats{Chats: []tg.ChatClass{&tg.Channel{ID: 1001, AccessHash: -1, Title: "Papers", Megagroup: true, Photo: &tg.ChatPhotoEmpty{}}}}, nil
		})
		ops, hashes := newTestChannelOps(f)
		hashes.m[1001] = -1
		ch, err := ops.ResolveChannelID(t.Context(), testUserID, 1001)
		if err != nil || ch.ID != 1001 || ch.Kind != service.ChannelSupergroup {
			t.Fatalf("ResolveChannelID() = %+v, %v", ch, err)
		}
		in, ok := got[0].(*tg.InputChannel)
		if len(got) != 1 || !ok || in.ChannelID != 1001 || in.AccessHash != -1 {
			t.Errorf("request = %+v", got)
		}
	})
	t.Run("found in the dialogs", func(t *testing.T) {
		f := newFakeTelegram(t)
		f.on(&tg.MessagesGetDialogsRequest{}, newDialogServer().answer)
		ops, hashes := newTestChannelOps(f)
		ch, err := ops.ResolveChannelID(t.Context(), testUserID, 1001)
		if err != nil || ch.Title != "Papers" || !ch.Protected || hashes.m[1001] != -1 {
			t.Fatalf("ResolveChannelID() = %+v, %v", ch, err)
		}
	})
	t.Run("stale access hash falls back to the dialogs", func(t *testing.T) {
		f := newFakeTelegram(t)
		f.on(&tg.ChannelsGetChannelsRequest{}, rpcError(400, "CHANNEL_INVALID"))
		f.on(&tg.MessagesGetDialogsRequest{}, newDialogServer().answer)
		ops, hashes := newTestChannelOps(f)
		hashes.m[1001] = 12345
		ch, err := ops.ResolveChannelID(t.Context(), testUserID, 1001)
		if err != nil || ch.ID != 1001 || hashes.m[1001] != -1 {
			t.Fatalf("ResolveChannelID() = %+v, %v (hash %d)", ch, err, hashes.m[1001])
		}
	})
	for _, tt := range []struct {
		name string
		id   int64
	}{{"not in the dialogs", 4242}, {"left", 1002}} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeTelegram(t)
			f.on(&tg.MessagesGetDialogsRequest{}, newDialogServer().answer)
			ops, _ := newTestChannelOps(f)
			if _, err := ops.ResolveChannelID(t.Context(), testUserID, tt.id); !errors.Is(err, service.ErrChannelNotJoined) {
				t.Fatalf("ResolveChannelID() error = %v, want ErrChannelNotJoined", err)
			}
		})
	}
	t.Run("private", func(t *testing.T) {
		f := newFakeTelegram(t)
		f.on(&tg.ChannelsGetChannelsRequest{}, rpcError(400, "CHANNEL_PRIVATE"))
		ops, hashes := newTestChannelOps(f)
		hashes.m[1001] = -1
		if _, err := ops.ResolveChannelID(t.Context(), testUserID, 1001); !errors.Is(err, service.ErrChannelNotReadable) {
			t.Fatalf("ResolveChannelID() error = %v", err)
		}
	})
}

func TestChannelOpsWithoutAHashStore(t *testing.T) {
	ops := newChannelOps(newFakeTelegram(t).invoker(), nil)
	if _, err := ops.ListChannels(t.Context(), testUserID); !errors.Is(err, errNoAccessHashStore) {
		t.Errorf("ListChannels() error = %v", err)
	}
	if _, err := ops.ResolveUsername(t.Context(), testUserID, "x"); !errors.Is(err, errNoAccessHashStore) {
		t.Errorf("ResolveUsername() error = %v", err)
	}
	if _, err := ops.ResolveChannelID(t.Context(), testUserID, 1); !errors.Is(err, errNoAccessHashStore) {
		t.Errorf("ResolveChannelID() error = %v", err)
	}
}

func TestListChannelsIncludesTheArchive(t *testing.T) {
	srv := newDialogServer()
	srv.archive = &dialogServer{}
	srv.archive.add(&tg.PeerChannel{ChannelID: 3001}, &tg.Channel{ID: 3001, AccessHash: -31, Title: "Archived", Broadcast: true, Photo: &tg.ChatPhotoEmpty{}}, nil)
	f := newFakeTelegram(t)
	f.on(&tg.MessagesGetDialogsRequest{}, srv.answer)
	ops, hashes := newTestChannelOps(f)
	list, err := ops.ListChannels(t.Context(), testUserID)
	if err != nil {
		t.Fatalf("ListChannels() error = %v", err)
	}
	if !slices.ContainsFunc(list.Channels, func(ch service.TelegramChannel) bool { return ch.ID == 3001 }) || hashes.m[3001] != -31 {
		t.Errorf("archived channel not listed or stored: %d channels, hash %d", len(list.Channels), hashes.m[3001])
	}
	if !slices.Contains(srv.folders, 0) || !slices.Contains(srv.folders, 1) {
		t.Errorf("folders requested = %v, want 0 and 1", srv.folders)
	}
}

func TestListChannelsCapCoversBothFolders(t *testing.T) {
	srv := &dialogServer{archive: &dialogServer{}}
	for i := range maxDialogs - 3 {
		id := int64(5000 + i)
		srv.add(&tg.PeerChannel{ChannelID: id}, &tg.Channel{ID: id, AccessHash: 1, Title: "x", Broadcast: true, Photo: &tg.ChatPhotoEmpty{}}, nil)
	}
	for i := range 10 {
		id := int64(9000 + i)
		srv.archive.add(&tg.PeerChannel{ChannelID: id}, &tg.Channel{ID: id, AccessHash: 1, Title: "a", Broadcast: true, Photo: &tg.ChatPhotoEmpty{}}, nil)
	}
	f := newFakeTelegram(t)
	f.on(&tg.MessagesGetDialogsRequest{}, srv.answer)
	ops, _ := newTestChannelOps(f)
	list, err := ops.ListChannels(t.Context(), testUserID)
	if err != nil || !list.Truncated || len(list.Channels) != maxDialogs {
		t.Fatalf("ListChannels() = %d channels, truncated %v, %v; want %d, truncated", len(list.Channels), list.Truncated, err, maxDialogs)
	}
}

func TestResolveUsernameMinChannel(t *testing.T) {
	minChannel := &tg.Channel{ID: 1001, AccessHash: -9, Title: "Papers", Username: "papers", Broadcast: true, Min: true, Photo: &tg.ChatPhotoEmpty{}}
	resolved := result(&tg.ContactsResolvedPeer{Peer: &tg.PeerChannel{ChannelID: 1001}, Chats: []tg.ChatClass{minChannel}})

	t.Run("hash from the dialogs", func(t *testing.T) {
		f := newFakeTelegram(t)
		f.on(&tg.ContactsResolveUsernameRequest{}, resolved)
		f.on(&tg.MessagesGetDialogsRequest{}, newDialogServer().answer)
		ops, hashes := newTestChannelOps(f)
		ch, err := ops.ResolveUsername(t.Context(), testUserID, "papers")
		if err != nil || ch.ID != 1001 || hashes.m[1001] != -1 {
			t.Fatalf("ResolveUsername() = %+v, %v (hash %d), want the dialogs' hash -1", ch, err, hashes.m[1001])
		}
	})
	t.Run("not in the dialogs", func(t *testing.T) {
		f := newFakeTelegram(t)
		f.on(&tg.ContactsResolveUsernameRequest{}, resolved)
		f.on(&tg.MessagesGetDialogsRequest{}, (&dialogServer{}).answer)
		ops, hashes := newTestChannelOps(f)
		if _, err := ops.ResolveUsername(t.Context(), testUserID, "papers"); !errors.Is(err, service.ErrChannelNotJoined) {
			t.Fatalf("ResolveUsername() error = %v, want ErrChannelNotJoined", err)
		}
		if _, ok := hashes.m[1001]; ok {
			t.Error("a min channel's access hash was stored")
		}
	})
	t.Run("hash already stored", func(t *testing.T) {
		f := newFakeTelegram(t)
		f.on(&tg.ContactsResolveUsernameRequest{}, resolved)
		ops, hashes := newTestChannelOps(f)
		hashes.m[1001] = -1
		if ch, err := ops.ResolveUsername(t.Context(), testUserID, "papers"); err != nil || ch.ID != 1001 {
			t.Fatalf("ResolveUsername() = %+v, %v", ch, err)
		}
	})
}

func TestHistoryLowestIDCoversDeletedMessages(t *testing.T) {
	f := newFakeTelegram(t)
	f.on(&tg.MessagesGetHistoryRequest{}, historyAnswer(testChannel(false),
		&tg.MessageEmpty{ID: 90}, &tg.MessageEmpty{ID: 80}, &tg.MessageEmpty{ID: 70}))
	ops, _ := newTestChannelOps(f)
	page, err := ops.History(t.Context(), service.HistoryRequest{ChannelID: testChannelID, AccessHash: testAccessHash, OffsetID: 100, Limit: 3})
	if err != nil || len(page.Messages) != 0 || page.LowestID != 70 {
		t.Fatalf("History() = %+v, %v; want no messages and LowestID 70", page, err)
	}

	f = newFakeTelegram(t)
	f.on(&tg.MessagesGetHistoryRequest{}, historyAnswer(nil))
	ops, _ = newTestChannelOps(f)
	if page, err := ops.History(t.Context(), service.HistoryRequest{ChannelID: testChannelID, Limit: 3}); err != nil || page.LowestID != 0 {
		t.Fatalf("empty History() = %+v, %v; want LowestID 0", page, err)
	}
}

func TestHistoryRefreshesAStaleAccessHash(t *testing.T) {
	t.Run("refreshed and retried", func(t *testing.T) {
		f := newFakeTelegram(t)
		var hashes []int64
		f.on(&tg.MessagesGetHistoryRequest{}, func(req bin.Encoder) (bin.Encoder, error) {
			h := req.(*tg.MessagesGetHistoryRequest).Peer.(*tg.InputPeerChannel).AccessHash
			hashes = append(hashes, h)
			if h != -1 {
				return rpcError(400, "CHANNEL_INVALID")(req)
			}
			return historyAnswer(&tg.Channel{ID: 1001, AccessHash: -1, Title: "Papers", Photo: &tg.ChatPhotoEmpty{}}, msg(5, nil, false))(req)
		})
		f.on(&tg.MessagesGetDialogsRequest{}, newDialogServer().answer)
		ops, store := newTestChannelOps(f)
		page, err := ops.History(t.Context(), service.HistoryRequest{UserID: testUserID, ChannelID: 1001, AccessHash: 12345, Limit: 10})
		if err != nil || page.LowestID != 5 {
			t.Fatalf("History() = %+v, %v", page, err)
		}
		if !slices.Equal(hashes, []int64{12345, -1}) || store.m[1001] != -1 {
			t.Errorf("hashes sent = %v, stored %d", hashes, store.m[1001])
		}
	})
	t.Run("still invalid", func(t *testing.T) {
		f := newFakeTelegram(t)
		f.on(&tg.MessagesGetHistoryRequest{}, rpcError(400, "CHANNEL_INVALID"))
		f.on(&tg.MessagesGetDialogsRequest{}, newDialogServer().answer)
		ops, _ := newTestChannelOps(f)
		_, err := ops.History(t.Context(), service.HistoryRequest{UserID: testUserID, ChannelID: 1001, AccessHash: 12345, Limit: 10})
		if !errors.Is(err, service.ErrChannelNotReadable) || service.ErrorClass(err) != "telegram:CHANNEL_INVALID" {
			t.Fatalf("History() error = %v (class %s), want not readable, telegram:CHANNEL_INVALID", err, service.ErrorClass(err))
		}
		if n := f.count(&tg.MessagesGetHistoryRequest{}); n != 2 {
			t.Errorf("history requests = %d, want 2 (one retry with the refreshed hash)", n)
		}
	})
	t.Run("left channel", func(t *testing.T) {
		f := newFakeTelegram(t)
		f.on(&tg.MessagesGetHistoryRequest{}, rpcError(400, "CHANNEL_INVALID"))
		f.on(&tg.MessagesGetDialogsRequest{}, (&dialogServer{}).answer)
		ops, _ := newTestChannelOps(f)
		_, err := ops.History(t.Context(), service.HistoryRequest{UserID: testUserID, ChannelID: 1001, AccessHash: 12345, Limit: 10})
		if !errors.Is(err, service.ErrChannelNotReadable) {
			t.Fatalf("History() error = %v, want not readable", err)
		}
		if n := f.count(&tg.MessagesGetHistoryRequest{}); n != 1 {
			t.Errorf("history requests = %d, want 1", n)
		}
	})
}

func TestHistoryRangeErrorsArePermanent(t *testing.T) {
	ops, _ := newTestChannelOps(newFakeTelegram(t))
	for _, req := range []service.HistoryRequest{
		{Limit: 10, OffsetID: math.MaxInt32 + 1},
		{Limit: 10, MinID: math.MaxInt32 + 1},
		{Limit: 0},
	} {
		if _, err := ops.History(t.Context(), req); !errors.Is(err, service.ErrInvalidArgument) || service.ErrorClass(err) != classHistoryRequest {
			t.Errorf("History(%+v) error = %v, want ErrInvalidArgument", req, err)
		}
	}
}
