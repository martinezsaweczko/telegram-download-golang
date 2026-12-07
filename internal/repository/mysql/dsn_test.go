package mysql

import (
	"errors"
	"strings"
	"testing"
	"time"
)

const secretPassword = "Sup3r-Secret-Pw"

func TestDriverConfigEnforcesSafeSettings(t *testing.T) {
	tests := []struct {
		name          string
		dsn           string
		wantCollation string
		wantTimeout   time.Duration
	}{
		{name: "plain", dsn: "app:" + secretPassword + "@tcp(db:3306)/tg?tls=true", wantCollation: DefaultCollation, wantTimeout: 7 * time.Second},
		{
			name:          "unsafe settings are overridden",
			dsn:           "app:" + secretPassword + "@tcp(db:3306)/tg?tls=true&parseTime=false&loc=Local&multiStatements=true&allowAllFiles=true&interpolateParams=true&allowCleartextPasswords=true&allowFallbackToPlaintext=true&charset=latin1&collation=latin1_swedish_ci&time_zone=%27Europe%2FParis%27&sql_mode=%27%27",
			wantCollation: DefaultCollation,
			wantTimeout:   7 * time.Second,
		},
		{name: "utf8mb4 collation is kept", dsn: "app:" + secretPassword + "@tcp(db:3306)/tg?tls=true&collation=utf8mb4_unicode_ci", wantCollation: "utf8mb4_unicode_ci", wantTimeout: 7 * time.Second},
		{name: "explicit dial timeout is kept", dsn: "app:" + secretPassword + "@tcp(db:3306)/tg?tls=true&timeout=2s", wantCollation: DefaultCollation, wantTimeout: 2 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := driverConfig(tt.dsn, 7*time.Second, false)
			if err != nil {
				t.Fatalf("driverConfig() error = %v", err)
			}
			if !cfg.ParseTime {
				t.Error("ParseTime = false, want true")
			}
			if cfg.Loc != time.UTC {
				t.Errorf("Loc = %v, want UTC", cfg.Loc)
			}
			if cfg.MultiStatements {
				t.Error("MultiStatements = true, want false")
			}
			if cfg.AllowAllFiles {
				t.Error("AllowAllFiles = true, want false")
			}
			if cfg.InterpolateParams {
				t.Error("InterpolateParams = true, want false (server-side placeholders)")
			}
			if cfg.AllowCleartextPasswords {
				t.Error("AllowCleartextPasswords = true, want false")
			}
			if cfg.AllowFallbackToPlaintext {
				t.Error("AllowFallbackToPlaintext = true, want false when TLS is required")
			}
			if cfg.Collation != tt.wantCollation {
				t.Errorf("Collation = %q, want %q", cfg.Collation, tt.wantCollation)
			}
			formatted := cfg.FormatDSN()
			if !strings.Contains(formatted, "charset=utf8mb4") {
				t.Errorf("DSN %q does not force charset utf8mb4", redactForTest(formatted))
			}
			if got := cfg.Params["time_zone"]; got != "'+00:00'" {
				t.Errorf("time_zone = %q, want '+00:00'", got)
			}
			if got := cfg.Params["sql_mode"]; got != sessionSQLMode {
				t.Errorf("sql_mode = %q, want %q", got, sessionSQLMode)
			}
			if cfg.Timeout != tt.wantTimeout {
				t.Errorf("Timeout = %v, want %v", cfg.Timeout, tt.wantTimeout)
			}
		})
	}
}

