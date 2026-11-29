# Engine worker and background SQL admission inventory

Audited against the Engine source tree on 2026-11-28 (after the event-driven workers change). This inventory covers
production worker compositions, lifecycle-owned background work, and CLI
maintenance entry points. It distinguishes SQL admission from in-memory,
network, and future workers so later groups are not pulled forward implicitly.

## Engine-composed work

| Worker or path | Owner and bound | SQL admission boundary | Other pressure boundary / notes |
|---|---|---|---|
| Outbox publisher (`RunOutboxPublisher`) | Tenant runtime generation; commit wake plus 5 min sweep | Separate permit for each selection, claim, attempt lookup, payload lookup, retry/terminal update, and backlog query | Provider publish runs after SQL admission is released; batch and payload limits; fenced-lease-loss counter |
| Local outbox dispatcher (`RunWebhookOutboxDispatcher`) | Tenant runtime generation | Dispatcher admits selection and receipt/local transaction; webhook adapter admits its own SQL phases | HTTP delivery does not retain a DB permit; bounded batch/bytes and transactional receipt where configured |
| Durable scheduled occurrences (`scheduler.Scheduler`) | Tenant runtime generation; its internal workers are canceled and joined | One active-work permit across a scheduled local unit, with bounded DB lease; backlog sampler acquires separately | Bounded job concurrency, occurrence persistence, lease fencing, uncertain outcomes and sampled backlog |
| Human request/workflow recovery (`HumanWaitRecoveryWorker`) | Tenant runtime generation | One permit per bounded pass (request expiration and terminal/timer/signal continuation batches) | Batch 25; human-wait commit wake, 5 min sweep, wait until the next due time; durable scanner wakes unloaded tenants |
| Tenant session cleanup (`auth.SessionManager`) | Tenant runtime; cache-only sweep is in memory | One permit for the paired expired-session and magic-link cleanup statements | Cache sweep every 30 s, database cleanup every 5 min; cache entry and bytes are locally and process-wide bounded |
| Process session cleanup (`auth.SessionManager`) | Process resource owner; canceled/joined before platform DB close | Same paired-cleanup admission against the platform endpoint | Cache-only sweep is in memory |
| Authenticated tenant HTTP and request API | HTTP request lifecycle | Router middleware admits after tenant resolution and before session authentication; handlers reuse the request permit | Bounded active requests/waiters/deadline; stream and upload bodies use separate budgets |
| Tenant activation/reload | Engine runtime coordinator | Platform directory operations and tenant activation/connect/bootstrap/schema work are separately admitted; no nested platform/tenant permits | Activation waiters and resident/retiring runtimes are bounded |
| Directory consumer and optional NATS relay | Process owner | One platform permit per registry call; callbacks run after release; relay inherits the same admission | Bounded pages, cursor, wake queue; 1 s tick without NATS, 5 min with NATS |
| Cold durable-work scanner | Process owner | Separate platform permit per scan operation and one tenant endpoint permit for each cold probe | Bounded page size, at most one cold tenant probe at once, persisted cursor and capacity retry; 30 min reconciliation with NATS schedules, 15 s sweep without NATS (see the trigger table) |
| Directory lag monitor and platform readiness | Process owner / request | Platform endpoint permit per query/probe | Bounded context and interval; no tenant or SQL labels in metrics |
| Pending deletion recovery | Process owner; joined before platform DB close | One platform permit for each bounded retry pass | 5 min sweep, 30 s after a failed pass; attempts, failures and admission deferrals counted |
| Onboarding background provisioner | `ConsoleHandler`; at most 32 concurrent jobs, canceled and joined at shutdown | Platform/tenant work admitted around each persistence, lookup and installation unit | Provisioning intent persists; automatic restart resumption is a later G5/G7 recovery gate |
| Console/background site database provisioning | Synchronous console handler or bounded onboarding worker | The console route/worker holds platform work admission; Engine composition adds tenant maintenance admission when the endpoint differs and reuses the existing platform permit when both endpoints are the same | Capacity exhaustion returns a retryable HTTP response or keeps the durable onboarding job retrying; CLI `kora setup` reserves both endpoints and deduplicates a shared endpoint. |
| Async script hooks | Process-owned bounded queue and consumer | Tenant work is acquired after resolving the pinned tenant runtime and before the script's SQL work | Count, estimated bytes, item bytes and script concurrency/time are bounded; runtime handle pins DB until completion |
| CLI `site-directory`, analytics, migration, config, and initial setup commands | Command context | Platform lookups and tenant operations admitted; setup site provisioning reserves platform and tenant maintenance endpoints once each (deduplicated when shared), then config/schema import uses the tenant heavy-maintenance lane | Directory listing keyset-pages at 500; output streams instead of materializing all tenants |

## Bounded work without SQL

| Component | Ownership and bound |
|---|---|
| Event `MultiBus` fanout and local realtime queues | Tenant-owned and joined; listener count and conservative queued bytes capped; queue age is reported as an upper bound |
| NATS realtime bridge and outbox side-effect consumer | Tenant-owned and joined; application queues/subscriptions bounded; durable SQL source remains replay authority |
| Cloud analytics relay | Tenant-owned and joined; bounded subscriber queue and HTTP client timeout; it performs no tenant SQL |
| System-session cleanup | Process-owned and joined; it only removes expired in-memory entries |
| Script runner | Tenant-specific active execution and waiter limits, global tenant-gate cap, and context timeout; `MaxRAM` is a per-execution heap cap enforced by QuickJS (default); the goja fallback (`-tags gojascript`) treats it as advisory |

