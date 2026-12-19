// Package servicerequest owns request authorization for the Service Request
// application. It resolves reviewers from live tenant membership and the
// published status-transition policy; workflow payloads cannot name an action.
package servicerequest

import (
	"context"
	"fmt"
	"strings"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/kernel"
	"github.com/asenawritescode/kora/internal/policy"
	"github.com/asenawritescode/kora/internal/requests"
	"github.com/asenawritescode/kora/internal/workflow"
)

const (
	ServiceRequest                = "Service Request"
	ApprovalPolicyID              = "service-request-urgent-approval-v1"
	WorkflowApprovalSubmitGrant   = "requests.service_request_approval"
	WorkflowAssignmentSubmitGrant = "requests.service_request_assignment"
	ApprovalAction                = "Start Work"
	RejectAction                  = "Return to Queue"
	workPolicyID                  = "service-request-work-v1"
)

type UserRoles struct {
	Principal contract.PrincipalID
	Roles     []string
}

type ApprovalStore interface {
	AuthorizationRevisions(context.Context) (contract.Revision, contract.Revision, error)
	UserRoles(context.Context, string, contract.PrincipalID) ([]string, bool, error)
	UsersWithRoles(context.Context, string, []string, int) ([]UserRoles, error)
	Subject(context.Context, *doctype.Registry, contract.SubjectRef) (*doctype.Document, string, error)
}

type RequestAuthorizer struct {
	direct   requests.Authorizer
	store    ApprovalStore
	registry *doctype.Registry
	policies workflow.StatusPolicyReader
}

func NewRequestAuthorizer(direct requests.Authorizer, store ApprovalStore, registry *doctype.Registry, policies workflow.StatusPolicyReader) (*RequestAuthorizer, error) {
	if direct == nil || store == nil || registry == nil || registry.Permissions == nil || policies == nil {
		return nil, fmt.Errorf("service request authorization requires direct policy, live membership, registry and published status actions")
	}
	return &RequestAuthorizer{direct: direct, store: store, registry: registry, policies: policies}, nil
}

var _ requests.Authorizer = (*RequestAuthorizer)(nil)
var _ requests.WorkflowSubmissionAuthorizer = (*RequestAuthorizer)(nil)

type RequestProjector struct{ authorizer *RequestAuthorizer }

func (a *RequestAuthorizer) Projector() requests.Projector { return RequestProjector{authorizer: a} }

var _ requests.Projector = RequestProjector{}

// Request projects the Service Request workflow work items only after checking
// current tenant membership, participation, and DocType read permission. Other
// request shapes stay with the shared participant projector.
func (p RequestProjector) Request(ctx context.Context, exec policy.Execution, record requests.RequestRecord) (contract.RequestView, error) {
	a := p.authorizer
	if record.PolicyID != workPolicyID {
		return (requests.ParticipantProjector{}).Request(ctx, exec, record)
	}
	if err := a.canViewWorkRequest(ctx, exec, record); err != nil {
		return contract.RequestView{}, err
	}
	view := contract.RequestView{ID: record.ID, Revision: record.Revision, Kind: record.Kind, Status: record.Status,
		Requester: record.Requester, Subject: record.Subject, Title: record.Title, Message: record.Message,
		Source: record.Source, DueAt: record.DueAt, Outcome: record.Outcome, ResolvedAt: record.ResolvedAt,
		CreatedAt: record.CreatedAt, UpdatedAt: record.UpdatedAt,
		Assignments: make([]contract.AssignmentView, 0, len(record.Assignments)), AllowedResponses: []contract.ResponseKind{}}
	actor := contract.PrincipalID(exec.Actor().PrincipalID)
	for _, assignment := range record.Assignments {
		if actor != record.Requester && assignment.Principal != actor {
			continue
		}
		view.Assignments = append(view.Assignments, contract.AssignmentView{ID: assignment.ID, Stage: assignment.Stage,
			Assignee: contract.Assignee{Kind: contract.AssigneeUser, ID: string(assignment.Principal)},
			Status:   assignment.Status, AllowedResponses: append([]contract.ResponseKind(nil), assignment.AllowedResponses...)})
		if actor == assignment.Principal && assignment.Status == contract.AssignmentPending {
			view.AllowedResponses = append(view.AllowedResponses, assignment.AllowedResponses...)
		}
	}
	return view, nil
}

