package config_test

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/martinezsaweczko/telegram-download-golang/internal/config"
)

const (
	testPassword = "pa55-w0rd-SECRET"
	testDSN      = "app:" + testPassword + "@tcp(db.internal:3306)/telegram"
)

// newSessionKey returns a random key and its base64 encoding.
func newSessionKey(t *testing.T) (raw []byte, encoded string) {
	t.Helper()
	raw = make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return raw, base64.StdEncoding.EncodeToString(raw)
}

func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

func TestLoadMySQLDefaults(t *testing.T) {
	cfg, err := config.Load(nil, getenvFrom(requiredEnv(t)))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	checks := []struct {
		name string
		got  any
		want any
	}{
		{"dsn set", cfg.MySQL.DSN.IsSet(), true},
		{"max open conns", cfg.MySQL.MaxOpenConns, config.DefaultMySQLMaxOpenConns},
		{"max idle conns", cfg.MySQL.MaxIdleConns, config.DefaultMySQLMaxIdleConns},
		{"conn max lifetime", cfg.MySQL.ConnMaxLifetime, config.DefaultMySQLConnMaxLifetime},
		{"conn max idle time", cfg.MySQL.ConnMaxIdleTime, config.DefaultMySQLConnMaxIdleTime},
		{"connect timeout", cfg.MySQL.ConnectTimeout, config.DefaultMySQLConnectTimeout},
		{"migrate", cfg.MySQL.Migrate, true},
		{"session key set", cfg.Session.Key.IsSet(), true},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
}

func TestLoadMySQLAndSessionKeySources(t *testing.T) {
	keys := without(requiredEnv(t), "APP_MYSQL_DSN", "APP_SESSION_KEY")
	raw, encoded := newSessionKey(t)
	dsnFile := writeFile(t, "dsn", testDSN+"\n")
	keyFile := writeFile(t, "key", encoded+"\n")

	tests := []struct {
		name string
		args []string
		env  map[string]string
	}{
		{name: "values from env", env: map[string]string{"APP_MYSQL_DSN": testDSN, "APP_SESSION_KEY": encoded}},
		{name: "values from flags", args: []string{"-mysql-dsn", testDSN, "-session-key", encoded}},
		{name: "files from env", env: map[string]string{"APP_MYSQL_DSN_FILE": dsnFile, "APP_SESSION_KEY_FILE": keyFile}},
		{name: "files from flags", args: []string{"-mysql-dsn-file", dsnFile, "-session-key-file", keyFile}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := config.Load(tt.args, getenvFrom(withEnv(keys, tt.env)))
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if got := cfg.MySQL.DSN.Reveal(); got != testDSN {
				t.Errorf("DSN = %q, want %q (trailing newline trimmed)", got, testDSN)
			}
			if got := cfg.Session.Key.Bytes(); !bytes.Equal(got, raw) {
				t.Errorf("session key = %x, want %x", got, raw)
			}
		})
	}
}

func TestLoadMySQLSettingsFromEnvironment(t *testing.T) {
	_, encoded := newSessionKey(t)
	env := withEnv(requiredEnv(t), map[string]string{
		"APP_MYSQL_DSN":                testDSN,
		"APP_SESSION_KEY":              encoded,
		"APP_MYSQL_MAX_OPEN_CONNS":     "4",
		"APP_MYSQL_MAX_IDLE_CONNS":     "2",
		"APP_MYSQL_CONN_MAX_LIFETIME":  "10m",
		"APP_MYSQL_CONN_MAX_IDLE_TIME": "1m",
		"APP_MYSQL_CONNECT_TIMEOUT":    "3s",
		"APP_MYSQL_MIGRATE":            "false",
	})
	cfg, err := config.Load(nil, getenvFrom(env))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	m := cfg.MySQL
	if m.MaxOpenConns != 4 || m.MaxIdleConns != 2 || m.ConnMaxLifetime != 10*time.Minute ||
		m.ConnMaxIdleTime != time.Minute || m.ConnectTimeout != 3*time.Second || m.Migrate {
		t.Errorf("MySQL config = %+v", m)
	}
}

