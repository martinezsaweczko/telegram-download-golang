package mysql

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
)

// DefaultCollation is used when the DSN does not name a utf8mb4 collation.
const DefaultCollation = "utf8mb4_0900_ai_ci"

// sessionSQLMode is set on every connection, whatever the server default:
// strict mode turns silent truncation and invalid ENUM values into errors.
const sessionSQLMode = "'ONLY_FULL_GROUP_BY,STRICT_TRANS_TABLES,STRICT_ALL_TABLES,NO_ZERO_IN_DATE,NO_ZERO_DATE,ERROR_FOR_DIVISION_BY_ZERO,NO_ENGINE_SUBSTITUTION'"

// ErrInsecureTransport reports a TCP connection to a non-loopback host
// without TLS: the password and every query would cross the network in
// clear text.
var ErrInsecureTransport = errors.New("MySQL connection to a non-loopback host must use TLS: add tls=true to the DSN (or register a custom CA), or set -mysql-allow-insecure-transport to accept plain text")

// ErrInvalidDSN reports a DSN that cannot be parsed. The wrapping error
// never contains the password.
var ErrInvalidDSN = errors.New("invalid MySQL DSN")

// DSNSummary is the part of a DSN that is safe to log.
type DSNSummary struct {
	Host     string
	Port     string
	Database string
}

// SummarizeDSN returns the host, port and database of dsn, for logging.
func SummarizeDSN(dsn string) (DSNSummary, error) {
	cfg, err := parseDSN(dsn)
	if err != nil {
		return DSNSummary{}, err
	}
	s := DSNSummary{Host: cfg.Addr, Database: cfg.DBName}
	if cfg.Net != "unix" {
		if host, port, err := net.SplitHostPort(cfg.Addr); err == nil {
			s.Host, s.Port = host, port
		}
	}
	return s, nil
}

// driverConfig parses dsn and enforces the settings the repositories rely
// on, overriding whatever the DSN says:
//
//   - parseTime=true and loc=UTC, so DATETIME columns scan into UTC time.Time;
//   - time_zone='+00:00', so CURRENT_TIMESTAMP and NOW() are UTC too;
//   - charset utf8mb4 with a utf8mb4 collation (the DSN's, if it is one);
//   - multiStatements=false, so a single query cannot smuggle a second one;
//   - allowAllFiles=false, so LOAD DATA LOCAL INFILE cannot read local files;
//   - interpolateParams=false, so placeholders are bound by the server and
//     never escaped client-side;
//   - allowCleartextPasswords=false, so the password is never sent in clear;
//   - a strict sql_mode.
//
// It also refuses plain-text TCP to a non-loopback host (ErrInsecureTransport)
// unless allowInsecure is set; see checkTransport.
//
// connectTimeout becomes the dial timeout unless the DSN sets one.
func driverConfig(dsn string, connectTimeout time.Duration, allowInsecure bool) (*gomysql.Config, error) {
	cfg, err := parseDSN(dsn)
	if err != nil {
		return nil, err
	}
	if err := checkTransport(cfg, allowInsecure); err != nil {
		return nil, err
	}
	collation := cfg.Collation
	if !strings.HasPrefix(collation, "utf8mb4_") {
		collation = DefaultCollation
	}
	if err := cfg.Apply(gomysql.Charset("utf8mb4", collation)); err != nil {
		return nil, fmt.Errorf("%w: setting charset: %w", ErrInvalidDSN, err)
	}
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	cfg.MultiStatements = false
	cfg.AllowAllFiles = false
	cfg.InterpolateParams = false
	cfg.AllowCleartextPasswords = false
	if cfg.Params == nil {
		cfg.Params = map[string]string{}
	}
	cfg.Params["time_zone"] = "'+00:00'"
	cfg.Params["sql_mode"] = sessionSQLMode
	if cfg.Timeout == 0 {
		cfg.Timeout = connectTimeout
	}
	return cfg, nil
}

// checkTransport allows Unix sockets and loopback TCP without TLS; any
// other TCP address needs TLS that cannot fall back to plain text, unless
// allowInsecure is set. tls=true (system roots, hostname verified) is the
// recommended setting; tls=skip-verify encrypts but accepts any certificate.
func checkTransport(cfg *gomysql.Config, allowInsecure bool) error {
	if allowInsecure {
		return nil
	}
	if cfg.Net == "unix" || isLoopback(cfg.Addr) {
		return nil
	}
	switch cfg.TLSConfig {
	case "", "false", "preferred":
		// preferred falls back to plain text when the server lacks TLS.
		return ErrInsecureTransport
	}
	cfg.AllowFallbackToPlaintext = false
	return nil
}

// isLoopback reports whether addr (host:port) names the loopback interface.
// Host names other than localhost are not resolved, so they need TLS.
func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// parseDSN wraps mysql.ParseDSN so that its error never echoes the password.
func parseDSN(dsn string) (*gomysql.Config, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, fmt.Errorf("%w: empty", ErrInvalidDSN)
	}
	cfg, err := gomysql.ParseDSN(dsn)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidDSN, scrubPassword(err.Error(), dsn))
	}
	return cfg, nil
}

// scrubPassword removes from msg anything that could be the password in dsn:
// the text between the first ':' and the last '@' of the user info. The
// driver's parse errors do not quote it today; this guards against a future
// driver that does, and against a password pasted into a parameter.
func scrubPassword(msg, dsn string) string {
	at := strings.LastIndex(dsn, "@")
	if at < 0 {
		return msg
	}
	userinfo := dsn[:at]
	colon := strings.Index(userinfo, ":")
	if colon < 0 || colon == len(userinfo)-1 {
		return msg
	}
	return strings.ReplaceAll(msg, userinfo[colon+1:], "[REDACTED]")
}
