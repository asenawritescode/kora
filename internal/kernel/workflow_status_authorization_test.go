package kernel

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/policy"
)

func TestWorkflowStatusTransitionRequiresRegisteredServiceGrant(t *testing.T) {
	tenant := contract.TenantID("tenant-workflow-status")
	registry := doctype.NewRegistry()
	registry.Register(&doctype.DocType{Name: "Service Request"})
	makeExecution := func(kind contract.PrincipalType, grants []policy.Grant) policy.Execution {
		execution, err := policy.NewVerifiedExecutionWithGrants(tenant, contract.ActorContext{
			PrincipalID: "workflow-runtime", PrincipalType: kind, Site: "tenant.example.test", AuthenticatedAt: time.Now().UTC(),
		}, grants)
		if err != nil {
			t.Fatal("create verified execution:", err)
		}
		return execution
	}
	operation := func(source Source, execution policy.Execution) Operation {
		payload, _ := json.Marshal(WorkflowStatusTransitionPayload{Doctype: "Service Request", Name: "SR-1", Action: "Complete"})
		return Operation{Command: CommandWorkflowStatusTransition, Payload: payload, Context: OperationContext{
			TenantID: tenant, Site: "tenant.example.test", Source: source, Execution: execution, Actor: execution.Actor(),
		}}
	}
	registrationGrant := policy.Grant{Resource: "workflow.status", Operation: "submit"}
	if err := authorize(registry, operation(SourceWorker, makeExecution(contract.PrincipalService, []policy.Grant{registrationGrant})), commandRegistry[CommandWorkflowStatusTransition]); err != nil {
		t.Fatalf("registered workflow service grant rejected: %v", err)
	}
	if err := authorize(registry, operation(SourceWorker, makeExecution(contract.PrincipalService, nil)), commandRegistry[CommandWorkflowStatusTransition]); err == nil {
		t.Fatal("workflow status transition accepted without its registered action grant")
	}
	if err := authorize(registry, operation(SourceHTTP, makeExecution(contract.PrincipalHuman, []policy.Grant{registrationGrant})), commandRegistry[CommandWorkflowStatusTransition]); err == nil {
		t.Fatal("human transport used the internal workflow action grant")
	}
}

func TestEntityWorkflowStatusTransitionRequiresEntityScopedGrant(t *testing.T) {
	tenant := contract.TenantID("tenant-workflow-status")
	scope := contract.BusinessScope{TenantID: tenant, Kind: contract.ScopeKindLegalEntity, LegalEntityID: "entity-a"}
	registry := doctype.NewRegistry()
	registry.Register(&doctype.DocType{Name: "Service Request", BusinessScopePolicy: contract.ScopeEntityOwned})
	execution, err := policy.NewVerifiedExecutionWithGrants(tenant, contract.ActorContext{
		PrincipalID: "workflow-runtime", PrincipalType: contract.PrincipalService, Site: "tenant.example.test", AuthenticatedAt: time.Now().UTC(),
	}, []policy.Grant{{Resource: "workflow.status", Operation: "submit"}})
	if err != nil {
		t.Fatal("create verified execution:", err)
	}
	payload, _ := json.Marshal(WorkflowStatusTransitionPayload{Doctype: "Service Request", Name: "SR-1", Action: "Complete"})
	op := Operation{Command: CommandWorkflowStatusTransition, Payload: payload, Context: OperationContext{
		TenantID: tenant, Site: "tenant.example.test", Source: SourceWorker, Execution: execution, Actor: execution.Actor(), BusinessScope: scope,
	}}
	if err := authorize(registry, op, commandRegistry[CommandWorkflowStatusTransition]); err == nil {
		t.Fatal("tenant wide workflow grant authorized an entity owned record")
	}
}
