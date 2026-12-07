package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
)

// OpenConfig configures Open.
type OpenConfig struct {
	// DSN is the go-sql-driver/mysql DSN. Settings the repositories rely on
	// are enforced on top of it (see driverConfig).
	DSN             string
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration
	// ConnectTimeout bounds the dial (unless the DSN sets timeout=) and the
	// startup ping.
	ConnectTimeout time.Duration
	// AllowInsecureTransport permits plain-text TCP to a non-loopback host.
	AllowInsecureTransport bool
	// Log receives the driver's own messages. Nil keeps the driver default
	// (standard error).
	Log *slog.Logger
}

// Open opens a connection pool, applies the pool limits and pings the server
// within ConnectTimeout. Its errors never contain the password.
func Open(ctx context.Context, cfg OpenConfig) (*sql.DB, error) {
	dcfg, err := driverConfig(cfg.DSN, cfg.ConnectTimeout, cfg.AllowInsecureTransport)
	if err != nil {
		return nil, err
	}
	if cfg.Log != nil {
		dcfg.Logger = driverLogger{log: cfg.Log}
	}
	connector, err := gomysql.NewConnector(dcfg)
	if err != nil {
		return nil, fmt.Errorf("creating MySQL connector for %s: %w", dcfg.Addr, err)
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(cfg.MaxOpenConns)
	db.SetMaxIdleConns(cfg.MaxIdleConns)
	db.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	db.SetConnMaxIdleTime(cfg.ConnMaxIdleTime)

	pingCtx, cancel := context.WithTimeout(ctx, cfg.ConnectTimeout)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		// Driver errors name the user and host, never the password.
		return nil, fmt.Errorf("connecting to MySQL at %s/%s: %w", dcfg.Addr, dcfg.DBName, err)
	}
	return db, nil
}

// driverLogger routes go-sql-driver/mysql messages to slog.
type driverLogger struct{ log *slog.Logger }

func (l driverLogger) Print(v ...any) {
	l.log.Warn("MySQL driver", "message", fmt.Sprint(v...))
}
