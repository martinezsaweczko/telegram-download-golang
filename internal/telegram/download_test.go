package telegram

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

const (
	testChannelID  = 1001
	testAccessHash = -555
	testMessageID  = 42
	testDocumentID = 777
	testFileDC     = 4
	hashWindow     = 128 << 10
)

var testRef = service.DocumentRef{ChannelID: testChannelID, AccessHash: testAccessHash, MessageID: testMessageID, DocumentID: testDocumentID}

func testData() []byte {
	data := make([]byte, 300_000)
	for i := range data {
		data[i] = byte(i * 7)
	}
	return data
}

// channelMessages builds a channels.getMessages answer.
func channelMessages(channelNoforwards bool, msgs ...tg.MessageClass) *tg.MessagesChannelMessages {
	return &tg.MessagesChannelMessages{
		Messages: msgs,
		Chats: []tg.ChatClass{&tg.Channel{
			ID: testChannelID, AccessHash: testAccessHash, Title: "c", Broadcast: true,
			Noforwards: channelNoforwards, Photo: &tg.ChatPhotoEmpty{},
		}},
	}
}

func testDocument(size int64, fileRef string) *tg.Document {
	return &tg.Document{
		ID: testDocumentID, AccessHash: 99, FileReference: []byte(fileRef), MimeType: "application/pdf",
		Size: size, DCID: testFileDC, Thumbs: nil,
		Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "../../evil.pdf"}},
	}
}

func docMessage(doc tg.DocumentClass, noforwards bool) *tg.Message {
	return &tg.Message{
		ID: testMessageID, PeerID: &tg.PeerChannel{ChannelID: testChannelID}, Noforwards: noforwards,
		Media: &tg.MessageMediaDocument{Document: doc},
	}
}

// fileServer answers upload.getFile and upload.getFileHashes from memory.
type fileServer struct {
	data []byte
	// hashes overrides the correct hashes.
	hashes func(offset int64) ([]tg.FileHash, error)
	// validRef is the only file reference accepted; empty accepts any.
	validRef string

	mu      sync.Mutex
	getFile int
	refs    []string
}

func (s *fileServer) install(f *fakeTelegram) {
	f.on(&tg.UploadGetFileRequest{}, func(req bin.Encoder) (bin.Encoder, error) {
		r := req.(*tg.UploadGetFileRequest)
		loc := r.Location.(*tg.InputDocumentFileLocation)
		s.mu.Lock()
		s.getFile++
		s.refs = append(s.refs, string(loc.FileReference))
		s.mu.Unlock()
		if s.validRef != "" && string(loc.FileReference) != s.validRef {
			return nil, tgerr.New(400, "FILE_REFERENCE_EXPIRED")
		}
		off := min(r.Offset, int64(len(s.data)))
		end := min(off+int64(r.Limit), int64(len(s.data)))
		return &tg.UploadFile{Type: &tg.StorageFileUnknown{}, Bytes: slices.Clone(s.data[off:end])}, nil
	})
	f.on(&tg.UploadGetFileHashesRequest{}, func(req bin.Encoder) (bin.Encoder, error) {
		offset := req.(*tg.UploadGetFileHashesRequest).Offset
		h := s.hashes
		if h == nil {
			h = correctHashes(s.data, false)
		}
		res, err := h(offset)
		if err != nil {
			return nil, err
		}
		return &tg.FileHashVector{Elems: res}, nil
	})
}

// correctHashes answers like Telegram: every window from offset, and
// VOLUME_LOC_NOT_FOUND past the end.
func correctHashes(data []byte, corrupt bool) func(int64) ([]tg.FileHash, error) {
	return func(offset int64) ([]tg.FileHash, error) {
		if offset >= int64(len(data)) {
			return nil, tgerr.New(400, "VOLUME_LOC_NOT_FOUND")
		}
		var res []tg.FileHash
		for off := offset; off < int64(len(data)); off += hashWindow {
			end := min(off+hashWindow, int64(len(data)))
			sum := sha256.Sum256(data[off:end])
			if corrupt {
				sum[0] ^= 0xff
			}
			res = append(res, tg.FileHash{Offset: off, Limit: hashWindow, Hash: sum[:]})
		}
		return res, nil
	}
}

