package handlers

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/martinezsaweczko/telegram-download-golang/internal/model"
	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
	"github.com/martinezsaweczko/telegram-download-golang/internal/transport/http/middleware"
)

// WatchService reports the live watch.
type WatchService interface {
	Status(ctx context.Context) service.WatchStatus
}

// WatchHandlerConfig holds the dependencies of the watch handler.
type WatchHandlerConfig struct {
	Log      *slog.Logger
	Watch    WatchService
	BasePath string
}

// WatchHandler serves the live watch's status.
type WatchHandler struct {
	log      *slog.Logger
	watch    WatchService
	basePath string
}

// NewWatchHandler creates the watch handler.
func (c *WatchHandlerConfig) NewWatchHandler() *WatchHandler {
	return &WatchHandler{log: c.Log, watch: c.Watch, basePath: c.BasePath}
}

// RegisterRoutes registers the routes behind the given middlewares.
func (h *WatchHandler) RegisterRoutes(router Router, middlewares ...middleware.Middleware) {
	router.HandleFuncWithMiddleware("GET "+h.basePath+"/watch/status", h.status, middlewares...)
}

// Live watch status
//
//	@Summary      Live watch status
//	@Description  Reports whether new posts of the registered channels are being recorded, when the latest update arrived, and what the watch recorded, skipped and ignored since the process started. The login state is at /telegram/status.
//	@Tags         watch
//	@Produce      json
//	@Success      200  {object}  model.WatchStatus
//	@Failure      401  {object}  model.HTTPError
//	@Router       /watch/status [get]
//	@Security     Bearer
func (h *WatchHandler) status(w http.ResponseWriter, r *http.Request) {
	st := h.watch.Status(r.Context())
	writeResponse(w, r, h.log, http.StatusOK, model.WatchStatus{
		Enabled: st.Enabled, Running: st.Running, LastUpdateAt: optionalTime(st.LastUpdateAt),
		Recorded: st.Recorded, Skipped: st.Skipped, Ignored: st.Ignored, Duplicates: st.Duplicates, OverCap: st.OverCap,
		GapsReported: st.GapsReported, GapJobs: st.GapJobs, GapsDropped: st.GapsDropped, GapsTruncated: st.GapsTruncated,
	})
}
