# Engine overview

How the Engine works today. Moved out of `CLAUDE.md`, which keeps only the working rules. For restructuring work, follow [the target-state specification](target-state-spec.md).

Kigae is currently a **DocType-centric config-driven application engine**. The codebase has kernel, contract, workflow, AI/MCP, and reconciliation capabilities, while the generic resource/runtime architecture is still evolving.


## Startup Flow (`internal/cli/serve.go`)

1. Load config from environment variables (`CommonConfigFromEnv` — no YAML files)
2. Connect to platform DB (MySQL or remote LibSQL via `DB_DSN`)
3. Discover sites from the canonical `_kora_site_registry` only; missing registry is a startup error
4. Per site: reconstruct config from persisted site registry data + platform defaults → connect → bootstrap `_kora_*` tables → load config from DB → build Registry → run schema migration
5. Build `SiteRouter` (domain → site map)
6. Wire middleware: Recovery → RequestID → SecurityHeaders → CORS → SiteRouter → RateLimiter
7. Register auth routes (public), API routes (/api — SiteGuard), path-based tenant routes (/s/:site/api — NoRoute re-dispatch), console API (/console — SystemGuard). The Engine serves no UI files.
8. Start scheduler, listen, graceful shutdown on SIGTERM

**Site config is reconstructed from env vars + the durable site registry** — no `site_config.yaml` files. Sites survive container redeploys because metadata persists in `_kora_site_registry`, while tenant config history remains in `_kora_config_version`. Application behavior itself is still DocType/config-pack driven, not a fully generic resource model, and Cloud does not own the tenant business truth stored there.

## Middleware Chain

```
Request  → Recovery → RequestID → SecurityHeaders → CORS → SiteRouter → RateLimiter
         → API routes: SiteGuard (Auth + CSRF) → Permission check → Validation → ORM
         → /s/:site/api/...: NoRoute handler injects the site and re-dispatches to the API routes
         → /console: SystemGuard (system_credentials.yaml, separate from site auth)
         → /api/auth: public (no guard)
```

**Password sign-in limits** (`POST /api/auth/login`, `internal/auth/password_login_limits.go`), per site and 10-minute window: an account (email) takes at most 8 failed attempts, and a correct password clears them; a client IP takes at most 8 failed attempts across all accounts (a correct password returns only its own slot); a client IP takes at most 64 attempts in total. Successful sign-ins never lock an account. Refusals answer 429 `auth.rate_limited` with `Retry-After` and `retry_after_seconds`.

## Multi-Site Routing

Three methods coexist:
- **Host-based**: `Host` header → site (production, needs DNS)
- **Path-based**: `/s/:site/api/...` → site (dev, no config needed; the standalone UI uses this form)
- **Default**: localhost/IP → first loaded site

The `SiteRouter` middleware sets `site_name`, `site_db`, `site_registry` in Gin context. **All auth is site-scoped** — login, session creation, session validation, and logout all read `site_db` from context. A session from one site doesn't work on another.

Path-based routing (`net.RegisterPathSiteRoutes`) resolves the site from the `/s/:site` prefix, adds a `kora_site` cookie to the re-dispatched request, and serves nothing but API routes. Path-based routing skips host validation entirely — the site is identified by the URL path prefix, not the Host header.

## API Envelope

All responses: `{"data": ..., "meta": {"doctype": "...", "total": N, "config_version": N}}`  
Errors: `{"error": "plain message"}` or `{"error": {"type": "UniqueConstraint", "message": "...", "field": "fieldname"}}`  
Multiple: `{"error": {"errors": [{"type": "...", "message": "...", "field": "..."}]}}`

**YAML validation errors** (from `POST /api/system/doctype/validate`):
```json
{"valid": false, "syntax": [{"line": 4, "column": 1, "key": "is_submittible", "context": "doctype", "detail": "did you mean \"is_submittable\"?"}]}
```
Unknown YAML keys are rejected with line numbers and Levenshtein-based suggestions. Fields inside `fields[]`, `constraints[]`, and `doc_constraints[]` are checked recursively.

