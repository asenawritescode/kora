//go:build integration

package site

import (
	"context"
	"database/sql"
	"testing"

	kdb "github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/script"
)

// A composed template whose two components each hook before_save on a different
// DocType validates, imports with both hooks bound and active, and runs both.
func TestComposedTemplateComponentHooksBindAndRun(t *testing.T) {
	const expenseDoctype = "name: Expense\nmodule: Sales\nfields:\n  - fieldname: note\n    fieldtype: Data\n"
	const cashDoctype = "name: Cash Movement\nmodule: Sales\nfields:\n  - fieldname: note\n    fieldtype: Data\n"
	files := []PackFile{
		{Path: "doctypes/components/aaaaaaaaaaaaaaaa/expense.yaml", ContentType: "doctype", Content: expenseDoctype},
		{Path: "scripts/components/aaaaaaaaaaaaaaaa/Expense/before_save.js", ContentType: "script", Content: `var doc = __kora_event__.doc; doc.note = "expense"; return {doc: doc};`},
		{Path: "doctypes/components/bbbbbbbbbbbbbbbb/cash_movement.yaml", ContentType: "doctype", Content: cashDoctype},
		{Path: "scripts/components/bbbbbbbbbbbbbbbb/Cash Movement/before_save.js", ContentType: "script", Content: `var doc = __kora_event__.doc; doc.note = "cash"; return {doc: doc};`},
	}
	snapshot, bodies, err := ParseConfigPack("retail", files)
	if err != nil {
		t.Fatalf("parse composed template: %v", err)
	}
	forEachScriptDialect(t, func(t *testing.T, conn *sql.DB, dbName string, dialect kdb.Dialect) {
		const site = "composed-scripts.example.test"
		importPackSnapshot(t, conn, dialect, dbName, site, "retail", files)
		for _, docType := range []string{"Expense", "Cash Movement"} {
			if hooks := activeHooks(t, conn, dialect, site, docType, "before_save"); len(hooks) != 1 || hooks["retail"] != 1 {
				t.Fatalf("%s before_save hooks = %v, want one active hook owned by retail", docType, hooks)
			}
		}
	})
	for _, tc := range []struct{ docType, note string }{{"Expense", "expense"}, {"Cash Movement", "cash"}} {
		var name, body string
		for _, s := range snapshot.Scripts {
			if s.DocType == tc.docType && s.Event == "before_save" {
				name, body = s.Name, bodies[s.ScriptHash]
			}
		}
		if body == "" {
			t.Fatalf("composed snapshot has no %s before_save body", tc.docType)
		}
		runner := script.NewEmbeddedRunner(script.EmbeddedConfig{PoolSize: 1})
		result, runErr := runner.Execute(context.Background(), script.ExecuteRequest{
			Script: body, ScriptType: script.TypeDocEvent, ScriptName: name,
			DocType: tc.docType, Event: script.Event("before_save"), Document: map[string]any{},
		})
		closeErr := runner.Close()
		if runErr != nil {
			t.Fatalf("run %s before_save: %v", tc.docType, runErr)
		}
		if closeErr != nil {
			t.Fatalf("close script runner: %v", closeErr)
		}
		if result.Document["note"] != tc.note {
			t.Fatalf("%s note = %#v, want %q", tc.docType, result.Document["note"], tc.note)
		}
	}
}