// newTestFileOps returns file operations whose metadata and file requests
// go to f, and records the DCs asked for.
func newTestFileOps(f *fakeTelegram) (*fileOps, *[]int) {
	var dcs []int
	var mu sync.Mutex
	inv := f.invoker()
	ops := newFileOps(inv, func(_ context.Context, dc int) (tg.Invoker, error) {
		mu.Lock()
		defer mu.Unlock()
		dcs = append(dcs, dc)
		return inv, nil
	}, DefaultDownloadThreads)
	return ops, &dcs
}

// memWriterAt is an in-memory io.WriterAt.
type memWriterAt struct {
	mu  sync.Mutex
	buf []byte
}

func (m *memWriterAt) WriteAt(p []byte, off int64) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if end := int(off) + len(p); end > len(m.buf) {
		m.buf = append(m.buf, make([]byte, end-len(m.buf))...)
	}
	copy(m.buf[off:], p)
	return len(p), nil
}

func (f *fakeTelegram) count(req bin.Encoder) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if sameType(r, req) {
			n++
		}
	}
	return n
}

func sameType(a, b bin.Encoder) bool {
	ta, ok1 := a.(interface{ TypeID() uint32 })
	tb, ok2 := b.(interface{ TypeID() uint32 })
	return ok1 && ok2 && ta.TypeID() == tb.TypeID()
}

func TestFetchDocumentClassifies(t *testing.T) {
	doc := testDocument(1000, "ref")
	other := testDocument(1000, "ref")
	other.ID = testDocumentID + 1
	tests := []struct {
		name string
		res  *tg.MessagesChannelMessages
		want service.RemoteVerdict
	}{
		{name: "downloadable", res: channelMessages(false, docMessage(doc, false)), want: service.VerdictDownloadable},
		{name: "channel noforwards", res: channelMessages(true, docMessage(doc, false)), want: service.VerdictNoforwardsChannel},
		{name: "message noforwards", res: channelMessages(false, docMessage(doc, true)), want: service.VerdictNoforwardsMessage},
		{name: "both noforwards", res: channelMessages(true, docMessage(doc, true)), want: service.VerdictNoforwardsChannel},
		{name: "deleted", res: channelMessages(false, &tg.MessageEmpty{ID: testMessageID}), want: service.VerdictMessageDeleted},
		{name: "not returned", res: channelMessages(false), want: service.VerdictMessageDeleted},
		{name: "service message", res: channelMessages(false, &tg.MessageService{ID: testMessageID, PeerID: &tg.PeerChannel{ChannelID: testChannelID}, Action: &tg.MessageActionEmpty{}}), want: service.VerdictNoDocument},
		{name: "text only", res: channelMessages(false, &tg.Message{ID: testMessageID, PeerID: &tg.PeerChannel{ChannelID: testChannelID}, Message: "hi"}), want: service.VerdictNoDocument},
		{name: "document empty", res: channelMessages(false, docMessage(&tg.DocumentEmpty{ID: testDocumentID}, false)), want: service.VerdictNoDocument},
		{name: "document changed", res: channelMessages(false, docMessage(other, false)), want: service.VerdictDocumentChanged},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeTelegram(t)
			f.on(&tg.ChannelsGetMessagesRequest{}, func(req bin.Encoder) (bin.Encoder, error) {
				r := req.(*tg.ChannelsGetMessagesRequest)
				ch := r.Channel.(*tg.InputChannel)
				ids := r.ID
				if ch.ChannelID != testChannelID || ch.AccessHash != testAccessHash || len(ids) != 1 || ids[0].(*tg.InputMessageID).ID != testMessageID {
					t.Errorf("channels.getMessages = %+v", r)
				}
				return tt.res, nil
			})
			ops, _ := newTestFileOps(f)
			got, err := ops.FetchDocument(t.Context(), testRef)
			if err != nil {
				t.Fatalf("FetchDocument() error = %v", err)
			}
			if got.Verdict != tt.want {
				t.Errorf("verdict = %s, want %s", got.Verdict, tt.want)
			}
			if (got.File != nil) != (tt.want == service.VerdictDownloadable) {
				t.Errorf("File = %v for verdict %s", got.File, got.Verdict)
			}
			if got.File != nil && (got.File.Size() != 1000 || got.File.MimeType() != "application/pdf") {
				t.Errorf("file = size %d mime %s", got.File.Size(), got.File.MimeType())
			}
		})
	}
}