## DocType & Field Config (`config/{app}/doctypes/*.yaml`)

Fields map to DB columns. Key field types: Data, Int, Float, Currency, Select, Link (autocomplete to target doctype), Table (child table — separate DB table with parent/parentfield/parenttype columns), Attach (file upload), Attach Image (image with thumbnail preview), Attach Audio (audio with player), Section Break, Column Break.

**New config-driven properties:**
- `computed: "quantity * unit_price"` — expression auto-calculated when dependencies change. Supports `+`, `-`, `*`, `/`, `SUM(table.field)`, `ROUND(expr, N)`
- `linked_field: "product.selling_price"` — auto-populates from linked document when Link field changes
- `unique: true` — DB UNIQUE index enforced at database level (MySQL error 1062 → field-level ValidationError)
- `renamed_from: "old_fieldname"` — non-breaking column rename via `ALTER TABLE RENAME COLUMN` during migration
- `constraints` — field constraints (min, max, regex, one_of, etc.) editable via visual form builder or YAML


## Config Versioning

Config versions use a status workflow: **Draft → Active → Superseded**. The `_kora_config_version` table has a `status` column (replaced `is_active`). Versions store a full config snapshot + diff changelog. Only one version is Active at a time. Draft versions are not applied to the live schema — they must be Activated. Versions can be rolled back. This is a current implementation detail, not yet the RFC's full immutable application-definition and reconciliation model.

## Schema Migration Safety Tiers

Every doctype change is classified on activation:

| Tier | Changes | Action |
|------|---------|--------|
| Safe | Add nullable field, new doctype, add index, rename via `renamed_from` | Auto-apply |
| Warning | Add required field no default, orphan field | Show impact, require confirm |
| Blocked | Change field type, rename without `renamed_from` | Require explicit fix |

The `schema.AnalyzeImpact()` function compares old vs new doctype, counts affected rows, and classifies each change.

## Key Packages

| Package | Purpose |
|---|---|
| `internal/doctype/` | DocType, Field, Constraint, Document, Registry, PermissionMatrix, Workflow, expression engine. Current resource model is DocType-first. |
| `internal/orm/` | Generic CRUD (Insert, Save, GetDoc, GetList, Delete), filter parsing, DB-level unique enforcement, batched child INSERTs, diff-based Save, ULID name generation, NOT NULL error parsing |
| `internal/db/` | SQL Dialect abstraction — MySQL/LibSQL DDL, DML, error parsing, schema introspection |
| `internal/schema/` | Diff registry vs live schema → DDL via dialect; column rename via `renamed_from` |
| `internal/api/` | REST handlers, envelope, CRUD, unified automations and status transitions, system endpoints, YAML validation, AI Chat, User management (`users.go`), Secrets management (`secrets.go`), OpenAPI spec generation. Kernel entrypoints exist but are not the only RFC target surface. |
| `internal/auth/` | Session auth (bcrypt), in-memory session cache (30s TTL), CSRF (double-submit cookie), SystemGuard, SiteGuard |
| `internal/net/` | SiteRouter with host validation, security headers, CORS, rate limiter, TLS (autocert), ULID request IDs |
| `internal/cli/` | Cobra CLI: serve, setup, migrate, config (import/export/versions/diff/rollback), new-site, mcp, secret |
| `internal/configstore/` | Read/write config to/from DB (_kora_doctype, _kora_field, etc.) |
| `internal/scheduler/` | Cron-style background jobs |
| `internal/secret/` | Encrypted API key storage (AES-256-GCM) for AI provider keys (settable in Studio: Settings → Secrets) |
| `internal/storage/` | Pluggable attachment blob storage — local filesystem + S3-compatible (MinIO/AWS/R2/Garage) backends with AWS SigV4 signing, presigned URLs, range reads |
| `internal/metrics/`, `internal/facts/`, `internal/projection/` | Metrics engine, fact tables and module projection storage (`_kora_analytics_module_projection`, `_kora_analytics_rebuild_lock`). The old counter and rollup engine was removed |
| `internal/mcp/` | Model Context Protocol server — auto-generates tools from doctype registry for Claude Desktop |
| `internal/api/ai/` | AI Chat handlers, AI config, tool execution loop, token accounting |
| `internal/script/` | JS script runtime — sandboxed execution engine for extensions |
| `internal/webhook/` | Webhook dispatcher — outgoing and incoming webhook management |
| `sdk/` | Go SDK client library for external integrations |

