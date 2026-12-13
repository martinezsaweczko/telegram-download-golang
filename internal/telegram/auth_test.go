package telegram

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/tgmock"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

const (
	testAPIID    = 12345
	testAPIHash  = "0123456789abcdef0123456789abcdef"
	testPhone    = "+34600112233"
	testCodeHash = "code-hash-abcdef"
	testCode     = "24680"
	testPassword = "s3cret pass"
)

// fakeTelegram answers requests by type and records them.
type fakeTelegram struct {
	t *testing.T

	mu       sync.Mutex
	requests []bin.Encoder
	answer   map[string]func(req bin.Encoder) (bin.Encoder, error)
}

func newFakeTelegram(t *testing.T) *fakeTelegram {
	return &fakeTelegram{t: t, answer: map[string]func(bin.Encoder) (bin.Encoder, error){}}
}

func (f *fakeTelegram) on(req bin.Encoder, fn func(bin.Encoder) (bin.Encoder, error)) {
	f.answer[fmt.Sprintf("%T", req)] = fn
}

func (f *fakeTelegram) invoker() tgmock.Invoker {
	return func(req bin.Encoder) (bin.Encoder, error) {
		f.mu.Lock()
		f.requests = append(f.requests, req)
		fn, ok := f.answer[fmt.Sprintf("%T", req)]
		f.mu.Unlock()
		if !ok {
			f.t.Errorf("unexpected request %T", req)
			return nil, errors.New("unexpected request")
		}
		return fn(req)
	}
}

func result(r bin.Encoder) func(bin.Encoder) (bin.Encoder, error) {
	return func(bin.Encoder) (bin.Encoder, error) { return r, nil }
}

func rpcError(code int, msg string) func(bin.Encoder) (bin.Encoder, error) {
	return func(bin.Encoder) (bin.Encoder, error) { return nil, tgerr.New(code, msg) }
}

func newTestOps(f *fakeTelegram) (*authOps, *connState) {
	state := newConnState(time.Now)
	inv := f.invoker()
	return newAuthOps(inv, inv, testAPIID, testAPIHash, testPhone, state), state
}

func TestSendCode(t *testing.T) {
	tests := []struct {
		typ  tg.AuthSentCodeTypeClass
		want service.CodeDelivery
	}{
		{&tg.AuthSentCodeTypeApp{}, service.CodeDeliveryApp},
		{&tg.AuthSentCodeTypeSMS{}, service.CodeDeliverySMS},
		{&tg.AuthSentCodeTypeFragmentSMS{}, service.CodeDeliverySMS},
		{&tg.AuthSentCodeTypeCall{}, service.CodeDeliveryCall},
		{&tg.AuthSentCodeTypeEmailCode{}, service.CodeDeliveryEmail},
		{&tg.AuthSentCodeTypeSetUpEmailRequired{}, service.CodeDeliveryOther},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%T", tt.typ), func(t *testing.T) {
			f := newFakeTelegram(t)
			f.on(&tg.AuthSendCodeRequest{}, func(req bin.Encoder) (bin.Encoder, error) {
				r := req.(*tg.AuthSendCodeRequest)
				if r.PhoneNumber != testPhone || r.APIID != testAPIID || r.APIHash != testAPIHash {
					t.Errorf("auth.sendCode = phone %q id %d hash %q", r.PhoneNumber, r.APIID, r.APIHash)
				}
				return &tg.AuthSentCode{Type: tt.typ, PhoneCodeHash: testCodeHash}, nil
			})
			ops, _ := newTestOps(f)
			sent, err := ops.SendCode(t.Context())
			if err != nil {
				t.Fatalf("SendCode() error = %v", err)
			}
			if sent.Handle.Reveal() != testCodeHash || sent.Delivery != tt.want {
				t.Errorf("SendCode() = handle %q delivery %s, want %q %s", sent.Handle.Reveal(), sent.Delivery, testCodeHash, tt.want)
			}
		})
	}
}

func TestSendCodeUnsupportedResults(t *testing.T) {
	for _, res := range []bin.Encoder{
		&tg.AuthSentCodeSuccess{Authorization: &tg.AuthAuthorization{User: &tg.User{ID: 1}}},
		&tg.AuthSentCodePaymentRequired{},
		&tg.AuthSentCode{Type: &tg.AuthSentCodeTypeApp{}},
	} {
		f := newFakeTelegram(t)
		f.on(&tg.AuthSendCodeRequest{}, result(res))
		ops, _ := newTestOps(f)
		if _, err := ops.SendCode(t.Context()); err == nil {
			t.Errorf("SendCode() with %T = nil error", res)
		}
	}
}

