package mysql

import (
	"context"
	"errors"
	"fmt"
	"testing"

	gomysql "github.com/go-sql-driver/mysql"
)

func TestRetryTransient(t *testing.T) {
	deadlock := &gomysql.MySQLError{Number: 1213, Message: "Deadlock found"}
	lockWait := &gomysql.MySQLError{Number: 1205, Message: "Lock wait timeout exceeded"}
	other := &gomysql.MySQLError{Number: 1062, Message: "Duplicate entry"}

	tests := []struct {
		name      string
		results   []error
		wantCalls int
		wantErr   error
	}{
		{name: "success", results: []error{nil}, wantCalls: 1},
		{name: "deadlock then success", results: []error{deadlock, nil}, wantCalls: 2},
		{name: "wrapped lock wait then success", results: []error{fmt.Errorf("x: %w", lockWait), nil}, wantCalls: 2},
		{name: "gives up after max attempts", results: []error{deadlock, deadlock, deadlock, deadlock}, wantCalls: maxTxAttempts, wantErr: deadlock},
		{name: "other error not retried", results: []error{other, nil}, wantCalls: 1, wantErr: other},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			err := retryTransient(context.Background(), func() error {
				err := tt.results[calls]
				calls++
				return err
			})
			if calls != tt.wantCalls {
				t.Errorf("calls = %d, want %d", calls, tt.wantCalls)
			}
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestRetryTransientStopsOnCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	err := retryTransient(ctx, func() error {
		calls++
		cancel()
		return &gomysql.MySQLError{Number: 1213}
	})
	if calls != 1 || !errors.Is(err, context.Canceled) {
		t.Errorf("calls = %d, error = %v; want 1 call and context.Canceled", calls, err)
	}
}
