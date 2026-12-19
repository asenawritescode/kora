package engine

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/eventbus"
	"github.com/asenawritescode/kora/internal/eventstream"
	"github.com/asenawritescode/kora/internal/workflow"
)

func TestWorkflowStatusNotificationSurvivesEventBusRestart(t *testing.T) {
	database := openServiceRequestTestDB(t, filepath.Join(t.TempDir(), "notification.db"))
	dialect := db.Resolve("libsql")
	if _, err := database.ExecContext(t.Context(), `CREATE TABLE "tabService Request" (name TEXT PRIMARY KEY, requester TEXT NOT NULL, status TEXT NOT NULL)`); err != nil {
		t.Fatal("create Service Request fixture:", err)
	}
	if _, err := database.ExecContext(t.Context(), `INSERT INTO "tabService Request" (name, requester, status) VALUES ('SR-1', 'requester-a', 'In Progress')`); err != nil {
		t.Fatal("insert Service Request fixture:", err)
	}
	registry := doctype.NewRegistry()
	registry.Register(&doctype.DocType{Name: "Service Request", Fields: []doctype.Field{
		{Fieldname: "requester", Label: "Requester", Fieldtype: "Data"},
		{Fieldname: "status", Label: "Status", Fieldtype: "Data"},
	}})
	bus := eventbus.NewChannelBus(16, 1<<20)
	defer bus.Close()
	notifications, err := bus.Subscribe()
	if err != nil {
		t.Fatal("subscribe to workflow notifications:", err)
	}
	execution := serviceRequestWorkflowExecution(t, "tenant-a", "service-request.example.test", "kora-workflow-runtime", contract.PrincipalService, nil, nil)
	input, err := json.Marshal(map[string]any{
		"channel": "in_app", "recipient_fields": []string{"requester"}, "state_field": "status",
		"subject": "Request updated", "message": "Your request is now In Progress",
	})
	if err != nil {
		t.Fatal("encode notification input:", err)
	}
	action := recordNotificationWorkflowAction{database: database, registry: registry, dialect: dialect, bus: bus}
	result, err := action.Execute(t.Context(), workflow.ActionContext{
		Execution: execution, InstanceID: "instance-1", StepID: "notify_requester", ExecutionID: "execution-1",
		Subject: contract.SubjectRef{Kind: "Service Request", ID: "SR-1", Revision: "2"},
	}, workflow.ActionInput{Schema: notificationWorkflowInputSchema, Data: input})
	if err != nil {
		t.Fatal("execute workflow status notification:", err)
	}
	if result.Schema != notificationWorkflowOutputSchema {
		t.Fatalf("notification result schema=%+v, want %+v", result.Schema, notificationWorkflowOutputSchema)
	}
	var event eventstream.ChangeEvent
	select {
	case event = <-notifications:
	case <-time.After(time.Second):
		t.Fatal("workflow notification was not published")
	}
	if event.Operation != eventstream.EventNotification || event.Site != "service-request.example.test" || event.Doctype != "Service Request" || event.DocName != "SR-1" || event.ModifiedBy != "kora-workflow-runtime" || event.Data["recipient"] != "requester-a" || event.Data["state"] != "In Progress" {
		t.Fatalf("recovered workflow notification lost tenant, actor, or business context: %+v", event)
	}
}