func TestLoadRejectsInvalidMySQLConfiguration(t *testing.T) {
	keys := without(requiredEnv(t), "APP_MYSQL_DSN", "APP_SESSION_KEY")
	_, encoded := newSessionKey(t)
	short := base64.StdEncoding.EncodeToString(make([]byte, 16))
	long := base64.StdEncoding.EncodeToString(make([]byte, 33))
	badBase64 := "not-base64!!" + testPassword
	dsnFile := writeFile(t, "dsn", testDSN)
	keyFile := writeFile(t, "key", encoded)
	emptyFile := writeFile(t, "empty", " \n")
	withKey := map[string]string{"APP_MYSQL_DSN": testDSN, "APP_SESSION_KEY": encoded}

	tests := []struct {
		name    string
		args    []string
		env     map[string]string
		wantErr string
	}{
		{name: "missing dsn", env: map[string]string{"APP_SESSION_KEY": encoded}, wantErr: "MySQL DSN is required"},
		{name: "missing session key", env: map[string]string{"APP_MYSQL_DSN": testDSN}, wantErr: "session key is required"},
		{name: "dsn value and file", env: map[string]string{"APP_MYSQL_DSN": testDSN, "APP_MYSQL_DSN_FILE": dsnFile, "APP_SESSION_KEY": encoded}, wantErr: "only one of -mysql-dsn and -mysql-dsn-file"},
		{name: "missing dsn file", env: map[string]string{"APP_MYSQL_DSN_FILE": "/does/not/exist", "APP_SESSION_KEY": encoded}, wantErr: "MySQL DSN file"},
		{name: "empty dsn file", env: map[string]string{"APP_MYSQL_DSN_FILE": emptyFile, "APP_SESSION_KEY": encoded}, wantErr: "MySQL DSN file is empty"},
		{name: "key value and file", env: map[string]string{"APP_MYSQL_DSN": testDSN, "APP_SESSION_KEY": encoded, "APP_SESSION_KEY_FILE": keyFile}, wantErr: "only one of -session-key and -session-key-file"},
		{name: "missing key file", env: map[string]string{"APP_MYSQL_DSN": testDSN, "APP_SESSION_KEY_FILE": "/does/not/exist"}, wantErr: "session key file"},
		{name: "empty key file", env: map[string]string{"APP_MYSQL_DSN": testDSN, "APP_SESSION_KEY_FILE": emptyFile}, wantErr: "session key file is empty"},
		{name: "key not base64", env: map[string]string{"APP_MYSQL_DSN": testDSN, "APP_SESSION_KEY": badBase64}, wantErr: "base64"},
		{name: "key too short", env: map[string]string{"APP_MYSQL_DSN": testDSN, "APP_SESSION_KEY": short}, wantErr: "exactly 32 bytes"},
		{name: "key too long", env: map[string]string{"APP_MYSQL_DSN": testDSN, "APP_SESSION_KEY": long}, wantErr: "exactly 32 bytes"},
		{name: "invalid key without dsn", env: map[string]string{"APP_SESSION_KEY": short}, wantErr: "exactly 32 bytes"},
		{name: "one open connection", args: []string{"-mysql-max-open-conns", "1"}, env: withKey, wantErr: "max open connections"},
		{name: "negative idle connections", args: []string{"-mysql-max-idle-conns", "-1"}, env: withKey, wantErr: "max idle connections"},
		{name: "idle above open", args: []string{"-mysql-max-open-conns", "3", "-mysql-max-idle-conns", "4"}, env: withKey, wantErr: "max idle connections"},
		{name: "negative lifetime", args: []string{"-mysql-conn-max-lifetime", "-1s"}, env: withKey, wantErr: "connection lifetime"},
		{name: "negative idle time", args: []string{"-mysql-conn-max-idle-time", "-1s"}, env: withKey, wantErr: "connection idle time"},
		{name: "zero connect timeout", args: []string{"-mysql-connect-timeout", "0s"}, env: withKey, wantErr: "connect timeout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := config.Load(tt.args, getenvFrom(withEnv(keys, tt.env)))
			if err == nil {
				t.Fatalf("Load() = %+v, want error containing %q", cfg, tt.wantErr)
			}
			msg := err.Error()
			if !strings.Contains(msg, tt.wantErr) {
				t.Errorf("Load() error = %q, want it to contain %q", msg, tt.wantErr)
			}
			for _, secret := range []string{testPassword, encoded} {
				if strings.Contains(msg, secret) {
					t.Errorf("Load() error %q leaks a secret", msg)
				}
			}
		})
	}
}

