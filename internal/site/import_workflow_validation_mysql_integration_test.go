//go:build integration

package site

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
)

func TestMySQLConfigImportRejectsUnknownWorkflowActionBeforeActivation(t *testing.T) {
	dsn := os.Getenv("KORA_POS_E2E_MYSQL_DSN")
	if dsn == "" {
		t.Skip("set KORA_POS_E2E_MYSQL_DSN to a disposable MySQL server")
	}
	database, databaseName := posDB(t, "mysql", dsn)
	dialect := db.MySQL()
	if err := BootstrapSystemTables(database, dialect); err != nil {
		t.Fatal("bootstrap config tables:", err)
	}
	siteName := "invalid-workflow.example"

	input, err := json.Marshal(map[string]any{})
	if err != nil {
		t.Fatal("encode workflow input:", err)
	}
	snapshot := &doctype.ConfigSnapshot{
		DocTypes: []*doctype.DocType{{Name: "Task", Module: "Operations", TitleField: "title", Fields: []doctype.Field{{Fieldname: "title", Label: "Title", Fieldtype: "Data"}}}},
		WorkflowDefinitions: []contract.WorkflowDefinition{{
			ID: "task-created", Version: 1, Entry: "notify", Trigger: &contract.RecordTrigger{Kind: "record.created", Table: "Task"},
			Steps: []contract.StepDefinition{
				{ID: "notify", Kind: contract.StepAction, Action: &contract.ActionSpec{Name: "developer.notify", Version: 1, InputSchema: "developer.notify.input", Input: input, Next: "done"}},
				{ID: "done", Kind: contract.StepEnd, End: &contract.EndSpec{Outcome: "complete"}},
			},
		}},
	}
	err = ImportConfigFromSnapshotContext(context.Background(), database, doctype.NewRegistry(), databaseName, siteName, "tenant-a", "invalid workflow fixture", snapshot, dialect, nil)
	if err == nil {
		t.Fatal("config import accepted an action absent from the trusted import catalog")
	}
	var versions int
	if err := database.QueryRow(`SELECT COUNT(*) FROM _kora_config_version WHERE site = ?`, siteName).Scan(&versions); err != nil {
		t.Fatal("count config versions after rejected import:", err)
	}
	if versions != 0 {
		t.Fatalf("invalid workflow left %d committed config versions; want none", versions)
	}
	var tables int
	if err := database.QueryRow(`SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`, "tabTask").Scan(&tables); err != nil {
		t.Fatal("inspect candidate DocType table after rejected import:", err)
	}
	if tables != 0 {
		t.Fatalf("invalid workflow left %d live DocType tables; want none", tables)
	}
}
