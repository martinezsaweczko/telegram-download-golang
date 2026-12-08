package handlers

import (
	"log/slog"
	"net/http"

	"github.com/martinezsaweczko/telegram-download-golang/internal/model"
	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
	"github.com/martinezsaweczko/telegram-download-golang/internal/transport/http/middleware"
)

// JobsHandlerConfig holds the dependencies of the jobs handler.
type JobsHandlerConfig struct {
	Log      *slog.Logger
	Jobs     JobService
	BasePath string
}

// JobsHandler serves the backfill jobs.
type JobsHandler struct {
	log      *slog.Logger
	jobs     JobService
	basePath string
}

// NewJobsHandler creates the jobs handler.
func (c *JobsHandlerConfig) NewJobsHandler() *JobsHandler {
	return &JobsHandler{log: c.Log, jobs: c.Jobs, basePath: c.BasePath}
}

// RegisterRoutes registers the routes behind the given middlewares.
func (h *JobsHandler) RegisterRoutes(router Router, middlewares ...middleware.Middleware) {
	routes := map[string]func(http.ResponseWriter, *http.Request){
		"GET " + h.basePath + "/jobs":              h.list,
		"GET " + h.basePath + "/jobs/{id}":         h.get,
		"POST " + h.basePath + "/jobs/{id}/cancel": h.cancel,
	}
	for pattern, fn := range routes {
		router.HandleFuncWithMiddleware(pattern, fn, middlewares...)
	}
}

// List jobs
//
//	@Summary      List backfill jobs
//	@Description  Lists jobs newest first. Pass next_cursor as cursor for the next page.
//	@Tags         jobs
//	@Produce      json
//	@Param        channel_id  query     int     false  "Only this channel"
//	@Param        status      query     string  false  "Only this status"  Enums(queued, running, done, failed, cancelled)
//	@Param        cursor      query     int     false  "next_cursor of the previous page"
//	@Param        limit       query     int     false  "Page size (default 50, at most 200)"
//	@Success      200         {object}  model.JobList
//	@Failure      400         {object}  model.HTTPError
//	@Failure      401         {object}  model.HTTPError
//	@Failure      500         {object}  model.HTTPError
//	@Router       /jobs [get]
//	@Security     Bearer
func (h *JobsHandler) list(w http.ResponseWriter, r *http.Request) {
	q, ok := parseListQuery(w, r, h.log)
	if !ok {
		return
	}
	list, err := h.jobs.List(r.Context(), service.JobFilter{
		ChannelID: q.channelID, Status: service.JobStatus(q.status), Before: q.cursor, Limit: q.limit,
	})
	if err != nil {
		writeServiceError(w, r, h.log, err)
		return
	}
	out := model.JobList{Jobs: make([]model.Job, 0, len(list.Jobs)), NextCursor: list.NextCursor}
	for _, j := range list.Jobs {
		out.Jobs = append(out.Jobs, toJob(j))
	}
	writeResponse(w, r, h.log, http.StatusOK, out)
}

// Get a job
//
//	@Summary      Get a backfill job
//	@Description  Returns the job's status, cursor and counters. last_error holds an error class, never Telegram's text.
//	@Tags         jobs
//	@Produce      json
//	@Param        id   path      int  true  "Job ID"
//	@Success      200  {object}  model.Job
//	@Failure      400  {object}  model.HTTPError
//	@Failure      401  {object}  model.HTTPError
//	@Failure      404  {object}  model.HTTPError
//	@Failure      500  {object}  model.HTTPError
//	@Router       /jobs/{id} [get]
//	@Security     Bearer
func (h *JobsHandler) get(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, h.log)
	if !ok {
		return
	}
	job, err := h.jobs.Get(r.Context(), id)
	if err != nil {
		writeServiceError(w, r, h.log, err)
		return
	}
	writeResponse(w, r, h.log, http.StatusOK, toJob(job))
}

// Cancel a job
//
//	@Summary      Cancel a backfill job
//	@Description  Cancels a queued or running job. A running job stops at its next page boundary; the page in flight is not recorded. Documents already queued stay queued.
//	@Tags         jobs
//	@Produce      json
//	@Param        id   path      int  true  "Job ID"
//	@Success      200  {object}  model.Job
//	@Failure      400  {object}  model.HTTPError
//	@Failure      401  {object}  model.HTTPError
//	@Failure      404  {object}  model.HTTPError
//	@Failure      409  {object}  model.HTTPError  "The job already ended"
//	@Failure      500  {object}  model.HTTPError
//	@Router       /jobs/{id}/cancel [post]
//	@Security     Bearer
func (h *JobsHandler) cancel(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, h.log)
	if !ok {
		return
	}
	job, err := h.jobs.Cancel(r.Context(), id)
	if err != nil {
		writeServiceError(w, r, h.log, err)
		return
	}
	h.log.InfoContext(r.Context(), "Backfill job cancelled", "job", id)
	writeResponse(w, r, h.log, http.StatusOK, toJob(job))
}
