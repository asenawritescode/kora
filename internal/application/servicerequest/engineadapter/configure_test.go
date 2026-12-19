package engineadapter

import (
	"testing"

	"github.com/asenawritescode/kora/internal/application/process"
	"github.com/asenawritescode/kora/internal/application/servicerequest"
	"github.com/asenawritescode/kora/internal/engine"
	"github.com/asenawritescode/kora/internal/policy"
)

func TestConfigureRegistersRequestApprovalAndWorkflowGrants(t *testing.T) {
	config := &engine.Config{Workflow: engine.SelfHostedWorkflowConfig(), WorkflowApprovals: map[string]process.WorkflowApproval{"existing": {SubjectKind: "Other", Action: "Approve"}}}
	Configure(config)
	if config.RequestAuthorizer == nil {
		t.Fatal("Service Request authorizer was not registered")
	}
	want := process.WorkflowApproval{SubjectKind: servicerequest.ServiceRequest, Action: servicerequest.ApprovalAction, RejectAction: servicerequest.RejectAction}
	if got := config.WorkflowApprovals[servicerequest.ApprovalPolicyID]; got != want {
		t.Fatalf("approval mapping=%+v, want %+v", got, want)
	}
	if _, ok := config.WorkflowApprovals["existing"]; !ok {
		t.Fatal("existing domain approval mapping was discarded")
	}
	wantGrants := map[policy.Grant]bool{
		{Resource: servicerequest.ServiceRequest, Operation: "read"}:                  true,
		{Resource: servicerequest.WorkflowApprovalSubmitGrant, Operation: "submit"}:   true,
		{Resource: servicerequest.WorkflowAssignmentSubmitGrant, Operation: "submit"}: true,
	}
	for _, grant := range config.Workflow.ServiceGrants {
		delete(wantGrants, grant)
	}
	if len(wantGrants) != 0 {
		t.Fatalf("missing workflow grants: %+v", wantGrants)
	}
}
