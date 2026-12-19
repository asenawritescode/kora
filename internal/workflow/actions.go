package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/policy"
)

// ActionKey identifies an immutable, versioned workflow action adapter.
type ActionKey struct {
	Name    string
	Version uint32
}

type ActionInput struct {
	Schema contract.SchemaRef `json:"schema"`
	Data   json.RawMessage    `json:"data"`
}

type ActionResult struct {
	Schema contract.SchemaRef `json:"schema"`
	Data   json.RawMessage    `json:"data"`
}

type ActionContext struct {
	Execution      policy.Execution
	BusinessScope  contract.BusinessScope
	CausationDepth uint16
	RequiredGrant  policy.Grant
	InstanceID     contract.InstanceID
	StepID         contract.StepID
	ExecutionID    string
	Subject        contract.SubjectRef
	IdempotencyKey contract.IdempotencyKey
	PinnedDispatch *contract.PinnedDispatch
}

type Action interface {
	Execute(context.Context, ActionContext, ActionInput) (ActionResult, error)
}

// ExternalFailureKind records only what an adapter can prove about an
// unsuccessful provider call. Unclassified errors remain outcome-unknown.
type ExternalFailureKind uint8

const (
	ExternalOutcomeUnknown ExternalFailureKind = iota
	ExternalNotAppliedRetryable
	ExternalNotAppliedPermanent
)

// ExternalActionFailure may be returned only when the adapter has evidence for
// the stated outcome. Wrapping a network error as NotApplied is unsafe unless
// the provider confirms rejection before applying the effect.
type ExternalActionFailure struct {
	Kind  ExternalFailureKind
	Cause error
}

func (e *ExternalActionFailure) Error() string {
	if e == nil || e.Cause == nil {
		return "external workflow action failed"
	}
	return e.Cause.Error()
}

func (e *ExternalActionFailure) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

type ActionClass string

const (
	ActionLocal    ActionClass = "local_transaction"
	ActionExternal ActionClass = "external"
)

// LocalActionExecutor must atomically validate the claim, invoke the domain
// operation, and persist workflow progress with its idempotency receipt.
type LocalActionExecutor interface {
	ExecuteLocal(context.Context, Claim, ActionContext, ActionKey, ActionInput, contract.StepID) (ActionResult, error)
}

type LocalActionFailureKind uint8

const (
	// LocalActionNotAppliedRetryable means the action transaction was rolled
	// back before its commit request; retrying cannot duplicate a local effect.
	LocalActionNotAppliedRetryable LocalActionFailureKind = iota + 1
	// LocalActionNotAppliedPermanent is a deterministic domain or validation
	// rejection known to have rolled back.
	LocalActionNotAppliedPermanent
	// LocalActionOutcomeUnknown means commit may have reached the database and
	// an operator-visible uncertain outcome must be persisted.
	LocalActionOutcomeUnknown
)

// LocalActionFailure carries transaction outcome evidence from an adapter.
// Plain errors remain conservatively uncertain for compatibility.
type LocalActionFailure struct {
	Kind  LocalActionFailureKind
	Cause error
}

func (e *LocalActionFailure) Error() string {
	if e == nil || e.Cause == nil {
		return "local workflow action failed"
	}
	return e.Cause.Error()
}

func (e *LocalActionFailure) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

type ActionRegistration struct {
	Key           ActionKey
	Class         ActionClass
	InputSchema   contract.SchemaRef
	OutputSchema  contract.SchemaRef
	RequiredGrant policy.Grant
	// AdvancesSubjectRevision marks a trusted local action that mutates its
	// bound workflow subject exactly once in the same transaction.
	AdvancesSubjectRevision bool
	External                Action
	Local                   LocalActionExecutor
	Capability              *contract.CapabilityAction
	ProviderID              string
	BindingRevision         uint64
	CallerModuleID          contract.ModuleID
	PinnedDispatcher        PinnedCapabilityDispatcher
	CapabilityLease         *contract.CapabilityLease
	LocalCapabilityLease    *contract.CapabilityLease
	CredentialResolver      ProviderCredentialResolver
}

// ProviderCredentialResolver resolves one secret reference at dispatch time.
// Implementations must return generic errors that do not contain secret values.
type ProviderCredentialResolver interface {
	ResolveCredential(context.Context, string) (string, error)
}

// Catalog is mutable only during assembly. Freeze is required before lookup
// and makes the action set stable for published definition validation.
type Catalog struct {
	mu      sync.RWMutex
	entries map[ActionKey]ActionRegistration
	frozen  bool
}