func TestSignIn(t *testing.T) {
	f := newFakeTelegram(t)
	f.on(&tg.AuthSignInRequest{}, func(req bin.Encoder) (bin.Encoder, error) {
		r := req.(*tg.AuthSignInRequest)
		if r.PhoneNumber != testPhone || r.PhoneCode != testCode || r.PhoneCodeHash != testCodeHash {
			t.Errorf("auth.signIn = %+v", r)
		}
		return &tg.AuthAuthorization{User: &tg.User{ID: 42, Username: "owner", Phone: "34600112233"}}, nil
	})
	ops, state := newTestOps(f)
	state.onAuthLost()
	user, err := ops.SignIn(t.Context(), service.NewCodeHandle(testCodeHash), testCode)
	if err != nil {
		t.Fatalf("SignIn() error = %v", err)
	}
	if user != (service.TelegramUser{ID: 42, Username: "owner"}) {
		t.Errorf("SignIn() = %+v", user)
	}
	if state.status().AuthLost {
		t.Error("a successful sign in did not clear the lost authorization")
	}
}

func TestCheckPassword(t *testing.T) {
	t.Parallel()
	f := newFakeTelegram(t)
	f.on(&tg.AccountGetPasswordRequest{}, result(testAccountPassword(t)))
	f.on(&tg.AuthCheckPasswordRequest{}, func(req bin.Encoder) (bin.Encoder, error) {
		srp, ok := req.(*tg.AuthCheckPasswordRequest).Password.(*tg.InputCheckPasswordSRP)
		if !ok || len(srp.A) == 0 || len(srp.M1) == 0 {
			t.Errorf("auth.checkPassword without an SRP answer: %+v", req)
		}
		return &tg.AuthAuthorization{User: &tg.User{ID: 42, Username: "owner"}}, nil
	})
	ops, _ := newTestOps(f)
	user, err := ops.CheckPassword(t.Context(), testPassword)
	if err != nil {
		t.Fatalf("CheckPassword() error = %v", err)
	}
	if user.ID != 42 {
		t.Errorf("CheckPassword() = %+v", user)
	}
	for _, req := range f.requests {
		if strings.Contains(fmt.Sprintf("%+v", req), testPassword) {
			t.Errorf("the plaintext password was sent: %T", req)
		}
	}
}

func TestAuthStatus(t *testing.T) {
	t.Run("authorized", func(t *testing.T) {
		f := newFakeTelegram(t)
		f.on(&tg.UsersGetUsersRequest{}, result(&tg.UserClassVector{Elems: []tg.UserClass{&tg.User{ID: 7, Username: "me", Self: true, Phone: "34600112233"}}}))
		ops, state := newTestOps(f)
		state.onAuthLost()
		st, err := ops.AuthStatus(t.Context())
		if err != nil {
			t.Fatalf("AuthStatus() error = %v", err)
		}
		if !st.Authorized || st.User != (service.TelegramUser{ID: 7, Username: "me"}) {
			t.Errorf("AuthStatus() = %+v", st)
		}
		if state.status().AuthLost {
			t.Error("an authorized session did not clear the lost authorization")
		}
	})
	t.Run("unauthorized", func(t *testing.T) {
		f := newFakeTelegram(t)
		f.on(&tg.UsersGetUsersRequest{}, rpcError(401, "AUTH_KEY_UNREGISTERED"))
		ops, _ := newTestOps(f)
		st, err := ops.AuthStatus(t.Context())
		if err != nil || st.Authorized {
			t.Errorf("AuthStatus() = %+v, %v; want unauthorized", st, err)
		}
	})
	t.Run("error", func(t *testing.T) {
		f := newFakeTelegram(t)
		f.on(&tg.UsersGetUsersRequest{}, rpcError(500, "INTERNAL"))
		ops, _ := newTestOps(f)
		if _, err := ops.AuthStatus(t.Context()); err == nil {
			t.Error("AuthStatus() = nil error on INTERNAL")
		}
	})
}

