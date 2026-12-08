package handlers_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/martinezsaweczko/telegram-download-golang/internal/model"
	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
	"github.com/martinezsaweczko/telegram-download-golang/internal/transport/http/handlers"
	"github.com/martinezsaweczko/telegram-download-golang/internal/transport/http/middleware"
)

var testTime = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

// fakeCatalog implements the channel, job and document services. err is
// returned by every call; the last arguments are recorded.
type fakeCatalog struct {
	err       error
	protected bool

	ref       string
	mimes     []string
	enabled   *bool
	id        int64
	from, to  *int64
	jobFilter service.JobFilter
	docFilter service.DocumentFilter
}

func (f *fakeCatalog) channel(id int64) service.Channel {
	return service.Channel{ID: id, Title: "Papers", Username: "papers", MimeTypes: []string{"application/pdf"}, Enabled: true, CreatedAt: testTime, UpdatedAt: testTime}
}

func (f *fakeCatalog) job(id int64) service.Job {
	return service.Job{ID: id, Kind: "backfill", Origin: service.JobOriginManual, ChannelID: 1001, Status: service.JobQueued, ToMessageID: 500, CreatedAt: testTime, UpdatedAt: testTime}
}

func (f *fakeCatalog) ListDialogs(context.Context) (service.DialogList, error) {
	return service.DialogList{Channels: []service.TelegramChannel{{ID: 1001, Title: "Papers", Kind: service.ChannelBroadcast, Protected: true}}}, f.err
}

func (f *fakeCatalog) Register(_ context.Context, ref string, mimes []string) (service.RegisteredChannel, error) {
	f.ref, f.mimes = ref, mimes
	return service.RegisteredChannel{Channel: f.channel(1001), Kind: service.ChannelBroadcast, Protected: f.protected}, f.err
}

func (f *fakeCatalog) List(context.Context) ([]service.Channel, error) {
	return []service.Channel{f.channel(1001)}, f.err
}

func (f *fakeCatalog) Get(_ context.Context, id int64) (service.Channel, error) {
	f.id = id
	return f.channel(id), f.err
}

func (f *fakeCatalog) Update(_ context.Context, id int64, enabled *bool, mimes []string) (service.Channel, error) {
	f.id, f.enabled, f.mimes = id, enabled, mimes
	return f.channel(id), f.err
}

func (f *fakeCatalog) Unregister(_ context.Context, id int64) error {
	f.id = id
	return f.err
}

// fakeJobs implements handlers.JobService on a fakeCatalog.
type fakeJobs struct{ *fakeCatalog }

func (f fakeJobs) CreateBackfill(_ context.Context, channelID int64, from, to *int64) (service.Job, error) {
	f.id, f.from, f.to = channelID, from, to
	return f.job(9), f.err
}

func (f fakeJobs) Get(_ context.Context, id int64) (service.Job, error) {
	f.id = id
	return f.job(id), f.err
}

func (f fakeJobs) List(_ context.Context, filter service.JobFilter) (service.JobList, error) {
	f.jobFilter = filter
	return service.JobList{Jobs: []service.Job{f.job(3)}, NextCursor: 3}, f.err
}

func (f fakeJobs) Cancel(_ context.Context, id int64) (service.Job, error) {
	f.id = id
	j := f.job(id)
	j.Status, j.FinishedAt = service.JobCancelled, testTime
	return j, f.err
}

// fakeDocs implements handlers.DocumentService on a fakeCatalog.
type fakeDocs struct{ *fakeCatalog }

func (f fakeDocs) doc(id int64) service.DocumentInfo {
	return service.DocumentInfo{ID: id, ChannelID: 1001, MessageID: 5, DocumentID: 6, MimeType: "application/pdf", SizeBytes: 10,
		Status: "done", StoredPath: "1001/5-6.pdf", SHA256: []byte{0xab, 0xcd}, NextAttemptAt: testTime, DownloadedAt: testTime, CreatedAt: testTime, UpdatedAt: testTime}
}

func (f fakeDocs) List(_ context.Context, filter service.DocumentFilter) (service.DocumentList, error) {
	f.docFilter = filter
	return service.DocumentList{Documents: []service.DocumentInfo{f.doc(4)}}, f.err
}

func (f fakeDocs) Get(_ context.Context, id int64) (service.DocumentInfo, error) {
	f.id = id
	return f.doc(id), f.err
}

