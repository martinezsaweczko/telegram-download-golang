package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/martinezsaweczko/telegram-download-golang/internal/model"
	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
	"github.com/martinezsaweczko/telegram-download-golang/internal/transport/http/middleware"
)

// TelegramLoginService is the login state machine the handler drives. The
// steps that call Telegram return at once and run in the background.
type TelegramLoginService interface {
	RequestCode(ctx context.Context) (service.LoginStatus, error)
	SubmitCode(ctx context.Context, code string) (service.LoginStatus, error)
	SubmitPassword(ctx context.Context, password string) (service.LoginStatus, error)
	Status(ctx context.Context) service.LoginStatus
}

// TelegramHandlerConfig holds the dependencies of the Telegram handler.
type TelegramHandlerConfig struct {
	Log      *slog.Logger
	Login    TelegramLoginService
	BasePath string
}

// TelegramHandler serves the Telegram login and status endpoints.
type TelegramHandler struct {
	log      *slog.Logger
	login    TelegramLoginService
	basePath string
}

// NewTelegramHandler creates the Telegram handler.
func (c *TelegramHandlerConfig) NewTelegramHandler() *TelegramHandler {
	return &TelegramHandler{log: c.Log, login: c.Login, basePath: c.BasePath}
}

// RegisterRoutes registers the Telegram routes. Every route needs the
// authorization middleware: a token gives access to the account.
func (h *TelegramHandler) RegisterRoutes(router Router, middlewares ...middleware.Middleware) {
	routes := map[string]func(http.ResponseWriter, *http.Request){
		"POST " + h.basePath + "/telegram/login/code":        h.requestCode,
		"POST " + h.basePath + "/telegram/login/code/submit": h.submitCode,
		"POST " + h.basePath + "/telegram/login/password":    h.submitPassword,
		"GET " + h.basePath + "/telegram/status":             h.status,
	}
	for pattern, fn := range routes {
		router.HandleFuncWithMiddleware(pattern, fn, middlewares...)
	}
}

// Request a login code
//
//	@Summary      Request a Telegram login code
//	@Description  Asks Telegram to send a login code to the configured account. The phone number comes from the server configuration only. The request returns at once with the new state (code_requested); poll GET /telegram/status until it becomes code_sent or failed. At most one code per code interval; a Telegram flood wait blocks requests until it ends (see retry_after_seconds).
//	@Tags         telegram
//	@Produce      json
//	@Success      202  {object}  model.TelegramStatus
//	@Failure      401  {object}  model.HTTPError
//	@Failure      409  {object}  model.HTTPError  "A login step is in progress, already authorized, or the account is frozen"
//	@Failure      429  {object}  model.HTTPError  "Too soon or over an hourly or daily cap: see the Retry-After header"
//	@Failure      500  {object}  model.HTTPError
//	@Failure      503  {object}  model.HTTPError
//	@Router       /telegram/login/code [post]
//	@Security     Bearer
func (h *TelegramHandler) requestCode(w http.ResponseWriter, r *http.Request) {
	st, err := h.login.RequestCode(r.Context())
	h.respond(w, r, st, err)
}

// Submit the login code
//
//	@Summary      Submit the Telegram login code
//	@Description  Submits the code Telegram sent. Returns at once with state signing_in; poll GET /telegram/status for the outcome: authorized, password_required (2FA), code_sent again after a wrong code (see last_error and attempts_left) or failed. Too many wrong codes, or an expired code, require a new code request.
//	@Tags         telegram
//	@Accept       json
//	@Produce      json
//	@Param        request  body      model.TelegramCodeRequest  true  "Login code"
//	@Success      202      {object}  model.TelegramStatus
//	@Failure      400      {object}  model.HTTPError  "Malformed body or code"
//	@Failure      401      {object}  model.HTTPError
//	@Failure      409      {object}  model.HTTPError  "No code is pending"
//	@Failure      413      {object}  model.HTTPError
//	@Failure      429      {object}  model.HTTPError  "Daily cap of wrong guesses reached: see the Retry-After header"
//	@Failure      500      {object}  model.HTTPError
//	@Failure      503      {object}  model.HTTPError
//	@Router       /telegram/login/code/submit [post]
//	@Security     Bearer
func (h *TelegramHandler) submitCode(w http.ResponseWriter, r *http.Request) {
	var req model.TelegramCodeRequest
	if !h.decode(w, r, &req) {
		return
	}
	st, err := h.login.SubmitCode(r.Context(), req.Code)
	h.respond(w, r, st, err)
}