func (p RequestProjector) History(ctx context.Context, exec policy.Execution, record requests.RequestRecord, entry contract.RequestHistoryEntry) (contract.RequestHistoryEntry, error) {
	a := p.authorizer
	if record.PolicyID != workPolicyID {
		return (requests.ParticipantProjector{}).History(ctx, exec, record, entry)
	}
	if err := a.canViewWorkRequest(ctx, exec, record); err != nil {
		return contract.RequestHistoryEntry{}, err
	}
	actor := contract.PrincipalID(exec.Actor().PrincipalID)
	if actor != record.Requester && !workHistoryVisibleTo(record, actor, entry) {
		entry.Actor = nil
		entry.AssignmentID = ""
		entry.PreviousAssignee = nil
		entry.NewAssignee = nil
		entry.Response = nil
		entry.Comment = ""
	}
	return entry, nil
}

func (p RequestProjector) Response(ctx context.Context, exec policy.Execution, record requests.RequestRecord, decision requests.DecisionRecord) (contract.ResponseDetail, error) {
	a := p.authorizer
	if record.PolicyID != workPolicyID {
		return (requests.ParticipantProjector{}).Response(ctx, exec, record, decision)
	}
	if err := a.canViewWorkRequest(ctx, exec, record); err != nil {
		return contract.ResponseDetail{}, err
	}
	if decision.RequestID != record.ID {
		return contract.ResponseDetail{}, contract.NewError(contract.CodeNotFound, "response not found")
	}
	actor := contract.PrincipalID(exec.Actor().PrincipalID)
	if actor != record.Requester {
		allowed := false
		for _, assignment := range record.Assignments {
			allowed = allowed || (assignment.ID == decision.AssignmentID && assignment.Principal == actor)
		}
		if !allowed {
			return contract.ResponseDetail{}, contract.NewError(contract.CodeNotFound, "response not found")
		}
	}
	return contract.ResponseDetail{DecisionID: decision.ID, RequestID: decision.RequestID, AssignmentID: decision.AssignmentID,
		Response: decision.Response, Comment: decision.Comment, At: decision.At}, nil
}

func (a *RequestAuthorizer) canViewWorkRequest(ctx context.Context, exec policy.Execution, record requests.RequestRecord) error {
	if err := requireHuman(ctx, exec); err != nil {
		return err
	}
	if (record.Kind != contract.RequestTask && record.Kind != contract.RequestReview) || record.Subject == nil || record.Subject.Kind != ServiceRequest {
		return contract.NewError(contract.CodeNotFound, "request not found")
	}
	actor := contract.PrincipalID(exec.Actor().PrincipalID)
	participant := record.Requester == actor
	for _, assignment := range record.Assignments {
		participant = participant || assignment.Principal == actor
	}
	if !participant {
		return contract.NewError(contract.CodeNotFound, "request not found")
	}
	roles, active, err := a.store.UserRoles(ctx, exec.Actor().Site, actor)
	if err != nil {
		return err
	}
	if !active {
		return contract.NewError(contract.CodePermissionDenied, "request participant is not an active tenant user")
	}
	document, owner, err := a.store.Subject(ctx, a.registry, *record.Subject)
	if err != nil {
		return err
	}
	if document == nil || document.DocType != ServiceRequest || document.Name != record.Subject.ID || !a.canRead(roles, actor, owner) {
		return contract.NewError(contract.CodeNotFound, "request not found")
	}
	return nil
}

func workHistoryVisibleTo(record requests.RequestRecord, actor contract.PrincipalID, entry contract.RequestHistoryEntry) bool {
	for _, assignment := range record.Assignments {
		if assignment.ID == entry.AssignmentID && assignment.Principal == actor {
			return true
		}
	}
	return false
}

