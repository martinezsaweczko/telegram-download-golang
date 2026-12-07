package mysql

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

// closedPort returns a loopback port with nothing listening on it.
func closedPort(t *testing.T) int {
	t.Helper()
	var lc net.ListenConfig
	l, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	if err := l.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return port
}

func TestOpenErrorsHideThePassword(t *testing.T) {
	unreachable := "app:" + secretPassword + "@tcp(127.0.0.1:" + strconv.Itoa(closedPort(t)) + ")/tg"
	tests := []struct {
		name    string
		dsn     string
		wantIs  error
		wantMsg string
	}{
		{name: "invalid DSN", dsn: "app:" + secretPassword + "@tcp(db", wantIs: ErrInvalidDSN, wantMsg: "invalid MySQL DSN"},
		{name: "unreachable server", dsn: unreachable, wantMsg: "connecting to MySQL at 127.0.0.1:"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, err := Open(context.Background(), OpenConfig{
				DSN: tt.dsn, MaxOpenConns: 2, MaxIdleConns: 1, ConnectTimeout: 2 * time.Second,
			})
			if err == nil {
				_ = db.Close()
				t.Fatal("Open() error = nil, want an error")
			}
			if tt.wantIs != nil && !errors.Is(err, tt.wantIs) {
				t.Errorf("Open() error = %v, want %v", err, tt.wantIs)
			}
			if !strings.Contains(err.Error(), tt.wantMsg) {
				t.Errorf("Open() error = %q, want it to contain %q", err, tt.wantMsg)
			}
			if strings.Contains(err.Error(), secretPassword) {
				t.Errorf("Open() error %q leaks the password", err)
			}
		})
	}
}
