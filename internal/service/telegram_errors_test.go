package service_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/martinezsaweczko/telegram-download-golang/internal/service"
)

func TestLogErrorKeepsOnlyStructuredFacts(t *testing.T) {
	const secret = "+34600112233 code 12345"
	tests := []struct {
		name string
		err  error
		want []string
	}{
		{
			name: "rpc error",
			err:  fmt.Errorf("signing in (%s): %w: %w", secret, service.ErrInvalidCode, &service.RPCError{Code: 400, Type: "PHONE_CODE_INVALID"}),
			want: []string{"error.kind=", "error.rpc_code=400", "error.rpc_type=PHONE_CODE_INVALID"},
		},
		{
			name: "flood wait",
			err:  fmt.Errorf("%s: %w", secret, &service.FloodWaitError{Wait: time.Hour}),
			want: []string{"error.flood_wait=1h0m0s"},
		},
		{
			name: "client error",
			err:  fmt.Errorf("%s: %w", secret, &service.ClientError{Cause: "*net.OpError"}),
			want: []string{"error.client_error=*net.OpError"},
		},
		{
			name: "context",
			err:  fmt.Errorf("%s: %w", secret, context.DeadlineExceeded),
			want: []string{"error.context=deadline_exceeded"},
		},
		{
			name: "anything else: only the type",
			err:  fmt.Errorf("%s: %w", secret, errors.New(secret)),
			want: []string{"error.type=*errors.errorString"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var b strings.Builder
			slog.New(slog.NewTextHandler(&b, nil)).Info("x", service.LogError(tt.err))
			out := b.String()
			for _, w := range tt.want {
				if !strings.Contains(out, w) {
					t.Errorf("log %q lacks %q", out, w)
				}
			}
			if strings.Contains(out, "34600") || strings.Contains(out, "12345") {
				t.Errorf("log leaks the wrapped text: %q", out)
			}
		})
	}
}
