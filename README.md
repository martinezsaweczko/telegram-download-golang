# telegram-download-golang

A Go service that downloads PDFs and other files from Telegram channels, signed in as the owner's regular Telegram account. REST calls start download jobs, and subscribed channels are watched for new posts.

> **Status:** feature complete for its first release: Telegram login, the client lifecycle, file storage, the download worker, retention, channel registration, backfill jobs, the live watch of new posts, Prometheus metrics and Kubernetes manifests. See [`AGENTS.md`](AGENTS.md) for the design decisions and rules.

[![CI](https://github.com/martinezsaweczko/telegram-download-golang/actions/workflows/ci.yml/badge.svg)](https://github.com/martinezsaweczko/telegram-download-golang/actions/workflows/ci.yml)
[![CodeQL](https://github.com/martinezsaweczko/telegram-download-golang/actions/workflows/codeql.yml/badge.svg)](https://github.com/martinezsaweczko/telegram-download-golang/actions/workflows/codeql.yml)
[![Coverage](https://img.shields.io/endpoint?url=https://raw.githubusercontent.com/martinezsaweczko/telegram-download-golang/badges/coverage.json)](https://github.com/martinezsaweczko/telegram-download-golang/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/martinezsaweczko/telegram-download-golang?sort=semver)](https://github.com/martinezsaweczko/telegram-download-golang/releases/latest)
[![Container image](https://img.shields.io/badge/image-ghcr.io-blue?logo=docker)](https://github.com/martinezsaweczko/telegram-download-golang/pkgs/container/telegram-download-golang)
[![Go Report Card](https://goreportcard.com/badge/github.com/martinezsaweczko/telegram-download-golang)](https://goreportcard.com/report/github.com/martinezsaweczko/telegram-download-golang)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Go version](https://img.shields.io/github/go-mod/go-version/martinezsaweczko/telegram-download-golang)](go.mod)

## Features

- Telegram user login (code, 2FA password) through authenticated endpoints, with the session stored encrypted in MySQL. The phone number comes from configuration only.
- A MySQL lock keeps a single instance per account: a second instance refuses to start, and an instance that loses the lock, at any point, stops its Telegram client at once, stops writing the session, and exits.
- A download worker takes queued documents one at a time, refetches each message so no stored file reference is used, skips content-protected channels and messages, and downloads with hash verification into the storage mount. Files appear atomically; failures retry with backoff.
- Size-based retention: above a usage threshold the oldest downloads are deleted. See [Storage and retention](#storage-and-retention).
- Channel registration with a per-channel MIME filter (PDF by default), and backfill jobs that walk a channel's history slowly, one page at a time, queueing matching documents once each. See [First download](#first-download).
- A live watch of Telegram updates queues new posts of registered channels as they arrive, and backfills what it missed. See [Live watch](#live-watch).

Built on [`gotd/td`](https://github.com/gotd/td) (pure Go, no cgo) and MySQL 8.4. It runs as a **single replica**: Telegram invalidates a session that is used from two processes at once.

## Getting started

Use the Go version from [`go.mod`](go.mod) and `.go-version` (1.27.5). If your version manager does not have it, run with `GOTOOLCHAIN=go1.27.5` and Go downloads it.

1. Generate the JWT signing keys (written to the gitignored `keys/`), unless you [run without authentication](#running-without-authentication):

   ```bash
   make keys
   ```

2. Provide MySQL 8.4, a session encryption key and your Telegram credentials. Copy [`.env.example`](.env.example) to `.env` (never committed), fill it in, and load it in a subshell:

   ```bash
   ( set -a; . ./.env; set +a; make run )
   ```

   Use your own `api_id` and `api_hash` from <https://my.telegram.org>.

3. Check it:

   ```bash
   curl -s localhost:8080/livez                # {"status":"ok"}
   curl -s localhost:8080/api/v1/version
   ```

   Swagger UI is at <http://localhost:8080/swagger/index.html>.

### Log in to Telegram

Every Telegram endpoint needs a Bearer JWT. For a local run, enable the development token endpoint (needs [`jq`](https://jqlang.org/)); a token controls the Telegram account through this API, so never enable that endpoint outside local development.

```bash
make build
( set -a; . ./.env; set +a; ./build/main -jwt-dev-token-endpoint ) &
sleep 2   # wait for the server to listen
TOKEN=$(curl -s -X POST localhost:8080/api/v1/token -d '{"subject":"dev"}' | jq -r .token)
AUTH="Authorization: Bearer $TOKEN"

curl -s -H "$AUTH" localhost:8080/api/v1/telegram/status          # login_state: unauthorized
curl -s -H "$AUTH" -X POST localhost:8080/api/v1/telegram/login/code
curl -s -H "$AUTH" localhost:8080/api/v1/telegram/status          # poll until code_sent
read -rs -p 'Login code: ' CODE; echo
jq -n --arg code "$CODE" '{code: $code}' | curl -s -H "$AUTH" -X POST localhost:8080/api/v1/telegram/login/code/submit --data-binary @-
unset CODE
curl -s -H "$AUTH" localhost:8080/api/v1/telegram/status          # authorized, or password_required
read -rs -p '2FA password: ' PASSWORD; echo
jq -n --arg password "$PASSWORD" '{password: $password}' | curl -s -H "$AUTH" -X POST localhost:8080/api/v1/telegram/login/password --data-binary @-
unset PASSWORD
kill %1
```

The code and the password are read without echo and sent through a pipe, so they never appear in the shell history or in the process list.

The login steps return `202 Accepted` at once and run in the background, so a Telegram flood wait never holds a request open; poll the status. The session survives restarts: a service with an authorized session starts as `authorized`.

**Login states:** `unauthorized` → `code_requested` → `code_sent` → `signing_in` → `authorized`, or `password_required` → `checking_password` → `authorized`. A wrong code or password returns to the previous step (see `last_error` and `attempts_left`). After too many wrong attempts, when the code expires, or on a Telegram error the state is `failed` with a `failure_reason`; request a new code to start again. A new code is accepted at most once per `-telegram-login-code-interval`, within the hourly and daily caps, while the daily cap of wrong guesses is not reached, and never before a Telegram flood wait ends (`retry_after_seconds`). No code is requested while Telegram reports the account as frozen. If the session cannot be checked at startup (network, flood wait), the service still starts as `unauthorized` and keeps checking in the background. The service never creates accounts: a phone number without one ends in `failed` / `sign_up_required`.

### First download

Join the channel in a Telegram app first: the service only reads channels the account is already a member of, and never joins one. Then, logged in as above (or with `-auth-disabled`, without the `-H "$AUTH"`):

```bash
curl -s -H "$AUTH" localhost:8080/api/v1/telegram/dialogs        # channels the account can read, with their IDs
curl -s -H "$AUTH" -X POST localhost:8080/api/v1/channels -d '{"channel":"@papers"}'   # or "1234567890"; PDF only by default
curl -s -H "$AUTH" -X POST localhost:8080/api/v1/channels/1234567890/backfill          # 202 with the job; whole history
curl -s -H "$AUTH" localhost:8080/api/v1/jobs/1                   # poll: queued -> running -> done
curl -s -H "$AUTH" "localhost:8080/api/v1/documents?channel_id=1234567890&status=done"
```

The backfill walks the history from the newest message down, 100 messages per request with a pause of `-backfill-page-delay` between requests, and records each document that matches the channel's MIME types; the download worker then fetches them one at a time. Pass `{"from_message_id":1,"to_message_id":5000}` to walk only that range. Progress is checkpointed after every page, so a restart resumes where it stopped, and a document found twice (by two jobs, or a retried page) is queued once. A channel has at most one active job: a second request answers `409` with the active `job_id`. Documents in a channel or message that forbids forwarding are recorded as `skipped` (`noforwards_channel` / `noforwards_message`) and never downloaded; registering such a channel answers with `protected: true` and a warning. A flood wait pauses the runner and requeues the job, and the runner sends nothing while the client is honouring one; a channel the account can no longer read ends the job `failed`, as do `-backfill-max-job-failures` failures in a row. A stale channel access hash is refreshed once from the dialogs. If a later page or job finds a queued or failed document protected, it becomes `skipped`; the download worker also checks both protection flags again on every attempt.

Because the API is often run without authentication, the service caps the Telegram traffic it causes on its own: dialog listings are cached (`-dialogs-cache-ttl`), channel lookups are limited per hour (`-channel-resolves-per-hour`), a channel is backfilled at most once per `-backfill-cooldown`, and at most `-max-channels` channels are enabled.

### Live watch

While the account is logged in, the service follows Telegram's update stream (gotd's `updates.Manager`) and queues every new or edited post of a registered, enabled channel whose document matches the channel's MIME types. Nothing is downloaded from the update handler: it only records the document in MySQL, where the unique key on (channel, message, document) makes a redelivered update, an edit or a post a backfill already found resolve to one download. The same protection rules apply: a channel or message that forbids forwarding records the document as `skipped`; when the update carries no channel information, the document is queued and the download worker decides, as it re-checks both flags on every attempt. The watch starts after a login, stops when the session is revoked (`failed(auth_lost)`) and stops at once, writing nothing, when the instance lock is lost. Channel changes through the API apply at once; other changes within `-watch-channel-cache-ttl`. A channel queues at most `-watch-channel-docs-per-hour` live documents per hour; more are not queued, counted as `over_cap` and logged with the channel ID, so a flood of posts cannot fill the queue. Backfill the channel later to get them.

The update state (pts, qts, date, seq and each channel's pts) is stored in MySQL after every applied update. If recording an update fails, the manager stops before storing its state and restarts with backoff, so the update is delivered again.

**Missed posts.** Telegram resends what the account missed when it asks for the difference since the stored state: at a restart, after a disconnection, and when the stream reports a gap. Posts missed while the service was down are therefore recovered at the next start, as long as Telegram still has them. When a channel's difference is too long, Telegram sends only its latest messages: the service stores the range between the last message it knows in that channel and them as the channel's **pending gap** in MySQL, merged with any range already pending, then records the latest messages. If storing fails, it is retried three times over a few seconds; a gap still failing is logged at error level with its extent for a manual backfill. Pending gaps become **gap** backfill jobs (`"origin":"gap"` in `/jobs`):

- one per channel per `-watch-gap-cooldown`, and one across all channels per `-watch-gap-global-interval`; gap jobs do not count toward `-backfill-cooldown`;
- never beside the channel's active job: the gap waits until that job ends;
- each covers the newest `-watch-gap-max-messages` messages of the range; the older rest stays pending, so a large gap drains in chunks;
- whatever cannot be queued at once stays pending and is queued when a job of the channel ends or at the next sweep (every minute), and the pending range is cleared in the transaction that creates the job, so a gap is never lost and never queued twice;
- are not created for a channel the service never recorded anything from: a first full backfill is a manual decision.

A new post further ahead than the last one seen is not a gap: deleted and service messages leave holes too, and the update manager fetches what the stream missed on its own.

On the very first start, with no stored state, the watch begins at the current state: older posts need a manual backfill. Set `-watch-enabled=false` to run without updates.

`GET /api/v1/watch/status` reports whether the update manager is running (from the moment it has loaded its state), when the latest update arrived, and the documents recorded, skipped, ignored, duplicated and over the cap, and the gaps reported, queued as jobs, dropped (unknown extent) and split by the cap since the process started.

### Running without authentication

`-auth-disabled` (`APP_AUTH_DISABLED=true`) turns authentication off. The JWT key paths are then neither checked nor loaded, so `keys/` is not needed, and every route marked "Bearer JWT" below answers without a token. It cannot be combined with `-jwt-dev-token-endpoint`: the service refuses to start.

Anyone who can reach the listen address then controls the Telegram account through this API. Run it this way only on an internal network that only trusted clients reach; every start logs a warning saying so. For the login example above, start `./build/main -auth-disabled` instead of `-jwt-dev-token-endpoint`, and drop the `TOKEN` and `AUTH` lines and every `-H "$AUTH"`.

## Repository settings to enable

These live in GitHub settings, not in the code.

- [ ] **Branch protection or a ruleset on `main`**: require pull requests and the CI checks `Lint`, `Test`, `Integration`, `Vulnerability scan`, `Verify generated files and build`, `Docker build` and `Analyze (Go)`; block force pushes and deletion.
- [ ] **Protect the `badges` branch from deletion only**: CI force-pushes the coverage badge to it with `GITHUB_TOKEN`, so a ruleset that blocks force pushes or requires pull requests on it, including one on all branches, breaks the badge. See [Test coverage](#test-coverage).
- [ ] **GHCR package visibility** (Packages > package settings) after the first image is published.
- [ ] **Private vulnerability reporting** (Settings > Security), used by [`SECURITY.md`](SECURITY.md).
- [ ] **Dependabot alerts and security updates** (Settings > Security).
- [ ] **Secret scanning and push protection** (Settings > Security).
- [ ] **Actions workflow permissions** (Settings > Actions > General): keep the default `GITHUB_TOKEN` read-only; workflows request the write scopes they need.

## Configuration

Precedence is **flag > environment variable > default**. Run `./build/main -h` to list everything.

| Flag | Environment variable | Default | Description |
| --- | --- | --- | --- |
| `-address` | `APP_ADDRESS` | `0.0.0.0` | HTTP listen address |
| `-port` | `APP_PORT` | `8080` | HTTP listen port |
| `-read-header-timeout` | `APP_READ_HEADER_TIMEOUT` | `5s` | Maximum time to read request headers |
| `-read-timeout` | `APP_READ_TIMEOUT` | `10s` | Maximum time to read the whole request (`0` disables) |
| `-write-timeout` | `APP_WRITE_TIMEOUT` | `10s` | Maximum time to write the response (`0` disables) |
| `-idle-timeout` | `APP_IDLE_TIMEOUT` | `1m0s` | Keep-alive idle timeout (`0` uses the read timeout) |
| `-shutdown-timeout` | `APP_SHUTDOWN_TIMEOUT` | `30s` | Graceful shutdown deadline |
| `-max-body-bytes` | `APP_MAX_BODY_BYTES` | `1048576` | Maximum request body size in bytes |
| `-cors-allowed-origins` | `APP_CORS_ALLOWED_ORIGINS` | empty | Comma-separated allowed origins, or `*` (empty disables CORS) |
| `-log-level` | `APP_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error` |
| `-log-file-path` | `APP_LOG_FILE_PATH` | `stdout` | Log file path, or `stdout` |
| `-service-name` | `APP_SERVICE_NAME` | `telegram-download-golang` | `service.name` reported in traces and metrics |
| `-otel-endpoint` | `APP_OTEL_ENDPOINT` | empty | OTLP gRPC trace endpoint as `host:port` (empty disables export) |
| `-metrics-path` | `APP_METRICS_PATH` | `/metrics` | Prometheus metrics path (empty disables metrics) |
| `-metrics-address` | `APP_METRICS_ADDRESS` | empty (the `-address`) | Bind address of the metrics listener |
| `-metrics-port` | `APP_METRICS_PORT` | `9090` | Port of the metrics listener, which serves only the metrics path. `0` serves metrics on the API port instead, as before this setting existed; any other value must differ from `-port` |
| `-auth-disabled` | `APP_AUTH_DISABLED` | `false` | Serve every API route without a token and load no JWT keys. Internal networks only; see [Running without authentication](#running-without-authentication) |
| `-jwt-public-key-path` | `APP_JWT_PUBLIC_KEY_PATH` | `keys/public.pem` | JWT RSA public key |
| `-jwt-private-key-path` | `APP_JWT_PRIVATE_KEY_PATH` | `keys/private.pem` | JWT RSA private key |
| `-jwt-issuer` | `APP_JWT_ISSUER` | `telegram-download-golang` | Issuer set on and required from tokens |
| `-jwt-audience` | `APP_JWT_AUDIENCE` | empty | Audience set on and required from tokens (empty disables the check) |
| `-jwt-token-ttl` | `APP_JWT_TOKEN_TTL` | `1h0m0s` | Lifetime of issued tokens |
| `-jwt-dev-token-endpoint` | `APP_JWT_DEV_TOKEN_ENDPOINT` | `false` | Enable the unauthenticated `POST /api/v1/token` (development only) |
| `-mysql-dsn` | `APP_MYSQL_DSN` | empty | **Secret, required.** MySQL DSN, e.g. `user:pass@tcp(host:3306)/db` |
| `-mysql-dsn-file` | `APP_MYSQL_DSN_FILE` | empty | File holding the DSN (set only one of the DSN and the file) |
| `-mysql-max-open-conns` | `APP_MYSQL_MAX_OPEN_CONNS` | `10` | Maximum open connections (at least 2: the instance lock holds one) |
| `-mysql-max-idle-conns` | `APP_MYSQL_MAX_IDLE_CONNS` | `5` | Maximum idle connections |
| `-mysql-conn-max-lifetime` | `APP_MYSQL_CONN_MAX_LIFETIME` | `30m0s` | Maximum connection lifetime (`0` keeps connections) |
| `-mysql-conn-max-idle-time` | `APP_MYSQL_CONN_MAX_IDLE_TIME` | `5m0s` | Maximum connection idle time (`0` keeps idle connections) |
| `-mysql-connect-timeout` | `APP_MYSQL_CONNECT_TIMEOUT` | `10s` | Dial and startup ping timeout |
| `-mysql-migrate` | `APP_MYSQL_MIGRATE` | `true` | Apply pending schema migrations at startup |
| `-mysql-allow-insecure-transport` | `APP_MYSQL_ALLOW_INSECURE_TRANSPORT` | `false` | Allow plain-text (no TLS) connections to a non-loopback MySQL host. Leave off: the password and data would cross the network unencrypted |
| `-mysql-lock-check-interval` | `APP_MYSQL_LOCK_CHECK_INTERVAL` | `2s` | How often the single-instance lock is re-confirmed |
| `-mysql-lock-check-timeout` | `APP_MYSQL_LOCK_CHECK_TIMEOUT` | `2s` | Timeout of one lock confirmation (loss is detected within about interval + timeout) |
| `-session-key` | `APP_SESSION_KEY` | empty | **Secret, required.** Base64 of 32 random bytes (`openssl rand -base64 32`) encrypting the Telegram session |
| `-session-key-file` | `APP_SESSION_KEY_FILE` | empty | File holding the base64 session key (set only one of the key and the file) |
| `-telegram-api-id` | `APP_TELEGRAM_API_ID` | `0` | **Required.** Your own `api_id` from <https://my.telegram.org> |
| `-telegram-api-hash` | `APP_TELEGRAM_API_HASH` | empty | **Secret, required.** Your own `api_hash` (32 hexadecimal characters) |
| `-telegram-api-hash-file` | `APP_TELEGRAM_API_HASH_FILE` | empty | File holding the `api_hash` (set only one of the value and the file) |
| `-telegram-phone` | `APP_TELEGRAM_PHONE` | empty | **Secret, required.** Phone number of the account in international format, e.g. `+34600000000`. The API never accepts a phone number |
| `-telegram-phone-file` | `APP_TELEGRAM_PHONE_FILE` | empty | File holding the phone number (set only one of the value and the file) |
| `-telegram-account-key` | `APP_TELEGRAM_ACCOUNT_KEY` | derived | Name of the account's session row and instance lock (letters, digits, `.`, `_`, `-`; at most 64). Empty derives `acct-<hex>` from a SHA-256 of the phone number, so another account never reuses this one's session, and rotating the `api_hash` keeps it. The key can be brute-forced back to the phone number: logs show only its first characters |
| `-telegram-start-timeout` | `APP_TELEGRAM_START_TIMEOUT` | `1m0s` | Maximum time to connect to Telegram at startup |
| `-telegram-login-code-expiry` | `APP_TELEGRAM_LOGIN_CODE_EXPIRY` | `5m0s` | How long a requested code, and the 2FA step after it, stays usable |
| `-telegram-login-code-interval` | `APP_TELEGRAM_LOGIN_CODE_INTERVAL` | `1m0s` | Minimum time between two code requests |
| `-telegram-login-max-attempts` | `APP_TELEGRAM_LOGIN_MAX_ATTEMPTS` | `5` | Wrong codes accepted per requested code, and separately wrong passwords per 2FA step; then a new code is required |
| `-telegram-login-code-requests-per-hour` | `APP_TELEGRAM_LOGIN_CODE_REQUESTS_PER_HOUR` | `5` | Code requests allowed in any hour |
| `-telegram-login-code-requests-per-day` | `APP_TELEGRAM_LOGIN_CODE_REQUESTS_PER_DAY` | `10` | Code requests allowed in any 24 hours (at least the hourly cap) |
| `-telegram-login-wrong-guesses-per-day` | `APP_TELEGRAM_LOGIN_WRONG_GUESSES_PER_DAY` | `15` | Wrong codes and passwords together allowed in any 24 hours, across all codes |
| `-telegram-auth-check-interval` | `APP_TELEGRAM_AUTH_CHECK_INTERVAL` | `15m0s` | How often an authorized session is checked with Telegram; a session that is no longer authorized becomes `failed` / `auth_lost` |
| `-storage-root` | `APP_STORAGE_ROOT` | `/data/downloads` | Absolute path of the download storage (the CephFS mount). It must hold the marker file `.telegram-download-golang-root`; see [Storage and retention](#storage-and-retention) |
| `-storage-init-root` | `APP_STORAGE_INIT_ROOT` | `false` | Create the marker file with a new root ID and record the ID in MySQL. Refuses a root holding anything but the marker. Use it once, on the first start with a new, empty storage, then turn it off |
| `-storage-max-file-bytes` | `APP_STORAGE_MAX_FILE_BYTES` | `2147483648` (2 GiB) | Largest document downloaded. Larger ones are marked `failed` with reason `too_large` and never retried. 2 GiB covers what an account without Premium can upload (2000 MiB) |
| `-storage-min-free-bytes` | `APP_STORAGE_MIN_FREE_BYTES` | `1073741824` (1 GiB) | Space always left available on the storage |
| `-storage-evict-threshold-percent` | `APP_STORAGE_EVICT_THRESHOLD_PERCENT` | `90` | Usage (1 to 99 %) above which the oldest downloads are deleted |
| `-storage-capacity-bytes` | `APP_STORAGE_CAPACITY_BYTES` | `0` (off) | Capacity the threshold applies to when the storage shares its file system; see [Storage and retention](#storage-and-retention) |
| `-storage-evict-max-bytes-per-run` | `APP_STORAGE_EVICT_MAX_BYTES_PER_RUN` | `0` (10 % of the capacity) | Bytes one eviction run may delete |
| `-storage-evict-max-files-per-run` | `APP_STORAGE_EVICT_MAX_FILES_PER_RUN` | `1000` | Files one eviction run may delete |
| `-storage-reconcile-max-missing-percent` | `APP_STORAGE_RECONCILE_MAX_MISSING_PERCENT` | `20` | Share (1 to 100 %) of downloaded files that may be missing at startup before the start is refused |
| `-storage-reconcile-min-missing` | `APP_STORAGE_RECONCILE_MIN_MISSING` | `10` | Missing downloaded files always accepted at startup; the start is refused only above both this count and the share |
| `-storage-allow-mass-reconcile` | `APP_STORAGE_ALLOW_MASS_RECONCILE` | `false` | Start anyway and mark every missing file `evicted`. For one start, after checking the storage |
| `-download-threads` | `APP_DOWNLOAD_THREADS` | `2` | Parallel part requests per download (1 to 4) |
| `-download-max-attempts` | `APP_DOWNLOAD_MAX_ATTEMPTS` | `5` | Tries per document before it is marked `failed` (1 to 100) |
| `-download-breaker-failures` | `APP_DOWNLOAD_BREAKER_FAILURES` | `5` | Consecutive failed downloads, across documents and not counting flood waits, that pause the worker: 1 minute, doubling up to 30 |
| `-backfill-page-size` | `APP_BACKFILL_PAGE_SIZE` | `100` | Messages per history request of a backfill (1 to 100, Telegram's maximum) |
| `-backfill-page-delay` | `APP_BACKFILL_PAGE_DELAY` | `1s` | Pause between two history requests (100ms to 1h) |
| `-backfill-breaker-failures` | `APP_BACKFILL_BREAKER_FAILURES` | `5` | Consecutive failed history requests, not counting flood waits, that pause the backfill runner: 1 minute, doubling up to 30 (1 to 1000) |
| `-backfill-max-job-failures` | `APP_BACKFILL_MAX_JOB_FAILURES` | `10` | Consecutive failures of one backfill job, while connected and not counting flood waits, that end it `failed` with its error class (1 to 1000) |
| `-backfill-cooldown` | `APP_BACKFILL_COOLDOWN` | `1h0m0s` | Minimum time from a channel's last `done` backfill (its end), or cancelled backfill (its start), to the next one; earlier requests get `429` (1m to 168h) |
| `-watch-enabled` | `APP_WATCH_ENABLED` | `true` | Follow Telegram updates and queue new posts of the registered channels. See [Live watch](#live-watch) |
| `-watch-gap-cooldown` | `APP_WATCH_GAP_COOLDOWN` | `10m0s` | Minimum time between two gap backfill jobs of a channel; a later gap stays pending (1m to 24h) |
| `-watch-gap-global-interval` | `APP_WATCH_GAP_GLOBAL_INTERVAL` | `1m0s` | Minimum time between two gap backfill jobs of any channels; others stay pending (10s to 24h) |
| `-watch-gap-max-messages` | `APP_WATCH_GAP_MAX_MESSAGES` | `5000` | Messages one gap job covers at most; the older rest of a larger gap stays pending for later jobs (1 to 100000) |
| `-watch-channel-cache-ttl` | `APP_WATCH_CHANNEL_CACHE_TTL` | `30s` | How long the watch reuses the registered channels; API changes apply at once (1s to 10m) |
| `-watch-channel-docs-per-hour` | `APP_WATCH_CHANNEL_DOCS_PER_HOUR` | `200` | Live documents queued per channel and hour at most; more are ignored and counted (1 to 10000) |
| `-dialogs-cache-ttl` | `APP_DIALOGS_CACHE_TTL` | `1m0s` | How long `GET /telegram/dialogs` reuses a listing; concurrent calls share one request (1s to 1h) |
| `-channel-resolves-per-hour` | `APP_CHANNEL_RESOLVES_PER_HOUR` | `20` | Channel lookups (registrations, successful or not) allowed in any rolling hour; more get `429` (1 to 200) |
| `-max-channels` | `APP_MAX_CHANNELS` | `100` | Maximum enabled channels; registering or enabling one more gets `409` (1 to 10000) |

**Secrets:** flags are visible to every user of the host in the process list. In production, pass the DSN, the session key, the `api_hash` and the phone number through the `_FILE` settings (mounted secrets) or environment variables, never as flags. Secret files are limited to 4 KiB; a file readable by group or others still loads (Kubernetes mounts default to `0644`) but logs a warning naming the file. A session key that is one byte repeated (such as all zeros) is refused. Logs show only the DSN's host, port and database, and secrets print as `[REDACTED]`. Losing the session key means logging in to Telegram again.

MySQL, the session key and the Telegram credentials are required: the service refuses to start without them. At startup it connects to MySQL, applies migrations, takes the single-instance lock, connects to Telegram and only then serves HTTP. The MySQL connection enforces `parseTime`, UTC (`loc` and `time_zone`), `utf8mb4`, a strict `sql_mode`, server-side placeholders, and no multi-statement queries, local-file loading or cleartext passwords, whatever the DSN says.

**TLS:** a TCP connection to anything other than loopback (`127.0.0.0/8`, `::1`, `localhost`) needs TLS, or startup fails. Use `tls=true` in the DSN, which verifies the server certificate against the system roots. `tls=skip-verify` encrypts but accepts any certificate, so prefer `tls=true`. `tls=preferred` is refused because it falls back to plain text. Unix sockets need no TLS. `-mysql-allow-insecure-transport` disables the check.

## Storage and retention

Downloads go to `-storage-root`, the CephFS mount in production. Each file is stored as `<channel_id>/<message_id>-<document_id>.<ext>`, built from IDs only; the extension comes from the MIME type, or from the original name when that extension is one the MIME table uses (`pdf`, `epub`, `djvu`, ...), and is `bin` otherwise. The original name is kept in MySQL and in the file's sidecar. Files are written to `.tmp/` on the same mount, fsynced, checked against the document size and their SHA-256, and only then renamed into place, so readers never see a partial file.

Next to each file is its sidecar, `<channel_id>/<message_id>-<document_id>.<ext>.meta.json`, for apps that read the storage (read-only) and have no access to MySQL:

```json
{"version":1,"original_file_name":"The Economist 12, Dec 2026.pdf"}
```

The sidecar is written atomically just before its file is renamed into place, so a reader that sees the file finds its name, and it is deleted with the file (eviction, skipped or failed documents). The startup reconcile writes the sidecars that are missing, as for files stored before sidecars existed. `original_file_name` is the untrusted name from Telegram, as valid UTF-8 and at most 1024 characters: treat it as data. The format only gains fields, and `version` changes if one ever changes meaning.

**Marker file:** the root must contain `.telegram-download-golang-root`. Without it the service refuses to start, so nothing is ever written into the empty directory under a mount that failed. The marker holds a random root ID, also recorded in MySQL (`storage_roots`); a marker whose ID differs from the recorded one, such as another storage mounted in place or a database pointed at another storage, is refused before anything is reconciled or deleted. On the first start with a new, empty storage, set `-storage-init-root` once: it refuses a root that holds anything but the marker, creates the marker, and records its ID when MySQL has none yet. Then turn it off.

**Permissions:** the container runs as the distroless `nonroot` user (UID 65532). The mount must be writable by that UID (for example, owned by it, or by a group the pod joins through `fsGroup`); the service checks this at startup by creating and removing a file in `.tmp/`.

**Eviction:** before each download the service measures the usage of the root. When the usage plus the next document would pass `-storage-evict-threshold-percent`, or leave less than `-storage-min-free-bytes`, it deletes its own oldest downloads (by download time) and marks them `evicted` in MySQL, so they are never downloaded again. It never deletes the file it has just downloaded, nor anything that is not a downloaded file. When nothing is left to evict and the storage is still too full, downloading pauses for 10 minutes and the document waits in the queue. A document larger than the threshold allows on an empty storage, or than `-storage-max-file-bytes`, is marked `failed` (`too_large`).

Usage is measured in one of two modes:

- **statfs (default):** the file system usage of the root. Use it when the storage is a device or a CephFS directory with its own quota, so `statfs` reports that size.
- **Capacity (`-storage-capacity-bytes` set):** for a storage that shares a larger file system. The threshold applies to the configured capacity, and usage is the smaller of the `statfs` usage and the total size of the downloaded documents in MySQL. Available space never exceeds the capacity left, nor what `statfs` reports.

The usage is measured once per download: during eviction, and after the download, it is estimated from the sizes deleted and downloaded, because CephFS can report freed space late. One eviction run (before and after one download) deletes at most `-storage-evict-max-files-per-run` files and stops once it reached `-storage-evict-max-bytes-per-run` bytes, so a wrong measure cannot empty the storage; if that is not enough, downloading pauses as when the storage is full. Eviction stops at once when the instance lock is lost or the service shuts down. A downloaded document whose stored path is missing or invalid is marked `failed` (`bad_path`) and skipped.

On startup the service checks the root ID, returns interrupted downloads to the queue, removes its own stale temporary files from `.tmp/` and marks `evicted` any downloaded document whose file is missing. If more than `-storage-reconcile-max-missing-percent` of them, and more than `-storage-reconcile-min-missing`, are missing, it marks nothing and refuses to start: that points at a wrong or damaged mount. Check the storage, then start once with `-storage-allow-mass-reconcile` if the files are really gone.

**Failures:** a document that is skipped (protected content, deleted message) or failed never leaves a file behind, even one an earlier attempt stored. A download interrupted by a disconnection, a flood wait, a full storage or a shutdown does not use up an attempt. An outcome that cannot be written to MySQL is retried for a few seconds; if it still fails, the document is returned to the queue by a later sweep. After `-download-breaker-failures` failures in a row the worker pauses. `last_error` and the logs hold only an error class, such as `storage_io`, `db`, `hash_mismatch`, `size_mismatch` or `telegram:FILE_REFERENCE_EXPIRED`, never file paths or driver messages.

## Endpoints

| Method | Path | Auth | Notes |
| --- | --- | --- | --- |
| GET | `/livez` | none | Liveness probe |
| GET | `/readyz` | none | Readiness probe; `503` until the server is ready. It does not depend on the Telegram login, so a logged-out service still accepts one |
| GET | `/api/v1/health` | none | Health status with timestamp |
| GET | `/api/v1/version` | none | Build version, time and app name |
| GET | `/api/v1/telegram/status` | Bearer JWT¹ | Login state, failure reason, connection state, frozen flag, retry-after and the authorized user's ID and username. Never the phone, code, code hash or password |
| POST | `/api/v1/telegram/login/code` | Bearer JWT¹ | Request a login code (no body). `202` with the status; `409` while a step runs, when authorized, or when the account is frozen; `429` with `Retry-After` when too soon or over a cap |
| POST | `/api/v1/telegram/login/code/submit` | Bearer JWT¹ | Body `{"code":"12345"}` (4 to 8 digits). `202` with the status; `400` on a malformed body; `409` when no code is pending |
| POST | `/api/v1/telegram/login/password` | Bearer JWT¹ | Body `{"password":"..."}` (1 to 256 characters, not trimmed). `202` with the status; `409` when no password is expected |
| GET | `/api/v1/telegram/dialogs` | Bearer JWT¹ | Channels and supergroups the account is a member of, main list and archive (at most 1000 dialogs; `truncated` when more), with `protected`. Cached for `-dialogs-cache-ttl` |
| POST | `/api/v1/channels` | Bearer JWT¹ | Body `{"channel":"@name" or "<id>","mime_types":["application/pdf"]}`. `201`; `404` unknown username; `409` already registered, not joined or at `-max-channels`; `422` not a channel; `429` over `-channel-resolves-per-hour` |
| GET | `/api/v1/channels` | Bearer JWT¹ | Registered channels |
| GET | `/api/v1/channels/{id}` | Bearer JWT¹ | One registered channel; `404` when unknown |
| PATCH | `/api/v1/channels/{id}` | Bearer JWT¹ | Body `{"enabled":false,"mime_types":[...]}`; an absent field is kept, `[]` restores PDF. Disabling cancels the channel's active job |
| DELETE | `/api/v1/channels/{id}` | Bearer JWT¹ | Unregister: disables the channel and cancels its active job; its documents stay. `204` |
| POST | `/api/v1/channels/{id}/backfill` | Bearer JWT¹ | Optional body `{"from_message_id":1,"to_message_id":5000}` (1 to 2147483647). `202` with the job; `409` with `job_id` when one is active, or when the channel is disabled; `429` within `-backfill-cooldown` |
| GET | `/api/v1/jobs` | Bearer JWT¹ | Jobs, newest first, each with its `origin` (`manual` or `gap`). Query `channel_id`, `status`, `limit` (default 50, at most 200), `cursor` (the previous `next_cursor`) |
| GET | `/api/v1/jobs/{id}` | Bearer JWT¹ | One job with its cursor and counters |
| POST | `/api/v1/jobs/{id}/cancel` | Bearer JWT¹ | Cancel a queued or running job; a running one stops at the next page. `409` when it already ended |
| GET | `/api/v1/documents` | Bearer JWT¹ | Documents, newest first. Query `channel_id`, `status`, `limit`, `cursor` as for jobs |
| GET | `/api/v1/documents/{id}` | Bearer JWT¹ | One document with its status, skip reason, stored path and SHA-256 |
| GET | `/api/v1/watch/status` | Bearer JWT¹ | Live watch: enabled, running, last update time, and counts of documents (recorded, skipped, ignored, duplicated, over the cap) and gaps (reported, jobs, dropped, truncated) since the start |
| POST | `/api/v1/token` | none | **Development only**, exists only with `-jwt-dev-token-endpoint` |
| GET | `/metrics` | none | Prometheus metrics (path set by `-metrics-path`), on the **metrics port** (`-metrics-port`, 9090), not the API port; on the API port only with `-metrics-port 0` |
| GET | `/swagger/` | none | Swagger UI (`/swagger/index.html`) |
| GET | `/` | none | `302` redirect to the Swagger UI; only the exact root path |

¹ None with `-auth-disabled`: see [Running without authentication](#running-without-authentication).

The Telegram-backed endpoints (`dialogs`, registering a channel) answer `503` until the account is logged in and connected, and `429` with `Retry-After` during a Telegram flood wait. Request bodies are decoded strictly: unknown fields and trailing data are `400`.

## Metrics

`GET /metrics` (`-metrics-path`) serves Prometheus metrics on a listener of its own (`-metrics-port`, default `9090`; `-metrics-address`, default the API's address) that serves nothing else, so the metrics port can be opened to Prometheus without opening the API, and the reverse. `-metrics-port 0` serves them on the API port instead. It exposes the Go runtime and process collectors, the HTTP request metrics (`http_server_requests_total`, `http_server_request_duration_seconds`), gotd's own client metrics, and the application metrics below. Every series also carries `otel_scope_name` (and the empty `otel_scope_version` and `otel_scope_schema_url`); `target_info` holds `service.name` and `service.version`.

A ready-made Grafana dashboard for these metrics is in [`deploy/grafana/`](deploy/grafana/README.md): import the JSON, or apply it as a ConfigMap for Grafana's dashboard sidecar.

Labels never carry a channel, document, job or user ID, a file name or error text: every label value comes from a fixed set, and an unexpected value is reported as `other`. The document, job and storage gauges are read from MySQL and the mount by a background refresher every 30 seconds (5 seconds per read at most); a scrape only reads the last values, so a slow MySQL or mount never holds it. A failed read drops that gauge from the output until it succeeds again, is retried after about 5 seconds, and logs `Metrics refresh failed` once (with its error class) and `Metrics refresh recovered`.

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `tgdl_documents_downloaded_total` | counter | | Documents downloaded, stored and recorded `done` |
| `tgdl_downloaded_bytes_total` | counter | | Bytes of those documents |
| `tgdl_download_duration_seconds` | histogram | | Duration of a successful download, from the start of the transfer to the file in place (buckets 0.25s to 1h) |
| `tgdl_downloads_failed_total` | counter | `reason`: `too_large`, `max_attempts`, `channel_not_readable`, `invalid_size`, `bad_path` | Documents given up on |
| `tgdl_downloads_skipped_total` | counter | `reason`: `noforwards_channel`, `noforwards_message`, `message_deleted`, `no_document`, `document_changed` | Documents the download worker skipped on its refetch. Documents recorded as skipped by a backfill or the live watch are counted in `tgdl_documents{status="skipped"}` and the watch counters |
| `tgdl_download_retries_total` | counter | `reason`: an error class (`storage_io`, `db`, `hash_mismatch`, `size_mismatch`, `no_access_hash`, `timeout`, `internal`, ...), with every Telegram RPC error folded into `telegram_rpc`, and `telegram_client`, `telegram_flood_wait`, `verdict` | Failed attempts requeued with backoff. Interruptions that refund the attempt (disconnection, flood wait, full storage, shutdown) are not retries |
| `tgdl_breaker_trips_total` | counter | `component`: `download`, `backfill` | Circuit-breaker pauses after consecutive failures |
| `tgdl_documents` | gauge | `status`: `queued`, `downloading`, `done`, `skipped`, `failed`, `evicted` | Documents by status |
| `tgdl_jobs` | gauge | `status`: `queued`, `running`, `done`, `failed`, `cancelled` | Backfill jobs by status |
| `tgdl_evicted_files_total` | counter | | Files retention deleted |
| `tgdl_evicted_bytes_total` | counter | | Bytes retention deleted |
| `tgdl_storage_used_bytes` | gauge | | Storage used, as the eviction threshold measures it |
| `tgdl_storage_capacity_bytes` | gauge | | Capacity the threshold applies to (`statfs`, or `-storage-capacity-bytes`) |
| `tgdl_storage_pauses_total` | counter | | Download pauses because the storage is full and nothing is left to evict |
| `tgdl_telegram_flood_waits_total` | counter | | Telegram flood waits the client honoured |
| `tgdl_telegram_flood_wait_seconds_total` | counter | | Seconds of those flood waits |
| `tgdl_telegram_login_state` | gauge | `state`: `unauthorized`, `code_requested`, `code_sent`, `signing_in`, `password_required`, `checking_password`, `authorized`, `failed` | 1 for the current login state, 0 for the others |
| `tgdl_telegram_connection_state` | gauge | `state`: `unknown`, `connecting`, `connected`, `disconnected` | 1 for the current connection state, 0 for the others |
| `tgdl_telegram_frozen` | gauge | | 1 when Telegram reported the account frozen |
| `tgdl_telegram_auth_lost_total` | counter | | Authorizations lost while authorized (session revoked or expired); each needs a new login |
| `tgdl_watch_updates_total` | counter | `result`: `recorded`, `skipped`, `ignored`, `duplicate`, `over_cap` | Live messages handled, as in `GET /watch/status` |
| `tgdl_watch_gaps_reported_total` | counter | | Missed-update ranges stored as pending |
| `tgdl_watch_gap_jobs_total` | counter | | Gap backfill jobs queued |
| `tgdl_watch_pending_gap_channels` | gauge | | Enabled channels with missed messages not yet queued |
| `tgdl_watch_running` | gauge | | 1 while the update manager runs |
| `tgdl_backfill_jobs_finished_total` | counter | `result`: `done`, `failed`, `cancelled` | Backfill jobs ended |
| `tgdl_backfill_messages_scanned_total` | counter | | Channel messages scanned by backfills |
| `tgdl_backfill_documents_queued_total` | counter | | Documents backfills queued for download |
| `tgdl_instance_lock_held` | gauge | | 1 while this process holds the single-instance lock |

The `_total` counters of the live watch restart from zero with the process, like every counter. Useful alerts: `tgdl_telegram_login_state{state="authorized"} == 0` for longer than a few minutes, `increase(tgdl_telegram_auth_lost_total[1h]) > 0`, `tgdl_telegram_frozen == 1`, `increase(tgdl_storage_pauses_total[1h]) > 0`, `tgdl_watch_pending_gap_channels > 0` for hours, `tgdl_documents{status="queued"}` that never falls, and `absent(tgdl_instance_lock_held == 1)`.

## Deploying to Kubernetes

[`deploy/kubernetes/`](deploy/kubernetes/) holds plain manifests with a `kustomization.yaml`: namespace `telegram-download`, a service account without an API token, the CephFS PVC, the Deployment, a ClusterIP Service with an `http` (8080) and a `metrics` (9090) port, a `default-deny-all` NetworkPolicy for the namespace and the service's own NetworkPolicy. Every value to fill in is marked `REPLACE_ME` (`grep -rn REPLACE_ME deploy/kubernetes`): the image digest, the storage class and the MySQL address in the NetworkPolicy. Render them offline with `kubectl kustomize deploy/kubernetes`.

The Deployment runs **one replica with `strategy: Recreate`**, because Telegram invalidates a session used from two processes (`AUTH_KEY_DUPLICATED`) and the MySQL instance lock refuses a second instance. It runs as UID/GID 65532 with a read-only root file system, no capabilities, no privilege escalation and the `RuntimeDefault` seccomp profile. It sets `APP_AUTH_DISABLED=true`: **the NetworkPolicy is then the only access control** of the API and of the Telegram account. Everything in the namespace is denied by default; the API port admits only pods in the namespace labelled `telegram-download.martinezsaweczko/client: "true"`, and the metrics port only Prometheus through the monitoring add-on. Keep the policies applied and use a CNI that enforces them. Egress is limited to the cluster DNS (a NodeLocal DNSCache rule is ready to uncomment), MySQL on 3306, and TCP 443 to Telegram's published address ranges ([`cidr.txt`](https://core.telegram.org/resources/cidr.txt), copied on 2026-12-08). gotd's built-in DC list uses those ranges on 443; Telegram can move DCs or announce ports 80 and 5222 at runtime, which stay closed: see "Telegram DC blocked" in the runbook.

**Access control beyond the NetworkPolicy:** `kubectl port-forward` and any pod created in the namespace reach the API without passing the NetworkPolicy (a port-forward enters through the kubelet), and the API has no authentication. **Restrict `create` on `pods`, `pods/portforward`, `pods/exec` and `pods/attach`, and the label above, to administrators** with RBAC in the `telegram-download` namespace, and do not grant `edit` or `admin` there to anyone else. Only these administrators should hold the label on client pods.

**Probes:** the startup probe allows 5 minutes on `/livez`, because HTTP starts only after MySQL, migrations, the lock, the Telegram connection and the storage reconcile. Liveness then uses `/livez`. Readiness uses `/readyz`, which is ready from the moment HTTP serves until shutdown begins and does not depend on the Telegram login, so a logged-out pod is ready to accept the login. `terminationGracePeriodSeconds` (45) is above `APP_SHUTDOWN_TIMEOUT` (30s).

**Prerequisites:**

- A CephFS storage class and a volume whose root directory is **owned by, or group-writable for, UID/GID 65532**. CephFS often ignores `fsGroup`, so pre-own the directory; the service refuses to start if it cannot create a file in `.tmp/`.
- An **empty** storage root for the first start.
- MySQL 8.4 with a dedicated database and user, reached over **TLS** (`tls=true` in the DSN; the service refuses plain text to a non-loopback host). Fill its address into the NetworkPolicy.
- Your own `api_id` and `api_hash`, and a session key (`openssl rand -base64 32`). Back the key up: without it the stored session is unreadable.

**Steps:**

1. **Create the namespace and the Secret from files**, never from a manifest with values (see [`secret.example.yaml`](deploy/kubernetes/secret.example.yaml); `deploy/kubernetes/secrets/` and filled-in `*secret*.yaml` files are gitignored):

   ```bash
   kubectl apply -f deploy/kubernetes/namespace.yaml
   install -d -m 0700 deploy/kubernetes/secrets && cd deploy/kubernetes/secrets && umask 077
   # Read each value without echo; nothing lands in the shell history.
   for key in mysql-dsn api-id api-hash phone; do
     read -rs -p "$key: " value; echo; printf '%s' "$value" > "$key"
   done; unset value
   openssl rand -base64 32 | tr -d '\n' > session-key
   kubectl -n telegram-download create secret generic telegram-download-golang \
     --from-file=mysql-dsn --from-file=session-key --from-file=api-id --from-file=api-hash --from-file=phone
   cd - && rm -r deploy/kubernetes/secrets
   ```

   The DSN has the form `user:password@tcp(mysql.internal:3306)/telegram?tls=true`. Keep a copy of `session-key` in a password manager before the directory is removed.

   The Secret is mounted read-only with mode `0400` and read through the `APP_*_FILE` settings; only `api_id`, which has no file setting and is useless without `api_hash`, comes in as a variable. With `fsGroup` the kubelet makes the files group-readable, so the service logs a warning about each secret file at start; the group is the pod's own (65532).

2. **First start:** uncomment `APP_STORAGE_INIT_ROOT=true` in `deployment.yaml`, set the image **digest** in `kustomization.yaml` (`images: digest: sha256:...`), and apply. Deploy by digest only, never by tag: a tag can be moved to another image. Images are published as `ghcr.io/martinezsaweczko/telegram-download-golang:<version>` by `docker.yml`; take the digest of the release from the registry (`podman manifest inspect docker://ghcr.io/martinezsaweczko/telegram-download-golang:<version>`, or the workflow's output):

   ```bash
   kubectl apply -k deploy/kubernetes
   kubectl -n telegram-download logs -f deploy/telegram-download-golang
   ```

   The service creates the storage marker and records its ID in MySQL. Once it serves, **remove `APP_STORAGE_INIT_ROOT` again** and re-apply: it refuses a non-empty root, so leaving it on only breaks the next start after downloads exist.

3. **Log in** through a port-forward. The API has no authentication, so no token is needed:

   ```bash
   kubectl -n telegram-download port-forward svc/telegram-download-golang 8080:8080 &
   curl -s localhost:8080/api/v1/telegram/status                    # unauthorized
   curl -s -X POST localhost:8080/api/v1/telegram/login/code
   curl -s localhost:8080/api/v1/telegram/status                    # poll until code_sent
   read -rs -p 'Login code: ' CODE; echo
   jq -n --arg code "$CODE" '{code: $code}' | curl -s -X POST localhost:8080/api/v1/telegram/login/code/submit --data-binary @-
   unset CODE
   curl -s localhost:8080/api/v1/telegram/status                    # authorized, or password_required
   read -rs -p '2FA password: ' PASSWORD; echo
   jq -n --arg password "$PASSWORD" '{password: $password}' | curl -s -X POST localhost:8080/api/v1/telegram/login/password --data-binary @-
   unset PASSWORD
   kill %1
   ```

   The code and the password are read without echo and piped to `curl` (needs [`jq`](https://jqlang.org/)), so they reach neither the shell history nor the process list. The login limits of [Log in to Telegram](#log-in-to-telegram) apply. The session is stored encrypted in MySQL and survives restarts and upgrades.

4. **Register channels** the account already joined, as in [First download](#first-download), through the same port-forward or from a client pod:

   ```bash
   curl -s localhost:8080/api/v1/telegram/dialogs
   curl -s -X POST localhost:8080/api/v1/channels -d '{"channel":"@papers"}'
   curl -s -X POST localhost:8080/api/v1/channels/1234567890/backfill
   ```

5. **Monitoring (optional):** with the Prometheus Operator, `kubectl apply -k deploy/kubernetes/monitoring` adds a ServiceMonitor and a NetworkPolicy admitting Prometheus from the `monitoring` namespace, both on the `metrics` port only; adjust their labels first.

**Upgrading:** change the image digest and `kubectl apply -k deploy/kubernetes`. Recreate stops the old pod, which shuts down cleanly (the backfill job is checkpointed, the download in progress is requeued, the lock released), before the new one starts; migrations run at its start. Expect a short outage, and never scale above one replica or switch to `RollingUpdate`. A new pod that starts while MySQL still holds the old session's lock exits and is restarted until the lock is free; see the runbook.

**Node failure:** if the node running the pod stops responding, Kubernetes cannot know whether the pod still runs there, and `Recreate` does not guarantee that the old process is gone. **Only the MySQL `GET_LOCK` then prevents a second instance:** the replacement pod waits, crash-looping on the lock, until MySQL drops the old connection. Never force-delete the pod (`kubectl delete pod --force --grace-period=0`) while its node might still run it, and do not kill the old MySQL connection unless the node is confirmed down (powered off or fenced): two live instances make Telegram invalidate the session (`AUTH_KEY_DUPLICATED`).

**Rotating the session key:** there is no re-encryption. A new key cannot read the stored session, so rotating it means a **fresh Telegram login**: replace `session-key` in the Secret, restart the pod, and log in again (step 3). Plan it as a login, with its code request limits.

**Backups:** back up the MySQL database (sessions, update state, channels, jobs and documents) and the CephFS directory, marker file included, together and from the same moment, ideally with the pod scaled to zero. A restored database and a storage that do not match are refused at start (root ID mismatch) or reconciled: files missing from the storage are marked `evicted`, within the reconcile limits. Keep the session key with the backups, but separately from the database dump.

## Operations runbook

| Symptom | Signals | What to do |
| --- | --- | --- |
| **Authorization lost** | `failed` / `auth_lost` in `GET /telegram/status`; `tgdl_telegram_auth_lost_total` increases; log `Telegram authorization lost; a new login is required` | The session was terminated from another device or expired. Downloads, backfills and the watch pause and resume after a new login. Check the account's active sessions in an official app, then log in again (step 3 above). Do not retry in a loop: code requests are capped per hour and day. |
| **Flood wait** | `retry_after_seconds` / `flood_wait` in the status; `tgdl_telegram_flood_waits_total` and `..._seconds_total` increase; log `Telegram flood wait` | Telegram asked to slow down. The client waits it out; downloads and backfills pause and requeue without using attempts. Never restart to "clear" it. If waits recur, raise `-backfill-page-delay`, lower `-download-threads`, or register fewer channels. |
| **Telegram DC blocked** | Downloads of some channels keep requeueing with `telegram:client` retries (`tgdl_download_retries_total{reason="telegram_client"}`) or time out, while others work; `tgdl_telegram_connection_state` flaps; logs show dial timeouts | The NetworkPolicy allows TCP 443 to Telegram's published ranges only. A file on another DC, or a DC Telegram moved, may sit outside them or need port 80 or 5222. Find the address the pod dials (CNI flow logs, such as Cilium Hubble or Calico flow logs, show dropped egress; or compare against `https://core.telegram.org/resources/cidr.txt`) and widen the Telegram egress rule in `deploy/kubernetes/networkpolicy.yaml`: add the new range, or the port, then re-apply. Never open egress to `0.0.0.0/0` on every port. |
| **Account frozen** | `tgdl_telegram_frozen == 1`; log `Telegram account is frozen` | No code is requested while frozen. Resolve the freeze in an official Telegram app (appeal); the service cannot. |
| **Storage full or eviction pause** | `tgdl_storage_pauses_total` increases; `tgdl_storage_used_bytes` near the threshold of `tgdl_storage_capacity_bytes`; log `Storage full and nothing left to evict; pausing downloads` | Nothing evictable is left: the space is used by files the service did not download, or every download is newer than what eviction may delete in one run. Grow the volume or quota, free other files, or lower `-storage-evict-threshold-percent`. Downloads resume on their own after the 10-minute pause. `failed` / `too_large` documents exceed `-storage-max-file-bytes` or the threshold on an empty storage. |
| **Lock lost or crash loop on the lock** | Log `Instance lock lost; Telegram client stopped` then exit; or at start `instance lock is held by another session ... another instance is running`; `tgdl_instance_lock_held` absent or 0 | Lost: MySQL was unreachable for more than the check interval plus timeout (4s by default) or killed the connection; the pod exits and is restarted. Check MySQL and the network. Held at start: make sure **no other pod or process** for this account and database runs, including on a node that stopped responding (never force-delete its pod) (`kubectl -n telegram-download get pods`, other clusters, a local `make run`). If none does, MySQL still keeps the dead pod's connection until it notices it is gone. List the user-level locks with their owners: `SELECT l.OBJECT_NAME, t.PROCESSLIST_ID, t.PROCESSLIST_USER, t.PROCESSLIST_HOST FROM performance_schema.metadata_locks l JOIN performance_schema.threads t ON t.THREAD_ID = l.OWNER_THREAD_ID WHERE l.OBJECT_TYPE = 'USER LEVEL LOCK'`. The service's lock is named `telegram-download-golang:<database>:<account key>`, or the SHA-256 hex of that when it is longer than 64 characters, as it is with the derived account key; its owner is the service's MySQL user from the old pod's address. `KILL` that `PROCESSLIST_ID`. Never run two instances to "test": Telegram then invalidates the session. |
| **Crash loop at start, other causes** | `kubectl logs --previous` | `Configuration error`: fix the Secret or environment. `MySQL startup error`: connectivity, TLS or the NetworkPolicy's MySQL CIDR. `storage root has no .telegram-download-golang-root marker file`: the volume is not mounted, or the first start lacked `APP_STORAGE_INIT_ROOT`. `storage root is not writable`: pre-own the directory by 65532. `storage root is not empty` with `APP_STORAGE_INIT_ROOT`: remove the setting. Startup probe failures: raise its `failureThreshold` if the reconcile of a large storage takes longer. |
| **Mass-reconcile refusal** | Start fails with `too many stored files are missing: N of M done documents have no file` | The storage looks wrong or damaged: a different or empty volume, a failed mount, or lost data. Check what is mounted at `/data/downloads` before anything else. Only if the files are really gone, start once with `APP_STORAGE_ALLOW_MASS_RECONCILE=true` (they are marked `evicted` and never downloaded again), then remove it. |
| **Storage root mismatch** | Start fails with `storage root does not match the one recorded in MySQL` | The marker's root ID differs from the one in MySQL: another storage is mounted, or the database belongs to another storage (for example, a restored backup). Mount the storage this database uses, or point the service at the database of this storage. Do not delete the marker or set `APP_STORAGE_INIT_ROOT` to get past it. |
| **Pending gaps** | `tgdl_watch_pending_gap_channels > 0`; `GET /watch/status` gaps reported but few jobs; log `Telegram reported missed channel updates` | Missed live posts wait as pending ranges and are queued as gap jobs at most once per channel per `-watch-gap-cooldown` and once per `-watch-gap-global-interval` overall, never beside the channel's active job. A count that stays up for hours means a channel's job keeps failing or the channel is busy: check `GET /jobs?channel_id=...`. Logs `Gap not backfilled` mean the extent was unknown: run a manual backfill of the channel. |

## Make targets

| Target | Description |
| --- | --- |
| `make keys` | Generate the RSA key pair in `keys/` if missing (`FORCE=1` overwrites) |
| `make run` | Build and run the API |
| `make build` | Build `build/main` with version metadata |
| `make test` | Run tests with the race detector |
| `make test-integration` | Run the `integration`-tagged tests against a throwaway MySQL 8.4 container (Podman socket by default, or `DOCKER_HOST`) |
| `make coverage` | Run the tests with a coverage profile (`coverage.out`, generated `docs` excluded) and print the total; `TAGS=integration` adds the MySQL tests, as CI does |
| `make check` | Non-mutating gofmt, vet and module tidiness checks |
| `make fmt` | Format code and tidy modules |
| `make lint` | Run golangci-lint |
| `make vulncheck` | Run govulncheck |
| `make swagger` | Regenerate the OpenAPI docs in `docs/` |
| `make docker-build` | Build the container image with Podman (`CONTAINER_ENGINE=docker` uses Docker) |
| `make release-check` | Validate `.goreleaser.yaml` |
| `make clean` | Remove `build/` |
| `make clean-swagger` | Remove the generated `docs/` (run `make swagger` to restore it) |
| `make clean-keys` | Delete the JWT signing keys in `keys/` |

## Project layout

```text
.
├── cmd/api/                    # entry point and wiring
├── deploy/kubernetes/          # Kubernetes manifests (kustomize) and the monitoring add-on
├── docs/                       # generated OpenAPI docs (make swagger)
├── internal/
│   ├── app/                    # lifecycle and route registration
│   ├── config/                 # flags, APP_* env vars, validation
│   ├── model/                  # request and response types
│   ├── observability/          # OpenTelemetry, Prometheus metrics and slog setup
│   ├── repository/filestore/   # storage root: atomic writes, marker, usage
│   ├── repository/mysql/       # MySQL: sessions, lock, queues, update state, migrations
│   ├── secretbox/              # session encryption
│   ├── service/                # business logic: login, channels, jobs, retention, watch
│   ├── telegram/               # gotd adapter: client lifecycle, login, files, updates
│   ├── worker/                 # download worker, backfill runner, live watch runner
│   └── transport/http/
│       ├── handlers/           # HTTP handlers
│       ├── middleware/         # middleware chain and authorization
│       └── server/             # http.Server wrapper
├── Dockerfile                  # multi-stage, distroless, non-root
└── .goreleaser.yaml            # release binaries and archives
```

## CI/CD

| Workflow | Trigger | What it does |
| --- | --- | --- |
| [`ci.yml`](.github/workflows/ci.yml) | push to `main`, pull requests | `make check` + golangci-lint, race tests, MySQL integration tests with coverage, coverage badge (on `main`), govulncheck, swagger drift and build, Docker build (no push) |
| [`release.yml`](.github/workflows/release.yml) | tag `v*.*.*` | GoReleaser GitHub release (`linux/amd64` binary, checksums, changelog), build provenance attestation |
| [`docker.yml`](.github/workflows/docker.yml) | tag `v*.*.*`, manual | `linux/amd64` image to `ghcr.io/<owner>/<repo>` with SBOM and provenance |
| [`codeql.yml`](.github/workflows/codeql.yml) | push to `main`, pull requests, weekly | CodeQL analysis for Go |
| [`vulncheck.yml`](.github/workflows/vulncheck.yml) | weekly, manual | govulncheck on `main`, so new advisories show up without a commit |
| [`dependabot.yml`](.github/dependabot.yml) | weekly | Go modules, GitHub Actions and Docker base image updates |

### Test coverage

The coverage badge is refreshed by CI on every push to `main`. The Integration job runs the unit and integration tests together with a coverage profile, and the `coverage-badge` job publishes `coverage.json` to the orphan `badges` branch, which the badge reads through shields.io. The figure excludes the generated `docs` package; `make coverage TAGS=integration` reproduces it locally. Each CI run also keeps `coverage.out` as an artifact for 14 days: `go tool cover -html=coverage.out` shows it line by line.

Cut a release from a `main` commit whose CI run passed; the release workflow does not run the tests again:

```bash
git tag v1.2.3
git push origin v1.2.3
```

The changelog is built from [Conventional Commits](https://www.conventionalcommits.org/).

## Known trade-offs

- **Blank environment variables count.** A set but empty `APP_*` variable overrides the default (`APP_METRICS_PATH=` disables metrics); an empty numeric, duration or boolean value fails startup. Unset the variable to keep the default.
- **Tool fallbacks need network.** `make lint`, `make vulncheck` and `make release-check` use the installed binary, or download the pinned version with `go run`.
- **Provenance runs after publishing.** The attestation step runs after GoReleaser publishes, so a failed attestation leaves a published release without provenance. Do not re-run the job: GoReleaser would try to publish the same release again and fail. Either accept the release without provenance, or delete the GitHub release and the tag, fix the cause and push the tag again.

## More

- [CONTRIBUTING.md](CONTRIBUTING.md): workflow and checks.
- [SECURITY.md](SECURITY.md): reporting vulnerabilities.
- [AGENTS.md](AGENTS.md): design decisions, conventions and Telegram rules (also for AI agents).
- [LICENSE](LICENSE): MIT.
