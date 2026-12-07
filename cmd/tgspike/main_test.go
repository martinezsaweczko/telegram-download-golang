package main

import (
	"context"
	"strings"
	"testing"
)

// TestRunWithoutNetwork covers the exits that happen before any connection.
func TestRunWithoutNetwork(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		env        map[string]string
		wantCode   int
		wantStderr string
	}{
		{name: "help", args: []string{"-h"}, env: validEnv(), wantCode: 0, wantStderr: "Usage: tgspike"},
		{name: "missing channel", args: nil, env: validEnv(), wantCode: 2, wantStderr: "-channel is required"},
		{
			name:       "bad credentials",
			args:       []string{"-channel", "abcde"},
			env:        map[string]string{envAPIID: "x", envAPIHash: "not-a-hash-but-secret", envPhone: "600111212"},
			wantCode:   2,
			wantStderr: "TG_API_HASH must be 32 hexadecimal",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr strings.Builder
			code := run(context.Background(), tt.args, envFrom(tt.env), strings.NewReader(""), &stdout, &stderr)
			assertEqual(t, code, tt.wantCode)
			if !strings.Contains(stderr.String(), tt.wantStderr) {
				t.Errorf("stderr = %q, want containing %q", stderr.String(), tt.wantStderr)
			}
			all := stdout.String() + stderr.String()
			for _, v := range tt.env {
				if len(v) > 3 && strings.Contains(all, v) {
					t.Errorf("output leaks %q", v)
				}
			}
		})
	}
}

func TestSummaryPrint(t *testing.T) {
	var b strings.Builder
	(&summary{LoginMethod: "phone code", SessionReused: "no", ChannelProtected: "no", Listed: 3}).print(&b)
	for _, want := range []string{"Login method:      phone code", "Session reused:    no", "Documents listed:  3", "Download:          -", "Throughput:        -"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("summary missing %q:\n%s", want, b.String())
		}
	}
}
