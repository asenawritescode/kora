# Engine public API inventory

Concise inventory of the Go contract and SDK packages and the HTTP surfaces they describe. This records the current source boundary; endpoint availability can be conditional on Engine composition and enabled capabilities.

## Packages and contract artifacts

- `github.com/asenawritescode/kora/contract` is the provider-neutral public contract package. `contract/schema/engine-v1.json` and `engine-v2.json` are schema roots; `contract/generated/engine-v1.ts` and `engine-v2.ts` are generated TypeScript projections. Contract types are grouped below by wire family.
- `github.com/asenawritescode/kora/sdk` is a separate Go module (`./sdk`). `sdk/tenant` is actor-authenticated business access; `sdk/management` is service-token platform management. Credentials and base URLs are deliberately configured independently.

## HTTP routes and contract families

The table summarizes the principal contract-backed route families. Other public route groups include authentication, dashboard/report/metrics, system configuration and metadata, scripts, and channels; `route-inventory.json` is authoritative for the complete registered route set.

| Surface | Routes | Primary contract types |
|---|---|---|
| Business resources (`/api` and compatibility `/api/v1`) | `GET/POST /{doctype}`, `GET/PUT/DELETE /{doctype}/{name}`, `GET /{doctype}/{name}/history`; plus module query/projection and reconciliation routes | Resource/document payloads; `PublishedQueryRequest`, `QueryResult`, `ApplicationCatalog`, `OperationReceipt`, business reconciliation types |
| Requests (`/api/v2`) | `GET/POST /requests`; `GET /requests/{id}`; response, reassignment, cancel, read, history and response-detail subroutes | `SubmitRequest`, `RequestFilter`, `RequestView`, `RespondRequest`, `ResponseReceipt`, `ReassignRequest`, `CancelRequest`, `RequestHistoryEntry`, `ResponseDetail` |
| Workflows (`/api/v2`) | Definition validate/preview/publish/list/read; preview and capability reads; instance start/list/read/history/reconcile/cancel | Workflow definition, `StartWorkflow`, `WorkflowInstance`, `WorkflowHistoryEntry`, `ReconcileWorkflow`, command metadata |
| Published module execution and offline sync (`/api/v2`) | Catalog, published operation execution and lookup/receipt; offline capabilities, intents, bootstrap and pull | `ApplicationCatalog`, published query/operation/projection types, `OfflineIntent*`, offline operation and sync types |
| Tenant management (`/api/management/v2`) | Capabilities; tenant inspect/resolve; directory resolve; package validate; provision, package, state, delete, invitation, module lifecycle and member operations; operation read/reconciliation | `ManagementCapabilitiesV2`, `TenantDescriptorV2`, `SiteDirectoryEntryV2`, package types, `ManagedOperation`, tenant command/plan/inspection types |
| Platform console | `/api/console/login`, `/change-password`, `/sites` and site update/delete | Console-specific JSON payloads; not represented as the main `contract` schema family |

Business resource routes are registered under both `/api` and `/api/v1`; `/api/v2` request, workflow and published-operation paths are distinct. Management mutation/read routes are bearer-authenticated and only registered when their operation capabilities are composed. The credential-free management inspection handler separately registers tenant inspection, alias/directory resolution, and package validation.

## Constructors and entry points

- `contract.NewError(Code, message)` builds the standard typed error; `NewID`, `NewEventID`, `NewCommandID`, `NewOperationID`, and `NewCorrelationID` create ULID identifiers. Parse functions validate typed IDs. `NewRuntime` creates the capability registry; `NewStaticIssuer` creates a grant-backed handle issuer. Module execution helpers include `NewModuleExecution` and `NewCommandModuleExecution`.
- `sdk/tenant.NewClient(tenant.Config) (*tenant.Client, error)` configures the actor token source, site, base URL, and optional `Doer` transport (with `http.Client` as the default implementation). `(*Client).WithScope(contract.BusinessScope)` returns an immutable `ScopedClient` used for catalog/query/projection, published execution, workflow and reconciliation calls.
- `sdk/management.NewClient(management.Config) (management.Client, error)` configures the management base URL, service token source and optional `Doer` transport (with `http.Client` as the default implementation). Its interface covers pack validation, tenant provision/inspection/package/state/delete, operation polling/reconciliation, directory resolution, module lifecycle/inspection, and member planning/grant/revoke.
- Script execution types (`ExecuteRequest`, `ExecuteResult`) are data passed to an Engine host; they are not remote HTTP clients.

## Interfaces

- `contract.EventPublisher`, `CommandBus`, `Consumer`, and `Handler` define provider-neutral event/command delivery. `ResourceRegistry` and `ModuleStore` define contract-level resource/module access.
- Capability boundaries: `CapabilityHandle`, `HandleIssuer`, `BusinessReferenceResolver`, and related provider-handle interfaces. Offline sync exposes `OfflineStore`; identity includes `AuthProvider`.
- `sdk/tenant.TokenSource` and `sdk/management.TokenSource` both use `Token(context.Context) (string, error)` but represent separate actor and management credential domains. Each has a function adapter `TokenSourceFunc`.
- `sdk/tenant.Doer` and `sdk/management.Doer` define the exported transport seam `Do(*http.Request) (*http.Response, error)`. These request and response types are allowed only on this method; the client configs expose `Doer`, while the clients adapt it internally to `http.Client`.
- `sdk/management.Client` is the public management client interface. The tenant client is concrete (`*tenant.Client`) with its scope-bound view (`*tenant.ScopedClient`).
- Script host interfaces in `sdk`: `DocProvider`, `SecretProvider`, `HTTPProvider`; `KoraProvider` composes all three.

## Transport types

- Shared envelopes and metadata: `contract.Error` with stable `Code`, `Status`, `CommandEnvelope`, `EventEnvelope`, `CommandResult`, `TaskReceipt`, `Delivery`, `ActorContext`, `CommandMeta`, `PageRequest`, `Page[T]`, `SubjectRef`, and `SchemaRef`.
- Typed IDs include tenant, principal, request, assignment, decision, workflow instance/definition/step, operation, deployment, database server, idempotency key, revision, and opaque page cursor.
- Domain transport families include request/assignment/response/history; workflow; module/catalog/query/projection/operation receipt; tenant management and durable operation; package manifest/files/validation; channel session/chat; configuration snapshots/drafts; reports, dashboards, metrics; and offline intent/sync/conflict records.
- Script/extension transport records in `sdk` include `ScriptRecord`, `ExecuteRequest`, `ExecuteResult`, `LogEntry`, `ExtensionRecord`, and `DeliveryRecord`. Script HTTP passthrough uses `HTTPRequest` and `HTTPResponse` (`Status`, headers, text and byte body).
- SDK HTTP methods exchange JSON contract values using the Engine `{data, meta}` success and `{error, meta}` error envelopes and return `RemoteError` for remote failures.

## Source of truth

Route composition: `internal/api/router.go`, `requests_api.go`, `workflow_api.go`, `internal/engine/application_routes.go`, and the management handlers. Wire definitions: `contract/`, with schemas and generated TypeScript beside it. SDK signatures and transport: `sdk/tenant/client.go`, `sdk/management/client.go`, and `sdk/*.go`. The generated [route inventory](route-inventory.json) records the exact registered route set, including compatibility routes and conditional registrations.
