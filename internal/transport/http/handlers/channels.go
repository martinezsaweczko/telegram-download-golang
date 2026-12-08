package handlers

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/martinezsaweczko/telegram-download-golang/internal/model"
	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
	"github.com/martinezsaweczko/telegram-download-golang/internal/transport/http/middleware"
)

// protectedWarning explains a protected channel's registration.
const protectedWarning = "The channel forbids forwarding: every document found in it is recorded as skipped (noforwards_channel) and never downloaded."

// ChannelService registers channels and lists the readable ones.
type ChannelService interface {
	ListDialogs(ctx context.Context) (service.DialogList, error)
	Register(ctx context.Context, ref string, mimeTypes []string) (service.RegisteredChannel, error)
	List(ctx context.Context) ([]service.Channel, error)
	Get(ctx context.Context, id int64) (service.Channel, error)
	Update(ctx context.Context, id int64, enabled *bool, mimeTypes []string) (service.Channel, error)
	Unregister(ctx context.Context, id int64) error
}

// JobService creates, lists and cancels backfill jobs.
type JobService interface {
	CreateBackfill(ctx context.Context, channelID int64, from, to *int64) (service.Job, error)
	Get(ctx context.Context, id int64) (service.Job, error)
	List(ctx context.Context, f service.JobFilter) (service.JobList, error)
	Cancel(ctx context.Context, id int64) (service.Job, error)
}

// ChannelsHandlerConfig holds the dependencies of the channels handler.
type ChannelsHandlerConfig struct {
	Log      *slog.Logger
	Channels ChannelService
	Jobs     JobService
	BasePath string
}

// ChannelsHandler serves the dialog listing, the registered channels and
// their backfills.
type ChannelsHandler struct {
	log      *slog.Logger
	channels ChannelService
	jobs     JobService
	basePath string
}

// NewChannelsHandler creates the channels handler.
func (c *ChannelsHandlerConfig) NewChannelsHandler() *ChannelsHandler {
	return &ChannelsHandler{log: c.Log, channels: c.Channels, jobs: c.Jobs, basePath: c.BasePath}
}

// RegisterRoutes registers the routes. Every route needs the authorization
// middleware: a token gives access to the Telegram account.
func (h *ChannelsHandler) RegisterRoutes(router Router, middlewares ...middleware.Middleware) {
	routes := map[string]func(http.ResponseWriter, *http.Request){
		"GET " + h.basePath + "/telegram/dialogs":        h.dialogs,
		"POST " + h.basePath + "/channels":               h.register,
		"GET " + h.basePath + "/channels":                h.list,
		"GET " + h.basePath + "/channels/{id}":           h.get,
		"PATCH " + h.basePath + "/channels/{id}":         h.update,
		"DELETE " + h.basePath + "/channels/{id}":        h.unregister,
		"POST " + h.basePath + "/channels/{id}/backfill": h.backfill,
	}
	for pattern, fn := range routes {
		router.HandleFuncWithMiddleware(pattern, fn, middlewares...)
	}
}

// List readable channels
//
//	@Summary      List the account's readable channels
//	@Description  Lists the broadcast channels and supergroups among the account's Telegram dialogs (the main list and the archive, at most 1000 dialogs), from Telegram; a listing is reused for -dialogs-cache-ttl, and concurrent calls share one request. Use it to find a channel to register. Joining a channel is done in a Telegram app, never here.
//	@Tags         channels
//	@Produce      json
//	@Success      200  {object}  model.TelegramDialogList
//	@Failure      401  {object}  model.HTTPError
//	@Failure      429  {object}  model.HTTPError  "Telegram flood wait: see the Retry-After header"
//	@Failure      500  {object}  model.HTTPError
//	@Failure      502  {object}  model.HTTPError  "Telegram request failed"
//	@Failure      503  {object}  model.HTTPError  "Not authorized or not connected to Telegram"
//	@Router       /telegram/dialogs [get]
//	@Security     Bearer
func (h *ChannelsHandler) dialogs(w http.ResponseWriter, r *http.Request) {
	list, err := h.channels.ListDialogs(r.Context())
	if err != nil {
		writeServiceError(w, r, h.log, err)
		return
	}
	out := model.TelegramDialogList{Channels: make([]model.TelegramDialog, 0, len(list.Channels)), Truncated: list.Truncated}
	for _, ch := range list.Channels {
		out.Channels = append(out.Channels, model.TelegramDialog{
			ID: ch.ID, Title: ch.Title, Username: ch.Username, Kind: string(ch.Kind), Protected: ch.Protected, Left: ch.Left,
		})
	}
	writeResponse(w, r, h.log, http.StatusOK, out)
}

