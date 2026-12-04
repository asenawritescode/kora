# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Agent Rules (read first)

Standing rules for every agent ticket (source: the M1 tracker, #123). They override convenience.

**Scope**
- One ticket = one PR, branched from `main` only after its "Depends on" items are merged. No stacked PRs.
- ≤300 changed lines including tests. Overages are allowed only for tests and must be noted in the PR. Tests prove every "Done when" point.
- Stay inside the ticket. Out-of-scope bugs or ideas become a new issue (labels `m1-next,blocked`, plus a "Depends on" list), never a side fix.
- Spec gap or unclear ticket: comment the question on the ticket, label it `blocked`, stop. Never invent design.
- No hard-coding: verticals (POS, inventory) are config packages on generic core features. No vertical names in Engine or client code.
- Internal users are referenced only through a User field (link to the person), never as text.

**Code and verification**
- All SQL goes through the dialect (`internal/db/`). Changes must pass Integration (MySQL) and Integration (Postgres).
- Integration (MySQL) and Integration (Postgres) run in CI on every PR and must pass before merge. Locally, run the integration tests of the packages you changed against disposable `mysql:8.0` and `postgres:16` containers (DSN env vars as in the workflow); `scripts/ci-integration.sh mysql|postgres` runs the full suite. Always set `KORA_TEST_DSN` explicitly: unset, the tests default to 127.0.0.1:3306, which is the developer's own MySQL. State what you ran in the PR.
- Do not trust unit tests with fake tables for SQL changes. They once hid a real table-prefix bug; run against a real database.
- This repository contains no UI code. UI changes belong in the standalone UI repository (kora-ui, local clone `~/projects/kora-studio-mvp`); embed screenshots in those PRs via its `pr-assets` branch.

**Git and CI**
- Work in a worktree off a fresh `git fetch`; never edit the main checkout. The user's own clones (`~/projects/kora`, `~/projects/kora-studio-mvp`, etc.) hold uncommitted work: use worktrees only.
- Push only to the `kora-upstream` remote. In the local clone, `origin` points at a different repo (kora-ui); never push there.
- Never force-push. Never delete branches you did not create.
- No attribution: never add `Co-authored-by` trailers, "Generated with" lines or any tool/agent credit to commits, PR or issue text, code comments or docs. Commits carry the repository owner's own identity only.
- Never merge on a red or pending `Go`, `Integration (MySQL)` or `Integration (Postgres)` check, even when the failure looks unrelated.
- kora-ui merges also require the `contracts` check (lint ratchet: no new `any`, `react-refresh/only-export-components`, set-state-in-effect).
- Never run the contract sync script with default paths; it writes into the user's real sibling clones. Point `KORA_PROJECTS_ROOT` at a scratch directory. After 3 failed fix rounds, comment the blocker on the ticket, label it `blocked`, close the PR.
- PR title `<ticket-id>: <title>`, body ≤10 lines with `Closes #N`.

**Shared machine state**
- Do not run `go clean`, delete module/build caches, prune Docker, or otherwise remove shared state other agents depend on. Use disposable, uniquely named containers and remove only what you created.

**Tickets** use `.github/ISSUE_TEMPLATE/agent-task.md` (Goal, Done when, Depends on, Rules).

## Build & Run

```bash
make dev                # MySQL + build + setup + serve (one command)
make build              # Build the Go binary
make serve              # Start server on :8000
make restart            # Kill old server + rebuild all + start fresh
make setup              # Setup a site (SITE=airtime.local CONFIG=config/v0/airtime/)
make test               # Run Go tests (18 packages)
make lint               # Run linters (golangci-lint)
make fmt                # Format code
make release TAG=v1.0.1 # Open the release PR (then: make release-tag TAG=v1.0.1)
make help               # Show all commands
```

### Manual Commands

```bash
# Backend (Go)
go build -o kora ./cmd/kora                  # Build binary
go run ./cmd/kora serve --port 8000          # Dev run
go run ./cmd/kora migrate --all              # Apply all pending migrations
go run ./cmd/kora config import --site X --path Y  # Re-import YAML config to DB

# AI & Secrets (also configurable in Studio: Settings → Secrets)
./kora secret set --site X --key deepseek_api_key --value sk-...   # Set AI provider key (CLI)
./kora mcp --site X                           # Start MCP server (stdio) for Claude Desktop

# Frontend: not in this repository. Studio (the React UI) lives in kora-ui; see "Repository Layout".
# To run it against a local Engine: cd ~/projects/kora-studio-mvp && bun install && bun run dev  (proxies /api → :8000)

# Docker
docker compose up -d mysql                   # MySQL 8.0 (root:kora123)
```


## Architecture

For restructuring work, follow [the target-state specification](docs/architecture/target-state-spec.md). Its G0–G10 groups define migration order and contract compatibility; do not treat existing startup ownership as the target.

Reference, read only when the task touches it:
- [Engine overview](docs/architecture/engine-overview.md): startup flow, middleware, multi-site routing, API envelope, DocType fields, config versioning, migration safety tiers, key packages, attachments, AI chat, extensibility, ORM, multi-tenancy, SQL dialect, environment variables.
- [Release workflow](docs/architecture/release-workflow.md): CI, release script, version file, branch rules, Docker release.

Rules from those sections that always apply:
- All SQL goes through `db.Dialect` (`internal/db/`); never hardcode database-specific syntax.
- Site config comes from `KORA_*` env vars and `_kora_site_registry`; no YAML site config files.
- New work targets MySQL and Postgres; LibSQL is being dropped.

### Repository Layout

This repository is the **Engine only**: a single Go binary built from `cmd/kora` (API, kernel, workflow, AI/MCP, scheduler, CLI) plus the config packs under `config/`. It no longer contains or embeds any UI, and there is no Bun/Node toolchain here.

| Repository | Local clone | What it is |
|---|---|---|
| `kora` (this repo) | `~/projects/kora` | Engine: Go module `github.com/asenawritescode/kora`, nested Go module `sdk/`, `config/` packs, `contract/` source of truth for the wire contract |
| `kora-ui` | `~/projects/kora-studio-mvp` | Studio, the React 19 workspace and admin UI (TanStack Router/Query/Table/Form, Tailwind v4, Zustand, Vite + Bun). Serves itself and proxies `/api` to the Engine |
| `kora-cloud` | `~/projects/kora-cloud` | Control plane: marketplace, signup, provisioning, customer portal (`web/`) |
| `kora-mobile-app` | `~/projects/kora-mobile` | Android client (Kotlin, Jetpack Compose), offline-first |
| `kora-website` | `~/projects/kora-website` | Public marketing site |
| `kora-ts-extension-sdk` | `~/projects/kora-ts-sdk` | TypeScript SDK and extension tooling |

The Engine's wire contract is generated here (`go run ./contract/gen -write`, output in `contract/generated/` and `contract/schema/`) and copied into the consumer repositories with `scripts/sync-contract-consumers.py`. Fixtures are in `contract-fixtures/` and catalogued in `docs/architecture/contract-fixture-manifest.json`.

Studio-specific behaviour (routes, admin pages, chat widget, component library) is documented in the kora-ui repository, not here. The Engine-side surfaces Studio calls are the REST API (`/api/v1`), the v2 request/module/offline routes (`/api/v2`), and the OpenAPI document at `/api/swagger-ui`.


## Code Quality

Go code follows these quality standards:

- **Lint gate (CI `Lint` job, run locally with `make lint-all`)** has four parts:
  1. `.golangci.yml` — govet (with `shadow`), errcheck, staticcheck, gosimple, unused, ineffassign, wastedassign, unconvert, unparam, nilerr, errorlint, durationcheck, copyloopvar, exhaustive, gocritic, bodyclose, noctx, contextcheck, rowserrcheck, sqlclosecheck, gosec, revive (exported-symbol docs, error and context conventions), misspell, with `-tags integration`. It fails a PR on any finding on a line the PR changes (`--new-from-rev`), so new code is clean while the backlog is cleared package by package. `make lint`.
  2. **Function complexity ratchet** — `.golangci-complexity.yml` sets the limits (cognitive and cyclomatic 15, 80 lines, 40 statements). `.lint-baseline/complexity.json` lists every function already over them. A function may not be newly over a limit, and a listed function may not get worse; extract named, tested steps instead of growing a god function. After refactoring run `make complexity-baseline`, which only lowers the baseline. `make complexity-ratchet`.
  3. **Dead code ratchet** — `deadcode ./...` lists functions unreachable from the binary and `cmd/` tools; `.lint-baseline/deadcode.txt` lists the existing ones. A newly unreachable function fails the build: delete it or call it. Deliberately kept code (API for another repository, helpers shared by integration tests) is added with `python3 scripts/deadcode-ratchet.py --update --allow-new` and justified in the PR. `make deadcode-ratchet`, `make deadcode-baseline`.
  4. **Parameter-count ratchet** — `go run ./cmd/param-count` lists functions with more than 5 parameters; `.lint-baseline/params.json` records each existing one with its count. A function may not be newly over the limit and a listed one may not take more parameters. After fixing some run `make params-baseline`, which only lowers. `make params-ratchet`.
  `make lint-complexity` reports every hotspot, including nesting, duplication and repeated constants, which are informational.
- **Names** — MixedCaps for identifiers; keep a name as short as its scope allows (`i`, `ctx`, `err` in a few lines; a full word for a package-level name). Do not repeat the context: no `site.SiteConfig`, `auth.AuthProvider` or `cmd/contractgen` inside `contract/` (use `site.Config`, `auth.Provider`, `contract/gen`). Directory and command names stay readable: `cmd/route-inventory`, not `cmd/routeinventory`.
- **Name the thing** — a package-level function that validates, tests or reshapes a bare primitive (`validateMemberEmail(email string) error`) is a method of a missing type: `type memberEmail string` with `func (e memberEmail) validate() error`. Three or more functions sharing a noun in one package (`parseView…`, `validatePack…`) belong to a type. `make primitive-funcs-ratchet` fails on a new offender; `.lint-baseline/primitive-funcs.txt` lists the existing ones and only shrinks.
- **Few parameters** — a function takes at most 5 parameters (`ctx` counts, the receiver does not). Past that, pass `ctx`, the one or two required arguments and a single named options struct owned by the package (`api.RouteOptions`, not twelve positional values and a row of `nil`). Zero values in the struct mean the default, so an omitted dependency is simply an omitted field. `make params-ratchet` fails on a new offender or a listed one that gains parameters; `.lint-baseline/params.json` lists the existing ones and only shrinks.
- **One function, not a suffix chain** — do not add `FooWithX`/`FooWithY` beside `Foo`; when a function needs more inputs, take an options struct (or functional options) so there is one entry point. Prefer `Foo(ctx, …)` over a `Foo`/`FooContext` pair.
- **Errors** — handle every error or discard it with `_ =` and a reason. Never shadow `err` inside an `if` that the code after it depends on. Use `errors.Is`/`As`, not string matching. Context keys use a private type, never a bare string.
- **No ignored parameters** — a function must not accept an identity (actor, owner, roles) that it then overwrites from the verified execution; remove the parameter. Check with `unparam`.
- **Dead code** — `deadcode ./...` (golang.org/x/tools/cmd/deadcode) lists functions unreachable from the binary. Check `//go:build integration` tests and Cloud before deleting.
- **Table-driven tests** — new code uses table-driven test patterns
- **Interface hygiene** — small interfaces (1-3 methods), defined at consumption point
- **No `utils`, `helpers`, `common` packages** — packages are organized by domain capability
- **Module layout** follows https://go.dev/doc/modules/layout for a server project: logic in `internal/`, commands in `cmd/`, and as few exported packages as possible. Exported packages are the contract with other repositories (`contract`, the nested `sdk` module); anything else Cloud or tooling needs should be exposed through them rather than by importing implementation packages. The layout is: `cmd/kora` (the server and CLI binary), `contract/gen` and `cmd/route-inventory` (developer tools), `internal/` (all implementation packages), `contract/` (the public wire contract) and `sdk/` (the public Go client module). Other repositories must not import `internal/...` (Go enforces this); anything they need is added to `contract` or `sdk`. Cloud tests that used to import `site`, `db`, `auth`, `api`, `doctype` or `management` need to run the Engine binary or use the SDK instead.
- **Error wrapping** — all errors use `%w` for proper error chains


## Contributing

See `CONTRIBUTING.md` for full guidelines. PRs must pass CI before merging. All changes to `main` go through pull requests — never push directly to `main`.