func NewCatalog() *Catalog { return &Catalog{entries: make(map[ActionKey]ActionRegistration)} }

// ActionResolver supplies trusted action metadata to definition validation.
// Runtime dispatch still requires the executable Catalog and its adapters.
type ActionResolver interface {
	Resolve(ActionKey) (ActionRegistration, error)
}

// ActionDefinitionCatalog is a validation-only view of compiled Go action
// registrations. It intentionally strips executable adapters and pinned
// provider leases, so it cannot be used by a workflow worker.
type ActionDefinitionCatalog struct {
	entries map[ActionKey]ActionRegistration
}

func NewActionDefinitionCatalog(registrations []ActionRegistration) (*ActionDefinitionCatalog, error) {
	catalog := &ActionDefinitionCatalog{entries: make(map[ActionKey]ActionRegistration, len(registrations))}
	for _, registration := range registrations {
		if registration.Key.Name == "" || len(registration.Key.Name) > 160 || strings.TrimSpace(registration.Key.Name) != registration.Key.Name || registration.Key.Version == 0 ||
			registration.InputSchema.ID == "" || registration.InputSchema.Version == 0 || registration.OutputSchema.ID == "" || registration.OutputSchema.Version == 0 ||
			!registration.RequiredGrant.Valid() || (registration.Class != ActionLocal && registration.Class != ActionExternal) {
			return nil, fmt.Errorf("action definition requires a versioned key, input/output schemas, class, and exact permission grant")
		}
		if registration.Capability != nil || registration.ProviderID != "" || registration.BindingRevision != 0 || registration.CallerModuleID != "" || registration.PinnedDispatcher != nil || registration.CapabilityLease != nil || registration.LocalCapabilityLease != nil {
			return nil, fmt.Errorf("tenant-bound provider action %s@%d requires the live Engine runtime for validation", registration.Key.Name, registration.Key.Version)
		}
		if _, exists := catalog.entries[registration.Key]; exists {
			return nil, fmt.Errorf("duplicate action %s@%d", registration.Key.Name, registration.Key.Version)
		}
		catalog.entries[registration.Key] = ActionRegistration{
			Key: registration.Key, Class: registration.Class,
			InputSchema: registration.InputSchema, OutputSchema: registration.OutputSchema,
			RequiredGrant:           registration.RequiredGrant,
			AdvancesSubjectRevision: registration.AdvancesSubjectRevision,
		}
	}
	return catalog, nil
}

func (c *ActionDefinitionCatalog) Resolve(key ActionKey) (ActionRegistration, error) {
	if c == nil {
		return ActionRegistration{}, fmt.Errorf("action definition catalog is nil")
	}
	registration, ok := c.entries[key]
	if !ok {
		return ActionRegistration{}, fmt.Errorf("unknown action %s@%d", key.Name, key.Version)
	}
	return registration, nil
}

func (c *ActionDefinitionCatalog) ValidateSchemas(schemas PayloadSchemaRegistry) error {
	if c == nil || schemas == nil {
		return fmt.Errorf("action definition catalog and schema registry are required")
	}
	for key, registration := range c.entries {
		if !schemas.Registered(registration.InputSchema) {
			return fmt.Errorf("action %s@%d input schema %s@%d is not registered", key.Name, key.Version, registration.InputSchema.ID, registration.InputSchema.Version)
		}
		if !schemas.Registered(registration.OutputSchema) {
			return fmt.Errorf("action %s@%d output schema %s@%d is not registered", key.Name, key.Version, registration.OutputSchema.ID, registration.OutputSchema.Version)
		}
	}
	return nil
}