func (a *RequestAuthorizer) Submission(ctx context.Context, exec policy.Execution, cmd contract.SubmitRequest) (requests.SubmissionAuthorization, error) {
	if cmd.Kind != contract.RequestApproval || cmd.PolicyID != ApprovalPolicyID {
		return a.direct.Submission(ctx, exec, cmd)
	}
	if err := requireHuman(ctx, exec); err != nil {
		return requests.SubmissionAuthorization{}, err
	}
	return a.authorizeApproval(ctx, exec, cmd, false)
}

func (a *RequestAuthorizer) WorkflowSubmission(ctx context.Context, exec policy.Execution, cmd contract.SubmitRequest, source contract.RequestSource) (requests.SubmissionAuthorization, error) {
	if _, err := contract.ParseInstanceID(string(source.InstanceID)); err != nil {
		return requests.SubmissionAuthorization{}, contract.NewError(contract.CodeValidationFailed, "workflow request source instance is invalid")
	}
	if _, err := contract.ParseStepID(string(source.StepID)); err != nil {
		return requests.SubmissionAuthorization{}, contract.NewError(contract.CodeValidationFailed, "workflow request source step is invalid")
	}
	actor := exec.Actor()
	if ctx == nil || !exec.Valid() || actor.PrincipalType != contract.PrincipalService || actor.SubjectUserID != "" || actor.DelegationID != "" {
		return requests.SubmissionAuthorization{}, contract.NewError(contract.CodePermissionDenied, "verified workflow service identity is required")
	}
	if cmd.Kind == contract.RequestApproval && cmd.PolicyID == ApprovalPolicyID {
		if !exec.Allows(WorkflowApprovalSubmitGrant, "submit") {
			return requests.SubmissionAuthorization{}, contract.NewError(contract.CodePermissionDenied, "workflow lacks the Service Request approval grant")
		}
		return a.authorizeApproval(ctx, exec, cmd, true)
	}
	if cmd.Kind == contract.RequestApproval {
		if base, ok := a.direct.(requests.WorkflowSubmissionAuthorizer); ok {
			return base.WorkflowSubmission(ctx, exec, cmd, source)
		}
	}
	if cmd.Kind == contract.RequestReview || cmd.Kind == contract.RequestTask {
		if !exec.Allows(WorkflowAssignmentSubmitGrant, "submit") {
			return requests.SubmissionAuthorization{}, contract.NewError(contract.CodePermissionDenied, "workflow lacks the Service Request assignment grant")
		}
		return a.authorizeAssignment(ctx, exec, cmd)
	}
	return requests.SubmissionAuthorization{}, contract.NewError(contract.CodePermissionDenied, "workflow request is not authorized by Service Request policy")
}

// WorkflowApprovalAvailability supplies a policy-level authoring hint based on
// current tenant membership and the published approval transition. It does not
// know a future subject owner; request submission rechecks the actual owner and
// all current grants before creating assignments.
func (a *RequestAuthorizer) WorkflowApprovalAvailability(ctx context.Context, exec policy.Execution, subjectKind, policyID string) (bool, error) {
	if subjectKind != ServiceRequest || policyID != ApprovalPolicyID {
		return false, nil
	}
	if ctx == nil || !exec.Valid() || exec.Actor().PrincipalType != contract.PrincipalHuman || exec.Actor().Site == "" {
		return false, contract.NewError(contract.CodePermissionDenied, "verified tenant user execution is required")
	}
	status, found, err := a.policies.GetStatusPolicy(ctx, exec.Tenant(), ServiceRequest)
	if err != nil {
		return false, err
	}
	if !found || status == nil {
		return false, contract.NewError(contract.CodeDependencyUnavailable, "Service Request status actions are not published")
	}
	var approve *workflow.StatusTransition
	for i := range status.Transitions {
		transition := &status.Transitions[i]
		if transition.From == "Submitted" && strings.EqualFold(transition.Action, ApprovalAction) {
			if approve != nil {
				return false, contract.NewError(contract.CodeDependencyUnavailable, "Service Request approval transition is ambiguous")
			}
			approve = transition
		}
	}
	if approve == nil {
		return false, contract.NewError(contract.CodeDependencyUnavailable, "Service Request approval transition is not configured")
	}
	roles := append([]string(nil), approve.AllowedRoles...)
	if len(roles) == 0 {
		roles = []string{"Service Manager"}
	}
	users, err := a.store.UsersWithRoles(ctx, exec.Actor().Site, roles, 500)
	if err != nil {
		return false, err
	}
	for _, user := range users {
		if !approvalRoleAllowed(user.Roles, approve.AllowedRoles) {
			continue
		}
		canRead, ownerOnly := a.registry.Permissions.UserCan(user.Roles, ServiceRequest, "read")
		canSubmit, submitOwnerOnly := a.registry.Permissions.UserCan(user.Roles, ServiceRequest, "submit")
		if canRead && !ownerOnly && canSubmit && !submitOwnerOnly {
			return true, nil
		}
	}
	return false, nil
}