func TestFetchDocumentErrors(t *testing.T) {
	tests := []struct {
		name  string
		reply func(bin.Encoder) (bin.Encoder, error)
		check func(error) bool
	}{
		{name: "flood wait", reply: rpcError(420, "FLOOD_WAIT_30"), check: func(err error) bool {
			var fw *service.FloodWaitError
			return errors.As(err, &fw) && fw.Wait == 30*time.Second
		}},
		{name: "private channel", reply: rpcError(400, "CHANNEL_PRIVATE"), check: func(err error) bool {
			return errors.Is(err, service.ErrChannelNotReadable)
		}},
		{name: "other RPC error", reply: rpcError(500, "INTERNAL"), check: func(err error) bool {
			var rpc *service.RPCError
			return errors.As(err, &rpc) && rpc.Type == "INTERNAL"
		}},
		{name: "forbidden channel", reply: result(&tg.MessagesChannelMessages{
			Messages: []tg.MessageClass{docMessage(testDocument(10, "r"), false)},
			Chats:    []tg.ChatClass{&tg.ChannelForbidden{ID: testChannelID, Title: "x"}},
		}), check: func(err error) bool { return errors.Is(err, service.ErrChannelNotReadable) }},
		// A min channel carries no reliable noforwards flag: never
		// downloadable, even when the flag reads false.
		{name: "min channel", reply: result(&tg.MessagesChannelMessages{
			Messages: []tg.MessageClass{docMessage(testDocument(10, "r"), false)},
			Chats: []tg.ChatClass{func() *tg.Channel {
				c := &tg.Channel{ID: testChannelID, Title: "x", Min: true, Noforwards: false, Photo: &tg.ChatPhotoEmpty{}}
				c.SetAccessHash(testAccessHash)
				return c
			}()},
		}), check: func(err error) bool { return err != nil }},
		{name: "channel missing", reply: result(&tg.MessagesChannelMessages{
			Messages: []tg.MessageClass{docMessage(testDocument(10, "r"), false)},
		}), check: func(err error) bool { return err != nil }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeTelegram(t)
			f.on(&tg.ChannelsGetMessagesRequest{}, tt.reply)
			ops, _ := newTestFileOps(f)
			res, err := ops.FetchDocument(t.Context(), testRef)
			if !tt.check(err) {
				t.Fatalf("FetchDocument() = %+v, %v", res, err)
			}
		})
	}
}

// fetchAndDownload fetches the test message and downloads its document.
func fetchAndDownload(t *testing.T, f *fakeTelegram) ([]byte, error) {
	t.Helper()
	ops, dcs := newTestFileOps(f)
	res, err := ops.FetchDocument(t.Context(), testRef)
	if err != nil || res.File == nil {
		t.Fatalf("FetchDocument() = %+v, %v", res, err)
	}
	var out memWriterAt
	err = res.File.Download(t.Context(), &out)
	for _, dc := range *dcs {
		if dc != testFileDC {
			t.Errorf("file requests went to DC %d, want the document's DC %d", dc, testFileDC)
		}
	}
	if len(*dcs) == 0 {
		t.Error("the download did not go through FileDC")
	}
	return out.buf, err
}

