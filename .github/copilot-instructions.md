# Copilot instructions

Follow [`AGENTS.md`](../AGENTS.md) at the repository root: it is the single source of truth for the project's decisions, layout, commands, conventions, Telegram rules and the step-by-step guide to adding an endpoint. Copilot cannot import files, so the most important rules are repeated here.

## Key rules

1. Use stdlib `net/http` routing with Go 1.22 method patterns (`"GET /api/v1/version"`); no router frameworks. Register routes in `internal/app/handlers.go`; every login, channel, job and file route takes the authorization middleware.
2. Inject dependencies through constructor config structs; no globals or package-level mutable state.
3. Propagate `r.Context()` through every call and log with `slog` `*Context` methods. Telegram work runs in background jobs: endpoints return `202 Accepted` with an ID to poll.
4. Wrap errors with `fmt.Errorf("...: %w", err)`; never ignore them. Write JSON with the `writeJSON` helper.
5. Only `internal/telegram` imports `github.com/gotd/td`, and only `internal/repository/mysql` imports SQL drivers. Services own the interfaces.
6. Never download protected content: skip when `channel.noforwards` or `message.noforwards` is set and record why. No bypass.
7. The Telegram session, login codes, 2FA passwords and `api_hash` are secrets: never log, return or commit them. Only one process may use the session.
8. Write files to a temporary file on the same mount, verify them, then rename. Sanitize Telegram file names and keep paths inside the storage root.
9. New settings go in `internal/config` with a flag, a default and validation; each maps to an `APP_` env var. Never edit `docs/` by hand, add per-handler request metrics, or enable `-jwt-dev-token-endpoint` by default.
10. Write table-driven tests. Unit tests use no network and no real accounts; integration tests use a MySQL container. `make check lint test` must pass. Use Conventional Commits.
