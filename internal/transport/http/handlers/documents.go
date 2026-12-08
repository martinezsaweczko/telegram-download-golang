package handlers

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/martinezsaweczko/telegram-download-golang/internal/model"
	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
	"github.com/martinezsaweczko/telegram-download-golang/internal/transport/http/middleware"
)

// DocumentService lists document metadata.
type DocumentService interface {
	List(ctx context.Context, f service.DocumentFilter) (service.DocumentList, error)
	Get(ctx context.Context, id int64) (service.DocumentInfo, error)
}

// DocumentsHandlerConfig holds the dependencies of the documents handler.
type DocumentsHandlerConfig struct {
	Log       *slog.Logger
	Documents DocumentService
	BasePath  string
}

// DocumentsHandler serves document metadata. It never serves file content
// or the storage root's path.
type DocumentsHandler struct {
	log      *slog.Logger
	docs     DocumentService
	basePath string
}

// NewDocumentsHandler creates the documents handler.
func (c *DocumentsHandlerConfig) NewDocumentsHandler() *DocumentsHandler {
	return &DocumentsHandler{log: c.Log, docs: c.Documents, basePath: c.BasePath}
}

// RegisterRoutes registers the routes behind the given middlewares.
func (h *DocumentsHandler) RegisterRoutes(router Router, middlewares ...middleware.Middleware) {
	router.HandleFuncWithMiddleware("GET "+h.basePath+"/documents", h.list, middlewares...)
	router.HandleFuncWithMiddleware("GET "+h.basePath+"/documents/{id}", h.get, middlewares...)
}

// List documents
//
//	@Summary      List documents
//	@Description  Lists document metadata newest first: status, skip or failure reason, size, MIME type and the path relative to the storage root. Pass next_cursor as cursor for the next page.
//	@Tags         documents
//	@Produce      json
//	@Param        channel_id  query     int     false  "Only this channel"
//	@Param        status      query     string  false  "Only this status"  Enums(queued, downloading, done, skipped, failed, evicted)
//	@Param        cursor      query     int     false  "next_cursor of the previous page"
//	@Param        limit       query     int     false  "Page size (default 50, at most 200)"
//	@Success      200         {object}  model.DocumentList
//	@Failure      400         {object}  model.HTTPError
//	@Failure      401         {object}  model.HTTPError
//	@Failure      500         {object}  model.HTTPError
//	@Router       /documents [get]
//	@Security     Bearer
func (h *DocumentsHandler) list(w http.ResponseWriter, r *http.Request) {
	q, ok := parseListQuery(w, r, h.log)
	if !ok {
		return
	}
	list, err := h.docs.List(r.Context(), service.DocumentFilter{
		ChannelID: q.channelID, Status: q.status, Before: q.cursor, Limit: q.limit,
	})
	if err != nil {
		writeServiceError(w, r, h.log, err)
		return
	}
	out := model.DocumentList{Documents: make([]model.Document, 0, len(list.Documents)), NextCursor: list.NextCursor}
	for _, d := range list.Documents {
		out.Documents = append(out.Documents, toDocument(d))
	}
	writeResponse(w, r, h.log, http.StatusOK, out)
}

// Get a document
//
//	@Summary      Get a document
//	@Tags         documents
//	@Produce      json
//	@Param        id   path      int  true  "Document ID"
//	@Success      200  {object}  model.Document
//	@Failure      400  {object}  model.HTTPError
//	@Failure      401  {object}  model.HTTPError
//	@Failure      404  {object}  model.HTTPError
//	@Failure      500  {object}  model.HTTPError
//	@Router       /documents/{id} [get]
//	@Security     Bearer
func (h *DocumentsHandler) get(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, h.log)
	if !ok {
		return
	}
	d, err := h.docs.Get(r.Context(), id)
	if err != nil {
		writeServiceError(w, r, h.log, err)
		return
	}
	writeResponse(w, r, h.log, http.StatusOK, toDocument(d))
}