## Admission-aware workers

`notifications.NewWorkerWithAdmission` is composed for request notifications
(`internal/engine/request_notifications.go:101`), and `workflow.ExecutionWorker`
is composed for tenant workflows (`internal/engine/workflow_runtime.go:376`).
Both admit each SQL phase through the background lane. Their triggers are in the
table below.

## Worker triggers

Every timer below is a safety net. A committed write, a NATS wake or a
scheduled message does the work first. `sweep.Timer` applies ±20 % jitter to
each sweep (`internal/sweep/sweep.go:78`).

| Worker | Trigger and timer | Code |
|---|---|---|
| Outbox publisher | Commit wake; 5 min sweep | `tenant_workers.go:191`, `:204`, `:221` |
| Webhook outbox dispatcher | Commit wake; 5 min sweep | `tenant_workers.go:250`, `:260` |
| Request notification dispatcher | Commit wake; 5 min sweep; wakes delivery after planning | `tenant_workers.go:273`, `:277` |
| Request notification worker | Delivery wake; 5 min sweep; after a failed pass retries after 1 s, doubling to 30 s | `tenant_workers.go:303`, `:308` |
| Workflow trigger dispatcher (also run by the fact consumer) | Outbox wake; 5 min sweep | `workflow_triggers.go:81`, `engine/fact_consumer.go:102` |
| Workflow execution worker | Workflow wake; 5 min poll default; due-time wait | `workflow_runtime.go:374`, `:376`; `workflow/execution_worker.go:98-110` |
| Human wait recovery | Human-wait wake; 5 min sweep; due-time wait | `engine/human_wait_recovery.go:40`; `workflow/human_wait_worker.go:66-73` |
| Fact refresher | Facts wake; 5 min sweep | `facts/refresh.go:22`, `:78`; `engine/fact_consumer.go:73` |
| Fact rebuild runner | Facts wake; 5 min sweep | `facts/rebuild_runner.go:18`, `:47`; `engine/fact_consumer.go:87` |
| Fact model sync | Runs at start; retries every 30 s until it succeeds | `engine/fact_consumer.go:19`, `:45` |
| Fact drift checker | No wake; pause of 10 to 15 min between runs | `facts/drift.go:37`, `:127` |
| Management worker | Operation wake; 5 min jittered sweep; early wake at the next lease expiry | `engine/management_runtime.go:25`; `management/worker.go:118-135` |
| Pending deletion recovery | Deletion wake in this process; 5 min sweep; 30 s after a failed pass | `engine/deletion_worker.go:18`, `:21`, `:98`; `engine/http_process.go:280` |
| Durable lifecycle hooks | Commit wake; 5 min sweep; 1 s after a failed claim | `engine/durable_lifecycle_hooks.go:31`, `:33`, `:91` |
| Durable scheduled jobs (`scheduler.Scheduler`) | No wake; sleep until the stored next run; claim retry 250 ms to 15 s backoff | `scheduler/scheduler.go:420-520` |
| Scheduler backlog sampler | 5 min sweep; metrics only | `scheduler/scheduler.go:299` |
| Outbox archiver | Daily; first run at a random point in the first hour | `engine/outbox_archive.go:14`, `:33` |
| Session cache sweep | In memory every 30 s; database rows and rate limits every 5 min | `auth/session.go:57-58`, `:660-662` |
| Console session cleanup | Every 10 min | `auth/system.go:26`, `:190` |
| Usage reporter | Every 6 h by default; minimum 10 min | `usage/config.go:15-16`; `engine/tenant_services.go:909` |
| Directory consumer | 1 s tick without NATS; 5 min tick with NATS plus relayed revision wakes | `engine/directory_feed.go:56`, `:65`, `:73` |
| Directory relay (NATS) | Local directory change wake; 5 min sweep; 1 s retry | `engine/directory_feed.go:20`, `:124-148` |
| Directory NATS-down check | Every 5 s while the broker is down; reads one revision row; no SQL while connected | `engine/directory_feed.go:25`, `:160-175` |
| Directory lag monitor | Every 5 s | `engine/directory_lag.go:101`, `:154` |
| Cold durable-work scanner | With NATS: 30 min reconciliation, and a NATS schedule per tenant. Without NATS: 15 s sweep. A woken tenant is activated from the wake consumer | `engine/durable_wake.go:33`, `:42`, `:158`; `engine/tenant_runtime_assembly.go:61`; `engine/durable_work_scanner.go:137`, `:176`, `:210` |
| Webhook worker | In-process event listener; no timer | `webhook/worker.go:110` |
| Async script hooks | Queue channel; 100 ms retry while admission is exhausted | `engine/async_hooks.go:289` |

## Audit boundary

This is a source-composition audit, not a distributed quota claim. Configured
per-replica allocations must sum within the physical database-server budget;
no in-process semaphore coordinates other replicas. The inventory does not
authorize deleting durable rows. Outbox history, analytics receipts/checkpoints,
local WAL, broker redelivery, and backups still lack one safe retained source
floor. Replay retention remains disabled until a monotonic floor, backup/restore
validation, every replay-source acknowledgment, and resumable cross-store
pruning are implemented and tested. PgBouncer and ProxySQL are not recommended
or considered validated.
