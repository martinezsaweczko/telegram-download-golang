package handlers

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/martinezsaweczko/telegram-download-golang/internal/model"
	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// This file holds what the channel, job and document handlers share:
// strict body decoding, path and query parsing, error mapping and the
// conversions to the API models.

// decodeBody reads one JSON object with no unknown fields and no trailing
// data into v. With allowEmpty an empty body leaves v as it is. It writes
// the error response and returns false on failure; errors never echo the
// body.
func decodeBody(w http.ResponseWriter, r *http.Request, log *slog.Logger, v any, allowEmpty bool) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
	if errors.Is(err, io.EOF) && allowEmpty {
		return true
	}
	if err == nil && !errors.Is(dec.Decode(&struct{}{}), io.EOF) {
		err = errors.New("trailing data after the JSON object")
	}
	if err == nil {
		return true
	}
	status, message := http.StatusBadRequest, "invalid request body"
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		status, message = http.StatusRequestEntityTooLarge, "request body too large"
	}
	log.WarnContext(r.Context(), "Rejected request body", "status", status)
	writeResponse(w, r, log, status, model.HTTPError{Message: message})
	return false
}

// pathID parses the positive {id} path value, or writes 400.
func pathID(w http.ResponseWriter, r *http.Request, log *slog.Logger) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeResponse(w, r, log, http.StatusBadRequest, model.HTTPError{Message: "id must be a positive integer"})
		return 0, false
	}
	return id, true
}

// listQuery holds the shared listing parameters.
type listQuery struct {
	channelID int64
	status    string
	cursor    int64
	limit     int
}

// parseListQuery reads channel_id, status, cursor and limit, or writes
// 400. The service applies the default limit and checks the maximum.
func parseListQuery(w http.ResponseWriter, r *http.Request, log *slog.Logger) (listQuery, bool) {
	q := r.URL.Query()
	out := listQuery{status: q.Get("status")}
	var limit int64
	for _, p := range []struct {
		name string
		dst  *int64
	}{{"channel_id", &out.channelID}, {"cursor", &out.cursor}, {"limit", &limit}} {
		n, err := positiveParam(q, p.name)
		if err != nil {
			writeResponse(w, r, log, http.StatusBadRequest, model.HTTPError{Message: err.Error()})
			return listQuery{}, false
		}
		*p.dst = n
	}
	if limit > service.MaxListLimit {
		writeResponse(w, r, log, http.StatusBadRequest, model.HTTPError{Message: "limit must be between 1 and " + strconv.Itoa(service.MaxListLimit)})
		return listQuery{}, false
	}
	out.limit = int(limit)
	return out, true
}

// positiveParam parses an optional positive integer parameter; absent is
// zero.
func positiveParam(q url.Values, name string) (int64, error) {
	v := q.Get(name)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		return 0, errors.New(name + " must be a positive integer")
	}
	return n, nil
}

// writeServiceError maps a service error to its status. Messages are the
// fixed texts of the service's errors; anything unexpected is logged as a
// class only and answered with a generic 500.
func writeServiceError(w http.ResponseWriter, r *http.Request, log *slog.Logger, err error) {
	ctx := r.Context()
	var (
		active    *service.ActiveJobError
		flood     *service.FloodWaitError
		throttled *service.ThrottledError
		rpc       *service.RPCError
		client    *service.ClientError
	)
	switch {
	case errors.Is(err, service.ErrInvalidArgument):
		writeResponse(w, r, log, http.StatusBadRequest, model.HTTPError{Message: err.Error()})
	case errors.As(err, &active):
		writeResponse(w, r, log, http.StatusConflict, model.JobConflictError{Message: service.ErrJobActive.Error(), JobID: active.JobID})
	case errors.As(err, &flood):
		wait := max(ceilSeconds(flood.Wait), 1)
		w.Header().Set("Retry-After", strconv.FormatInt(wait, 10))
		writeResponse(w, r, log, http.StatusTooManyRequests, model.HTTPError{Message: "Telegram asked to wait before more requests; retry later"})
	case errors.As(err, &throttled):
		w.Header().Set("Retry-After", strconv.FormatInt(max(ceilSeconds(throttled.RetryAfter), 1), 10))
		writeResponse(w, r, log, http.StatusTooManyRequests, model.HTTPError{Message: throttled.Error()})
	default:
		for _, m := range errorStatuses {
			if errors.Is(err, m.err) {
				writeResponse(w, r, log, m.status, model.HTTPError{Message: m.err.Error()})
				return
			}
		}
		switch {
		case errors.As(err, &rpc), errors.As(err, &client):
			log.WarnContext(ctx, "Telegram request failed", service.LogError(err))
			writeResponse(w, r, log, http.StatusBadGateway, model.HTTPError{Message: "Telegram request failed"})
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			log.InfoContext(ctx, "Request ended before completion", service.LogError(err))
			writeResponse(w, r, log, http.StatusServiceUnavailable, model.HTTPError{Message: "request cancelled"})
		default:
			log.ErrorContext(ctx, "Request failed", "error_class", service.ErrorClass(err), service.LogError(err))
			writeResponse(w, r, log, http.StatusInternalServerError, model.HTTPError{Message: "internal server error"})
		}
	}
}

