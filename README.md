# telegram-download-golang

A Go service that downloads PDFs and other files from Telegram channels, signed in as the owner's regular Telegram account. REST calls start download jobs, and subscribed channels are watched for new posts.

> **Status:** Telegram login, the client lifecycle, file storage, the download worker, retention, channel registration, backfill jobs and the live watch of new posts work. See [`AGENTS.md`](AGENTS.md) for the design decisions and rules.

[![CI](https://github.com/martinezsaweczko/telegram-download-golang/actions/workflows/ci.yml/badge.svg)](https://github.com/martinezsaweczko/telegram-download-golang/actions/workflows/ci.yml)
[![CodeQL](https://github.com/martinezsaweczko/telegram-download-golang/actions/workflows/codeql.yml/badge.svg)](https://github.com/martinezsaweczko/telegram-download-golang/actions/workflows/codeql.yml)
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

Use the Go version from [`go.mod`](go.mod) and `.go-version` (1.27.4). If your version manager does not have it, run with `GOTOOLCHAIN=go1.27.4` and Go downloads it.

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
curl -s -H "$AUTH" -X POST localhost:8080/api/v1/telegram/login/code/submit -d '{"code":"12345"}'
curl -s -H "$AUTH" localhost:8080/api/v1/telegram/status          # authorized, or password_required
curl -s -H "$AUTH" -X POST localhost:8080/api/v1/telegram/login/password -d '{"password":"..."}'
kill %1
```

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

- [ ] **Branch protection or a ruleset on `main`**: require pull requests and the CI checks `Lint`, `Test`, `Vulnerability scan`, `Verify generated files and build`, `Docker build` and `Analyze (Go)`.
- [ ] **GHCR package visibility** (Packages > package settings) after the first image is published.
- [ ] **Private vulnerability reporting** (Settings > Security), used by [`SECURITY.md`](SECURITY.md).
- [ ] **Dependabot alerts and security updates** (Settings > Security).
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
| `-telegram-api-id` | `APP_TELEGRAM_API_ID` | empty | **Required.** Your own `api_id` from <https://my.telegram.org> |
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

Downloads go to `-storage-root`, the CephFS mount in production. Each file is stored as `<channel_id>/<message_id>-<document_id>.<ext>`, built from IDs only; the extension comes from the MIME type, or from the original name when that extension is one the MIME table uses (`pdf`, `epub`, `djvu`, ...), and is `bin` otherwise. The original name is kept only in MySQL. Files are written to `.tmp/` on the same mount, fsynced, checked against the document size and their SHA-256, and only then renamed into place, so readers never see a partial file.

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
| GET | `/api/v1/dummyBusinessLogic` | Bearer JWT¹ | Example protected endpoint, to be replaced |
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
| GET | `/metrics` | none | Prometheus metrics (path set by `-metrics-path`) |
| GET | `/swagger/` | none | Swagger UI (`/swagger/index.html`) |

¹ None with `-auth-disabled`: see [Running without authentication](#running-without-authentication).

The Telegram-backed endpoints (`dialogs`, registering a channel) answer `503` until the account is logged in and connected, and `429` with `Retry-After` during a Telegram flood wait. Request bodies are decoded strictly: unknown fields and trailing data are `400`.

## Make targets

| Target | Description |
| --- | --- |
| `make keys` | Generate the RSA key pair in `keys/` if missing (`FORCE=1` overwrites) |
| `make run` | Build and run the API |
| `make build` | Build `build/main` with version metadata |
| `make test` | Run tests with the race detector |
| `make test-integration` | Run the `integration`-tagged tests against a throwaway MySQL 8.4 container (Podman socket by default, or `DOCKER_HOST`) |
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
├── cmd/api/                    # entry point
├── docs/                       # generated OpenAPI docs (make swagger)
├── internal/
│   ├── app/                    # lifecycle and route registration
│   ├── config/                 # flags, APP_* env vars, validation
│   ├── model/                  # request and response types
│   ├── observability/          # OpenTelemetry and slog setup
│   ├── repository/mysql/       # MySQL: session store, instance lock, migrations
│   ├── service/                # business logic: JWT, Telegram login state machine
│   ├── telegram/               # gotd adapter: client lifecycle, login, flood waits
│   └── transport/http/
│       ├── handlers/           # HTTP handlers
│       ├── middleware/         # middleware chain and authorization
│       └── server/             # http.Server wrapper
├── Dockerfile                  # multi-stage, distroless, non-root
└── .goreleaser.yaml            # release binaries and archives
```

The planned storage and worker packages are listed in [`AGENTS.md`](AGENTS.md).

## CI/CD

| Workflow | Trigger | What it does |
| --- | --- | --- |
| [`ci.yml`](.github/workflows/ci.yml) | push to `main`, pull requests | `make check` + golangci-lint, race tests with coverage, govulncheck, swagger drift and build, Docker build (no push) |
| [`release.yml`](.github/workflows/release.yml) | tag `v*.*.*` | tests, GoReleaser GitHub release (binaries, checksums, changelog), build provenance attestation |
| [`docker.yml`](.github/workflows/docker.yml) | tag `v*.*.*`, manual | multi-arch (`linux/amd64`, `linux/arm64`) image to `ghcr.io/<owner>/<repo>` with SBOM and provenance |
| [`codeql.yml`](.github/workflows/codeql.yml) | push to `main`, pull requests, weekly | CodeQL analysis for Go |
| [`dependabot.yml`](.github/dependabot.yml) | weekly | Go modules, GitHub Actions and Docker base image updates |

Cut a release from `main`:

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
