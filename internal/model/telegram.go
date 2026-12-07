package model

import "time"

// TelegramCodeRequest submits the login code Telegram sent.
type TelegramCodeRequest struct {
	// Code is the login code: 4 to 8 digits.
	Code string `json:"code" example:"12345"`
}

// TelegramPasswordRequest submits the account's 2FA password.
type TelegramPasswordRequest struct {
	// Password is the 2FA password, 1 to 256 characters, not trimmed.
	Password string `json:"password" example:"correct horse battery staple"`
}

// TelegramUser identifies the authorized account. It never includes the
// phone number.
type TelegramUser struct {
	ID       int64  `json:"id" example:"123456789"`
	Username string `json:"username,omitempty" example:"owner"`
}

// TelegramStatus is the login and connection status of the Telegram
// account. It never contains the phone number, a code, the code hash or a
// password.
type TelegramStatus struct {
	// LoginState is the state of the login state machine.
	LoginState string `json:"login_state" enums:"unauthorized,code_requested,code_sent,signing_in,password_required,checking_password,authorized,failed" example:"code_sent"`
	// FailureReason says why the last attempt failed (state failed only).
	FailureReason string `json:"failure_reason,omitempty" enums:"invalid_phone,phone_banned,sign_up_required,code_expired,too_many_attempts,flood_wait,auth_lost,timeout,telegram_error,internal_error"`
	// LastError is the last wrong code or password of the current attempt.
	LastError string `json:"last_error,omitempty" enums:"invalid_code,invalid_password"`
	// AttemptsLeft is the number of wrong codes or passwords still accepted
	// before a new code must be requested.
	AttemptsLeft int `json:"attempts_left,omitempty" example:"5"`
	// CodeDelivery is where Telegram sent the pending code.
	CodeDelivery string `json:"code_delivery,omitempty" enums:"app,sms,call,email,other"`
	// ExpiresAt is when the pending code, or the 2FA step, expires (UTC).
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// RetryAfterSeconds is how long until a new code may be requested,
	// because of the code interval or a Telegram flood wait.
	RetryAfterSeconds int64 `json:"retry_after_seconds,omitempty" example:"60"`
	// FloodWaitSeconds is how long the client still waits out a Telegram
	// flood wait before retrying a request.
	FloodWaitSeconds int64 `json:"flood_wait_seconds,omitempty"`
	// ConnectionState is the state of the connection to Telegram.
	ConnectionState string `json:"connection_state" enums:"unknown,connecting,connected,disconnected" example:"connected"`
	// Frozen is true once Telegram reported the account as frozen.
	Frozen bool `json:"frozen"`
	// User is the authorized account (state authorized only).
	User *TelegramUser `json:"user,omitempty"`
}
