package site

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/policy"
	"github.com/asenawritescode/kora/internal/workflow"
)

func TestServiceRequestConfigPackDefinesFormsAndChildRows(t *testing.T) {
	root := filepath.Join("..", "..", "config", "servicerequest")
	snapshot, _, err := ParseConfigPack("servicerequest", readPackFiles(t, root, ""))
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.DocTypes) != 2 || len(snapshot.Roles) != 3 || len(snapshot.Permissions) == 0 {
		t.Fatalf("incomplete request configuration: doctypes=%d roles=%d permissions=%d", len(snapshot.DocTypes), len(snapshot.Roles), len(snapshot.Permissions))
	}
	var request, item bool
	for _, dt := range snapshot.DocTypes {
		switch dt.Name {
		case "Service Request":
			request = true
			fields := map[string]bool{}
			for _, field := range dt.Fields {
				fields[field.Fieldname] = true
			}
			for _, name := range []string{"requester", "description", "priority", "status", "due_date", "items"} {
				if !fields[name] {
					t.Errorf("Service Request is missing field %q", name)
				}
			}
		case "Request Item":
			item = dt.IsChildTable
		}
	}
	if !request || !item {
		t.Fatalf("request/child DocTypes missing: request=%v child=%v", request, item)
	}
	if len(snapshot.Views) != 2 {
		t.Fatalf("views=%d, want form and queue", len(snapshot.Views))
	}
	permissions := map[string]doctype.Permission{}
	for _, permission := range snapshot.Permissions {
		if permission.Role == "Requester" {
			permissions[permission.Doctype] = *permission
		}
	}
	if !permissions["Workflow Definition"].Read || !permissions["Workflow Instance"].Create {
		t.Fatalf("requester lacks current workflow read/start permissions: %+v", permissions)
	}
	if !permissions["Service Request"].Read || !permissions["Service Request"].IfOwner {
		t.Fatalf("requester Service Request access must be creator-scoped: %+v", permissions["Service Request"])
	}
	if len(snapshot.WorkflowDefinitions) != 2 {
		t.Fatalf("workflow definitions=%d, want triage and status notification workflows", len(snapshot.WorkflowDefinitions))
	}
	var definition, notificationsDefinition *contract.WorkflowDefinition
	for i := range snapshot.WorkflowDefinitions {
		switch snapshot.WorkflowDefinitions[i].ID {
		case "service-request-triage":
			definition = &snapshot.WorkflowDefinitions[i]
		case "service-request-status-notifications":
			notificationsDefinition = &snapshot.WorkflowDefinitions[i]
		}
	}
	if definition == nil || notificationsDefinition == nil {
		t.Fatalf("pack is missing Service Request workflows: %+v", snapshot.WorkflowDefinitions)
	}
	if definition.Trigger == nil || definition.Trigger.Table != "Service Request" || definition.Entry != "urgent_check" || len(definition.Steps) != 14 {
		t.Fatalf("triage workflow is incomplete: %+v", definition)
	}
	if definition.Steps[0].Condition == nil || definition.Steps[0].Condition.Field == nil || definition.Steps[0].Condition.Field.Field != "priority" || string(definition.Steps[0].Condition.Field.Value) != `"Urgent"` {
		t.Fatalf("urgent request branch is missing: %+v", definition.Steps[0])
	}
	if definition.Steps[1].Human == nil || definition.Steps[1].Human.Request.Kind != contract.RequestApproval || definition.Steps[1].Human.Request.PolicyID != "service-request-urgent-approval-v1" || definition.Steps[1].Human.Request.Assignment != nil {
		t.Fatalf("urgent request is not using its governed approval policy: %+v", definition.Steps[1])
	}
	if len(definition.Steps[1].Human.Outcomes) != 3 || definition.Steps[1].Human.Outcomes[contract.ResponseApprove] != "agent_assignment" || definition.Steps[1].Human.Outcomes[contract.ResponseReject] != "rejected" || definition.Steps[1].Human.Outcomes[contract.ResponseReturn] != "rejected" {
		t.Fatalf("approval outcomes do not cover the Engine approval response contract: %+v", definition.Steps[1].Human.Outcomes)
	}
	statusActions := map[string]bool{}
	notifications := 0
	for _, step := range definition.Steps {
		if step.Action == nil {
			continue
		}
		if step.Action.Name == "record.update_status" {
			var input struct {
				Transition string `json:"transition_action"`
			}
			if err := json.Unmarshal(step.Action.Input, &input); err != nil {
				t.Fatal(err)
			}
			statusActions[input.Transition] = true
		}
		if step.Action.Name == "notification.send" {
			notifications++
		}
	}
	for _, name := range []string{"Start Work", "Return to Queue", "Complete Work", "Wait for More Information", "Close Request"} {
		if !statusActions[name] {
			t.Errorf("workflow is missing status transition %q", name)
		}
	}
	if notifications != 0 {
		t.Errorf("triage workflow has %d inline notifications; status changes should be notified by the update trigger", notifications)
	}
	if notificationsDefinition.Trigger == nil || notificationsDefinition.Trigger.Kind != "record.updated" || notificationsDefinition.Trigger.Table != "Service Request" || len(notificationsDefinition.Trigger.WatchedFields) != 1 || notificationsDefinition.Trigger.WatchedFields[0] != "status" || notificationsDefinition.Entry != "notify_requester" {
		t.Fatalf("status notification workflow does not watch Service Request status: %+v", notificationsDefinition)
	}
	if len(notificationsDefinition.Steps) != 2 || notificationsDefinition.Steps[0].Action == nil || notificationsDefinition.Steps[0].Action.Name != "notification.send" {
		t.Fatalf("status notification workflow has no notification action: %+v", notificationsDefinition.Steps)
	}
	catalog := workflow.NewCatalog()
	statusInput := contract.SchemaRef{ID: "kora.record.update_status", Version: 1}
	statusOutput := contract.SchemaRef{ID: "kora.record.update_status.result", Version: 1}
	notificationInput := contract.SchemaRef{ID: "kora.notification.send", Version: 1}
	notificationOutput := contract.SchemaRef{ID: "kora.notification.send.result", Version: 1}
	for _, registration := range []workflow.ActionRegistration{
		{Key: workflow.ActionKey{Name: "record.update_status", Version: 1}, Class: workflow.ActionExternal, InputSchema: statusInput, OutputSchema: statusOutput, RequiredGrant: policy.Grant{Resource: "workflow.status", Operation: "submit"}, External: serviceRequestFakeAction{}},
		{Key: workflow.ActionKey{Name: "notification.send", Version: 1}, Class: workflow.ActionExternal, InputSchema: notificationInput, OutputSchema: notificationOutput, RequiredGrant: policy.Grant{Resource: "workflow.notification", Operation: "submit"}, External: serviceRequestFakeAction{}},
	} {
		if err := catalog.Register(registration); err != nil {
			t.Fatal(err)
		}
	}
	if err := catalog.Freeze(); err != nil {
		t.Fatal(err)
	}
	for _, candidate := range []*contract.WorkflowDefinition{definition, notificationsDefinition} {
		validation := workflow.ValidateDefinition(*candidate, catalog, serviceRequestSchemas{}, serviceRequestWaits{})
		if !validation.Valid {
			t.Fatalf("Engine workflow validator rejected packaged workflow %q: %+v", candidate.ID, validation.Issues)
		}
	}
}

type serviceRequestSchemas struct{}

func (serviceRequestSchemas) Registered(ref contract.SchemaRef) bool {
	return ref.ID == "kora.record.update_status" || ref.ID == "kora.record.update_status.result" || ref.ID == "kora.notification.send" || ref.ID == "kora.notification.send.result"
}
func (s serviceRequestSchemas) Validate(ref contract.SchemaRef, data json.RawMessage) error {
	if !s.Registered(ref) || !json.Valid(data) {
		return fmt.Errorf("invalid workflow action schema payload")
	}
	return nil
}

type serviceRequestFakeAction struct{}

func (serviceRequestFakeAction) Execute(context.Context, workflow.ActionContext, workflow.ActionInput) (workflow.ActionResult, error) {
	return workflow.ActionResult{}, nil
}

type serviceRequestWaits struct{}

func (serviceRequestWaits) RegisteredCorrelationField(string, string) bool { return false }
