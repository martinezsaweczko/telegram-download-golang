package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"testing"
)

const (
	testHash  = "0123456789abcdef0123456789abcdef"
	testPhone = "+34600111212"
)

func envFrom(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func validEnv() map[string]string {
	return map[string]string{envAPIID: "12345", envAPIHash: testHash, envPhone: testPhone}
}

func TestParseConfig(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		env     map[string]string
		wantErr string // substring; empty means success
		check   func(t *testing.T, c config)
	}{
		{
			name: "defaults",
			args: []string{"-channel", "@SomeChannel"},
			env:  validEnv(),
			check: func(t *testing.T, c config) {
				if c.Channel != "SomeChannel" || c.Limit != defaultLimit || c.MIME != defaultMIME ||
					c.Download != 0 || c.Out != defaultOut || c.Session != defaultSession || c.Threads != defaultThreads {
					t.Errorf("unexpected defaults: %+v", c)
				}
				if c.APIID != 12345 || string(c.APIHash) != testHash || string(c.Phone) != testPhone {
					t.Errorf("credentials not read")
				}
			},
		},
		{
			name: "all flags",
			args: []string{"-channel", "https://t.me/some_channel/42", "-limit", "5", "-mime", " Application/PDF ", "-download", "42", "-out", "x", "-session", "s/a.session", "-threads", "4"},
			env:  validEnv(),
			check: func(t *testing.T, c config) {
				if c.Channel != "some_channel" || c.Limit != 5 || c.MIME != "application/pdf" || c.Download != 42 || c.Threads != 4 {
					t.Errorf("unexpected config: %+v", c)
				}
			},
		},
		{
			name:  "empty mime means all",
			args:  []string{"-channel", "abcde", "-mime", ""},
			env:   validEnv(),
			check: func(t *testing.T, c config) { assertEqual(t, c.MIME, "") },
		},
		{name: "missing channel", args: nil, env: validEnv(), wantErr: "-channel is required"},
		{name: "threads too high", args: []string{"-channel", "abcde", "-threads", "5"}, env: validEnv(), wantErr: "-threads must be between 1 and 4"},
		{name: "threads zero", args: []string{"-channel", "abcde", "-threads", "0"}, env: validEnv(), wantErr: "-threads"},
		{name: "limit zero", args: []string{"-channel", "abcde", "-limit", "0"}, env: validEnv(), wantErr: "-limit"},
		{name: "negative download", args: []string{"-channel", "abcde", "-download", "-1"}, env: validEnv(), wantErr: "-download"},
		{name: "empty out", args: []string{"-channel", "abcde", "-out", " "}, env: validEnv(), wantErr: "-out"},
		{name: "empty session", args: []string{"-channel", "abcde", "-session", ""}, env: validEnv(), wantErr: "-session"},
		{name: "unknown flag", args: []string{"-nope"}, env: validEnv(), wantErr: "flag provided but not defined"},
		{name: "extra args", args: []string{"-channel", "abcde", "extra"}, env: validEnv(), wantErr: "unexpected arguments"},
		{name: "no env", args: []string{"-channel", "abcde"}, env: map[string]string{}, wantErr: "TG_API_ID is not set"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := parseConfig(tt.args, envFrom(tt.env), io.Discard)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				if !errors.Is(err, errUsage) {
					t.Errorf("err is not errUsage: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			tt.check(t, c)
		})
	}
}

func TestParseConfigHelp(t *testing.T) {
	_, err := parseConfig([]string{"-h"}, envFrom(nil), io.Discard)
	if !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("err = %v, want flag.ErrHelp", err)
	}
}