## RFC Alignment Notes

- Kernel and contract surfaces are real and should be treated as the current base layer.
- Workflow runtime and reconciliation primitives exist, but they are smaller than the RFC target.
- The frontend is the standalone React-based Studio (kora-ui), not part of this repository.
- Docs should distinguish implemented behavior from aspirational RFC sections.
- New PostgreSQL/MySQL feature-parity work is intentionally excluded from follow-up implementation tickets unless explicitly reintroduced later. This does not waive verification: changes to existing dual-dialect code must still pass on both MySQL and Postgres (see Agent Rules).

## File Attachments & Storage

Attachments are stored as blobs in a pluggable storage backend, with only a site-scoped file reference stored in the doctype field. Field types:

- **`Attach`** — any file; renders as a filename link (PDF gets an inline preview).
- **`Attach Image`** — images only; renders an inline thumbnail.
- **`Attach Audio`** — audio only; renders an inline `<audio controls>` player with seeking.

Endpoints (all behind SiteGuard):
- `POST /api/v1/upload` — multipart upload; returns `{path, filename, key, mime_type, size, checksum}`.
- `GET /api/v1/files/*path` — serves a stored blob with HTTP Range support (audio/video seeking).
- `DELETE /api/v1/files/*path` — deletes a stored blob.

Each attach field can restrict accepted formats with an optional `accept` property (comma/newline-separated extensions `.pdf` or MIME types `image/*`). When set, it takes precedence over the field-type defaults and is enforced both client-side and at upload time.

The backend is resolved per site from the `file_storage` column in `_kora_site_registry` (overriding `KORA_STORAGE_BACKEND`), with S3 credentials/endpoint from env. Local backend persists a `.meta.json` sidecar (excluded from serving); the S3 backend stores metadata in object headers and supports SigV4 presigned GET URLs.

**Multiple attachments** use the existing child-table pattern: create an `Attachment` child doctype with an `Attach`/`Attach Image`/`Attach Audio` field, then add a `Table` field pointing at it. Each child row renders the same upload/preview control.

## AI Chat System

The canonical chat flow is `GET/POST /api/v1/ai/chat`. GET restores the durable transcript for the signed-in user and current page context; POST accepts only the new turn and context. The backend owns conversation history, creates a tracked run for each turn, and records messages, steps, tool execution, usage, and audit evidence. The shared UI API client must be used so path-routed `/s/:site` workspaces send chat to the active tenant.

A client may choose a turn's run id with `run_id` (a ULID, 409 `ai_run.duplicate_id` when taken); the requester lists their runs at `GET /api/v1/ai/runs` and reads one at `GET /api/v1/ai/runs/:id`, and cancelling a run mid-turn ends the turn with status `cancelled`.

Run cancellation, resume, and approval records live under `/api/v1/ai/runs` and `/api/v1/ai/approvals`. The old `/api/chat` and `/api/v1/chat` endpoints are retired. Site provider keys are configured in Studio (Settings → Secrets); shared provider keys can be enabled by the system administrator. `ai.chat` remains experimental while authorization and durable-effect risks are still open.

### Tool Catalog (`internal/api/ai/tools.go`)

`BuildToolCatalog()` is the canonical source for chat tools. Each non-child DocType contributes typed `_find`, `_list`, `_get`, `_create`, and `_update` tools. The system catalog also includes analytics, DocType draft, script, and view tools. Create/update and administrative mutations require confirmation and recent authentication where configured. Record mutations use the kernel command path; reads and domain-specific system tools retain their owning service contracts.

### Multi-Round Tool Execution Loop

The execution loop is `finish_reason`-driven (industry standard — same pattern as Anthropic SDK, OpenAI SDK, Vercel AI SDK, LangChain):

