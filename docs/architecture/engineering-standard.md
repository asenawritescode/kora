# Architecture philosophy and engineering standard

Status: proposed; review with the existing target-state specification before adoption.
Writing: ASD-STE100 principles (not certified compliance).

## Purpose
Software adapts to the business. Kora provides a shared runtime for business information systems. Keep the runtime independent of industries, delivery technologies and infrastructure providers. Prefer a modular monolith and simple self-hosting.

## Model
Definition describes resources, operations, constraints and presentation. Operation expresses verified intent. State is authoritative relational business information. Fact records an occurrence. Projection presents authorized information. This is a descriptive model, not a new runtime or replacement for existing contracts.

## Laws
1. Give each resource one authoritative owner.
2. Route business changes through explicit operations and approved transaction boundaries.
3. Enforce identity, scope, authorization and invariants at the authoritative boundary.
4. Use one coherent runtime generation per operation. Separate drafts, published definitions, desired state and observed state.
5. Commit local state and required durable records atomically. Make external effects, retries and uncertain outcomes explicit.
6. Apply equivalent read policy to queries, events, exports, analytics, AI and offline data.
7. Use versioned public contracts. Do not import private implementations across module boundaries.
8. Keep application shells, generic renderers and UI primitives independent of business domains.
9. Extend by composition and declared contribution points, not by core patches or implicit override order.
10. Preserve tenant customizations and business history during upgrades. Detect conflicts before activation.
11. Limit extension grants, execution time, memory, network and storage access.
12. Verify requirements with contract, isolation, recovery, concurrency, upgrade and resource tests.

## Extension design
Use the existing module and capability contracts. A package can contribute modules, resource definitions, operations, queries, events, pages and controlled overlays. Resolve dependencies and permission grants before activation. Pin approved artifacts. Separate publisher definitions from tenant overlays. Disable new work before draining and removing a module. Preserve business data.

Prefer settings, then configuration, then restricted functions, then plugins or external services. Do not require developers to understand internal leases or transaction machinery for simple customization. A plugin uses a public SDK, not raw database connections or unrestricted host access.

## Interface design
The shell provides session, routing, navigation, theme, accessibility and error handling. The loader resolves versioned contributions, loads approved components on demand and releases resources. UI primitives are domain neutral. Semantic components use primitives. Domain components use both, never the reverse.

Support declarative pages, trusted composed pages using public in-house components, and isolated external pages. Dynamic imports are not a security boundary. Untrusted executable web content requires separate-origin isolation and a restricted capability bridge. Native mobile extensions ship through approved app releases; use declarative mobile pages for dynamic contributions. Share semantic contracts, not renderer code.

## Change policy
Record the problem, ownership, invariants, affected public contracts, migration, security and verification. Establish existing behavior before cutover. Remove superseded paths only after acceptance tests pass. Do not add a parallel runtime or a new abstraction without demonstrated need. Keep the existing architecture specification authoritative until changes are approved.

## Acceptance
An independent developer can build, customize, install, upgrade and disable a business plugin using documented capabilities without modifying core source. Existing history and tenant overlays survive upgrades. Engine, web, mobile and SDK pass compatible contract tests.

## References
- Parnas, On the Criteria to Be Used in Decomposing Systems into Modules: https://doi.org/10.1145/361598.361623
- Cockburn, Hexagonal Architecture: https://alistair.cockburn.us/hexagonal-architecture/
- Dynamic Consistency Boundaries: https://dcb.events/
- Backstage frontend architecture: https://backstage.io/docs/frontend-system/architecture/index/
- VS Code contribution points: https://code.visualstudio.com/api/references/contribution-points
- Android architecture: https://developer.android.com/topic/architecture
- Android offline-first: https://developer.android.com/topic/architecture/data-layer/offline-first
- Odoo developer documentation: https://www.odoo.com/documentation/19.0/developer.html
- Frappe hooks: https://docs.frappe.io/framework/user/en/python-api/hooks
- OWASP third-party JavaScript management: https://cheatsheetseries.owasp.org/cheatsheets/Third_Party_Javascript_Management_Cheat_Sheet.html