// Register a channel
//
//	@Summary      Register a channel
//	@Description  Registers a channel the account is already a member of, by @username or numeric ID, with the MIME types to download (exact type/subtype values; default application/pdf). A channel that forbids forwarding can be registered, but all its documents are recorded as skipped; the response says so. Registering does not start a backfill.
//	@Tags         channels
//	@Accept       json
//	@Produce      json
//	@Param        request  body      model.RegisterChannelRequest  true  "Channel and MIME types"
//	@Success      201      {object}  model.ChannelRegistration
//	@Failure      400      {object}  model.HTTPError  "Malformed body, channel reference or MIME type"
//	@Failure      401      {object}  model.HTTPError
//	@Failure      404      {object}  model.HTTPError  "No channel with that username"
//	@Failure      409      {object}  model.HTTPError  "Already registered, not a member, not readable, or the enabled channel cap is reached"
//	@Failure      413      {object}  model.HTTPError
//	@Failure      422      {object}  model.HTTPError  "Not a channel or supergroup"
//	@Failure      429      {object}  model.HTTPError  "Telegram flood wait, or the hourly cap of channel lookups: see the Retry-After header"
//	@Failure      500      {object}  model.HTTPError
//	@Failure      502      {object}  model.HTTPError  "Telegram request failed"
//	@Failure      503      {object}  model.HTTPError  "Not authorized or not connected to Telegram"
//	@Router       /channels [post]
//	@Security     Bearer
func (h *ChannelsHandler) register(w http.ResponseWriter, r *http.Request) {
	var req model.RegisterChannelRequest
	if !decodeBody(w, r, h.log, &req, false) {
		return
	}
	reg, err := h.channels.Register(r.Context(), req.Channel, req.MimeTypes)
	if err != nil {
		writeServiceError(w, r, h.log, err)
		return
	}
	out := model.ChannelRegistration{Channel: toChannel(reg.Channel), Kind: string(reg.Kind), Protected: reg.Protected}
	if reg.Protected {
		out.Warning = protectedWarning
	}
	h.log.InfoContext(r.Context(), "Channel registered", "channel_id", reg.Channel.ID, "protected", reg.Protected)
	writeResponse(w, r, h.log, http.StatusCreated, out)
}

// List registered channels
//
//	@Summary      List the registered channels
//	@Tags         channels
//	@Produce      json
//	@Success      200  {object}  model.ChannelList
//	@Failure      401  {object}  model.HTTPError
//	@Failure      500  {object}  model.HTTPError
//	@Router       /channels [get]
//	@Security     Bearer
func (h *ChannelsHandler) list(w http.ResponseWriter, r *http.Request) {
	list, err := h.channels.List(r.Context())
	if err != nil {
		writeServiceError(w, r, h.log, err)
		return
	}
	out := model.ChannelList{Channels: make([]model.Channel, 0, len(list))}
	for _, ch := range list {
		out.Channels = append(out.Channels, toChannel(ch))
	}
	writeResponse(w, r, h.log, http.StatusOK, out)
}

// Get a registered channel
//
//	@Summary      Get a registered channel
//	@Tags         channels
//	@Produce      json
//	@Param        id   path      int  true  "Channel ID"
//	@Success      200  {object}  model.Channel
//	@Failure      400  {object}  model.HTTPError
//	@Failure      401  {object}  model.HTTPError
//	@Failure      404  {object}  model.HTTPError
//	@Failure      500  {object}  model.HTTPError
//	@Router       /channels/{id} [get]
//	@Security     Bearer
func (h *ChannelsHandler) get(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, h.log)
	if !ok {
		return
	}
	ch, err := h.channels.Get(r.Context(), id)
	if err != nil {
		writeServiceError(w, r, h.log, err)
		return
	}
	writeResponse(w, r, h.log, http.StatusOK, toChannel(ch))
}