// Submit the 2FA password
//
//	@Summary      Submit the Telegram 2FA password
//	@Description  Submits the account's 2FA password when the state is password_required. Returns at once with state checking_password; poll GET /telegram/status for the outcome. The password is used once and never stored or logged.
//	@Tags         telegram
//	@Accept       json
//	@Produce      json
//	@Param        request  body      model.TelegramPasswordRequest  true  "2FA password"
//	@Success      202      {object}  model.TelegramStatus
//	@Failure      400      {object}  model.HTTPError  "Malformed body or password"
//	@Failure      401      {object}  model.HTTPError
//	@Failure      409      {object}  model.HTTPError  "No password is expected"
//	@Failure      413      {object}  model.HTTPError
//	@Failure      429      {object}  model.HTTPError  "Daily cap of wrong guesses reached: see the Retry-After header"
//	@Failure      500      {object}  model.HTTPError
//	@Failure      503      {object}  model.HTTPError
//	@Router       /telegram/login/password [post]
//	@Security     Bearer
func (h *TelegramHandler) submitPassword(w http.ResponseWriter, r *http.Request) {
	var req model.TelegramPasswordRequest
	if !h.decode(w, r, &req) {
		return
	}
	st, err := h.login.SubmitPassword(r.Context(), req.Password)
	h.respond(w, r, st, err)
}

// Telegram status
//
//	@Summary      Get the Telegram status
//	@Description  Returns the login state, the failure reason, the connection state, whether the account is frozen, the wait before a new code may be requested, and the authorized user's ID and username. It never returns the phone number, a code, the code hash or a password.
//	@Tags         telegram
//	@Produce      json
//	@Success      200  {object}  model.TelegramStatus
//	@Failure      401  {object}  model.HTTPError
//	@Failure      500  {object}  model.HTTPError
//	@Router       /telegram/status [get]
//	@Security     Bearer
func (h *TelegramHandler) status(w http.ResponseWriter, r *http.Request) {
	h.write(w, r, http.StatusOK, toTelegramStatus(h.login.Status(r.Context())))
}

// decode reads one JSON object with no unknown fields and no trailing data.
// The body limit middleware caps its size. Errors never echo the body: it
// may hold a code or a password.
func (h *TelegramHandler) decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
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
	h.log.WarnContext(r.Context(), "Rejected Telegram login request body", "status", status)
	h.write(w, r, status, model.HTTPError{Message: message})
	return false
}

// respond answers a login step: 202 with the state when it was accepted,
// otherwise the error. Service errors never contain secrets.
func (h *TelegramHandler) respond(w http.ResponseWriter, r *http.Request, st service.LoginStatus, err error) {
	ctx := r.Context()
	var rateLimited *service.RateLimitError
	switch {
	case err == nil:
		h.write(w, r, http.StatusAccepted, toTelegramStatus(st))
	case errors.Is(err, service.ErrInvalidInput):
		h.write(w, r, http.StatusBadRequest, model.HTTPError{Message: err.Error()})
	case errors.Is(err, service.ErrAccountFrozen):
		h.log.WarnContext(ctx, "Telegram login refused: the account is frozen")
		h.write(w, r, http.StatusConflict, model.HTTPError{Message: err.Error()})
	case errors.Is(err, service.ErrInvalidTransition):
		h.log.InfoContext(ctx, "Telegram login step rejected", "error", err)
		h.write(w, r, http.StatusConflict, model.HTTPError{Message: err.Error()})
	case errors.As(err, &rateLimited):
		w.Header().Set("Retry-After", strconv.FormatInt(ceilSeconds(rateLimited.RetryAfter), 10))
		h.write(w, r, http.StatusTooManyRequests, model.HTTPError{Message: err.Error()})
	case errors.Is(err, service.ErrLoginNotStarted):
		h.write(w, r, http.StatusServiceUnavailable, model.HTTPError{Message: "Telegram login is not available"})
	default:
		h.log.ErrorContext(ctx, "Telegram login step failed", service.LogError(err))
		h.write(w, r, http.StatusInternalServerError, model.HTTPError{Message: "internal server error"})
	}
}

func (h *TelegramHandler) write(w http.ResponseWriter, r *http.Request, status int, v any) {
	if err := writeJSON(w, status, v); err != nil {
		h.log.ErrorContext(r.Context(), "Failed to send Telegram response", "error", err)
	}
}

// toTelegramStatus maps the service status to the API model, field by
// field, so nothing is exposed by accident.
func toTelegramStatus(st service.LoginStatus) model.TelegramStatus {
	out := model.TelegramStatus{
		LoginState:        string(st.State),
		FailureReason:     string(st.FailureReason),
		LastError:         string(st.LastError),
		AttemptsLeft:      st.AttemptsLeft,
		CodeDelivery:      string(st.CodeDelivery),
		RetryAfterSeconds: ceilSeconds(st.RetryAfter),
		FloodWaitSeconds:  ceilSeconds(st.FloodWait),
		ConnectionState:   string(st.Connection.State),
		Frozen:            st.Connection.Frozen,
	}
	if !st.ExpiresAt.IsZero() {
		at := st.ExpiresAt.UTC()
		out.ExpiresAt = &at
	}
	if st.User != nil {
		out.User = &model.TelegramUser{ID: st.User.ID, Username: st.User.Username}
	}
	return out
}

// ceilSeconds rounds a positive duration up to whole seconds, so a client
// that waits that long is never early.
func ceilSeconds(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	return int64(math.Ceil(d.Seconds()))
}
