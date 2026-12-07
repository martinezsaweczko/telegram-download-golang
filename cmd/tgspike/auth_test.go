package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/gotd/td/tg"
)

func TestTerminalAuthRefusesSignUp(t *testing.T) {
	a := newTerminalAuth(testPhone, strings.NewReader(""), io.Discard, nil)
	if _, err := a.SignUp(context.Background()); !errors.Is(err, errNoSignUp) {
		t.Errorf("SignUp err = %v, want errNoSignUp", err)
	}
	if err := a.AcceptTermsOfService(context.Background(), tg.HelpTermsOfService{}); !errors.Is(err, errNoSignUp) {
		t.Errorf("AcceptTermsOfService err = %v, want errNoSignUp", err)
	}
}

func TestTerminalAuthPhoneIsMasked(t *testing.T) {
	var out strings.Builder
	a := newTerminalAuth(testPhone, strings.NewReader(""), &out, nil)
	got, err := a.Phone(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	assertEqual(t, got, testPhone)
	if strings.Contains(out.String(), "600111212") {
		t.Errorf("prompt leaks the phone: %q", out.String())
	}
}

func TestTerminalAuthCode(t *testing.T) {
	tests := []struct {
		name, input, want string
		wantErr           bool
	}{
		{name: "line", input: "12345\n", want: "12345"},
		{name: "spaces", input: "  12345 \r\n", want: "12345"},
		{name: "eof without newline", input: "12345", want: "12345"},
		{name: "empty line", input: "\n", wantErr: true},
		{name: "eof", input: "", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out strings.Builder
			a := newTerminalAuth(testPhone, strings.NewReader(tt.input), &out, nil)
			got, err := a.Code(context.Background(), &tg.AuthSentCode{Type: &tg.AuthSentCodeTypeApp{}})
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected an error")
				}
				if tt.input != "" && strings.Contains(err.Error(), strings.TrimSpace(tt.input)) && strings.TrimSpace(tt.input) != "" {
					t.Errorf("error leaks the code: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			assertEqual(t, got, tt.want)
			if strings.Contains(out.String(), tt.want) {
				t.Errorf("output echoes the code: %q", out.String())
			}
			assertEqual(t, a.used.String(), "phone code")
		})
	}
}

func TestTerminalAuthPassword(t *testing.T) {
	tests := []struct {
		name    string
		read    func(context.Context) (string, error)
		want    string
		wantErr error
	}{
		{name: "ok", read: func(context.Context) (string, error) { return "hunter2", nil }, want: "hunter2"},
		{name: "empty", read: func(context.Context) (string, error) { return "", nil }, wantErr: errors.New("empty")},
		{name: "no terminal", read: func(context.Context) (string, error) { return "", errNoTerminal }, wantErr: errNoTerminal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out strings.Builder
			a := newTerminalAuth(testPhone, strings.NewReader(""), &out, nil)
			a.readPw = tt.read
			got, err := a.Password(context.Background())
			if tt.wantErr != nil {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr.Error()) {
					t.Fatalf("err = %v, want containing %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			assertEqual(t, got, tt.want)
			if strings.Contains(out.String(), tt.want) {
				t.Errorf("output echoes the password: %q", out.String())
			}
			assertEqual(t, a.used.String(), "phone code + 2FA password")
		})
	}
}

func TestReadPasswordRequiresTerminal(t *testing.T) {
	a := newTerminalAuth(testPhone, strings.NewReader("secret\n"), io.Discard, nil)
	if _, err := a.readPasswordTerminal(context.Background()); !errors.Is(err, errNoTerminal) {
		t.Errorf("err = %v, want errNoTerminal", err)
	}
}

func TestReadLineCancelled(t *testing.T) {
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := readLine(ctx, bufio.NewReader(pr)); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

func TestLoginMethodString(t *testing.T) {
	assertEqual(t, loginMethod{}.String(), "none (session reused)")
	assertEqual(t, loginMethod{Code: true}.String(), "phone code")
	assertEqual(t, loginMethod{Code: true, Password: true}.String(), "phone code + 2FA password")
}

func TestTerminalAuthReportsSecrets(t *testing.T) {
	var got []string
	a := newTerminalAuth(testPhone, strings.NewReader("54321\n"), io.Discard, func(s string) { got = append(got, s) })
	a.readPw = func(context.Context) (string, error) { return "pa55word", nil }
	if _, err := a.Code(context.Background(), &tg.AuthSentCode{Type: &tg.AuthSentCodeTypeSMS{}}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Password(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "54321" || got[1] != "pa55word" {
		t.Errorf("onSecret got %q, want code and password", got)
	}
}
