package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// MySQL defaults.
const (
	// DefaultMySQLMaxOpenConns caps the pool. The single-instance lock pins
	// one connection for the life of the process, so the minimum is 2.
	DefaultMySQLMaxOpenConns = 10
	// DefaultMySQLMaxIdleConns is the number of idle connections kept open.
	DefaultMySQLMaxIdleConns = 5
	// DefaultMySQLConnMaxLifetime recycles connections well before MySQL's
	// wait_timeout and typical proxy idle limits.
	DefaultMySQLConnMaxLifetime = 30 * time.Minute
	// DefaultMySQLConnMaxIdleTime closes connections idle for this long.
	DefaultMySQLConnMaxIdleTime = 5 * time.Minute
	// DefaultMySQLConnectTimeout bounds dialing and the startup ping.
	DefaultMySQLConnectTimeout = 10 * time.Second
	// DefaultMySQLMigrate runs pending migrations at startup.
	DefaultMySQLMigrate = true

	// DefaultMySQLLockCheckInterval is how often the single-instance lock is
	// re-confirmed. Loss is detected within about interval + timeout.
	DefaultMySQLLockCheckInterval = 2 * time.Second
	// DefaultMySQLLockCheckTimeout bounds one lock confirmation.
	DefaultMySQLLockCheckTimeout = 2 * time.Second

	// maxSecretFileSize caps a DSN or key file; anything larger is a mistake.
	maxSecretFileSize = 4096

	// minMySQLOpenConns leaves one connection besides the instance lock.
	minMySQLOpenConns = 2
)

// SessionKeySize is the length of the decoded session encryption key.
const SessionKeySize = 32

// MySQLConfig configures the MySQL connection pool. MySQL is optional for
// now: without a DSN it is disabled.
type MySQLConfig struct {
	// DSN is the go-sql-driver/mysql data source name. It contains the
	// password: never log it (it prints as [REDACTED]).
	DSN Secret
	// DSNFile is a file holding the DSN; it fills DSN at load time.
	DSNFile         string
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration
	// ConnectTimeout bounds dialing and the startup ping.
	ConnectTimeout time.Duration
	// Migrate runs pending schema migrations at startup.
	Migrate bool
	// AllowInsecureTransport permits plain-text TCP to a non-loopback host.
	AllowInsecureTransport bool
	// LockCheckInterval and LockCheckTimeout drive the single-instance lock
	// monitor.
	LockCheckInterval time.Duration
	LockCheckTimeout  time.Duration
}

// Enabled reports whether a DSN is configured.
func (m *MySQLConfig) Enabled() bool { return m.DSN.IsSet() }

// SessionConfig holds the key that encrypts the Telegram session at rest.
type SessionConfig struct {
	// Key is the decoded 32-byte key, or unset.
	Key Secret
	// KeyFile is a file holding the base64-encoded key.
	KeyFile string

	// encoded is the base64 value given with -session-key.
	encoded Secret
}

// resolve reads the DSN file, if any, and validates the pool settings. It
// returns warnings that do not stop the service.
func (m *MySQLConfig) resolve() (warnings []string, err error) {
	var errs []error
	switch {
	case m.DSN.IsSet() && m.DSNFile != "":
		errs = append(errs, errors.New("set only one of -mysql-dsn and -mysql-dsn-file"))
	case m.DSNFile != "":
		v, warning, err := readSecretFile(m.DSNFile, "MySQL DSN file")
		if err != nil {
			errs = append(errs, err)
		} else {
			m.DSN = NewSecret(v)
		}
		if warning != "" {
			warnings = append(warnings, warning)
		}
	}

	if m.MaxOpenConns < minMySQLOpenConns {
		errs = append(errs, fmt.Errorf("MySQL max open connections must be at least %d (the instance lock holds one)", minMySQLOpenConns))
	}
	if m.MaxIdleConns < 0 || m.MaxIdleConns > m.MaxOpenConns {
		errs = append(errs, errors.New("MySQL max idle connections must be between 0 and max open connections"))
	}
	if m.ConnMaxLifetime < 0 {
		errs = append(errs, errors.New("MySQL connection lifetime cannot be negative"))
	}
	if m.ConnMaxIdleTime < 0 {
		errs = append(errs, errors.New("MySQL connection idle time cannot be negative"))
	}
	if m.ConnectTimeout <= 0 {
		errs = append(errs, errors.New("MySQL connect timeout must be positive"))
	}
	if m.LockCheckInterval <= 0 || m.LockCheckTimeout <= 0 {
		errs = append(errs, errors.New("MySQL lock check interval and timeout must be positive"))
	}
	return warnings, errors.Join(errs...)
}