func approvalRoleAllowed(userRoles, allowedRoles []string) bool {
	if len(allowedRoles) == 0 {
		return true
	}
	for _, userRole := range userRoles {
		if userRole == doctype.AdminRole {
			return true
		}
		for _, allowedRole := range allowedRoles {
			if userRole == allowedRole {
				return true
			}
		}
	}
	return false
}

func (a *RequestAuthorizer) authorizeApproval(ctx context.Context, exec policy.Execution, cmd contract.SubmitRequest, workflowSource bool) (requests.SubmissionAuthorization, error) {
	if cmd.Subject == nil || cmd.Subject.Kind != ServiceRequest || cmd.PolicyID != ApprovalPolicyID || cmd.Assignment != nil || cmd.InformationSchema != nil {
		return requests.SubmissionAuthorization{}, contract.NewError(contract.CodePermissionDenied, "no Service Request approval policy applies")
	}
	policyRevision, membershipRevision, err := a.store.AuthorizationRevisions(ctx)
	if err != nil {
		return requests.SubmissionAuthorization{}, err
	}
	document, owner, err := a.store.Subject(ctx, a.registry, *cmd.Subject)
	if err != nil {
		return requests.SubmissionAuthorization{}, err
	}
	if err := subjectMatches(*cmd.Subject, document); err != nil {
		return requests.SubmissionAuthorization{}, err
	}
	if !workflowSource {
		roles, active, err := a.store.UserRoles(ctx, exec.Actor().Site, contract.PrincipalID(exec.Actor().PrincipalID))
		if err != nil {
			return requests.SubmissionAuthorization{}, err
		}
		if !active || !a.canRead(roles, contract.PrincipalID(exec.Actor().PrincipalID), owner) {
			return requests.SubmissionAuthorization{}, contract.NewError(contract.CodePermissionDenied, "requester cannot read this Service Request")
		}
	}
	status, approve, reject, state, err := a.approvalTransitions(ctx, exec.Tenant(), document)
	if err != nil {
		return requests.SubmissionAuthorization{}, err
	}
	roles := append([]string(nil), approve.AllowedRoles...)
	if len(roles) == 0 {
		roles = []string{"Service Manager"}
	}
	users, err := a.store.UsersWithRoles(ctx, exec.Actor().Site, roles, 51)
	if err != nil {
		return requests.SubmissionAuthorization{}, err
	}
	assignments := make([]requests.AssignmentRecord, 0, len(users))
	requester := exec.Actor().PrincipalID
	if exec.Actor().PrincipalType == contract.PrincipalService {
		requester = owner
	}
	for _, user := range users {
		if string(user.Principal) == requester || !a.canRead(user.Roles, user.Principal, owner) || !a.canSubmit(user.Roles) {
			continue
		}
		if _, _, err := workflow.ApplyStatusTransition(status, state, approve.Action, user.Roles, document); err != nil {
			continue
		}
		responses := []contract.ResponseKind{contract.ResponseApprove}
		if reject != nil {
			if _, _, err := workflow.ApplyStatusTransition(status, state, reject.Action, user.Roles, document); err == nil {
				responses = append(responses, contract.ResponseReject)
			}
		}
		assignments = append(assignments, requests.AssignmentRecord{Principal: user.Principal, OriginalTarget: contract.Assignee{Kind: contract.AssigneeUser, ID: string(user.Principal)}, Stage: 1, Status: contract.AssignmentPending, AllowedResponses: responses, MembershipRevision: membershipRevision})
	}
	if len(assignments) == 0 {
		return requests.SubmissionAuthorization{}, contract.NewError(contract.CodePermissionDenied, "no active Service Manager can read and approve this request")
	}
	return requests.SubmissionAuthorization{PolicyID: ApprovalPolicyID, PolicyRevision: policyRevision, MembershipRevision: membershipRevision, AssignmentMode: contract.AssignmentAny, Assignments: assignments, ExpectedSubject: cmd.Subject, SubjectDigest: kernel.CanonicalDocHash(document.Fields)}, nil
}