func TestSecretsAreRedacted(t *testing.T) {
	_, encoded := newSessionKey(t)
	cfg, err := config.Load(nil, getenvFrom(withEnv(requiredEnv(t), map[string]string{
		"APP_MYSQL_DSN":   testDSN,
		"APP_SESSION_KEY": encoded,
	})))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	var logged bytes.Buffer
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("cfg", "mysql", cfg.MySQL, "session", cfg.Session, "dsn", cfg.MySQL.DSN)
	var usage strings.Builder
	config.Usage(&usage)

	outputs := map[string]string{
		"%v":    fmt.Sprintf("%v", *cfg),
		"%+v":   fmt.Sprintf("%+v", *cfg),
		"%#v":   fmt.Sprintf("%#v", *cfg),
		"%s":    fmt.Sprintf("%s", cfg.MySQL.DSN),
		"%q":    fmt.Sprintf("%q", cfg.MySQL.DSN),
		"%x":    fmt.Sprintf("%x", cfg.Session.Key),
		"slog":  logged.String(),
		"usage": usage.String(),
	}
	key := cfg.Session.Key.Reveal()
	for name, out := range outputs {
		for _, secret := range []string{testPassword, encoded, key, fmt.Sprintf("%x", key)} {
			if strings.Contains(out, secret) {
				t.Errorf("%s output leaks a secret: %s", name, out)
			}
		}
	}
	if !strings.Contains(outputs["%v"], "[REDACTED]") {
		t.Errorf("%%v output = %s, want [REDACTED] markers", outputs["%v"])
	}
	for _, flagName := range []string{"-mysql-dsn", "APP_MYSQL_DSN_FILE", "-session-key", "APP_SESSION_KEY_FILE", "APP_MYSQL_MIGRATE"} {
		if !strings.Contains(usage.String(), flagName) {
			t.Errorf("Usage() does not mention %s", flagName)
		}
	}
}

func TestSecretZeroValue(t *testing.T) {
	var s config.Secret
	if s.IsSet() || s.Reveal() != "" || s.Bytes() != nil {
		t.Errorf("zero Secret = set %v reveal %q bytes %v", s.IsSet(), s.Reveal(), s.Bytes())
	}
	if got := s.String(); got != "" {
		t.Errorf("zero Secret String() = %q, want empty", got)
	}
}

func TestLoadLockAndTransportSettings(t *testing.T) {
	keys := requiredEnv(t)
	cfg, err := config.Load(nil, getenvFrom(keys))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.MySQL.LockCheckInterval != 2*time.Second || cfg.MySQL.LockCheckTimeout != 2*time.Second {
		t.Errorf("lock check = %v / %v, want 2s / 2s", cfg.MySQL.LockCheckInterval, cfg.MySQL.LockCheckTimeout)
	}
	if cfg.MySQL.AllowInsecureTransport {
		t.Error("insecure transport allowed by default")
	}

	cfg, err = config.Load([]string{"-mysql-lock-check-interval", "5s", "-mysql-lock-check-timeout", "1s", "-mysql-allow-insecure-transport"}, getenvFrom(keys))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.MySQL.LockCheckInterval != 5*time.Second || cfg.MySQL.LockCheckTimeout != time.Second || !cfg.MySQL.AllowInsecureTransport {
		t.Errorf("MySQL config = %+v", cfg.MySQL)
	}

	for _, args := range [][]string{{"-mysql-lock-check-interval", "0s"}, {"-mysql-lock-check-timeout", "-1s"}} {
		if _, err := config.Load(args, getenvFrom(keys)); err == nil || !strings.Contains(err.Error(), "lock check") {
			t.Errorf("Load(%v) error = %v, want a lock check error", args, err)
		}
	}
}