func TestDriverConfigTransportSecurity(t *testing.T) {
	const pw = "app:" + secretPassword
	tests := []struct {
		name          string
		dsn           string
		allowInsecure bool
		wantErr       bool
	}{
		{name: "unix socket without TLS", dsn: pw + "@unix(/run/mysqld/mysqld.sock)/tg"},
		{name: "default address is loopback", dsn: pw + "@/tg"},
		{name: "IPv4 loopback", dsn: pw + "@tcp(127.0.0.1:3306)/tg"},
		{name: "other IPv4 loopback", dsn: pw + "@tcp(127.5.5.5:3306)/tg"},
		{name: "IPv6 loopback", dsn: pw + "@tcp([::1]:3306)/tg"},
		{name: "localhost", dsn: pw + "@tcp(localhost:3306)/tg"},
		{name: "remote with tls=true", dsn: pw + "@tcp(db.internal:3306)/tg?tls=true"},
		{name: "remote with skip-verify", dsn: pw + "@tcp(db.internal:3306)/tg?tls=skip-verify"},
		{name: "remote without TLS", dsn: pw + "@tcp(db.internal:3306)/tg", wantErr: true},
		{name: "remote IP without TLS", dsn: pw + "@tcp(10.0.0.5:3306)/tg", wantErr: true},
		{name: "remote with tls=false", dsn: pw + "@tcp(db.internal:3306)/tg?tls=false", wantErr: true},
		{name: "remote with tls=preferred", dsn: pw + "@tcp(db.internal:3306)/tg?tls=preferred", wantErr: true},
		{name: "localhost-prefixed name is not loopback", dsn: pw + "@tcp(localhost.evil.example:3306)/tg", wantErr: true},
		{name: "remote without TLS, opted out", dsn: pw + "@tcp(db.internal:3306)/tg", allowInsecure: true},
		{name: "remote with tls=preferred, opted out", dsn: pw + "@tcp(db.internal:3306)/tg?tls=preferred", allowInsecure: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := driverConfig(tt.dsn, time.Second, tt.allowInsecure)
			if tt.wantErr {
				if !errors.Is(err, ErrInsecureTransport) {
					t.Fatalf("driverConfig() error = %v, want ErrInsecureTransport", err)
				}
				if !strings.Contains(err.Error(), "-mysql-allow-insecure-transport") || strings.Contains(err.Error(), secretPassword) {
					t.Errorf("error %q must name the opt-out flag and not leak the password", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("driverConfig() error = %v, want nil", err)
			}
		})
	}
}

func TestDriverConfigErrorsHideThePassword(t *testing.T) {
	tests := []struct {
		name string
		dsn  string
	}{
		{name: "missing slash", dsn: "app:" + secretPassword + "@tcp(db:3306)"},
		{name: "unterminated address", dsn: "app:" + secretPassword + "@tcp(db:3306/tg"},
		{name: "bad bool param", dsn: "app:" + secretPassword + "@tcp(db:3306)/tg?parseTime=" + secretPassword},
		{name: "empty", dsn: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := driverConfig(tt.dsn, time.Second, false)
			if !errors.Is(err, ErrInvalidDSN) {
				t.Fatalf("driverConfig() error = %v, want ErrInvalidDSN", err)
			}
			if strings.Contains(err.Error(), secretPassword) {
				t.Errorf("error %q leaks the password", err)
			}
		})
	}
}

func TestSummarizeDSN(t *testing.T) {
	tests := []struct {
		name string
		dsn  string
		want DSNSummary
	}{
		{name: "host and port", dsn: "app:" + secretPassword + "@tcp(db.internal:3307)/telegram", want: DSNSummary{Host: "db.internal", Port: "3307", Database: "telegram"}},
		{name: "default address", dsn: "app:" + secretPassword + "@/telegram", want: DSNSummary{Host: "127.0.0.1", Port: "3306", Database: "telegram"}},
		{name: "unix socket", dsn: "app:" + secretPassword + "@unix(/run/mysqld/mysqld.sock)/telegram", want: DSNSummary{Host: "/run/mysqld/mysqld.sock", Database: "telegram"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := SummarizeDSN(tt.dsn)
			if err != nil {
				t.Fatalf("SummarizeDSN() error = %v", err)
			}
			if got != tt.want {
				t.Errorf("SummarizeDSN() = %+v, want %+v", got, tt.want)
			}
		})
	}
	if _, err := SummarizeDSN("app:" + secretPassword + "@tcp(db"); !errors.Is(err, ErrInvalidDSN) || strings.Contains(err.Error(), secretPassword) {
		t.Errorf("SummarizeDSN(invalid) error = %v, want ErrInvalidDSN without the password", err)
	}
}

func redactForTest(s string) string { return strings.ReplaceAll(s, secretPassword, "***") }