```
while round < MaxRounds:
    call AI (WITH tools always)
    switch finish_reason:
        case "stop"        → return final response
        case "tool_calls"  → execute tools, feed results back, loop
        case "length"      → return truncated response
        case "content_filter" → return policy message
```

**Safety nets** (all thresholds configurable via `AIConfig`, per-model defaults + site overrides):
- Max rounds (fallback cap, not primary termination)
- Stall detection (3× identical tool call → specific nudge injected)
- Tool error circuit breaker (5 errors → force model to respond)
- Context compaction at 80% token budget (preserves system prompt + first user message)
- Tool result size cap (4KB per result, head+tail preservation)
- HTTP timeout + exponential backoff retry on 429/503
- Textified tool call detection (scans for `<｜｜DSML｜｜tool_calls>` in content — retries with `tool_choice: "required"`)
- Narrate-then-act detection (GPT-4o false finish — re-prompts with tool_choice escalation)

### AI Configuration (`internal/api/ai_config.go`)

`AIConfig` struct with per-model defaults + site-level overrides from `_kora_secret` (keys prefixed `ai.`):

```go
type AIConfig struct {
    MaxRounds, TokenBudget, MaxToolResultChars, StallThreshold, MaxToolErrors int
    CompactionThreshold float64  // 0.0-1.0
    MaxTokensPerCall, HTTPTimeoutSec, MaxRetries, RetryBackoffMs, HistoryLimit int
}
```

Model-specific defaults: GPT-4o (120K budget), Claude Sonnet (190K), DeepSeek V4 (120K).

### AI Audit Trail

AI-created records use `owner = <authenticated_user>` (for permissions) and `modified_by = "ai-assistant"` (for audit). Query `WHERE modified_by = 'ai-assistant'` to find all AI-created records.

### Safe Access Layer

All AI response parsing uses safe helpers (`safeGetString`, `safeGetMap`, `safeGetSlice`) — no bare type assertions. Prevents panics from unexpected provider response shapes (nil content, empty choices, missing finish_reason, DeepSeek `reasoning_content`).

### Tool Name Parsing

Uses suffix matching against known operations (`_find`, `_list`, `_get`, `_create`, `_update`, `_delete`) instead of `strings.SplitN(name, "_", 2)`. This correctly handles multi-word doctype names like "Work Order" → `work_order_create`.

### ORM Error Handling

Database errors are parsed via `db.Dialect.ParseError()` — dialect-neutral:
- MySQL: error 1062 (Duplicate) / 1364, 1048 (NOT NULL)
- LibSQL/SQLite: constraint violation messages (UNIQUE/NOT NULL constraint failed)
- Converted to `doctype.ValidationError` with user-friendly field labels

### Doctype Creation Safety

- `create_doctype_draft` ALWAYS sets `status: "Draft"` — no migration runs, no table created
- Human must review and activate via Versions admin panel
- Config version stores: `status: Draft`, `is_active: 0`, `label: "Created X via AI (Draft)"`
- Confirmation UX: AI validates → summarizes in 2-3 lines → asks "Create as draft?" → waits for user confirmation → creates

### Frontend Chat Widget

Implemented in Studio (kora-ui): `src/components/chat/ChatWidget.tsx` (floating panel) and `useChat.ts`, which restores the context-scoped transcript and sends new turns through `POST /api/v1/ai/chat` using the shared API client. The Engine contract is the chat endpoint above.

### MCP Server (`internal/mcp/server.go`)

Separate from chat API. Auto-generates MCP tools from the doctype registry for use with Claude Desktop, Cursor, etc. over stdio transport. The server is experimental and, for tenant tool projection, currently behaves as a validation/execution bridge rather than a standalone agent runtime.

## Extensibility System

Kigae provides a comprehensive extensibility system for customizing application behavior without modifying core code.

### Script Engine (`internal/script/`)