func (a *RequestAuthorizer) authorizeAssignment(ctx context.Context, exec policy.Execution, cmd contract.SubmitRequest) (requests.SubmissionAuthorization, error) {
	if cmd.Subject == nil || cmd.Subject.Kind != ServiceRequest || cmd.Assignment == nil || cmd.PolicyID != "" || cmd.InformationSchema != nil {
		return requests.SubmissionAuthorization{}, contract.NewError(contract.CodePermissionDenied, "Service Request workflow assignment shape is invalid")
	}
	policyRevision, membershipRevision, err := a.store.AuthorizationRevisions(ctx)
	if err != nil {
		return requests.SubmissionAuthorization{}, err
	}
	document, owner, err := a.store.Subject(ctx, a.registry, *cmd.Subject)
	if err != nil {
		return requests.SubmissionAuthorization{}, err
	}
	if err := subjectMatches(*cmd.Subject, document); err != nil {
		return requests.SubmissionAuthorization{}, err
	}
	roles := make([]string, 0, len(cmd.Assignment.Assignees))
	for _, assignee := range cmd.Assignment.Assignees {
		if assignee.Kind != contract.AssigneeRole {
			return requests.SubmissionAuthorization{}, contract.NewError(contract.CodePermissionDenied, "Service Request workflow assignment must target a role")
		}
		roles = append(roles, assignee.ID)
	}
	users, err := a.store.UsersWithRoles(ctx, exec.Actor().Site, roles, 51)
	if err != nil {
		return requests.SubmissionAuthorization{}, err
	}
	assignments := make([]requests.AssignmentRecord, 0, len(users))
	for _, user := range users {
		if !a.canRead(user.Roles, user.Principal, owner) {
			continue
		}
		assignments = append(assignments, requests.AssignmentRecord{Principal: user.Principal, OriginalTarget: contract.Assignee{Kind: contract.AssigneeUser, ID: string(user.Principal)}, Stage: 1, Status: contract.AssignmentPending, AllowedResponses: []contract.ResponseKind{contract.ResponseComplete, contract.ResponseReturn}, MembershipRevision: membershipRevision})
	}
	if len(assignments) == 0 {
		return requests.SubmissionAuthorization{}, contract.NewError(contract.CodePermissionDenied, "no active member of the assigned role can read this request")
	}
	return requests.SubmissionAuthorization{PolicyID: workPolicyID, PolicyRevision: policyRevision, MembershipRevision: membershipRevision, AssignmentMode: cmd.Assignment.Mode, Assignments: assignments, ExpectedSubject: cmd.Subject, SubjectDigest: kernel.CanonicalDocHash(document.Fields)}, nil
}

