package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// This file holds the ports the service layer needs from Telegram. The gotd
// adapter (internal/telegram) implements them; no gotd type appears here.

// redacted replaces a secret in every textual form.
const redacted = "[REDACTED]"

// CodeHandle is the opaque phone_code_hash Telegram returns with a login
// code. It is needed to sign in with that code, so it lives in memory only,
// and every way of printing it (fmt, slog, JSON) yields "[REDACTED]".
type CodeHandle struct{ v string }

// NewCodeHandle wraps a phone_code_hash.
func NewCodeHandle(v string) CodeHandle { return CodeHandle{v: v} }

// Reveal returns the wrapped value. Only the Telegram adapter calls it.
func (h CodeHandle) Reveal() string { return h.v }

// IsZero reports whether the handle is empty.
func (h CodeHandle) IsZero() bool { return h.v == "" }

// String implements fmt.Stringer without revealing the value.
func (h CodeHandle) String() string { return redacted }

// Format implements fmt.Formatter, so every verb prints the redacted form.
func (h CodeHandle) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(redacted)) }

// LogValue implements slog.LogValuer.
func (h CodeHandle) LogValue() slog.Value { return slog.StringValue(redacted) }

// MarshalText implements encoding.TextMarshaler (also used by encoding/json).
func (h CodeHandle) MarshalText() ([]byte, error) { return []byte(redacted), nil }

// CodeDelivery says where Telegram sent a login code.
type CodeDelivery string

// Code deliveries.
const (
	CodeDeliveryApp   CodeDelivery = "app"
	CodeDeliverySMS   CodeDelivery = "sms"
	CodeDeliveryCall  CodeDelivery = "call"
	CodeDeliveryEmail CodeDelivery = "email"
	CodeDeliveryOther CodeDelivery = "other"
)

// SentCode is the result of a code request.
type SentCode struct {
	Handle   CodeHandle
	Delivery CodeDelivery
}

// TelegramUser identifies the authorized account. It deliberately has no
// phone number.
type TelegramUser struct {
	ID       int64
	Username string
}

// AuthStatus is the authorization state of the stored session.
type AuthStatus struct {
	Authorized bool
	// User is set when Authorized.
	User TelegramUser
}

// TelegramAuth is the login operations the login service needs. The phone
// number is part of the adapter's configuration, never an argument, so no
// caller can choose the account.
//
// Errors match the sentinels below with errors.Is, or *FloodWaitError with
// errors.As. They never contain the code, the password or the phone number.
type TelegramAuth interface {
	// SendCode requests a login code for the configured phone number.
	SendCode(ctx context.Context) (SentCode, error)
	// SignIn signs in with a code. It returns ErrPasswordNeeded when the
	// account has 2FA enabled.
	SignIn(ctx context.Context, handle CodeHandle, code string) (TelegramUser, error)
	// CheckPassword completes a 2FA login.
	CheckPassword(ctx context.Context, password string) (TelegramUser, error)
	// AuthStatus reports whether the session is authorized.
	AuthStatus(ctx context.Context) (AuthStatus, error)
}

// ConnectionState is the state of the primary Telegram connection.
type ConnectionState string

// Connection states.
const (
	ConnectionUnknown      ConnectionState = "unknown"
	ConnectionConnecting   ConnectionState = "connecting"
	ConnectionConnected    ConnectionState = "connected"
	ConnectionDisconnected ConnectionState = "disconnected"
)

// ConnectionStatus is what the client reports about itself.
type ConnectionStatus struct {
	State ConnectionState
	// Frozen is true once Telegram reported the account as frozen.
	Frozen bool
	// FloodWaitUntil is when the latest flood wait the client is honouring
	// ends; zero when none was seen.
	FloodWaitUntil time.Time
	// AuthLost is true when the session's authorization was lost (for
	// example terminated from another device) and no login has succeeded
	// since.
	AuthLost bool
}

// TelegramConnection reports the client's connection status.
type TelegramConnection interface {
	ConnectionStatus() ConnectionStatus
}

// Errors reported by TelegramAuth.
var (
	// ErrPasswordNeeded means the code was accepted and the account needs
	// its 2FA password.
	ErrPasswordNeeded = errors.New("telegram: 2FA password required")
	// ErrInvalidCode means the login code is wrong.
	ErrInvalidCode = errors.New("telegram: invalid login code")
	// ErrCodeExpired means the login code (or its hash) expired.
	ErrCodeExpired = errors.New("telegram: login code expired")
	// ErrInvalidPassword means the 2FA password is wrong.
	ErrInvalidPassword = errors.New("telegram: invalid 2FA password")
	// ErrInvalidPhone means Telegram rejected the configured phone number.
	ErrInvalidPhone = errors.New("telegram: invalid phone number")
	// ErrPhoneBanned means the configured phone number is banned.
	ErrPhoneBanned = errors.New("telegram: phone number banned")
	// ErrSignUpRequired means no account exists for the phone number. The
	// service never creates accounts or accepts terms of service.
	ErrSignUpRequired = errors.New("telegram: no account for this phone number; sign-up is not supported")
	// ErrAccountFrozen means Telegram reported the account as frozen; no
	// login is attempted until the freeze is resolved.
	ErrAccountFrozen = errors.New("telegram: the account is frozen; resolve the freeze in an official Telegram app before logging in")
)

// FloodWaitError means Telegram asked to wait before retrying.
type FloodWaitError struct {
	// Wait is the duration Telegram asked for; zero when it gave none
	// (PHONE_NUMBER_FLOOD, PHONE_PASSWORD_FLOOD).
	Wait time.Duration
}

func (e *FloodWaitError) Error() string {
	if e.Wait <= 0 {
		return "telegram: too many attempts, wait before retrying"
	}
	return fmt.Sprintf("telegram: flood wait of %s", e.Wait)
}
