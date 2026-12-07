# telegram-download-golang

A Go service that downloads PDFs and other files from Telegram channels, signed in as the owner's regular Telegram account. REST calls start download jobs, and subscribed channels are watched for new posts.

> **Status:** scaffolded from [go-api-template](https://github.com/martinezsaweczko/go-api-template). The Telegram, MySQL and storage features are being built; the endpoints below are the template's. See [`AGENTS.md`](AGENTS.md) for the design decisions and rules.

[![CI](https://github.com/martinezsaweczko/telegram-download-golang/actions/workflows/ci.yml/badge.svg)](https://github.com/martinezsaweczko/telegram-download-golang/actions/workflows/ci.yml)
[![CodeQL](https://github.com/martinezsaweczko/telegram-download-golang/actions/workflows/codeql.yml/badge.svg)](https://github.com/martinezsaweczko/telegram-download-golang/actions/workflows/codeql.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Go version](https://img.shields.io/github/go-mod/go-version/martinezsaweczko/telegram-download-golang)](go.mod)

## Planned

- Telegram user login (code, 2FA password) through authenticated endpoints, with the session stored encrypted in MySQL.
- Backfill jobs per channel and live downloads of new posts, filtered by file type.
- Files written atomically to a CephFS mount, deduplicated and resumable.
- Content-protected channels are skipped, as Telegram requires.

Built on [`gotd/td`](https://github.com/gotd/td) (pure Go, no cgo) and MySQL 8.4. It runs as a **single replica**: Telegram invalidates a session that is used from two processes at once.

## Getting started

Use the Go version from [`go.mod`](go.mod) and `.go-version` (1.26.11). If your version manager does not have it, run with `GOTOOLCHAIN=go1.26.11` and Go downloads it.

1. Generate the JWT signing keys (written to the gitignored `keys/`):

   ```bash
   make keys
   ```

2. Run the API:

   ```bash
   make run
   ```

3. Check it:

   ```bash
   curl -s localhost:8080/livez                # {"status":"ok"}
   curl -s localhost:8080/api/v1/version
   ```

   Swagger UI is at <http://localhost:8080/swagger/index.html>.

### Try the protected endpoint

The token endpoint is off by default. Enable it locally only (needs [`jq`](https://jqlang.org/)):

```bash
make build
./build/main -jwt-dev-token-endpoint &
sleep 1   # wait for the server to listen
TOKEN=$(curl -s -X POST localhost:8080/api/v1/token -d '{"subject":"dev"}' | jq -r .token)
curl -s -H "Authorization: Bearer $TOKEN" localhost:8080/api/v1/dummyBusinessLogic
kill %1   # stop the background server
```

Once Telegram login exists, a token controls the Telegram account through this API: never enable the token endpoint outside local development.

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
| `-jwt-public-key-path` | `APP_JWT_PUBLIC_KEY_PATH` | `keys/public.pem` | JWT RSA public key |
| `-jwt-private-key-path` | `APP_JWT_PRIVATE_KEY_PATH` | `keys/private.pem` | JWT RSA private key |
| `-jwt-issuer` | `APP_JWT_ISSUER` | `telegram-download-golang` | Issuer set on and required from tokens |
| `-jwt-audience` | `APP_JWT_AUDIENCE` | empty | Audience set on and required from tokens (empty disables the check) |
| `-jwt-token-ttl` | `APP_JWT_TOKEN_TTL` | `1h0m0s` | Lifetime of issued tokens |
| `-jwt-dev-token-endpoint` | `APP_JWT_DEV_TOKEN_ENDPOINT` | `false` | Enable the unauthenticated `POST /api/v1/token` (development only) |

## Endpoints

| Method | Path | Auth | Notes |
| --- | --- | --- | --- |
| GET | `/livez` | none | Liveness probe |
| GET | `/readyz` | none | Readiness probe; `503` until the server is ready |
| GET | `/api/v1/health` | none | Health status with timestamp |
| GET | `/api/v1/version` | none | Build version, time and app name |
| GET | `/api/v1/dummyBusinessLogic` | Bearer JWT | Example protected endpoint, to be replaced |
| POST | `/api/v1/token` | none | **Development only**, exists only with `-jwt-dev-token-endpoint` |
| GET | `/metrics` | none | Prometheus metrics (path set by `-metrics-path`) |
| GET | `/swagger/` | none | Swagger UI (`/swagger/index.html`) |

## Make targets

| Target | Description |
| --- | --- |
| `make keys` | Generate the RSA key pair in `keys/` if missing (`FORCE=1` overwrites) |
| `make run` | Build and run the API |
| `make build` | Build `build/main` with version metadata |
| `make test` | Run tests with the race detector |
| `make check` | Non-mutating gofmt, vet and module tidiness checks |
| `make fmt` | Format code and tidy modules |
| `make lint` | Run golangci-lint |
| `make vulncheck` | Run govulncheck |
| `make swagger` | Regenerate the OpenAPI docs in `docs/` |
| `make docker-build` | Build the container image |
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
│   ├── repository/             # persistence adapters
│   ├── service/                # business logic (JWT service)
│   └── transport/http/
│       ├── handlers/           # HTTP handlers
│       ├── middleware/         # middleware chain and authorization
│       └── server/             # http.Server wrapper
├── Dockerfile                  # multi-stage, distroless, non-root
└── .goreleaser.yaml            # release binaries and archives
```

The planned Telegram, MySQL, storage and worker packages are listed in [`AGENTS.md`](AGENTS.md).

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
