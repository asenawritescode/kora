package servicerequest

import (
	"context"
	"testing"
	"time"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/policy"
	"github.com/asenawritescode/kora/internal/requests"
	"github.com/asenawritescode/kora/internal/workflow"
)

type requestTestDirect struct{}

func (requestTestDirect) Submission(context.Context, policy.Execution, contract.SubmitRequest) (requests.SubmissionAuthorization, error) {
	return requests.SubmissionAuthorization{}, nil
}
func (requestTestDirect) Response(context.Context, policy.Execution, requests.RequestRecord, contract.RespondRequest) (requests.ResponseAuthorization, error) {
	return requests.ResponseAuthorization{}, nil
}
func (requestTestDirect) Management(context.Context, policy.Execution, requests.RequestRecord, string, *contract.ReassignRequest) (requests.ManagementAuthorization, error) {
	return requests.ManagementAuthorization{}, nil
}
func (requestTestDirect) Visibility(context.Context, policy.Execution) (requests.VisibilityScope, error) {
	return requests.VisibilityScope{}, nil
}

type requestTestStore struct {
	document *doctype.Document
	users    []UserRoles
}

func (s requestTestStore) AuthorizationRevisions(context.Context) (contract.Revision, contract.Revision, error) {
	return "2", "3", nil
}
func (s requestTestStore) UserRoles(context.Context, string, contract.PrincipalID) ([]string, bool, error) {
	return []string{"Service Requester"}, true, nil
}
func (s requestTestStore) UsersWithRoles(context.Context, string, []string, int) ([]UserRoles, error) {
	return s.users, nil
}
func (s requestTestStore) Subject(_ context.Context, _ *doctype.Registry, _ contract.SubjectRef) (*doctype.Document, string, error) {
	return s.document, "requester-a", nil
}

type requestProjectionStore struct {
	requestTestStore
	roles  []string
	active bool
	owner  string
}

func (s requestProjectionStore) UserRoles(context.Context, string, contract.PrincipalID) ([]string, bool, error) {
	return s.roles, s.active, nil
}
func (s requestProjectionStore) Subject(_ context.Context, _ *doctype.Registry, _ contract.SubjectRef) (*doctype.Document, string, error) {
	return s.document, s.owner, nil
}

type requestTestPolicies struct{ status *workflow.StatusPolicy }

func (s requestTestPolicies) GetStatusPolicy(context.Context, contract.TenantID, string) (*workflow.StatusPolicy, bool, error) {
	return s.status, s.status != nil, nil
}

