package engine

import (
	"encoding/json"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/analytics"
	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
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
	walDir := filepath.Join(t.TempDir(), "workflow-notifications")
	bus := analytics.NewChannelBusWithLimits(16, 1<<20, 16<<20, walDir)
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
	if err := bus.Close(); err != nil {
		t.Fatal("close event bus before restart:", err)
	}

	restartedBus := analytics.NewChannelBusWithLimits(16, 1<<20, 16<<20, walDir)
	t.Cleanup(func() { _ = restartedBus.Close() })
	var recovered []eventstream.ChangeEvent
	count, err := restartedBus.DrainWAL(func(event eventstream.ChangeEvent) { recovered = append(recovered, event) })
	if err != nil {
		t.Fatal("recover workflow notification WAL after restart:", err)
	}
	if count != 1 || len(recovered) != 1 {
		t.Fatalf("recovered notification count=%d events=%d; want one durable event", count, len(recovered))
	}
	event := recovered[0]
	if event.Operation != eventstream.EventNotification || event.Site != "service-request.example.test" || event.Doctype != "Service Request" || event.DocName != "SR-1" || event.ModifiedBy != "kora-workflow-runtime" || event.Data["recipient"] != "requester-a" || event.Data["state"] != "In Progress" {
		t.Fatalf("recovered workflow notification lost tenant, actor, or business context: %+v", event)
	}
}