JavaScript runtime: QuickJS compiled to WebAssembly and run under wazero (default build). Each execution has a heap cap, enforced from `EmbeddedConfig.MaxRAM` (default 128 MB). Build with `-tags gojascript` for the goja fallback, which is removed one release after the switch. Scripts run sandboxed with HTTP/domain allowlists. Disabled by default — enable with `KORA_SCRIPTS_ENABLED=true`.

- **Script types**: Event hooks, custom API methods, scheduled scripts, and computed fields. Automations are defined and run by the Engine v2 workflow system; scripts are not workflow steps.
- **Sandboxing**: Memory limits, CPU limits, timeout enforcement, no filesystem or network access
- **Time limit**: each script runs for its own `timeout_ms` (default 5 s, `KORA_SCRIPT_TIMEOUT_MS`), up to a ceiling equal to the HTTP write timeout (`KORA_WRITE_TIMEOUT`, default 60 s) and never above 4 min. A script stopped at its limit fails with `script "<name>" stopped at its time limit of …`, naming the ceiling.
- **Admin UI**: the script editor, test runner and console log viewer are in Studio (Settings → Scripts)

### Event Hooks

Scripts can hook into document lifecycle events:

| Hook | Trigger |
|------|---------|
| `before_insert` | Before a document is created |
| `after_insert` | After a document is created |
| `before_save` | Before a document is saved (create or update) |
| `after_save` | After a document is saved |
| `before_delete` | Before a document is deleted |
| `after_delete` | After a document is deleted |
| `on_submit` | When a document is submitted via workflow |
| `on_cancel` | When a document is cancelled via workflow |

Hooks receive the document as context and can modify it, validate it, or perform side effects.

`after_insert`, `after_save` and `after_delete` run after the response, from a durable queue (`_kora_script_invocation`) written in the record's own transaction, so a committed save never loses its hooks. Each record's hooks run one at a time in the order they were queued (its commit order); a hook that is running or waiting to retry holds back only that record's later hooks, not other records'. A failing hook is retried up to 5 times with backoff and then marked `failed`; a hook that could not start because the tenant's script slots were busy is retried without using an attempt.

Without durable hook storage (a transaction with no `_kora_script_invocation` store, which the tenant runtime always wires when scripts are enabled), after hooks go to the process-local in-memory queue (`internal/engine/async_hooks.go`). It has one consumer, so hooks run one at a time in the order they were queued; hooks two concurrent requests queue for the same record follow enqueue order, not commit order. When it is full (count or bytes), the post-commit caller waits for space instead of dropping the hook, and the request ending does not cancel that wait. A hook is lost only on an oversized payload or a queue closed for shutdown (and anything still queued when the drain times out); each is logged at error level and counted in `async_hook_enqueue_failed`.

### Custom API Methods

Register custom REST endpoints implemented in JavaScript. Accessed at `/api/v1/x/:site/:method_name`. Useful for custom business logic, integrations, and specialized queries.

### Automations

Record-triggered automations are configured in the Automations workspace. Their effects use registered Engine actions and are validated, previewed, and published through the v2 workflow API. Do not add a second script-based workflow executor or load the retired document workflow configuration.

### Scheduled Scripts

Cron-style scheduled jobs written in JavaScript. Configured via the Extensions admin panel with standard cron expressions. Each scheduled script has its own sandboxed runtime.

### Pack Scripts

A pack's `scripts/<DocType>/<event>.js` binds only to a DocType the pack defines, or one defined by a pack in its transitive `requires` closure; otherwise the import is rejected naming the file and the DocType. Each owned row is named `<pack>__<DocType_with_underscores>_<event>` (or `<pack>__<file>` for unbound scripts) and records its `owner_pack`, so two packs' hooks on one DocType/event both run and neither overwrites the other. A pack library `scripts/lib/<name>.js` is stored as `lib_<name>` with its owner: importing a library owned by another pack is rejected, and a library must be define-only (no top-level side effects), which is a documented expectation, not enforced.

### Webhook Extensions (`internal/webhook/`)

- **Outgoing webhooks**: Trigger HTTP calls to external services on document events (create, update, delete, submit, cancel). Configure payload templates, headers, and retry policies.
- **Incoming webhooks**: External services can push data to Kigae via signed webhook endpoints. Each endpoint validates a secret token before processing.

