package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
	"golang.org/x/term"
)

// errNoSignUp is returned when Telegram asks to create an account: the spike
// only signs in to an existing one.
var errNoSignUp = errors.New("this phone number has no Telegram account; tgspike never creates accounts")

// errNoTerminal is returned when a 2FA password is needed but stdin is not a
// terminal, so the password could not be read without echo.
var errNoTerminal = errors.New("a 2FA password is required but stdin is not a terminal")

// terminalAuth implements auth.UserAuthenticator with terminal prompts. The
// code and the password are never printed or put into errors.
type terminalAuth struct {
	phone  string
	in     *bufio.Reader
	stdin  io.Reader
	out    io.Writer
	used   loginMethod
	readPw func(ctx context.Context) (string, error)
	// onSecret receives the code and the password once read, so they can be
	// redacted from any later output.
	onSecret func(string)
}

// loginMethod records which prompts a login needed.
type loginMethod struct {
	Code     bool
	Password bool
}

func (m loginMethod) String() string {
	switch {
	case m.Password:
		return "phone code + 2FA password"
	case m.Code:
		return "phone code"
	default:
		return "none (session reused)"
	}
}

var _ auth.UserAuthenticator = (*terminalAuth)(nil)

func newTerminalAuth(phone string, stdin io.Reader, out io.Writer, onSecret func(string)) *terminalAuth {
	if onSecret == nil {
		onSecret = func(string) {}
	}
	a := &terminalAuth{phone: phone, in: bufio.NewReader(stdin), stdin: stdin, out: out, onSecret: onSecret}
	a.readPw = a.readPasswordTerminal
	return a
}

// Phone implements auth.UserAuthenticator.
func (a *terminalAuth) Phone(context.Context) (string, error) {
	_, _ = fmt.Fprintf(a.out, "Requesting a login code for %s\n", maskPhone(a.phone))
	return a.phone, nil
}

// Code implements auth.CodeAuthenticator. The code is read as a line from
// stdin.
func (a *terminalAuth) Code(ctx context.Context, sent *tg.AuthSentCode) (string, error) {
	a.used.Code = true
	via := "Telegram"
	if sent != nil {
		via = sentCodeVia(sent.Type)
	}
	_, _ = fmt.Fprintf(a.out, "Enter the login code sent via %s: ", via)
	line, err := readLine(ctx, a.in)
	if err != nil {
		return "", fmt.Errorf("reading login code: %w", err)
	}
	code := strings.TrimSpace(line)
	if code == "" {
		return "", errors.New("empty login code")
	}
	a.onSecret(code)
	return code, nil
}

// Password implements auth.UserAuthenticator. It is only called when the
// account has 2FA enabled.
func (a *terminalAuth) Password(ctx context.Context) (string, error) {
	a.used.Password = true
	_, _ = fmt.Fprint(a.out, "Enter the 2FA password (not echoed): ")
	pw, err := a.readPw(ctx)
	_, _ = fmt.Fprintln(a.out)
	if err != nil {
		return "", fmt.Errorf("reading 2FA password: %w", err)
	}
	if pw == "" {
		return "", errors.New("empty 2FA password")
	}
	a.onSecret(pw)
	return pw, nil
}

// AcceptTermsOfService implements auth.UserAuthenticator. It is only reached
// on sign-up, which the spike refuses.
func (a *terminalAuth) AcceptTermsOfService(context.Context, tg.HelpTermsOfService) error {
	return errNoSignUp
}

// SignUp implements auth.UserAuthenticator and always refuses.
func (a *terminalAuth) SignUp(context.Context) (auth.UserInfo, error) {
	return auth.UserInfo{}, errNoSignUp
}

// readPasswordTerminal reads a password without echo. On cancellation it
// restores the terminal state, so Ctrl-C never leaves echo disabled.
func (a *terminalAuth) readPasswordTerminal(ctx context.Context) (string, error) {
	f, ok := a.stdin.(*os.File)
	if !ok || !term.IsTerminal(int(f.Fd())) { //nolint:gosec // Fd fits in int on supported platforms.
		return "", errNoTerminal
	}
	fd := int(f.Fd()) //nolint:gosec // Fd fits in int on supported platforms.
	state, err := term.GetState(fd)
	if err != nil {
		return "", fmt.Errorf("getting terminal state: %w", err)
	}
	type result struct {
		pw  []byte
		err error
	}
	ch := make(chan result, 1)
	go func() {
		pw, err := term.ReadPassword(fd)
		ch <- result{pw, err}
	}()
	select {
	case <-ctx.Done():
		_ = term.Restore(fd, state)
		return "", ctx.Err()
	case r := <-ch:
		if r.err != nil {
			return "", fmt.Errorf("reading from terminal: %w", r.err)
		}
		return string(r.pw), nil
	}
}

// readLine reads one line and gives up when ctx is cancelled. The reading
// goroutine is abandoned on cancellation; the process exits soon after.
func readLine(ctx context.Context, r *bufio.Reader) (string, error) {
	type result struct {
		line string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		line, err := r.ReadString('\n')
		ch <- result{line, err}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case res := <-ch:
		if res.err != nil && (!errors.Is(res.err, io.EOF) || res.line == "") {
			return "", res.err
		}
		return res.line, nil
	}
}

// sentCodeVia describes where Telegram sent the code.
func sentCodeVia(t tg.AuthSentCodeTypeClass) string {
	switch t.(type) {
	case *tg.AuthSentCodeTypeApp:
		return "the Telegram app"
	case *tg.AuthSentCodeTypeSMS:
		return "SMS"
	case *tg.AuthSentCodeTypeCall, *tg.AuthSentCodeTypeFlashCall, *tg.AuthSentCodeTypeMissedCall:
		return "phone call"
	case *tg.AuthSentCodeTypeEmailCode:
		return "email"
	default:
		return fmt.Sprintf("Telegram (%T)", t)
	}
}
