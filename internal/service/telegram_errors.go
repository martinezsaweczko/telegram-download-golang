package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
)

// RPCError is a Telegram RPC error reduced to its code and type, such as
// 400 PHONE_CODE_INVALID. The Telegram adapter returns it in place of the
// library's error, so no other text from Telegram crosses the boundary.
type RPCError struct {
	Code int
	Type string
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("telegram: rpc error %d %s", e.Code, e.Type)
}

// ClientError is a Telegram client failure that is not an RPC error, such
// as a network error. Only the Go type of the cause is kept.
type ClientError struct {
	// Cause is the Go type of the underlying error, e.g. "*net.OpError".
	Cause string
}

func (e *ClientError) Error() string {
	return "telegram: client error (" + e.Cause + ")"
}

// telegramSentinels are the typed errors TelegramAuth returns, in the order
// LogError reports them.
var telegramSentinels = []error{
	ErrPasswordNeeded, ErrInvalidCode, ErrCodeExpired, ErrInvalidPassword,
	ErrInvalidPhone, ErrPhoneBanned, ErrSignUpRequired, ErrAccountFrozen,
	ErrHashMismatch, ErrChannelNotReadable, ErrChannelNotJoined, ErrTelegramChannelNotFound, ErrNotAChannel,
}

// LogError returns a log attribute named "error" for an error from a
// Telegram call. It keeps only structured facts: the typed error kind, the
// RPC code and type, the flood wait, a context error, or else the Go type
// of the innermost error. No other text is logged, whatever the error
// wraps. Use it for every error that came from Telegram.
func LogError(err error) slog.Attr {
	if err == nil {
		return slog.String("error", "")
	}
	var attrs []any
	for _, s := range telegramSentinels {
		if errors.Is(err, s) {
			attrs = append(attrs, slog.String("kind", s.Error()))
			break
		}
	}
	var rpc *RPCError
	if errors.As(err, &rpc) {
		attrs = append(attrs, slog.Int("rpc_code", rpc.Code), slog.String("rpc_type", rpc.Type))
	}
	var flood *FloodWaitError
	if errors.As(err, &flood) {
		attrs = append(attrs, slog.Duration("flood_wait", flood.Wait))
	}
	var incomplete *IncompleteDownloadError
	if errors.As(err, &incomplete) {
		attrs = append(attrs, slog.Int64("written", incomplete.Written), slog.Int64("want", incomplete.Want))
	}
	var verdict *VerdictError
	if errors.As(err, &verdict) {
		attrs = append(attrs, slog.String("verdict", string(verdict.Verdict)))
	}
	var client *ClientError
	if errors.As(err, &client) {
		attrs = append(attrs, slog.String("client_error", client.Cause))
	}
	switch {
	case errors.Is(err, context.Canceled):
		attrs = append(attrs, slog.String("context", "canceled"))
	case errors.Is(err, context.DeadlineExceeded):
		attrs = append(attrs, slog.String("context", "deadline_exceeded"))
	}
	if len(attrs) == 0 {
		attrs = append(attrs, slog.String("type", fmt.Sprintf("%T", Innermost(err))))
	}
	return slog.Group("error", attrs...)
}

// Innermost follows single-error wrapping to the deepest error.
func Innermost(err error) error {
	for {
		next := errors.Unwrap(err)
		if next == nil {
			return err
		}
		err = next
	}
}