func TestDownloadVerified(t *testing.T) {
	data := testData()
	f := newFakeTelegram(t)
	f.on(&tg.ChannelsGetMessagesRequest{}, result(channelMessages(false, docMessage(testDocument(int64(len(data)), "ref"), false))))
	(&fileServer{data: data}).install(f)

	got, err := fetchAndDownload(t, f)
	if err != nil {
		t.Fatalf("Download() error = %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Error("downloaded content differs")
	}
	if n := f.count(&tg.UploadGetFileHashesRequest{}); n == 0 {
		t.Error("no hashes were requested: verification is off")
	}
}

func TestDownloadRefetchesAnExpiredFileReference(t *testing.T) {
	data := testData()
	f := newFakeTelegram(t)
	calls := 0
	f.on(&tg.ChannelsGetMessagesRequest{}, func(bin.Encoder) (bin.Encoder, error) {
		calls++
		ref := "stale"
		if calls > 1 {
			ref = "fresh"
		}
		return channelMessages(false, docMessage(testDocument(int64(len(data)), ref), false)), nil
	})
	srv := &fileServer{data: data, validRef: "fresh"}
	srv.install(f)

	got, err := fetchAndDownload(t, f)
	if err != nil {
		t.Fatalf("Download() error = %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Error("downloaded content differs")
	}
	if calls != 2 {
		t.Errorf("channels.getMessages called %d times, want 2 (fetch and one refetch)", calls)
	}
	if !slices.Contains(srv.refs, "stale") || srv.refs[len(srv.refs)-1] != "fresh" {
		t.Errorf("file references used = %v", srv.refs)
	}
}

func TestDownloadRefetchesOnlyOnce(t *testing.T) {
	data := testData()
	f := newFakeTelegram(t)
	f.on(&tg.ChannelsGetMessagesRequest{}, result(channelMessages(false, docMessage(testDocument(int64(len(data)), "stale"), false))))
	(&fileServer{data: data, validRef: "fresh"}).install(f)

	_, err := fetchAndDownload(t, f)
	if err == nil {
		t.Fatal("Download() with a reference that never refreshes succeeded")
	}
	if n := f.count(&tg.ChannelsGetMessagesRequest{}); n != 2 {
		t.Errorf("channels.getMessages called %d times, want 2", n)
	}
}

func TestDownloadRefetchFindsProtection(t *testing.T) {
	data := testData()
	f := newFakeTelegram(t)
	calls := 0
	f.on(&tg.ChannelsGetMessagesRequest{}, func(bin.Encoder) (bin.Encoder, error) {
		calls++
		return channelMessages(calls > 1, docMessage(testDocument(int64(len(data)), "stale"), false)), nil
	})
	(&fileServer{data: data, validRef: "fresh"}).install(f)

	_, err := fetchAndDownload(t, f)
	var ve *service.VerdictError
	if !errors.As(err, &ve) || ve.Verdict != service.VerdictNoforwardsChannel {
		t.Fatalf("Download() error = %v, want a noforwards_channel verdict", err)
	}
}

func TestDownloadHashMismatch(t *testing.T) {
	data := testData()
	f := newFakeTelegram(t)
	f.on(&tg.ChannelsGetMessagesRequest{}, result(channelMessages(false, docMessage(testDocument(int64(len(data)), "ref"), false))))
	(&fileServer{data: data, hashes: correctHashes(data, true)}).install(f)

	_, err := fetchAndDownload(t, f)
	if !errors.Is(err, service.ErrHashMismatch) {
		t.Fatalf("Download() error = %v, want ErrHashMismatch", err)
	}
}

// gotd ends a verified download early, without an error, when Telegram
// returns no hashes (AGENTS.md, Known risks).
func TestDownloadShortWriteWithoutError(t *testing.T) {
	data := testData()
	f := newFakeTelegram(t)
	f.on(&tg.ChannelsGetMessagesRequest{}, result(channelMessages(false, docMessage(testDocument(int64(len(data)), "ref"), false))))
	(&fileServer{data: data, hashes: func(int64) ([]tg.FileHash, error) { return nil, nil }}).install(f)

	_, err := fetchAndDownload(t, f)
	var inc *service.IncompleteDownloadError
	if !errors.As(err, &inc) || inc.Want != int64(len(data)) || inc.Written >= inc.Want {
		t.Fatalf("Download() error = %v, want *IncompleteDownloadError", err)
	}
}

// TestGotdEmptyHashesEndDownload pins the gotd behavior the size check
// guards against. If an upgrade changes it, revisit the check.
func TestGotdEmptyHashesEndDownload(t *testing.T) {
	data := testData()
	f := newFakeTelegram(t)
	(&fileServer{data: data, hashes: func(int64) ([]tg.FileHash, error) { return nil, nil }}).install(f)
	var out memWriterAt
	_, err := downloader.NewDownloader().Download(tg.NewClient(f.invoker()), &tg.InputDocumentFileLocation{}).
		WithVerify(true).WithThreads(2).WithSize(int64(len(data))).Parallel(t.Context(), &out)
	if err != nil {
		t.Fatalf("gotd now returns an error for empty hashes: %v", err)
	}
	if len(out.buf) >= len(data) {
		t.Fatalf("gotd wrote %d of %d bytes without hashes; expected a short file", len(out.buf), len(data))
	}
}

func TestDownloadErrorsCarryNoTelegramText(t *testing.T) {
	data := testData()
	f := newFakeTelegram(t)
	f.on(&tg.ChannelsGetMessagesRequest{}, result(channelMessages(false, docMessage(testDocument(int64(len(data)), "ref"), false))))
	srv := &fileServer{data: data, hashes: func(int64) ([]tg.FileHash, error) {
		return nil, tgerr.New(400, "FILE_ID_INVALID")
	}}
	srv.install(f)
	_, err := fetchAndDownload(t, f)
	var rpc *service.RPCError
	if !errors.As(err, &rpc) || rpc.Type != "FILE_ID_INVALID" {
		t.Fatalf("Download() error = %v, want an RPCError", err)
	}
}

func TestNewRejectsTooManyThreads(t *testing.T) {
	for _, threads := range []int{-1, MaxDownloadThreads + 1} {
		_, err := New(Config{APIID: testAPIID, APIHash: testAPIHash, Phone: testPhone, Session: nopSession{}, DownloadThreads: threads})
		if err == nil {
			t.Errorf("New(threads %d) error = nil", threads)
		}
	}
}

type nopSession struct{}

func (nopSession) Load(context.Context) ([]byte, error) { return nil, ErrSessionNotFound }
func (nopSession) Store(context.Context, []byte) error  { return nil }

// Every attempt refetches the message and checks both protection levels
// before any file request: a protection set after an earlier attempt stops
// the download.
func TestEveryAttemptRechecksProtection(t *testing.T) {
	data := testData()
	f := newFakeTelegram(t)
	answers := []*tg.MessagesChannelMessages{
		channelMessages(false, docMessage(testDocument(int64(len(data)), "ref"), false)),
		channelMessages(true, docMessage(testDocument(int64(len(data)), "ref"), false)),
		channelMessages(false, docMessage(testDocument(int64(len(data)), "ref"), true)),
	}
	calls := 0
	f.on(&tg.ChannelsGetMessagesRequest{}, func(bin.Encoder) (bin.Encoder, error) {
		calls++
		return answers[min(calls, len(answers))-1], nil
	})
	(&fileServer{data: data}).install(f)

	if _, err := fetchAndDownload(t, f); err != nil {
		t.Fatalf("first attempt error = %v", err)
	}
	files := f.count(&tg.UploadGetFileRequest{})
	ops, _ := newTestFileOps(f)
	for _, want := range []service.RemoteVerdict{service.VerdictNoforwardsChannel, service.VerdictNoforwardsMessage} {
		res, err := ops.FetchDocument(t.Context(), testRef)
		if err != nil || res.Verdict != want || res.File != nil {
			t.Fatalf("attempt = %+v, %v; want verdict %s and no file", res, err, want)
		}
	}
	if calls != 3 || f.count(&tg.UploadGetFileRequest{}) != files {
		t.Errorf("message fetches = %d, file requests after the first attempt = %d; want 3 and none", calls, f.count(&tg.UploadGetFileRequest{})-files)
	}
}