// TestLoginErrorMapping drives each login operation into Telegram errors
// built with tgerr and checks the typed service error.
func TestLoginErrorMapping(t *testing.T) {
	t.Parallel()
	type call func(ops *authOps, ctx context.Context) error
	sendCode := func(ops *authOps, ctx context.Context) error { _, err := ops.SendCode(ctx); return err }
	signIn := func(ops *authOps, ctx context.Context) error {
		_, err := ops.SignIn(ctx, service.NewCodeHandle(testCodeHash), testCode)
		return err
	}
	password := func(ops *authOps, ctx context.Context) error {
		_, err := ops.CheckPassword(ctx, testPassword)
		return err
	}

	tests := []struct {
		name   string
		req    bin.Encoder
		answer func(bin.Encoder) (bin.Encoder, error)
		call   call
		want   error
		wait   time.Duration
	}{
		{name: "invalid phone", req: &tg.AuthSendCodeRequest{}, answer: rpcError(400, "PHONE_NUMBER_INVALID"), call: sendCode, want: service.ErrInvalidPhone},
		{name: "banned phone", req: &tg.AuthSendCodeRequest{}, answer: rpcError(400, "PHONE_NUMBER_BANNED"), call: sendCode, want: service.ErrPhoneBanned},
		{name: "flood wait on send code", req: &tg.AuthSendCodeRequest{}, answer: rpcError(420, "FLOOD_WAIT_3600"), call: sendCode, wait: time.Hour},
		{name: "premium flood wait", req: &tg.AuthSendCodeRequest{}, answer: rpcError(420, "FLOOD_PREMIUM_WAIT_30"), call: sendCode, wait: 30 * time.Second},
		{name: "phone number flood", req: &tg.AuthSendCodeRequest{}, answer: rpcError(400, "PHONE_NUMBER_FLOOD"), call: sendCode, wait: 0},
		{name: "invalid code", req: &tg.AuthSignInRequest{}, answer: rpcError(400, "PHONE_CODE_INVALID"), call: signIn, want: service.ErrInvalidCode},
		{name: "empty code", req: &tg.AuthSignInRequest{}, answer: rpcError(400, "PHONE_CODE_EMPTY"), call: signIn, want: service.ErrInvalidCode},
		{name: "expired code", req: &tg.AuthSignInRequest{}, answer: rpcError(400, "PHONE_CODE_EXPIRED"), call: signIn, want: service.ErrCodeExpired},
		{name: "empty code hash", req: &tg.AuthSignInRequest{}, answer: rpcError(400, "PHONE_CODE_HASH_EMPTY"), call: signIn, want: service.ErrCodeExpired},
		{name: "password needed", req: &tg.AuthSignInRequest{}, answer: rpcError(401, "SESSION_PASSWORD_NEEDED"), call: signIn, want: service.ErrPasswordNeeded},
		{name: "sign up required (response)", req: &tg.AuthSignInRequest{}, answer: result(&tg.AuthAuthorizationSignUpRequired{}), call: signIn, want: service.ErrSignUpRequired},
		{name: "sign up required (error)", req: &tg.AuthSignInRequest{}, answer: rpcError(400, "PHONE_NUMBER_UNOCCUPIED"), call: signIn, want: service.ErrSignUpRequired},
		{name: "flood wait on sign in", req: &tg.AuthSignInRequest{}, answer: rpcError(420, "FLOOD_WAIT_120"), call: signIn, wait: 2 * time.Minute},
		{name: "invalid password", req: &tg.AuthCheckPasswordRequest{}, answer: rpcError(400, "PASSWORD_HASH_INVALID"), call: password, want: service.ErrInvalidPassword},
		{name: "password flood", req: &tg.AuthCheckPasswordRequest{}, answer: rpcError(400, "PHONE_PASSWORD_FLOOD"), call: password, wait: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeTelegram(t)
			f.on(&tg.AccountGetPasswordRequest{}, result(testAccountPassword(t)))
			f.on(tt.req, tt.answer)
			ops, _ := newTestOps(f)
			err := tt.call(ops, t.Context())
			if err == nil {
				t.Fatal("error = nil")
			}
			if tt.want != nil {
				if !errors.Is(err, tt.want) {
					t.Errorf("error = %v, want %v", err, tt.want)
				}
			} else {
				var flood *service.FloodWaitError
				if !errors.As(err, &flood) || flood.Wait != tt.wait {
					t.Errorf("error = %v, want FloodWaitError of %s", err, tt.wait)
				}
			}
			for _, secret := range []string{testPhone, "600112233", testCode, testCodeHash, testPassword, testAPIHash} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("error %q contains a secret", err)
				}
			}
		})
	}
}

