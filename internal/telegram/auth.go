package telegram

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"

	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

// authOps implements the login operations on top of two invokers: login
// requests go through the flood wait Waiter only, the status check also
// through the metadata rate limiter.
type authOps struct {
	login  *auth.Client
	status *auth.Client
	phone  string
	state  *connState
}

func newAuthOps(login, meta tg.Invoker, apiID int, apiHash, phone string, state *connState) *authOps {
	return &authOps{
		login:  auth.NewClient(tg.NewClient(login), rand.Reader, apiID, apiHash),
		status: auth.NewClient(tg.NewClient(meta), rand.Reader, apiID, apiHash),
		phone:  phone,
		state:  state,
	}
}

// SendCode implements service.TelegramAuth.
func (a *authOps) SendCode(ctx context.Context) (service.SentCode, error) {
	sent, err := a.login.SendCode(ctx, a.phone, auth.SendCodeOptions{})
	if err != nil {
		return service.SentCode{}, mapError("requesting a login code", err)
	}
	switch s := sent.(type) {
	case *tg.AuthSentCode:
		if s.PhoneCodeHash == "" {
			return service.SentCode{}, errors.New("requesting a login code: Telegram returned no code hash")
		}
		return service.SentCode{Handle: service.NewCodeHandle(s.PhoneCodeHash), Delivery: codeDelivery(s.Type)}, nil
	case *tg.AuthSentCodePaymentRequired:
		return service.SentCode{}, errors.New("requesting a login code: Telegram requires a payment to send the code, which is not supported")
	default:
		// auth.sentCodeSuccess answers future auth tokens, which this
		// service never sends.
		return service.SentCode{}, fmt.Errorf("requesting a login code: unexpected response %T", sent)
	}
}

// SignIn implements service.TelegramAuth.
func (a *authOps) SignIn(ctx context.Context, handle service.CodeHandle, code string) (service.TelegramUser, error) {
	res, err := a.login.SignIn(ctx, a.phone, code, handle.Reveal())
	if err != nil {
		return service.TelegramUser{}, mapError("signing in", err)
	}
	return a.authorized(res)
}

// CheckPassword implements service.TelegramAuth. The password is copied to
// a byte slice that is zeroed afterwards; the caller's string cannot be.
func (a *authOps) CheckPassword(ctx context.Context, password string) (service.TelegramUser, error) {
	pw := []byte(password)
	defer clear(pw)
	res, err := a.login.PasswordWith(ctx, auth.PasswordHashFor(pw))
	if err != nil {
		return service.TelegramUser{}, mapError("checking the 2FA password", err)
	}
	return a.authorized(res)
}

// AuthStatus implements service.TelegramAuth.
func (a *authOps) AuthStatus(ctx context.Context) (service.AuthStatus, error) {
	st, err := a.status.Status(ctx)
	if err != nil {
		return service.AuthStatus{}, mapError("checking the authorization", err)
	}
	if !st.Authorized || st.User == nil {
		return service.AuthStatus{}, nil
	}
	a.state.onAuthorized()
	return service.AuthStatus{Authorized: true, User: telegramUser(st.User)}, nil
}

func (a *authOps) authorized(res *tg.AuthAuthorization) (service.TelegramUser, error) {
	user, ok := res.User.AsNotEmpty()
	if !ok {
		return service.TelegramUser{}, fmt.Errorf("signing in: unexpected user %T", res.User)
	}
	a.state.onAuthorized()
	return telegramUser(user), nil
}

// telegramUser keeps the ID and username only: never the phone.
func telegramUser(u *tg.User) service.TelegramUser {
	return service.TelegramUser{ID: u.ID, Username: u.Username}
}