func (a *RequestAuthorizer) Response(ctx context.Context, exec policy.Execution, record requests.RequestRecord, cmd contract.RespondRequest) (requests.ResponseAuthorization, error) {
	if record.PolicyID != ApprovalPolicyID && record.PolicyID != workPolicyID {
		return a.direct.Response(ctx, exec, record, cmd)
	}
	if err := requireHuman(ctx, exec); err != nil {
		return requests.ResponseAuthorization{}, err
	}
	actor := contract.PrincipalID(exec.Actor().PrincipalID)
	roles, active, err := a.store.UserRoles(ctx, exec.Actor().Site, actor)
	if err != nil {
		return requests.ResponseAuthorization{}, err
	}
	if !active {
		return requests.ResponseAuthorization{}, contract.NewError(contract.CodePermissionDenied, "reviewer is not an active tenant user")
	}
	eligible := false
	for _, assignment := range record.Assignments {
		if assignment.ID == cmd.AssignmentID && assignment.Principal == actor && assignment.Status == contract.AssignmentPending {
			for _, allowed := range assignment.AllowedResponses {
				eligible = eligible || allowed == cmd.Response
			}
		}
	}
	if !eligible {
		return requests.ResponseAuthorization{}, contract.NewError(contract.CodePermissionDenied, "actor is not eligible for this request response")
	}
	if record.PolicyID == workPolicyID {
		policyRevision, membershipRevision, err := a.store.AuthorizationRevisions(ctx)
		if err != nil {
			return requests.ResponseAuthorization{}, err
		}
		if record.Subject == nil || record.Subject.Kind != ServiceRequest {
			return requests.ResponseAuthorization{}, contract.NewError(contract.CodePermissionDenied, "Service Request assignment subject is unavailable")
		}
		document, owner, err := a.store.Subject(ctx, a.registry, *record.Subject)
		if err != nil {
			return requests.ResponseAuthorization{}, err
		}
		if err := subjectMatches(*record.Subject, document); err != nil || kernel.CanonicalDocHash(document.Fields) != record.SubjectDigest {
			return requests.ResponseAuthorization{}, contract.NewError(contract.CodeStaleSubject, "Service Request changed after work was assigned")
		}
		if !a.canRead(roles, actor, owner) {
			return requests.ResponseAuthorization{}, contract.NewError(contract.CodePermissionDenied, "assignee no longer has permission to read this Service Request")
		}
		return requests.ResponseAuthorization{PolicyRevision: policyRevision, MembershipRevision: membershipRevision, ExpectedSubject: record.Subject, SubjectDigest: record.SubjectDigest}, nil
	}
	if record.Subject == nil {
		return requests.ResponseAuthorization{}, contract.NewError(contract.CodePermissionDenied, "approval subject is unavailable")
	}
	policyRevision, membershipRevision, err := a.store.AuthorizationRevisions(ctx)
	if err != nil {
		return requests.ResponseAuthorization{}, err
	}
	document, owner, err := a.store.Subject(ctx, a.registry, *record.Subject)
	if err != nil {
		return requests.ResponseAuthorization{}, err
	}
	if err := subjectMatches(*record.Subject, document); err != nil || kernel.CanonicalDocHash(document.Fields) != record.SubjectDigest {
		return requests.ResponseAuthorization{}, contract.NewError(contract.CodeStaleSubject, "Service Request changed after approval was assigned")
	}
	if !a.canRead(roles, actor, owner) || !a.canSubmit(roles) {
		return requests.ResponseAuthorization{}, contract.NewError(contract.CodePermissionDenied, "reviewer no longer has permission to approve this request")
	}
	status, approve, reject, state, err := a.approvalTransitions(ctx, exec.Tenant(), document)
	if err != nil {
		return requests.ResponseAuthorization{}, err
	}
	transition := approve
	if cmd.Response == contract.ResponseReject {
		transition = reject
	}
	if transition == nil {
		return requests.ResponseAuthorization{}, contract.NewError(contract.CodePermissionDenied, "current Service Request policy does not allow this response")
	}
	if _, _, err := workflow.ApplyStatusTransition(status, state, transition.Action, roles, document); err != nil {
		return requests.ResponseAuthorization{}, contract.NewError(contract.CodePermissionDenied, "current Service Request policy does not allow this response")
	}
	return requests.ResponseAuthorization{PolicyRevision: policyRevision, MembershipRevision: membershipRevision, ExpectedSubject: record.Subject, SubjectDigest: record.SubjectDigest}, nil
}