// Update a channel
//
//	@Summary      Update a registered channel
//	@Description  Enables or disables a channel and replaces its MIME filter; absent fields stay as they are, and an empty mime_types list restores application/pdf. Disabling cancels the channel's queued or running backfill; enabling a disabled channel counts against the enabled channel cap.
//	@Tags         channels
//	@Accept       json
//	@Produce      json
//	@Param        id       path      int                         true  "Channel ID"
//	@Param        request  body      model.UpdateChannelRequest  true  "Changes"
//	@Success      200      {object}  model.Channel
//	@Failure      400      {object}  model.HTTPError
//	@Failure      401      {object}  model.HTTPError
//	@Failure      404      {object}  model.HTTPError
//	@Failure      409      {object}  model.HTTPError  "The enabled channel cap is reached"
//	@Failure      413      {object}  model.HTTPError
//	@Failure      500      {object}  model.HTTPError
//	@Router       /channels/{id} [patch]
//	@Security     Bearer
func (h *ChannelsHandler) update(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, h.log)
	if !ok {
		return
	}
	var req model.UpdateChannelRequest
	if !decodeBody(w, r, h.log, &req, false) {
		return
	}
	ch, err := h.channels.Update(r.Context(), id, req.Enabled, req.MimeTypes)
	if err != nil {
		writeServiceError(w, r, h.log, err)
		return
	}
	writeResponse(w, r, h.log, http.StatusOK, toChannel(ch))
}

// Unregister a channel
//
//	@Summary      Unregister a channel
//	@Description  Disables the channel and cancels its queued or running backfill. Nothing is deleted: its documents and jobs stay listed, and PATCH enabled=true registers it again.
//	@Tags         channels
//	@Param        id   path  int  true  "Channel ID"
//	@Success      204
//	@Failure      400  {object}  model.HTTPError
//	@Failure      401  {object}  model.HTTPError
//	@Failure      404  {object}  model.HTTPError
//	@Failure      500  {object}  model.HTTPError
//	@Router       /channels/{id} [delete]
//	@Security     Bearer
func (h *ChannelsHandler) unregister(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, h.log)
	if !ok {
		return
	}
	if err := h.channels.Unregister(r.Context(), id); err != nil {
		writeServiceError(w, r, h.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Start a backfill
//
//	@Summary      Start a backfill of a channel
//	@Description  Queues a job that walks the channel's history from to_message_id (or the newest message) down to from_message_id (or the oldest), both inclusive, and records the documents matching the channel's MIME filter for download. It returns at once; poll GET /jobs/{id}. Message IDs are 1 to 2147483647. A channel has at most one queued or running backfill: a second one returns 409 with its job_id. Within -backfill-cooldown after the channel's last backfill finished, or after a cancelled one started, it returns 429 with Retry-After.
//	@Tags         channels
//	@Accept       json
//	@Produce      json
//	@Param        id       path      int                    true   "Channel ID"
//	@Param        request  body      model.BackfillRequest  false  "Optional message range"
//	@Success      202      {object}  model.Job
//	@Failure      400      {object}  model.HTTPError
//	@Failure      401      {object}  model.HTTPError
//	@Failure      404      {object}  model.HTTPError  "Channel not registered"
//	@Failure      409      {object}  model.JobConflictError  "An active backfill exists (job_id), or the channel is disabled"
//	@Failure      413      {object}  model.HTTPError
//	@Failure      429      {object}  model.HTTPError  "Backfill cooldown: see the Retry-After header"
//	@Failure      500      {object}  model.HTTPError
//	@Router       /channels/{id}/backfill [post]
//	@Security     Bearer
func (h *ChannelsHandler) backfill(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, h.log)
	if !ok {
		return
	}
	var req model.BackfillRequest
	if !decodeBody(w, r, h.log, &req, true) {
		return
	}
	job, err := h.jobs.CreateBackfill(r.Context(), id, req.FromMessageID, req.ToMessageID)
	if err != nil {
		writeServiceError(w, r, h.log, err)
		return
	}
	h.log.InfoContext(r.Context(), "Backfill queued", "job", job.ID, "channel_id", id)
	writeResponse(w, r, h.log, http.StatusAccepted, toJob(job))
}