func (c *Catalog) Register(reg ActionRegistration) error {
	if c == nil {
		return fmt.Errorf("action catalog is nil")
	}
	if reg.Key.Name == "" || len(reg.Key.Name) > 160 || strings.TrimSpace(reg.Key.Name) != reg.Key.Name || reg.Key.Version == 0 || reg.InputSchema.ID == "" || reg.InputSchema.Version == 0 || reg.OutputSchema.ID == "" || reg.OutputSchema.Version == 0 {
		return fmt.Errorf("action key and input/output schema versions are required")
	}
	if !reg.RequiredGrant.Valid() {
		return fmt.Errorf("action %s@%d requires one exact valid service grant", reg.Key.Name, reg.Key.Version)
	}
	pinned := reg.Capability != nil || reg.ProviderID != "" || reg.BindingRevision != 0 || reg.CallerModuleID != "" || reg.PinnedDispatcher != nil
	if reg.LocalCapabilityLease != nil && (reg.Class != ActionLocal || reg.LocalCapabilityLease.Validate() != nil || reg.LocalCapabilityLease.State != "active") {
		return fmt.Errorf("local capability lease is invalid for action %s@%d", reg.Key.Name, reg.Key.Version)
	}
	if pinned && (reg.Class != ActionExternal || reg.Capability == nil || reg.ProviderID == "" || reg.BindingRevision == 0 || reg.CallerModuleID == "" || reg.PinnedDispatcher == nil || reg.CapabilityLease == nil || reg.CapabilityLease.Validate() != nil || reg.External != nil || reg.Local != nil || reg.Capability.CapabilityName == "" || reg.Capability.OperationName == "" || reg.Capability.InputSchema != reg.InputSchema || reg.Capability.OutputSchema != reg.OutputSchema || reg.CapabilityLease.ProviderID != reg.ProviderID || reg.CapabilityLease.CallerModuleID != reg.CallerModuleID || reg.CapabilityLease.BindingRevision != reg.BindingRevision || reg.CapabilityLease.Operation != reg.Capability.OperationName) {
		return fmt.Errorf("pinned capability registration requires provider, revision, caller, operation schemas, and pinned dispatcher")
	}
	if (reg.Class == ActionExternal && ((!pinned && reg.External == nil) || (pinned && reg.External != nil) || reg.Local != nil)) || (reg.Class == ActionLocal && (reg.Local == nil || reg.External != nil || pinned)) || (reg.Class != ActionExternal && reg.Class != ActionLocal) {
		return fmt.Errorf("action adapter does not match declared class")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.frozen {
		return fmt.Errorf("action catalog is frozen")
	}
	if _, ok := c.entries[reg.Key]; ok {
		return fmt.Errorf("duplicate action %s@%d", reg.Key.Name, reg.Key.Version)
	}
	c.entries[reg.Key] = reg
	return nil
}

func (c *Catalog) Resolve(key ActionKey) (ActionRegistration, error) {
	if c == nil {
		return ActionRegistration{}, fmt.Errorf("action catalog is nil")
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.frozen {
		return ActionRegistration{}, fmt.Errorf("action catalog must be frozen before use")
	}
	reg, ok := c.entries[key]
	if !ok {
		return ActionRegistration{}, fmt.Errorf("unknown action %s@%d", key.Name, key.Version)
	}
	return reg, nil
}

// Registrations returns a stable, caller-owned snapshot for capability
// discovery. Adapter values are intentionally omitted from the public shape;
// callers may expose only Key, Class and schema metadata.
func (c *Catalog) Registrations() []ActionRegistration {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	registrations := make([]ActionRegistration, 0, len(c.entries))
	for _, registration := range c.entries {
		registrations = append(registrations, registration)
	}
	sort.Slice(registrations, func(i, j int) bool {
		if registrations[i].Key.Name == registrations[j].Key.Name {
			return registrations[i].Key.Version < registrations[j].Key.Version
		}
		return registrations[i].Key.Name < registrations[j].Key.Name
	})
	return registrations
}

func (c *Catalog) Freeze() error {
	if c == nil {
		return fmt.Errorf("action catalog is nil")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.frozen = true
	return nil
}

func (c *Catalog) Frozen() bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.frozen
}

func (c *Catalog) ValidateSchemas(schemas PayloadSchemaRegistry) error {
	if c == nil || schemas == nil {
		return fmt.Errorf("catalog and schema registry are required")
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.frozen {
		return fmt.Errorf("action catalog must be frozen")
	}
	for key, reg := range c.entries {
		if !schemas.Registered(reg.InputSchema) {
			return fmt.Errorf("action %s@%d input schema %s@%d is not registered", key.Name, key.Version, reg.InputSchema.ID, reg.InputSchema.Version)
		}
		if !schemas.Registered(reg.OutputSchema) {
			return fmt.Errorf("action %s@%d output schema %s@%d is not registered", key.Name, key.Version, reg.OutputSchema.ID, reg.OutputSchema.Version)
		}
	}
	return nil
}

type PayloadSchemaRegistry interface {
	Registered(contract.SchemaRef) bool
	Validate(contract.SchemaRef, json.RawMessage) error
}

// PayloadSchemaDocumentProvider optionally exposes the JSON Schema document
// for builder discovery. Validation remains authoritative at execution time;
// a missing description must never make an otherwise registered schema usable.
type PayloadSchemaDocumentProvider interface {
	Describe(contract.SchemaRef) (json.RawMessage, bool)
}

type WaitFieldRegistry interface {
	RegisteredCorrelationField(eventType, field string) bool
}