// resolve reads and decodes the session key. required is true when MySQL is
// enabled, since the session store cannot work without a key. It returns
// warnings that do not stop the service.
func (s *SessionConfig) resolve(required bool) (warnings []string, err error) {
	// fmt prints unexported fields without calling their methods, so the
	// encoded key must not stay in the struct once it has been read.
	given := s.encoded
	s.encoded = Secret{}

	var encoded string
	switch {
	case given.IsSet() && s.KeyFile != "":
		return nil, errors.New("set only one of -session-key and -session-key-file")
	case s.KeyFile != "":
		v, warning, err := readSecretFile(s.KeyFile, "session key file")
		if err != nil {
			return nil, err
		}
		if warning != "" {
			warnings = append(warnings, warning)
		}
		encoded = v
	default:
		encoded = strings.TrimSpace(given.Reveal())
	}

	if encoded == "" {
		if required {
			return warnings, errors.New("session key is required when MySQL is enabled: set -session-key-file or APP_SESSION_KEY_FILE (or -session-key / APP_SESSION_KEY)")
		}
		return warnings, nil
	}
	// The decoding error is dropped: it is generic, but nothing derived from
	// the key belongs in an error.
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return warnings, errors.New("session key must be standard base64 (for example the output of `openssl rand -base64 32`)")
	}
	if len(raw) != SessionKeySize {
		return warnings, fmt.Errorf("session key must decode to exactly %d bytes, got %d", SessionKeySize, len(raw))
	}
	if singleByteRepeated(raw) {
		return warnings, errors.New("session key must be random (it is one byte repeated, e.g. all zeros): generate one with `openssl rand -base64 32`")
	}
	s.Key = NewSecret(string(raw))
	return warnings, nil
}

// singleByteRepeated reports whether b is one byte value repeated, such as
// an all-zero placeholder key.
func singleByteRepeated(b []byte) bool {
	for _, c := range b[1:] {
		if c != b[0] {
			return false
		}
	}
	return true
}

// readSecretFile reads a file holding a secret, at most maxSecretFileSize
// bytes, and trims surrounding whitespace. A file readable by group or
// others is accepted, since Kubernetes secret mounts default to 0644, but
// yields a warning. Errors and warnings name the file, never its content.
func readSecretFile(path, what string) (value, warning string, err error) {
	f, err := os.Open(path) //nolint:gosec // the path comes from the operator's configuration
	if err != nil {
		return "", "", fmt.Errorf("reading %s: %w", what, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", "", fmt.Errorf("reading %s: %w", what, err)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxSecretFileSize+1))
	if err != nil {
		return "", "", fmt.Errorf("reading %s: %w", what, err)
	}
	if len(b) > maxSecretFileSize {
		return "", "", fmt.Errorf("%s is larger than %d bytes: %s", what, maxSecretFileSize, path)
	}
	v := strings.TrimSpace(string(b))
	if v == "" {
		return "", "", fmt.Errorf("%s is empty: %s", what, path)
	}
	if perm := info.Mode().Perm(); perm&0o044 != 0 {
		warning = fmt.Sprintf("%s %s is readable by group or others (mode %04o); restrict it to the service user (0400 or 0600)", what, path, perm)
	}
	return v, warning, nil
}