### Extension Auth

Extensions authenticate via:
- **API keys** — generated in the Extensions admin panel, scoped to specific doctypes and operations
- **Webhook secrets** — shared secrets for incoming webhook verification (HMAC-SHA256)
- **Session tokens** — existing user sessions for UI-triggered extensions

This surface is permission-gated and auditable, but it is not a general-purpose plugin runtime or unchecked code execution environment.

### Script and pack trust model (current)

**Script and pack authors are trusted.** A script runs author-provided JavaScript with the authority of the user whose action triggered it. The sandbox caps RAM, CPU and time and withholds filesystem and arbitrary network access, but it is **not** an adversarial-isolation boundary — anyone who can author or install a script or a pack (a workspace admin, whoever a site owner installs a pack from, a contractor or a compromised admin credential) is inside the trust boundary. Scripts are off by default (`KORA_SCRIPTS_ENABLED`); enabling them, or installing a pack that ships scripts, is a decision to trust those authors. This is adequate for self-hosted single-tenant deployments where the site owner controls who writes and installs scripts; it is not sufficient for untrusted third-party code or the multi-tenant adversarial isolation Kigae Cloud needs before shared-process scripting ships (WASM epic, #843).

Consequences for review: in-engine controls around scripts — e.g. the SSRF/private-IP block on `kora.http` egress (#844) — are **defense-in-depth against footguns, not a boundary against a hostile author**. But trusting one pack author to install pack A must still not let pack B silently rewrite A's library/globals or bind a hook to a doctype it does not own; that cross-pack gap is a real defect even under this model (#847 library isolation, #848 pack script binding).

## API Versioning

The REST API is versioned via URL prefix:

| Prefix | Status |
|--------|--------|
| `/api/v1/` | Stable — backward compatible |
| `/api/` | Legacy — redirects to `/api/v1/` |

Versioning ensures that integrations built against `/api/v1/` continue to work across core updates. New features are added to the stable API without breaking changes.

All endpoints documented in the auto-generated OpenAPI 3.0 spec at `/api/swagger-ui` (uses `/api/v1/` base path).

## SDKs

Kigae provides two official SDKs for building integrations:

- **Go SDK** (`sdk/`): `import "github.com/asenawritescode/kora/sdk"` — full CRUD client, filter building, connection pooling. Use for Go services that need to interact with Kigae programmatically.
- **TypeScript SDK** (`@kora/sdk`): Available on npm, integrates with any JS/TS runtime (Node, Bun, Deno, browser). Full type safety with generated TypeScript types from doctype definitions.


## ORM Document Model

Documents are `map[string]any`. Parent document names are auto-generated: `PREFIX-NNNN` via `SELECT COUNT(*)` (prefix = first 4 chars of single-word names, first-letter-of-each-word for multi-word). Child row names use ULID: `PREFIX-<ulid>` (26-char sortable unique ID, no DB query needed). System columns on every table: `name`, `owner`, `creation`, `modified`, `modified_by`, `doc_status`, `idx`. Child tables add: `parent`, `parentfield`, `parenttype`. Table names are backtick-quoted for SQL safety (spaces in names like "Work Order").

`Insert(dt, doc, owner, modifiedBy)` — `modified_by` tracks the actor. REST API passes `owner` (user creating directly); AI Chat passes `"ai-assistant"` for audit trail.

## Multi-Tenancy

**MySQL**: Each site = separate database. Complete isolation.  
**LibSQL**: Every LibSQL site resolves to the shared `DB_DSN` database, and business tables are not tenant-prefixed, so a LibSQL deployment serves exactly one tenant. Activation claims the database in `_kora_database_owner` and refuses any second tenant (`site.ClaimDatabaseOwner`).

System console API at `/console` sees all sites (SystemGuard, env var credentials). Workspace API access is per-site (SiteGuard, per-site `_kora_user` table). Console auth uses Bearer tokens, separate from workspace session auth.

## SQL Dialect (`internal/db/` package)

All SQL must go through the Dialect; never hardcode database-specific syntax.

The `db.Dialect` interface abstracts all DB-specific SQL generation for MySQL and LibSQL:
- DDL: `CreateTable`, `AddColumn`, `ColumnType`, schema introspection (`LoadSchema` via INFORMATION_SCHEMA vs PRAGMA)
- DML: `UpsertClause` (ON DUPLICATE KEY UPDATE vs ON CONFLICT DO UPDATE), `InsertOrIgnorePrefix`
- Error parsing: `ParseError` (MySQL error codes vs SQLite constraint messages)
- `SystemTableSQL()` returns all 11 `_kora_*` CREATE TABLE statements per dialect

Dialect is resolved once at startup via `db.Resolve(common.DBType)` and threaded through all packages.

## Config is DB-Sourced

No YAML files for site config. `CommonConfigFromEnv()` builds all config from `KORA_*` environment variables. Sites are discovered from `_kora_site_registry` (see Startup Flow). YAML doctype files are used only for bulk import/export (`internal/cli/config_impl.go`).

Key environment variables for extensibility and analytics:
- `KORA_SCRIPTS_ENABLED` — Enable the JS script engine (default: `false`)
- `KORA_ANALYTICS_CHANNEL_SIZE` — Per-tenant in-memory change-event queue capacity (default: `1000`, max `10000`)
- `KORA_ANALYTICS_MAX_EVENT_BYTES` — Largest encoded change event accepted by the bus (default: `1048576`)
- `KORA_ANALYTICS_MAX_SUBSCRIBERS` — Process-wide listener limit on the in-memory bus (default: `4096`)
- `KORA_ANALYTICS_PROCESS_MAX_QUEUED_BYTES` — Process-wide byte budget for queued change events (default: `512 MiB`, max `4 GiB`; falls back to `KORA_ANALYTICS_MAX_QUEUED_BYTES`)
- `KORA_NATS_SUBJECT_PREFIX` — Event subject tree `<prefix>.>` captured by the JetStream event stream (default: `kora`)
- `KORA_NATS_DEAD_LETTER` — Literal dead-letter subject, stored by the event stream but outside every consumer filter (default: `<prefix>_deadletter`; was `kora.deadletter`). Startup rejects a value the consumer filter (default `<prefix>.>`) matches, which would re-consume dead letters in a loop
- `KORA_STORAGE_BACKEND` — Attachment storage backend: `local` or `s3` (default: `local`)
- `KORA_STORAGE_LOCAL_PATH` — Local storage root dir (default: `.`)
- `KORA_STORAGE_S3_ENDPOINT` / `_REGION` / `_BUCKET` / `_ACCESS_KEY` / `_SECRET_KEY` — S3-compatible backend config
- `KORA_STORAGE_S3_USE_SSL` — TLS to S3 endpoint (default: `true`)
- `KORA_STORAGE_S3_PUBLIC_URL` — Optional public base URL (else presigned URLs are used)
- On startup, S3-compatible backends are checked and the bucket is created idempotently when missing.
- `KORA_INTEGRATION_TOKEN` — the one secret shared with Cloud (same value in both); it replaced the separate management, artifact, provisioning, identity, reload, AI gateway and events tokens, which are no longer read (startup warns if they are still set)
- `KORA_ENGINE_CLOUD_IDENTITY_URL` — Cloud sign-in handoff redemption endpoint; requires `KORA_INTEGRATION_TOKEN` (unset: startup WARN and `POST /api/auth/cloud/handoff` answers 503 `auth.cloud_handoff_unconfigured`). Local dev: `http://127.0.0.1:8081/internal/identity/handoff/redeem`
- `KORA_MAX_UPLOAD_MB` — Per-file upload cap (default: `50`)
- `KORA_CLOUD_USAGE_URL` — Cloud usage endpoint; when set each tenant posts its record count and database size every `KORA_CLOUD_USAGE_INTERVAL` (default 6h, min 10m) using `KORA_INTEGRATION_TOKEN`