func newCatalogRouter(f *fakeCatalog) http.Handler {
	router := newTestRouter()
	log := discardLogger()
	(&handlers.ChannelsHandlerConfig{Log: log, Channels: f, Jobs: fakeJobs{f}, BasePath: testBasePath}).NewChannelsHandler().RegisterRoutes(router, markHeader)
	(&handlers.JobsHandlerConfig{Log: log, Jobs: fakeJobs{f}, BasePath: testBasePath}).NewJobsHandler().RegisterRoutes(router, markHeader)
	(&handlers.DocumentsHandlerConfig{Log: log, Documents: fakeDocs{f}, BasePath: testBasePath}).NewDocumentsHandler().RegisterRoutes(router, markHeader)
	return middleware.BodyLimit(512)(router)
}

func TestCatalogRoutes(t *testing.T) {
	tests := []struct {
		name       string
		method     string
		path       string
		body       string
		err        error
		protected  bool
		wantStatus int
		// wantBody, when set, must appear in the response.
		wantBody string
		check    func(t *testing.T, f *fakeCatalog, body []byte)
	}{
		{name: "dialogs", method: "GET", path: "/telegram/dialogs", wantStatus: 200, wantBody: `"protected":true`},
		{name: "dialogs not ready", method: "GET", path: "/telegram/dialogs", err: service.ErrTelegramUnavailable, wantStatus: 503},
		{name: "dialogs Telegram error", method: "GET", path: "/telegram/dialogs", err: &service.RPCError{Code: 500, Type: "INTERNAL"}, wantStatus: 502},

		{name: "register", method: "POST", path: "/channels", body: `{"channel":"@papers","mime_types":["application/pdf"]}`, wantStatus: 201,
			check: func(t *testing.T, f *fakeCatalog, body []byte) {
				var reg model.ChannelRegistration
				if err := json.Unmarshal(body, &reg); err != nil || reg.Channel.ChannelID != 1001 || reg.Protected || reg.Warning != "" || reg.Kind != "broadcast" {
					t.Errorf("body = %s", body)
				}
				if f.ref != "@papers" || !reflect.DeepEqual(f.mimes, []string{"application/pdf"}) {
					t.Errorf("service got %q %v", f.ref, f.mimes)
				}
			}},
		{name: "register protected", method: "POST", path: "/channels", body: `{"channel":"1001"}`, protected: true, wantStatus: 201, wantBody: "noforwards_channel"},
		{name: "register unknown field", method: "POST", path: "/channels", body: `{"channel":"@x","join":true}`, wantStatus: 400},
		{name: "register malformed", method: "POST", path: "/channels", body: `{"channel":`, wantStatus: 400},
		{name: "register trailing data", method: "POST", path: "/channels", body: `{"channel":"@x"} {}`, wantStatus: 400},
		{name: "register empty body", method: "POST", path: "/channels", wantStatus: 400},
		{name: "register oversized", method: "POST", path: "/channels", body: `{"channel":"` + strings.Repeat("a", 600) + `"}`, wantStatus: 413},
		{name: "register invalid", method: "POST", path: "/channels", body: `{"channel":"x"}`, err: errors.Join(service.ErrInvalidArgument, errors.New("channel must be @username")), wantStatus: 400, wantBody: "channel must be"},
		{name: "register exists", method: "POST", path: "/channels", body: `{"channel":"@x"}`, err: service.ErrChannelExists, wantStatus: 409},
		{name: "register not joined", method: "POST", path: "/channels", body: `{"channel":"@x"}`, err: service.ErrChannelNotJoined, wantStatus: 409, wantBody: "join it"},
		{name: "register unknown username", method: "POST", path: "/channels", body: `{"channel":"@x"}`, err: service.ErrTelegramChannelNotFound, wantStatus: 404},
		{name: "register user", method: "POST", path: "/channels", body: `{"channel":"@x"}`, err: service.ErrNotAChannel, wantStatus: 422},
		{name: "register over the lookup cap", method: "POST", path: "/channels", body: `{"channel":"@x"}`, err: &service.ThrottledError{What: "channel lookups", RetryAfter: 90 * time.Second}, wantStatus: 429, wantBody: "channel lookups"},
		{name: "register over the channel cap", method: "POST", path: "/channels", body: `{"channel":"@x"}`, err: service.ErrChannelLimit, wantStatus: 409, wantBody: "too many enabled channels"},
		{name: "register flood wait", method: "POST", path: "/channels", body: `{"channel":"@x"}`, err: &service.FloodWaitError{Wait: 2500 * time.Millisecond}, wantStatus: 429},

		{name: "list channels", method: "GET", path: "/channels", wantStatus: 200, wantBody: `"mime_types":["application/pdf"]`},
		{name: "get channel", method: "GET", path: "/channels/1001", wantStatus: 200, wantBody: `"channel_id":1001`},
		{name: "get channel bad id", method: "GET", path: "/channels/abc", wantStatus: 400},
		{name: "get channel zero id", method: "GET", path: "/channels/0", wantStatus: 400},
		{name: "get channel unknown", method: "GET", path: "/channels/5", err: service.ErrChannelNotFound, wantStatus: 404},
		{name: "patch", method: "PATCH", path: "/channels/7", body: `{"enabled":false,"mime_types":[]}`, wantStatus: 200,
			check: func(t *testing.T, f *fakeCatalog, _ []byte) {
				if f.id != 7 || f.enabled == nil || *f.enabled || f.mimes == nil || len(f.mimes) != 0 {
					t.Errorf("service got id %d enabled %v mimes %#v", f.id, f.enabled, f.mimes)
				}
			}},
		{name: "patch keeps absent fields", method: "PATCH", path: "/channels/7", body: `{"enabled":true}`, wantStatus: 200,
			check: func(t *testing.T, f *fakeCatalog, _ []byte) {
				if f.mimes != nil || f.enabled == nil || !*f.enabled {
					t.Errorf("service got enabled %v mimes %#v", f.enabled, f.mimes)
				}
			}},
		{name: "delete", method: "DELETE", path: "/channels/7", wantStatus: 204,
			check: func(t *testing.T, f *fakeCatalog, body []byte) {
				if f.id != 7 || len(body) != 0 {
					t.Errorf("id %d body %q", f.id, body)
				}
			}},

		{name: "backfill without body", method: "POST", path: "/channels/1001/backfill", wantStatus: 202,
			check: func(t *testing.T, f *fakeCatalog, body []byte) {
				var j model.Job
				if err := json.Unmarshal(body, &j); err != nil || j.ID != 9 || j.Status != "queued" || j.Origin != "manual" || j.ToMessageID == nil || *j.ToMessageID != 500 || j.FromMessageID != nil || j.StartedAt != nil {
					t.Errorf("body = %s", body)
				}
				if f.id != 1001 || f.from != nil || f.to != nil {
					t.Errorf("service got %d %v %v", f.id, f.from, f.to)
				}
			}},
		{name: "backfill with range", method: "POST", path: "/channels/1001/backfill", body: `{"from_message_id":10,"to_message_id":20}`, wantStatus: 202,
			check: func(t *testing.T, f *fakeCatalog, _ []byte) {
				if f.from == nil || *f.from != 10 || f.to == nil || *f.to != 20 {
					t.Errorf("service got %v %v", f.from, f.to)
				}
			}},
		{name: "backfill active", method: "POST", path: "/channels/1001/backfill", err: &service.ActiveJobError{JobID: 4}, wantStatus: 409, wantBody: `"job_id":4`},
		{name: "backfill cooldown", method: "POST", path: "/channels/1001/backfill", err: &service.ThrottledError{What: "backfills of this channel", RetryAfter: 50 * time.Minute}, wantStatus: 429, wantBody: "backfills of this channel"},
		{name: "backfill disabled", method: "POST", path: "/channels/1001/backfill", err: service.ErrChannelDisabled, wantStatus: 409},
		{name: "backfill bad body", method: "POST", path: "/channels/1001/backfill", body: `{"from_message_id":"1"}`, wantStatus: 400},

		{name: "list jobs", method: "GET", path: "/jobs?channel_id=1001&status=running&cursor=8&limit=10", wantStatus: 200, wantBody: `"next_cursor":3`,
			check: func(t *testing.T, f *fakeCatalog, _ []byte) {
				if f.jobFilter != (service.JobFilter{ChannelID: 1001, Status: service.JobRunning, Before: 8, Limit: 10}) {
					t.Errorf("filter = %+v", f.jobFilter)
				}
			}},
		{name: "list jobs limit too high", method: "GET", path: "/jobs?limit=201", wantStatus: 400},
		{name: "list jobs zero limit", method: "GET", path: "/jobs?limit=0", wantStatus: 400},
		{name: "list jobs bad channel", method: "GET", path: "/jobs?channel_id=x", wantStatus: 400},
		{name: "list jobs bad status", method: "GET", path: "/jobs?status=x", err: errors.Join(service.ErrInvalidArgument, errors.New("unknown job status")), wantStatus: 400},
		{name: "get job", method: "GET", path: "/jobs/3", wantStatus: 200, wantBody: `"id":3`},
		{name: "get job unknown", method: "GET", path: "/jobs/3", err: service.ErrJobNotFound, wantStatus: 404},
		{name: "cancel job", method: "POST", path: "/jobs/3/cancel", wantStatus: 200, wantBody: `"status":"cancelled"`},
		{name: "cancel ended job", method: "POST", path: "/jobs/3/cancel", err: service.ErrJobStateConflict, wantStatus: 409},

		{name: "list documents", method: "GET", path: "/documents?status=done", wantStatus: 200,
			check: func(t *testing.T, f *fakeCatalog, body []byte) {
				var l model.DocumentList
				if err := json.Unmarshal(body, &l); err != nil || len(l.Documents) != 1 || l.Documents[0].StoredPath != "1001/5-6.pdf" || l.Documents[0].SHA256 != "abcd" || l.NextCursor != 0 {
					t.Errorf("body = %s", body)
				}
				if f.docFilter != (service.DocumentFilter{Status: "done"}) {
					t.Errorf("filter = %+v", f.docFilter)
				}
			}},
		{name: "get document", method: "GET", path: "/documents/4", wantStatus: 200, wantBody: `"stored_path":"1001/5-6.pdf"`},
		{name: "get document unknown", method: "GET", path: "/documents/4", err: service.ErrDocumentNotFound, wantStatus: 404},
		{name: "unexpected error", method: "GET", path: "/documents/4", err: errors.New("dial tcp 10.0.0.5: user:secret@"), wantStatus: 500, wantBody: "internal server error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeCatalog{err: tt.err, protected: tt.protected}
			rec := do(newCatalogRouter(f), tt.method, testBasePath+tt.path, tt.body)
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d (body %s)", rec.Code, tt.wantStatus, rec.Body.String())
			}
			if rec.Header().Get("X-Wrapped") != "yes" {
				t.Error("route not wrapped by the given middleware")
			}
			body := rec.Body.Bytes()
			if tt.wantBody != "" && !strings.Contains(string(body), tt.wantBody) {
				t.Errorf("body = %s, want it to contain %s", body, tt.wantBody)
			}
			if tt.wantStatus >= 400 {
				var e model.HTTPError
				if err := json.Unmarshal(body, &e); err != nil || e.Message == "" {
					t.Errorf("error body = %s", body)
				}
				if strings.Contains(string(body), "secret") || strings.Contains(string(body), "10.0.0.5") {
					t.Errorf("error body leaks details: %s", body)
				}
			}
			if tt.check != nil {
				tt.check(t, f, body)
			}
		})
	}
}

