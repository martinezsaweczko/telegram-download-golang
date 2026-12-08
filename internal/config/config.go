// Package config loads the application configuration from command-line flags
// and APP_-prefixed environment variables.
//
// Every flag has a matching environment variable: the flag name upper-cased,
// with dashes replaced by underscores and the APP_ prefix added (for example
// -jwt-token-ttl is APP_JWT_TOKEN_TTL). Precedence is flag > environment >
// default. A variable that is set but empty is honoured, so APP_METRICS_PATH=
// disables metrics; an empty value for a numeric, duration or boolean setting
// is rejected as invalid. Unset the variable to keep the default.
package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
)

// EnvPrefix is prepended to every environment variable name.
const EnvPrefix = "APP_"

// Config is the complete application configuration.
type Config struct {
	Server        ServerConfig
	Log           LogConfig
	Observability ObservabilityConfig
	Auth          AuthConfig
	JWT           JWTConfig
	MySQL         MySQLConfig
	Session       SessionConfig
	Telegram      TelegramConfig
	Storage       StorageConfig
	Download      DownloadConfig
	Backfill      BackfillConfig
	Watch         WatchConfig
	Channels      ChannelsConfig

	// Warnings lists problems that do not stop the service, such as a
	// secret file readable by others. The caller logs them. They never
	// contain secret values.
	Warnings []string
}

// ConfigError aggregates every validation error found while loading.
type ConfigError struct {
	Message        string
	AppendedErrors []error
}

// Error implements the error interface for ConfigError
// It formats all validation errors into a single error message
func (ce *ConfigError) Error() string {
	if len(ce.AppendedErrors) == 0 {
		return ce.Message
	}

	var errMessages []string
	for _, err := range ce.AppendedErrors {
		errMessages = append(errMessages, err.Error())
	}

	return fmt.Sprintf("%s:\n  - %s", ce.Message, strings.Join(errMessages, "\n  - "))
}

// Unwrap exposes the individual validation errors to errors.Is and errors.As.
func (ce *ConfigError) Unwrap() []error {
	return ce.AppendedErrors
}

// secretFlags lists flags whose values must never appear in errors or output.
var secretFlags = map[string]bool{
	"mysql-dsn":         true,
	"session-key":       true,
	"telegram-api-hash": true,
	"telegram-phone":    true,
}

// EnvName returns the environment variable that sets the given flag.
func EnvName(flagName string) string {
	return EnvPrefix + strings.ToUpper(strings.ReplaceAll(flagName, "-", "_"))
}