func TestWorkflowAssignmentUsesLiveRoleMembersAndSubjectPermissions(t *testing.T) {
	doc := &doctype.Document{DocType: ServiceRequest, Name: "SR-1", Revision: 7, Fields: map[string]any{"status": "Submitted"}}
	registry := requestTestRegistry()
	store := requestTestStore{document: doc, users: []UserRoles{{Principal: "agent-a", Roles: []string{"Service Agent"}}, {Principal: "intruder", Roles: []string{"Other"}}}}
	authorizer, err := NewRequestAuthorizer(requestTestDirect{}, store, registry, requestTestPolicies{status: requestTestStatus()})
	if err != nil {
		t.Fatal(err)
	}
	exec := requestTestExecution(t, contract.PrincipalService, "workflow-runtime", nil, []policy.Grant{{Resource: WorkflowAssignmentSubmitGrant, Operation: "submit"}})
	subject := contract.SubjectRef{Kind: ServiceRequest, ID: "SR-1", Revision: "7"}
	result, err := authorizer.WorkflowSubmission(context.Background(), exec, contract.SubmitRequest{Kind: contract.RequestTask, Subject: &subject, Title: "Triage request", Message: "Please work this request", Assignment: &contract.AssignmentSpec{Mode: contract.AssignmentAny, Assignees: []contract.Assignee{{Kind: contract.AssigneeRole, ID: "Service Agent"}}}}, contract.RequestSource{InstanceID: "01K7INSTANCE00000000000000000", StepID: "assign"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Assignments) != 1 || result.Assignments[0].Principal != "agent-a" || result.SubjectDigest == "" || result.PolicyID != workPolicyID {
		t.Fatalf("role assignment authorization=%+v", result)
	}
}

func TestWorkflowApprovalRequiresCurrentPublishedTransitionAndPermission(t *testing.T) {
	doc := &doctype.Document{DocType: ServiceRequest, Name: "SR-2", Revision: 4, Fields: map[string]any{"status": "Submitted"}}
	registry := requestTestRegistry()
	store := requestTestStore{document: doc, users: []UserRoles{{Principal: "manager-a", Roles: []string{"Service Manager"}}}}
	authorizer, err := NewRequestAuthorizer(requestTestDirect{}, store, registry, requestTestPolicies{status: requestTestStatus()})
	if err != nil {
		t.Fatal(err)
	}
	exec := requestTestExecution(t, contract.PrincipalService, "workflow-runtime", nil, []policy.Grant{{Resource: WorkflowApprovalSubmitGrant, Operation: "submit"}})
	subject := contract.SubjectRef{Kind: ServiceRequest, ID: "SR-2", Revision: "4"}
	result, err := authorizer.WorkflowSubmission(context.Background(), exec, contract.SubmitRequest{Kind: contract.RequestApproval, PolicyID: ApprovalPolicyID, Subject: &subject, Title: "Approve urgent request", Message: "Review this work"}, contract.RequestSource{InstanceID: "01K7INSTANCE00000000000000000", StepID: "approve"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Assignments) != 1 || result.Assignments[0].Principal != "manager-a" || len(result.Assignments[0].AllowedResponses) != 2 || result.SubjectDigest == "" {
		t.Fatalf("approval authorization=%+v", result)
	}
	withoutGrant := requestTestExecution(t, contract.PrincipalService, "workflow-runtime", nil, nil)
	if _, err := authorizer.WorkflowSubmission(context.Background(), withoutGrant, contract.SubmitRequest{Kind: contract.RequestApproval, PolicyID: ApprovalPolicyID, Subject: &subject, Title: "Approve"}, contract.RequestSource{InstanceID: "01K7INSTANCE00000000000000000", StepID: "approve"}); err == nil {
		t.Fatal("workflow approval without exact service grant was accepted")
	}
}

func TestWorkflowApprovalAvailabilityReportsPolicyPoolNotSubjectEligibility(t *testing.T) {
	registry := requestTestRegistry()
	authorizer, err := NewRequestAuthorizer(requestTestDirect{}, requestTestStore{
		users: []UserRoles{{Principal: "manager-a", Roles: []string{"Service Manager"}}},
	}, registry, requestTestPolicies{status: requestTestStatus()})
	if err != nil {
		t.Fatal(err)
	}
	exec := requestTestExecution(t, contract.PrincipalHuman, "manager-a", []string{"Service Manager"}, nil)
	available, err := authorizer.WorkflowApprovalAvailability(context.Background(), exec, ServiceRequest, ApprovalPolicyID)
	if err != nil {
		t.Fatal("inspect self-only approval availability:", err)
	}
	if !available {
		t.Fatal("policy-level reviewer pool should include its only manager; the future request owner is not known here")
	}

	authorizer, err = NewRequestAuthorizer(requestTestDirect{}, requestTestStore{
		users: nil,
	}, registry, requestTestPolicies{status: requestTestStatus()})
	if err != nil {
		t.Fatal(err)
	}
	available, err = authorizer.WorkflowApprovalAvailability(context.Background(), exec, ServiceRequest, ApprovalPolicyID)
	if err != nil {
		t.Fatal("inspect empty approval reviewer pool:", err)
	}
	if available {
		t.Fatal("empty approval reviewer pool was reported as available")
	}
}

func TestWorkflowAssignmentResponseRejectsChangedSubject(t *testing.T) {
	doc := &doctype.Document{DocType: ServiceRequest, Name: "SR-3", Revision: 5, Fields: map[string]any{"status": "Completed"}}
	registry := requestTestRegistry()
	store := requestTestStore{document: doc}
	authorizer, err := NewRequestAuthorizer(requestTestDirect{}, store, registry, requestTestPolicies{status: requestTestStatus()})
	if err != nil {
		t.Fatal(err)
	}
	exec := requestTestExecution(t, contract.PrincipalHuman, "agent-a", []string{"Service Requester"}, nil)
	request := requests.RequestRecord{PolicyID: workPolicyID, Subject: &contract.SubjectRef{Kind: ServiceRequest, ID: "SR-3", Revision: "5"}, SubjectDigest: "stale", Assignments: []requests.AssignmentRecord{{ID: "01K7ASSIGNMENT0000000000000000", Principal: "agent-a", Status: contract.AssignmentPending, AllowedResponses: []contract.ResponseKind{contract.ResponseComplete}}}}
	_, err = authorizer.Response(context.Background(), exec, request, contract.RespondRequest{AssignmentID: "01K7ASSIGNMENT0000000000000000", Response: contract.ResponseComplete})
	apiErr, ok := err.(*contract.Error)
	if !ok || apiErr.Type != contract.CodeStaleSubject {
		t.Fatalf("changed work subject error=%v, want stale subject", err)
	}
}

func TestWorkflowWorkProjectorRequiresCurrentMembershipAndReadAccess(t *testing.T) {
	doc := &doctype.Document{DocType: ServiceRequest, Name: "SR-4", Revision: 8, Fields: map[string]any{"status": "In Progress"}}
	store := requestProjectionStore{requestTestStore: requestTestStore{document: doc}, roles: []string{"Service Agent"}, active: true, owner: "requester-a"}
	authorizer, err := NewRequestAuthorizer(requestTestDirect{}, store, requestTestRegistry(), requestTestPolicies{status: requestTestStatus()})
	if err != nil {
		t.Fatal(err)
	}
	projector := authorizer.Projector()
	exec := requestTestExecution(t, contract.PrincipalHuman, "agent-a", []string{"Service Agent"}, nil)
	record := requests.RequestRecord{ID: "01K7REQUEST00000000000000000", Revision: "2", Kind: contract.RequestTask,
		Status: contract.RequestPending, Requester: "requester-a", PolicyID: workPolicyID,
		Subject: &contract.SubjectRef{Kind: ServiceRequest, ID: "SR-4", Revision: "7"}, Title: "Work on service request",
		Assignments: []requests.AssignmentRecord{{ID: "01K7ASSIGNMENT0000000000000000", Principal: "agent-a", Status: contract.AssignmentPending,
			AllowedResponses: []contract.ResponseKind{contract.ResponseComplete, contract.ResponseReturn}}}}
	view, err := projector.Request(context.Background(), exec, record)
	if err != nil || view.ID != record.ID || len(view.AllowedResponses) != 2 || view.Subject == nil {
		t.Fatalf("assigned workflow task projection=%+v, err=%v", view, err)
	}

	store.roles = []string{"Other"}
	denied, err := NewRequestAuthorizer(requestTestDirect{}, store, requestTestRegistry(), requestTestPolicies{status: requestTestStatus()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := denied.Projector().Request(context.Background(), exec, record); err == nil {
		t.Fatal("workflow task was exposed after the assignee lost Service Request read permission")
	}

	store.roles = []string{"Service Agent"}
	store.active = false
	denied, err = NewRequestAuthorizer(requestTestDirect{}, store, requestTestRegistry(), requestTestPolicies{status: requestTestStatus()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := denied.Projector().Request(context.Background(), exec, record); err == nil {
		t.Fatal("workflow task was exposed to a disabled tenant member")
	}
}

func requestTestStatus() *workflow.StatusPolicy {
	return &workflow.StatusPolicy{Table: ServiceRequest, StateField: "status", InitialState: "Submitted", Transitions: []workflow.StatusTransition{
		{Action: ApprovalAction, From: "Submitted", To: "In Progress"},
		{Action: RejectAction, From: "Submitted", To: "Waiting"},
	}}
}

func requestTestRegistry() *doctype.Registry {
	registry := doctype.NewRegistry()
	registry.Register(&doctype.DocType{Name: ServiceRequest})
	registry.Permissions.AddRole(&doctype.Role{Name: "Service Requester"})
	registry.Permissions.AddRole(&doctype.Role{Name: "Service Agent"})
	registry.Permissions.AddRole(&doctype.Role{Name: "Service Manager"})
	registry.Permissions.SetPermission(&doctype.Permission{Doctype: ServiceRequest, Role: "Service Requester", Read: true, Create: true})
	registry.Permissions.SetPermission(&doctype.Permission{Doctype: ServiceRequest, Role: "Service Agent", Read: true})
	registry.Permissions.SetPermission(&doctype.Permission{Doctype: ServiceRequest, Role: "Service Manager", Read: true, Submit: true})
	return registry
}

func requestTestExecution(t *testing.T, kind contract.PrincipalType, principal string, roles []string, grants []policy.Grant) policy.Execution {
	t.Helper()
	actor := contract.ActorContext{PrincipalID: principal, PrincipalType: kind, Site: "tenant-route", Roles: roles, AuthenticatedAt: time.Now().UTC()}
	if kind == contract.PrincipalHuman {
		actor.SubjectUserID = principal
	}
	exec, err := policy.NewVerifiedExecutionWithGrants("tenant-stable-1", actor, grants)
	if err != nil {
		t.Fatal(err)
	}
	return exec
}