func TestCatalogFloodWaitSetsRetryAfter(t *testing.T) {
	f := &fakeCatalog{err: &service.FloodWaitError{Wait: 2500 * time.Millisecond}}
	rec := do(newCatalogRouter(f), http.MethodGet, testBasePath+"/telegram/dialogs", "")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "3" {
		t.Fatalf("status = %d Retry-After %q, want 429 and 3", rec.Code, rec.Header().Get("Retry-After"))
	}
	f.err = &service.FloodWaitError{}
	rec = do(newCatalogRouter(f), http.MethodGet, testBasePath+"/telegram/dialogs", "")
	if rec.Header().Get("Retry-After") != "1" {
		t.Errorf("Retry-After without a duration = %q, want 1", rec.Header().Get("Retry-After"))
	}
}

func TestCatalogThrottledSetsRetryAfter(t *testing.T) {
	f := &fakeCatalog{err: &service.ThrottledError{What: "backfills of this channel", RetryAfter: 50*time.Minute + 100*time.Millisecond}}
	rec := do(newCatalogRouter(f), http.MethodPost, testBasePath+"/channels/1001/backfill", "")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "3001" {
		t.Fatalf("status = %d Retry-After %q, want 429 and 3001", rec.Code, rec.Header().Get("Retry-After"))
	}
}
