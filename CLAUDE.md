# CLAUDE.md

`AGENTS.md` is the single source of truth for working in this repository; follow it and update it there, not here.

@AGENTS.md

## Orchestration (Claude Code only)

The main session orchestrates: it talks to the user, splits work, delegates and integrates. Edit directly only for small changes.

- **Phases:** research -> plan -> implement with tests -> review -> verify. Get the user's approval of the plan before implementing a milestone.
- **Delegate** self-contained work: library research, one implementation slice per agent, integration tests, review. Do a handful of tool calls yourself instead.
- **Suggested agents:** `general-purpose` (research, implementation), `ecc:tdd-guide` (test-first slices), `ecc:go-reviewer` (every Go change), `ecc:security-reviewer` (login, session, crypto, file paths), `ecc:database-reviewer` (check that its advice applies to MySQL, not PostgreSQL). If one is unavailable, use `general-purpose`.
- **Brief** each agent with the goal, the files it owns, what is out of scope, and the acceptance command. Give reviewers the code, not your conclusions.
- **Parallel** agents must own disjoint files. `internal/app`, `internal/config`, `go.mod` and migrations have one owner at a time.
- **Verify** agent reports yourself: run `make check lint test` and check external API claims against the pinned version. A report is not evidence.
- Agents never log in to Telegram, use the real account or session, touch the production MySQL or CephFS, commit, or push.
- Commit or push only when the user asks.