func TestReadCredentials(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		wantErr []string
	}{
		{name: "valid", env: validEnv()},
		{name: "phone with spaces", env: map[string]string{envAPIID: "1", envAPIHash: testHash, envPhone: "+34 600 11 12 12"}},
		{name: "all missing", env: map[string]string{}, wantErr: []string{"TG_API_ID is not set", "TG_API_HASH is not set", "TG_PHONE is not set"}},
		{name: "blank values", env: map[string]string{envAPIID: " ", envAPIHash: "", envPhone: ""}, wantErr: []string{"TG_API_ID is not set"}},
		{name: "api id not a number", env: map[string]string{envAPIID: "12a", envAPIHash: testHash, envPhone: testPhone}, wantErr: []string{"TG_API_ID must be a positive integer"}},
		{name: "api id negative", env: map[string]string{envAPIID: "-3", envAPIHash: testHash, envPhone: testPhone}, wantErr: []string{"TG_API_ID must be a positive integer"}},
		{name: "hash too short", env: map[string]string{envAPIID: "1", envAPIHash: "deadbeef", envPhone: testPhone}, wantErr: []string{"TG_API_HASH must be 32 hexadecimal"}},
		{name: "hash not hex", env: map[string]string{envAPIID: "1", envAPIHash: strings.Repeat("z", 32), envPhone: testPhone}, wantErr: []string{"TG_API_HASH must be 32 hexadecimal"}},
		{name: "phone without plus", env: map[string]string{envAPIID: "1", envAPIHash: testHash, envPhone: "34600111212"}, wantErr: []string{"TG_PHONE must be in international format"}},
		{name: "phone with letters", env: map[string]string{envAPIID: "1", envAPIHash: testHash, envPhone: "+34abc11212"}, wantErr: []string{"TG_PHONE"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, _, err := readCredentials(envFrom(tt.env))
			if len(tt.wantErr) == 0 {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected an error")
			}
			for _, w := range tt.wantErr {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("err = %q, want containing %q", err, w)
				}
			}
			for k, v := range tt.env {
				if len(strings.TrimSpace(v)) > 2 && strings.Contains(err.Error(), v) {
					t.Errorf("error leaks the value of %s: %q", k, err)
				}
			}
		})
	}
}

func TestSecretIsRedacted(t *testing.T) {
	c := config{APIHash: secret(testHash), Phone: secret(testPhone)}
	for _, format := range []string{"%v", "%+v", "%#v", "%s"} {
		got := fmt.Sprintf(format, c)
		if strings.Contains(got, testHash) || strings.Contains(got, testPhone) {
			t.Errorf("%s leaks a secret: %s", format, got)
		}
	}
}

func TestMaskPhone(t *testing.T) {
	tests := []struct{ in, want string }{
		{"+34600111212", "+34*******12"},
		{"+34 600 11 12 12", "+34*******12"},
		{"+3460011112", "+34******12"},
		{"+1234567", "+12***67"},
		{"+123", "[redacted]"},
		{"34600111212", "[redacted]"},
		{"", "[redacted]"},
		{"+34abc", "[redacted]"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			assertEqual(t, maskPhone(tt.in), tt.want)
		})
	}
}

func TestParseChannel(t *testing.T) {
	tests := []struct {
		in, want string
		wantErr  bool
	}{
		{in: "@durov", want: "durov"},
		{in: "durov", want: "durov"},
		{in: "  @Some_Chan1  ", want: "Some_Chan1"},
		{in: "https://t.me/durov", want: "durov"},
		{in: "http://t.me/durov/", want: "durov"},
		{in: "t.me/durov", want: "durov"},
		{in: "HTTPS://T.ME/durov", want: "durov"},
		{in: "https://telegram.me/durov", want: "durov"},
		{in: "https://t.me/durov/123", want: "durov"},
		{in: "https://t.me/durov?start=x", want: "durov"},
		{in: "", wantErr: true},
		{in: "@", wantErr: true},
		{in: "abc", wantErr: true},
		{in: "1abcde", wantErr: true},
		{in: "abc-def", wantErr: true},
		{in: strings.Repeat("a", 33), wantErr: true},
		{in: "https://t.me/+AbCdEf123", wantErr: true},
		{in: "https://t.me/joinchat/AbCdEf", wantErr: true},
		{in: "https://t.me/c/123456/7", wantErr: true},
		{in: "https://t.me/durov/abc", wantErr: true},
		{in: "https://t.me/durov/1/2", wantErr: true},
		{in: "https://example.com/durov", wantErr: true},
		{in: "@../../etc", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := parseChannel(tt.in)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parseChannel(%q) = %q, want error", tt.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			assertEqual(t, got, tt.want)
		})
	}
}

func assertEqual[T comparable](t *testing.T, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("got %v, want %v", got, want)
	}
}