// errorStatuses maps sentinel errors to statuses, in order.
var errorStatuses = []struct {
	err    error
	status int
}{
	{service.ErrTelegramUnavailable, http.StatusServiceUnavailable},
	{service.ErrChannelNotFound, http.StatusNotFound},
	{service.ErrJobNotFound, http.StatusNotFound},
	{service.ErrDocumentNotFound, http.StatusNotFound},
	{service.ErrTelegramChannelNotFound, http.StatusNotFound},
	{service.ErrNotAChannel, http.StatusUnprocessableEntity},
	{service.ErrChannelExists, http.StatusConflict},
	{service.ErrChannelLimit, http.StatusConflict},
	{service.ErrChannelDisabled, http.StatusConflict},
	{service.ErrJobStateConflict, http.StatusConflict},
	{service.ErrJobActive, http.StatusConflict},
	{service.ErrChannelNotJoined, http.StatusConflict},
	{service.ErrChannelNotReadable, http.StatusConflict},
}

func writeResponse(w http.ResponseWriter, r *http.Request, log *slog.Logger, status int, v any) {
	if err := writeJSON(w, status, v); err != nil {
		log.ErrorContext(r.Context(), "Failed to send response", "error", err)
	}
}

// Conversions to the API models, field by field.

func toChannel(ch service.Channel) model.Channel {
	return model.Channel{
		ChannelID: ch.ID, Username: ch.Username, Title: ch.Title, MimeTypes: nonNil(ch.MimeTypes), Enabled: ch.Enabled,
		BackfillCursorMessageID: optionalID(ch.BackfillCursor), CreatedAt: ch.CreatedAt.UTC(), UpdatedAt: ch.UpdatedAt.UTC(),
	}
}

func toJob(j service.Job) model.Job {
	return model.Job{
		ID: j.ID, Kind: j.Kind, Origin: string(j.Origin), ChannelID: j.ChannelID, Status: string(j.Status),
		FromMessageID: optionalID(j.FromMessageID), ToMessageID: optionalID(j.ToMessageID), CursorMessageID: optionalID(j.CursorMessageID),
		MessagesScanned: j.MessagesScanned, DocumentsQueued: j.DocumentsQueued, DocumentsSkipped: j.DocumentsSkipped,
		LastError: j.LastError, CreatedAt: j.CreatedAt.UTC(), UpdatedAt: j.UpdatedAt.UTC(),
		StartedAt: optionalTime(j.StartedAt), FinishedAt: optionalTime(j.FinishedAt),
	}
}

func toDocument(d service.DocumentInfo) model.Document {
	out := model.Document{
		ID: d.ID, ChannelID: d.ChannelID, MessageID: d.MessageID, DocumentID: d.DocumentID,
		OriginalFileName: d.OriginalFileName, MimeType: d.MimeType, SizeBytes: d.SizeBytes, Status: d.Status,
		SkipReason: d.SkipReason, LastError: d.LastError, Attempts: d.Attempts, StoredPath: d.StoredPath,
		NextAttemptAt: d.NextAttemptAt.UTC(), DownloadedAt: optionalTime(d.DownloadedAt),
		CreatedAt: d.CreatedAt.UTC(), UpdatedAt: d.UpdatedAt.UTC(),
	}
	if len(d.SHA256) > 0 {
		out.SHA256 = hex.EncodeToString(d.SHA256)
	}
	return out
}

func optionalID(id int64) *int64 {
	if id == 0 {
		return nil
	}
	return &id
}

func optionalTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