func (a *RequestAuthorizer) Management(ctx context.Context, exec policy.Execution, record requests.RequestRecord, operation string, command *contract.ReassignRequest) (requests.ManagementAuthorization, error) {
	if record.PolicyID == ApprovalPolicyID || record.PolicyID == workPolicyID {
		return requests.ManagementAuthorization{}, contract.NewError(contract.CodePermissionDenied, "Service Request workflow requests cannot be managed through direct-task operations")
	}
	return a.direct.Management(ctx, exec, record, operation, command)
}

func (a *RequestAuthorizer) Visibility(ctx context.Context, exec policy.Execution) (requests.VisibilityScope, error) {
	return a.direct.Visibility(ctx, exec)
}

func (a *RequestAuthorizer) approvalTransitions(ctx context.Context, tenant contract.TenantID, doc *doctype.Document) (*workflow.StatusPolicy, *workflow.StatusTransition, *workflow.StatusTransition, string, error) {
	if doc == nil || doc.DocType != ServiceRequest {
		return nil, nil, nil, "", contract.NewError(contract.CodePermissionDenied, "Service Request subject is unavailable")
	}
	status, found, err := a.policies.GetStatusPolicy(ctx, tenant, ServiceRequest)
	if err != nil {
		return nil, nil, nil, "", err
	}
	if !found || status == nil {
		return nil, nil, nil, "", contract.NewError(contract.CodeDependencyUnavailable, "Service Request status actions are not published")
	}
	state := fmt.Sprint(doc.Get(status.StateField))
	if state == "<nil>" || state == "" {
		state = status.InitialState
	}
	if state != "Submitted" {
		return nil, nil, nil, "", contract.NewError(contract.CodeConflict, "Service Request is no longer awaiting approval")
	}
	var approve, reject *workflow.StatusTransition
	for i := range status.Transitions {
		tr := &status.Transitions[i]
		if tr.From != state {
			continue
		}
		switch strings.ToLower(tr.Action) {
		case strings.ToLower(ApprovalAction):
			approve = tr
		case strings.ToLower(RejectAction):
			reject = tr
		}
	}
	if approve == nil || approve.To == "" {
		return nil, nil, nil, "", contract.NewError(contract.CodeDependencyUnavailable, "Service Request approval transition is not configured")
	}
	return status, approve, reject, state, nil
}

func (a *RequestAuthorizer) canRead(roles []string, principal contract.PrincipalID, owner string) bool {
	allowed, ownerOnly := a.registry.Permissions.UserCan(roles, ServiceRequest, "read")
	return allowed && (!ownerOnly || owner == string(principal))
}
func (a *RequestAuthorizer) canSubmit(roles []string) bool {
	allowed, ownerOnly := a.registry.Permissions.UserCan(roles, ServiceRequest, "submit")
	return allowed && !ownerOnly
}
func subjectMatches(ref contract.SubjectRef, doc *doctype.Document) error {
	if doc == nil || doc.Name != ref.ID || doc.Revision == 0 || string(ref.Revision) != fmt.Sprint(doc.Revision) {
		return contract.NewError(contract.CodeStaleSubject, "Service Request revision changed")
	}
	return nil
}
func requireHuman(ctx context.Context, exec policy.Execution) error {
	actor := exec.Actor()
	if ctx == nil || !exec.Valid() || actor.PrincipalType != contract.PrincipalHuman || actor.PrincipalID == "" || actor.SubjectUserID != actor.PrincipalID || strings.TrimSpace(actor.Site) == "" {
		return contract.NewError(contract.CodePermissionDenied, "verified tenant user execution is required")
	}
	return ctx.Err()
}