func codeDelivery(t tg.AuthSentCodeTypeClass) service.CodeDelivery {
	switch t.(type) {
	case *tg.AuthSentCodeTypeApp:
		return service.CodeDeliveryApp
	case *tg.AuthSentCodeTypeSMS, *tg.AuthSentCodeTypeSMSWord, *tg.AuthSentCodeTypeSMSPhrase,
		*tg.AuthSentCodeTypeFragmentSMS, *tg.AuthSentCodeTypeFirebaseSMS:
		return service.CodeDeliverySMS
	case *tg.AuthSentCodeTypeCall, *tg.AuthSentCodeTypeFlashCall, *tg.AuthSentCodeTypeMissedCall:
		return service.CodeDeliveryCall
	case *tg.AuthSentCodeTypeEmailCode:
		return service.CodeDeliveryEmail
	default:
		return service.CodeDeliveryOther
	}
}

// RPC error types mapped to service errors. See
// https://core.telegram.org/method/auth.signIn and auth.sendCode.
var rpcErrors = map[string]error{
	"PHONE_CODE_INVALID":      service.ErrInvalidCode,
	"PHONE_CODE_EMPTY":        service.ErrInvalidCode,
	"PHONE_CODE_EXPIRED":      service.ErrCodeExpired,
	"PHONE_CODE_HASH_EMPTY":   service.ErrCodeExpired,
	"PHONE_NUMBER_INVALID":    service.ErrInvalidPhone,
	"PHONE_NUMBER_BANNED":     service.ErrPhoneBanned,
	"PHONE_NUMBER_UNOCCUPIED": service.ErrSignUpRequired,
	"PASSWORD_HASH_INVALID":   service.ErrInvalidPassword,
	"SESSION_PASSWORD_NEEDED": service.ErrPasswordNeeded,
}

// rpcFloods are "too many attempts" errors without a wait duration.
var rpcFloods = []string{"PHONE_NUMBER_FLOOD", "PHONE_PASSWORD_FLOOD"}

// mapError maps a gotd error to the service's typed errors, keeping the
// original in the chain for logs. Matching uses tgerr types and gotd's
// sentinels, never message text. gotd's errors name the RPC error type,
// never the phone, code or password sent.
func mapError(action string, err error) error {
	var signUp *auth.SignUpRequired
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%s: %w", action, sanitize(err))
	case errors.Is(err, auth.ErrPasswordAuthNeeded):
		return fmt.Errorf("%s: %w", action, service.ErrPasswordNeeded)
	case errors.Is(err, auth.ErrPasswordInvalid):
		return fmt.Errorf("%s: %w", action, service.ErrInvalidPassword)
	case errors.As(err, &signUp):
		// The terms of service in the error are dropped: the service never
		// signs up or accepts them.
		return fmt.Errorf("%s: %w", action, service.ErrSignUpRequired)
	}
	safe := sanitize(err)
	if d, ok := tgerr.AsFloodWait(err); ok {
		return fmt.Errorf("%s: %w: %w", action, &service.FloodWaitError{Wait: d}, safe)
	}
	if tgerr.Is(err, rpcFloods...) {
		return fmt.Errorf("%s: %w: %w", action, &service.FloodWaitError{}, safe)
	}
	if rpcErr, ok := tgerr.As(err); ok {
		if mapped, ok := rpcErrors[rpcErr.Type]; ok {
			return fmt.Errorf("%s: %w: %w", action, mapped, safe)
		}
	}
	return fmt.Errorf("%s: %w", action, safe)
}

// sanitize replaces an error from gotd with one that keeps only structured
// facts: a context error, the RPC code and type, or the Go type of the
// cause. Session storage errors come from this program and are kept. No
// other text from gotd or Telegram leaves this package.
func sanitize(err error) error {
	var storage *storageError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &storage):
		return storage
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	}
	if rpcErr, ok := tgerr.As(err); ok {
		return &service.RPCError{Code: rpcErr.Code, Type: rpcErr.Type}
	}
	return &service.ClientError{Cause: fmt.Sprintf("%T", service.Innermost(err))}
}