func TestMapErrorKeepsOnlyTheRPCCodeAndType(t *testing.T) {
	internal := tgerr.New(500, "INTERNAL")
	internal.Message = "INTERNAL detail " + testPhone
	err := mapError("signing in", internal)
	var rpc *service.RPCError
	if !errors.As(err, &rpc) || rpc.Code != 500 || rpc.Type != "INTERNAL" {
		t.Errorf("mapError() = %v, want a service.RPCError 500 INTERNAL", err)
	}
	if errors.Is(err, internal) || strings.Contains(err.Error(), testPhone) {
		t.Errorf("mapError() = %v keeps gotd's error", err)
	}
	for _, sentinel := range []error{service.ErrInvalidCode, service.ErrCodeExpired, service.ErrInvalidPassword, service.ErrSignUpRequired} {
		if errors.Is(err, sentinel) {
			t.Errorf("INTERNAL mapped to %v", sentinel)
		}
	}
	if err := mapError("x", fmt.Errorf("wrapped: %w", context.Canceled)); !errors.Is(err, context.Canceled) {
		t.Errorf("mapError(canceled) = %v", err)
	}
	if err := mapError("x", auth.ErrPasswordInvalid); !errors.Is(err, service.ErrInvalidPassword) {
		t.Errorf("mapError(ErrPasswordInvalid) = %v", err)
	}
}

func TestSanitize(t *testing.T) {
	stored := &storageError{op: "storing", err: errors.New("instance lock lost")}
	tests := []struct {
		name  string
		err   error
		check func(error) bool
	}{
		{"nil", nil, func(e error) bool { return e == nil }},
		{"rpc", fmt.Errorf("rpc: %w", tgerr.New(400, "PHONE_CODE_INVALID")), func(e error) bool {
			var r *service.RPCError
			return errors.As(e, &r) && r.Type == "PHONE_CODE_INVALID" && r.Code == 400
		}},
		{"deadline", fmt.Errorf("dial %s: %w", testPhone, context.DeadlineExceeded), func(e error) bool {
			return errors.Is(e, context.DeadlineExceeded) && e.Error() == context.DeadlineExceeded.Error()
		}},
		{"other", fmt.Errorf("read tcp %s: %w", testPhone, io.ErrUnexpectedEOF), func(e error) bool {
			var c *service.ClientError
			return errors.As(e, &c) && c.Cause == "*errors.errorString"
		}},
		{"session storage is ours", fmt.Errorf("wrapped: %w", stored), func(e error) bool { return errors.Is(e, stored) && e.Error() == stored.Error() }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sanitize(tt.err)
			if !tt.check(got) {
				t.Errorf("sanitize() = %#v", got)
			}
			if got != nil && strings.Contains(got.Error(), testPhone) {
				t.Errorf("sanitize() = %v keeps the text", got)
			}
		})
	}
}

// testAccountPassword is account.password with gotd's test SRP parameters.
func testAccountPassword(t *testing.T) *tg.AccountPassword {
	t.Helper()
	decode := func(s string) []byte {
		b, err := hex.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	algo := &tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow{
		Salt1: decode("4D11FB6BEC38F9D2546BB0F61E4F1C99A1BC0DB8F0D5F35B1291B37B213123D7ED48F3C6794D495B"),
		Salt2: decode("A1B181AAFE88188680AE32860D60BB01"),
		G:     3,
		P: decode("C71CAEB9C6B1C9048E6C522F70F13F73980D40238E3E21C14934D037563D930F" +
			"48198A0AA7C14058229493D22530F4DBFA336F6E0AC925139543AED44CCE7C37" +
			"20FD51F69458705AC68CD4FE6B6B13ABDC9746512969328454F18FAF8C595F64" +
			"2477FE96BB2A941D5BCD1D4AC8CC49880708FA9B378E3C4F3A9060BEE67CF9A4" +
			"A4A695811051907E162753B56B0F6B410DBA74D8A84B2A14B3144E0EF1284754" +
			"FD17ED950D5965B4B9DD46582DB1178D169C6BC465B0D6FF9CA3928FEF5B9AE4" +
			"E418FC15E83EBEA0F87FA9FF5EED70050DED2849F47BF959D956850CE929851F" +
			"0D8115F635B105EE2E4E15D04B2454BF6F4FADF034B10403119CD8E3B92FCC5B"),
	}
	pwd := &tg.AccountPassword{
		HasPassword:   true,
		SRPID:         99,
		NewAlgo:       algo,
		NewSecureAlgo: &tg.SecurePasswordKdfAlgoPBKDF2HMACSHA512iter100000{},
	}
	pwd.SetCurrentAlgo(algo)
	return pwd
}
