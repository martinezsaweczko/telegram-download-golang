package handlers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/martinezsaweczko/telegram-download-golang/internal/model"
	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
	"github.com/martinezsaweczko/telegram-download-golang/internal/transport/http/handlers"
)

type fixedWatch struct{ st service.WatchStatus }

func (f fixedWatch) Status(context.Context) service.WatchStatus { return f.st }

func TestWatchStatus(t *testing.T) {
	tests := []struct {
		name string
		st   service.WatchStatus
		want model.WatchStatus
	}{
		{name: "disabled", st: service.WatchStatus{}, want: model.WatchStatus{}},
		{name: "running",
			st:   service.WatchStatus{Enabled: true, Running: true, LastUpdateAt: testTime, Recorded: 3, Skipped: 2, Ignored: 40, Duplicates: 1, OverCap: 6, GapsReported: 4, GapJobs: 1, GapsDropped: 2, GapsTruncated: 1},
			want: model.WatchStatus{Enabled: true, Running: true, LastUpdateAt: &testTime, Recorded: 3, Skipped: 2, Ignored: 40, Duplicates: 1, OverCap: 6, GapsReported: 4, GapJobs: 1, GapsDropped: 2, GapsTruncated: 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := newTestRouter()
			(&handlers.WatchHandlerConfig{Log: discardLogger(), Watch: fixedWatch{tt.st}, BasePath: testBasePath}).NewWatchHandler().RegisterRoutes(router, markHeader)
			rec := serve(router, http.MethodGet, testBasePath+"/watch/status")
			if rec.Code != http.StatusOK || rec.Header().Get("X-Wrapped") != "yes" {
				t.Fatalf("status %d, wrapped %q", rec.Code, rec.Header().Get("X-Wrapped"))
			}
			var got model.WatchStatus
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if (got.LastUpdateAt == nil) != (tt.want.LastUpdateAt == nil) || (got.LastUpdateAt != nil && !got.LastUpdateAt.Equal(*tt.want.LastUpdateAt)) {
				t.Errorf("last_update_at = %v, want %v", got.LastUpdateAt, tt.want.LastUpdateAt)
			}
			got.LastUpdateAt, tt.want.LastUpdateAt = nil, nil
			if got != tt.want {
				t.Errorf("body = %+v, want %+v", got, tt.want)
			}
		})
	}
}