func TestLoadRejectsWeakOrOversizedSecrets(t *testing.T) {
	keys := without(requiredEnv(t), "APP_MYSQL_DSN", "APP_SESSION_KEY")
	zeros := base64.StdEncoding.EncodeToString(make([]byte, 32))
	repeated := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x41}, 32))
	big := writeFile(t, "big", strings.Repeat("x", 4097))
	_, encoded := newSessionKey(t)

	tests := []struct {
		name    string
		env     map[string]string
		wantErr string
	}{
		{name: "all-zero key", env: map[string]string{"APP_MYSQL_DSN": testDSN, "APP_SESSION_KEY": zeros}, wantErr: "random"},
		{name: "repeated-byte key", env: map[string]string{"APP_MYSQL_DSN": testDSN, "APP_SESSION_KEY": repeated}, wantErr: "random"},
		{name: "oversized key file", env: map[string]string{"APP_MYSQL_DSN": testDSN, "APP_SESSION_KEY_FILE": big}, wantErr: "larger than 4096 bytes"},
		{name: "oversized DSN file", env: map[string]string{"APP_MYSQL_DSN_FILE": big, "APP_SESSION_KEY": encoded}, wantErr: "larger than 4096 bytes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := config.Load(nil, getenvFrom(withEnv(keys, tt.env)))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Load() error = %v, want it to contain %q", err, tt.wantErr)
			}
			if strings.Contains(err.Error(), "xxxx") {
				t.Errorf("error %q quotes the file content", err)
			}
		})
	}
}

func TestLoadWarnsAboutReadableSecretFiles(t *testing.T) {
	keys := without(requiredEnv(t), "APP_MYSQL_DSN", "APP_SESSION_KEY")
	_, encoded := newSessionKey(t)
	dsnFile := writeFile(t, "dsn", testDSN)
	keyFile := writeFile(t, "key", encoded)

	cfg, err := config.Load(nil, getenvFrom(withEnv(keys, map[string]string{"APP_MYSQL_DSN_FILE": dsnFile, "APP_SESSION_KEY_FILE": keyFile})))
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if len(cfg.Warnings) != 0 {
		t.Errorf("Warnings = %v for 0600 files, want none", cfg.Warnings)
	}

	for _, f := range []string{dsnFile, keyFile} {
		if err := os.Chmod(f, 0o644); err != nil {
			t.Fatalf("chmod: %v", err)
		}
	}
	cfg, err = config.Load(nil, getenvFrom(withEnv(keys, map[string]string{"APP_MYSQL_DSN_FILE": dsnFile, "APP_SESSION_KEY_FILE": keyFile})))
	if err != nil {
		t.Fatalf("Load() with 0644 secret files error = %v, want success (Kubernetes mounts default to 0644)", err)
	}
	all := strings.Join(cfg.Warnings, "\n")
	if len(cfg.Warnings) != 2 || !strings.Contains(all, dsnFile) || !strings.Contains(all, keyFile) || !strings.Contains(all, "readable by group or others") {
		t.Errorf("Warnings = %v, want one per readable secret file naming it", cfg.Warnings)
	}
	if strings.Contains(all, testPassword) || strings.Contains(all, encoded) {
		t.Errorf("Warnings leak a secret: %v", cfg.Warnings)
	}
}