// newFlagSet declares every setting, with its default, bound to cfg.
func newFlagSet(cfg *Config) *flag.FlagSet {
	fs := flag.NewFlagSet("api", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	// HTTP server
	fs.StringVar(&cfg.Server.Address, "address", DefaultAddress, "HTTP listen address")
	fs.IntVar(&cfg.Server.Port, "port", DefaultPort, "HTTP listen port")
	fs.DurationVar(&cfg.Server.ReadHeaderTimeout, "read-header-timeout", DefaultReadHeaderTimeout, "Maximum time to read request headers")
	fs.DurationVar(&cfg.Server.ReadTimeout, "read-timeout", DefaultReadTimeout, "Maximum time to read the whole request (0 disables)")
	fs.DurationVar(&cfg.Server.WriteTimeout, "write-timeout", DefaultWriteTimeout, "Maximum time to write the response (0 disables)")
	fs.DurationVar(&cfg.Server.IdleTimeout, "idle-timeout", DefaultIdleTimeout, "Keep-alive idle timeout (0 uses the read timeout)")
	fs.DurationVar(&cfg.Server.ShutdownTimeout, "shutdown-timeout", DefaultShutdownTimeout, "Graceful shutdown deadline")
	fs.Int64Var(&cfg.Server.MaxBodyBytes, "max-body-bytes", DefaultMaxBodyBytes, "Maximum request body size in bytes")
	fs.Func("cors-allowed-origins", "Comma-separated CORS allowed origins, or * (empty disables CORS)", func(v string) error {
		cfg.Server.CORSAllowedOrigins = splitList(v)
		return nil
	})

	// Logging
	fs.StringVar(&cfg.Log.Level, "log-level", DefaultLogLevel, "Log level (debug, info, warn, error)")
	fs.StringVar(&cfg.Log.FilePath, "log-file-path", LogStdout, `Log file path, or "stdout"`)

	// Observability
	fs.StringVar(&cfg.Observability.ServiceName, "service-name", DefaultServiceName, "service.name reported in traces and metrics")
	fs.StringVar(&cfg.Observability.OTLPEndpoint, "otel-endpoint", "", "OTLP gRPC trace endpoint as host:port (empty disables tracing export)")
	fs.StringVar(&cfg.Observability.MetricsPath, "metrics-path", DefaultMetricsPath, "Prometheus metrics path (empty disables metrics)")
	fs.StringVar(&cfg.Observability.MetricsAddress, "metrics-address", "", "Bind address of the metrics listener (empty uses -address)")
	fs.IntVar(&cfg.Observability.MetricsPort, "metrics-port", DefaultMetricsPort, "Port of the metrics listener, which serves only the metrics path (0 serves metrics on the API port)")

	// Authentication
	fs.BoolVar(&cfg.Auth.Disabled, "auth-disabled", false, "Serve every API route without authentication and load no JWT keys (internal networks only)")

	// JWT
	fs.StringVar(&cfg.JWT.PublicKeyPath, "jwt-public-key-path", "keys/public.pem", "Path to the JWT RSA public key")
	fs.StringVar(&cfg.JWT.PrivateKeyPath, "jwt-private-key-path", "keys/private.pem", "Path to the JWT RSA private key")
	fs.StringVar(&cfg.JWT.Issuer, "jwt-issuer", DefaultJWTIssuer, "JWT issuer set on and required from tokens")
	fs.StringVar(&cfg.JWT.Audience, "jwt-audience", "", "JWT audience set on and required from tokens (empty disables the audience check)")
	fs.DurationVar(&cfg.JWT.TokenTTL, "jwt-token-ttl", DefaultJWTTokenTTL, "Lifetime of issued JWT tokens")
	fs.BoolVar(&cfg.JWT.DevTokenEndpoint, "jwt-dev-token-endpoint", false, "Enable the unauthenticated POST /token endpoint (development only)")

	// MySQL. Secrets use fs.Func so no default or current value is ever
	// printed, and setting them cannot fail with an error that quotes them.
	fs.Func("mysql-dsn", "MySQL DSN, e.g. user:pass@tcp(host:3306)/db (secret: prefer -mysql-dsn-file; required)", func(v string) error {
		cfg.MySQL.DSN = NewSecret(v)
		return nil
	})
	fs.StringVar(&cfg.MySQL.DSNFile, "mysql-dsn-file", "", "File holding the MySQL DSN")
	fs.IntVar(&cfg.MySQL.MaxOpenConns, "mysql-max-open-conns", DefaultMySQLMaxOpenConns, "Maximum open MySQL connections (at least 2)")
	fs.IntVar(&cfg.MySQL.MaxIdleConns, "mysql-max-idle-conns", DefaultMySQLMaxIdleConns, "Maximum idle MySQL connections")
	fs.DurationVar(&cfg.MySQL.ConnMaxLifetime, "mysql-conn-max-lifetime", DefaultMySQLConnMaxLifetime, "Maximum lifetime of a MySQL connection (0 keeps connections forever)")
	fs.DurationVar(&cfg.MySQL.ConnMaxIdleTime, "mysql-conn-max-idle-time", DefaultMySQLConnMaxIdleTime, "Maximum idle time of a MySQL connection (0 keeps idle connections forever)")
	fs.DurationVar(&cfg.MySQL.ConnectTimeout, "mysql-connect-timeout", DefaultMySQLConnectTimeout, "Timeout for dialing MySQL and the startup ping")
	fs.BoolVar(&cfg.MySQL.Migrate, "mysql-migrate", DefaultMySQLMigrate, "Apply pending schema migrations at startup")
	fs.BoolVar(&cfg.MySQL.AllowInsecureTransport, "mysql-allow-insecure-transport", false, "Allow plain-text (no TLS) MySQL connections to non-loopback hosts: the password and data cross the network unencrypted")
	fs.DurationVar(&cfg.MySQL.LockCheckInterval, "mysql-lock-check-interval", DefaultMySQLLockCheckInterval, "How often the single-instance lock is re-confirmed")
	fs.DurationVar(&cfg.MySQL.LockCheckTimeout, "mysql-lock-check-timeout", DefaultMySQLLockCheckTimeout, "Timeout of one single-instance lock confirmation")

	// Telegram session encryption
	fs.Func("session-key", "Base64 of the 32-byte key encrypting the Telegram session (secret: prefer -session-key-file; required)", func(v string) error {
		cfg.Session.encoded = NewSecret(v)
		return nil
	})
	fs.StringVar(&cfg.Session.KeyFile, "session-key-file", "", "File holding the base64 session encryption key")

	// Telegram. The phone number comes only from here: the API never
	// accepts one, so a token holder cannot log in another account.
	fs.IntVar(&cfg.Telegram.APIID, "telegram-api-id", 0, "Your Telegram api_id from https://my.telegram.org (required)")
	fs.Func("telegram-api-hash", "Your Telegram api_hash (secret: prefer -telegram-api-hash-file; required)", func(v string) error {
		cfg.Telegram.APIHash = NewSecret(v)
		return nil
	})
	fs.StringVar(&cfg.Telegram.APIHashFile, "telegram-api-hash-file", "", "File holding the Telegram api_hash")
	fs.Func("telegram-phone", "Phone number of the Telegram account in international format, e.g. +34600000000 (secret: prefer -telegram-phone-file; required)", func(v string) error {
		cfg.Telegram.Phone = NewSecret(v)
		return nil
	})
	fs.StringVar(&cfg.Telegram.PhoneFile, "telegram-phone-file", "", "File holding the Telegram phone number")
	fs.StringVar(&cfg.Telegram.AccountKey, "telegram-account-key", "", "Name of the account's session row and instance lock (empty derives it from the phone number)")
	fs.DurationVar(&cfg.Telegram.StartTimeout, "telegram-start-timeout", DefaultTelegramStartTimeout, "Maximum time to connect to Telegram at startup")
	fs.DurationVar(&cfg.Telegram.LoginCodeExpiry, "telegram-login-code-expiry", DefaultTelegramLoginCodeExpiry, "How long a requested login code, and the 2FA step after it, stays usable")
	fs.DurationVar(&cfg.Telegram.LoginCodeInterval, "telegram-login-code-interval", DefaultTelegramLoginCodeInterval, "Minimum time between two login code requests")
	fs.IntVar(&cfg.Telegram.LoginMaxAttempts, "telegram-login-max-attempts", DefaultTelegramLoginMaxAttempts, "Wrong codes accepted per requested code, and wrong passwords per 2FA step")
	fs.IntVar(&cfg.Telegram.LoginCodeRequestsPerHour, "telegram-login-code-requests-per-hour", DefaultTelegramLoginCodeRequestsPerHour, "Maximum login code requests in any hour")
	fs.IntVar(&cfg.Telegram.LoginCodeRequestsPerDay, "telegram-login-code-requests-per-day", DefaultTelegramLoginCodeRequestsPerDay, "Maximum login code requests in any 24 hours")
	fs.IntVar(&cfg.Telegram.LoginWrongGuessesPerDay, "telegram-login-wrong-guesses-per-day", DefaultTelegramLoginWrongGuessesPerDay, "Maximum wrong codes and passwords together in any 24 hours")
	fs.DurationVar(&cfg.Telegram.AuthCheckInterval, "telegram-auth-check-interval", DefaultTelegramAuthCheckInterval, "How often an authorized session is checked with Telegram")

	// Storage and downloads
	fs.StringVar(&cfg.Storage.Root, "storage-root", DefaultStorageRoot, "Absolute path of the download storage (the CephFS mount); it must hold the marker file "+storageMarker)
	fs.BoolVar(&cfg.Storage.InitRoot, "storage-init-root", false, "Create the storage marker file with a new root ID and record the ID in MySQL (first start on a new, empty storage only)")
	fs.Int64Var(&cfg.Storage.MaxFileBytes, "storage-max-file-bytes", DefaultStorageMaxFileBytes, "Largest document downloaded, in bytes; larger ones fail as too_large")
	fs.Int64Var(&cfg.Storage.MinFreeBytes, "storage-min-free-bytes", DefaultStorageMinFreeBytes, "Bytes always left free on the storage")
	fs.IntVar(&cfg.Storage.EvictThresholdPercent, "storage-evict-threshold-percent", DefaultStorageEvictThresholdPercent, "Storage usage (1-99%) above which the oldest downloads are deleted")
	fs.Int64Var(&cfg.Storage.CapacityBytes, "storage-capacity-bytes", 0, "Capacity the eviction threshold applies to, for a storage sharing its file system; usage is then the smaller of statfs and the downloaded bytes (0: statfs alone)")
	fs.Int64Var(&cfg.Storage.EvictMaxBytesPerRun, "storage-evict-max-bytes-per-run", 0, "Bytes one eviction run may delete (0: 10% of the capacity)")
	fs.IntVar(&cfg.Storage.EvictMaxFilesPerRun, "storage-evict-max-files-per-run", DefaultStorageEvictMaxFilesPerRun, "Files one eviction run may delete")
	fs.IntVar(&cfg.Storage.ReconcileMaxMissingPercent, "storage-reconcile-max-missing-percent", DefaultStorageReconcileMaxMissingPercent, "Share (1-100%) of downloaded files that may be missing at startup before it is refused")
	fs.IntVar(&cfg.Storage.ReconcileMinMissing, "storage-reconcile-min-missing", DefaultStorageReconcileMinMissing, "Missing downloaded files always accepted at startup; the start is refused only above both this count and the share")
	fs.BoolVar(&cfg.Storage.AllowMassReconcile, "storage-allow-mass-reconcile", false, "Start even when more downloaded files are missing than allowed, marking them evicted (one start only)")
	fs.IntVar(&cfg.Download.Threads, "download-threads", DefaultDownloadThreads, "Parallel part requests per download (1-4)")
	fs.IntVar(&cfg.Download.MaxAttempts, "download-max-attempts", DefaultDownloadMaxAttempts, "Tries per document before it is marked failed")
	fs.IntVar(&cfg.Download.BreakerFailures, "download-breaker-failures", DefaultDownloadBreakerFailures, "Consecutive download failures that pause the worker (1 minute, doubling up to 30)")

	// Backfill
	fs.IntVar(&cfg.Backfill.PageSize, "backfill-page-size", DefaultBackfillPageSize, "Messages per history request of a backfill (1-100)")
	fs.DurationVar(&cfg.Backfill.PageDelay, "backfill-page-delay", DefaultBackfillPageDelay, "Pause between two history requests of a backfill (100ms-1h)")
	fs.IntVar(&cfg.Backfill.BreakerFailures, "backfill-breaker-failures", DefaultBackfillBreakerFailures, "Consecutive backfill failures that pause the runner (1 minute, doubling up to 30)")
	fs.IntVar(&cfg.Backfill.MaxJobFailures, "backfill-max-job-failures", DefaultBackfillMaxJobFailures, "Consecutive failures of one backfill job, while connected and not counting flood waits, that end it failed (1-1000)")
	fs.DurationVar(&cfg.Backfill.Cooldown, "backfill-cooldown", DefaultBackfillCooldown, "Minimum time between a channel's finished (or cancelled, from its start) backfill and the next one (1m-168h)")

	// Live watch
	fs.BoolVar(&cfg.Watch.Enabled, "watch-enabled", true, "Subscribe to Telegram updates and record new posts of the registered channels")
	fs.DurationVar(&cfg.Watch.GapCooldown, "watch-gap-cooldown", DefaultWatchGapCooldown, "Minimum time between two backfill jobs a channel's missed updates create (1m-24h)")
	fs.DurationVar(&cfg.Watch.GapGlobalInterval, "watch-gap-global-interval", DefaultWatchGapGlobalInterval, "Minimum time between two gap backfill jobs of any channels (10s-24h)")
	fs.IntVar(&cfg.Watch.GapMaxMessages, "watch-gap-max-messages", DefaultWatchGapMaxMessages, "Messages one gap backfill covers at most; the older rest of a larger gap stays pending for later jobs (1-100000)")
	fs.DurationVar(&cfg.Watch.ChannelCacheTTL, "watch-channel-cache-ttl", DefaultWatchChannelCacheTTL, "How long the live watch reuses the registered channels (1s-10m)")
	fs.IntVar(&cfg.Watch.ChannelDocsPerHour, "watch-channel-docs-per-hour", DefaultWatchChannelDocsPerHour, "Live documents queued per channel and hour at most; more are ignored and counted (1-10000)")

	// Channels
	fs.DurationVar(&cfg.Channels.DialogsCacheTTL, "dialogs-cache-ttl", DefaultDialogsCacheTTL, "How long a Telegram dialog listing is reused (1s-1h)")
	fs.IntVar(&cfg.Channels.ResolvesPerHour, "channel-resolves-per-hour", DefaultChannelResolvesPerHour, "Channel lookups (registrations) allowed in any rolling hour (1-200)")
	fs.IntVar(&cfg.Channels.MaxChannels, "max-channels", DefaultMaxChannels, "Maximum enabled channels (1-10000)")

	return fs
}

// storageMarker names the storage root's marker file; it matches
// filestore.MarkerName.
const storageMarker = ".telegram-download-golang-root"

// Load builds the configuration from defaults, then the environment read
// through lookupEnv (typically os.LookupEnv), then args (typically
// os.Args[1:]), and validates it. It returns flag.ErrHelp when help was
// requested.
func Load(args []string, lookupEnv func(string) (string, bool)) (*Config, error) {
	cfg := &Config{}
	fs := newFlagSet(cfg)

	var errs []error
	fs.VisitAll(func(f *flag.Flag) {
		name := EnvName(f.Name)
		v, ok := lookupEnv(name)
		if !ok {
			return
		}
		if err := fs.Set(f.Name, v); err != nil {
			if secretFlags[f.Name] {
				errs = append(errs, fmt.Errorf("invalid value for %s", name))
				return
			}
			errs = append(errs, fmt.Errorf("invalid value %q for %s: %w", v, name, err))
		}
	})

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil, err
		}
		return nil, &ConfigError{Message: "Invalid configuration", AppendedErrors: []error{err}}
	}
	if fs.NArg() > 0 {
		errs = append(errs, fmt.Errorf("unexpected argument %q", fs.Arg(0)))
	}

	if err := cfg.Server.validate(); err != nil {
		errs = append(errs, err)
	}
	if err := cfg.Log.validate(); err != nil {
		errs = append(errs, err)
	}
	if err := cfg.Observability.validate(); err != nil {
		errs = append(errs, err)
	}
	if cfg.Observability.SeparateMetricsListener() && cfg.Observability.MetricsPort == cfg.Server.Port {
		errs = append(errs, fmt.Errorf("metrics port %d must differ from the API port (set it to 0 to serve metrics on the API port)", cfg.Server.Port))
	}
	if err := cfg.Auth.validate(&cfg.JWT); err != nil {
		errs = append(errs, err)
	}
	if !cfg.Auth.Disabled {
		if err := cfg.JWT.LoadKeys(); err != nil {
			errs = append(errs, err)
		}
	}
	if err := cfg.Storage.validate(); err != nil {
		errs = append(errs, err)
	}
	if err := cfg.Download.validate(); err != nil {
		errs = append(errs, err)
	}
	if err := cfg.Backfill.validate(); err != nil {
		errs = append(errs, err)
	}
	if err := cfg.Channels.validate(); err != nil {
		errs = append(errs, err)
	}
	if err := cfg.Watch.validate(); err != nil {
		errs = append(errs, err)
	}
	warnings, err := cfg.MySQL.resolve()
	cfg.Warnings = append(cfg.Warnings, warnings...)
	if err != nil {
		errs = append(errs, err)
	}
	warnings, err = cfg.Session.resolve()
	cfg.Warnings = append(cfg.Warnings, warnings...)
	if err != nil {
		errs = append(errs, err)
	}
	warnings, err = cfg.Telegram.resolve()
	cfg.Warnings = append(cfg.Warnings, warnings...)
	if err != nil {
		errs = append(errs, err)
	}

	if len(errs) > 0 {
		return nil, &ConfigError{Message: "Invalid configuration", AppendedErrors: errs}
	}
	return cfg, nil
}

// Usage writes every flag with its environment variable and default to w.
func Usage(w io.Writer) {
	fs := newFlagSet(&Config{})
	fmt.Fprintf(w, "Usage: api [flags]\n\nEvery flag can also be set through its environment variable (flag > env > default).\n\n")
	fs.VisitAll(func(f *flag.Flag) {
		fmt.Fprintf(w, "  -%s (env %s)\n    \t%s", f.Name, EnvName(f.Name), f.Usage)
		if f.DefValue != "" {
			fmt.Fprintf(w, " (default %q)", f.DefValue)
		}
		fmt.Fprintln(w)
	})
}

// splitList splits a comma-separated list, trimming spaces and dropping empty items.
func splitList(v string) []string {
	var out []string
	for item := range strings.SplitSeq(v, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}
