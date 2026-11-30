package site

import (
	"strings"
	"testing"
)

// Cloud namespaces a template component's script as scripts/components/<ns>/...;
// the engine must bind and name it exactly like the flat scripts/<DocType>/<event>.js.
func TestPackComposedScriptPaths(t *testing.T) {
	const ns = "3d82103942aeafc0"
	for _, tc := range []struct {
		name, path, wantDocType, wantEvent, wantLib string
		wantLibOK                                   bool
	}{
		{name: "flat hook", path: "scripts/Expense/before_save.js", wantDocType: "Expense", wantEvent: "before_save"},
		{name: "flat library", path: "scripts/lib/util.js", wantLib: "util", wantLibOK: true},
		{name: "composed hook", path: "scripts/components/" + ns + "/Expense/before_save.js", wantDocType: "Expense", wantEvent: "before_save"},
		{name: "composed hook with space", path: "scripts/components/" + ns + "/Cash Movement/after_save.js", wantDocType: "Cash Movement", wantEvent: "after_save"},
		{name: "composed library", path: "scripts/components/" + ns + "/lib/util.js", wantLib: "util", wantLibOK: true},
		{name: "composed bare file", path: "scripts/components/x.js"},
		{name: "empty namespace", path: "scripts/components//Sale/before_save.js"},
		{name: "composed deeper nesting", path: "scripts/components/" + ns + "/Sale/nested/before_save.js"},
		{name: "composed library named like an event", path: "scripts/components/" + ns + "/lib/before_save.js", wantLib: "before_save", wantLibOK: true},
		{name: "composed unknown event", path: "scripts/components/" + ns + "/Sale/notify.js"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lib, libOK := packLibraryName(tc.path)
			if lib != tc.wantLib || libOK != tc.wantLibOK {
				t.Fatalf("packLibraryName(%q) = (%q, %t), want (%q, %t)", tc.path, lib, libOK, tc.wantLib, tc.wantLibOK)
			}
			doctypeName, eventName := packScriptBinding(tc.path)
			if doctypeName != tc.wantDocType || eventName != tc.wantEvent {
				t.Fatalf("packScriptBinding(%q) = (%q, %q), want (%q, %q)", tc.path, doctypeName, eventName, tc.wantDocType, tc.wantEvent)
			}
		})
	}
}

func TestValidatePackComposedScripts(t *testing.T) {
	const expense = "name: Expense\nmodule: Sales\nfields:\n  - fieldname: total\n    fieldtype: Currency\n"
	const cash = "name: Cash Movement\nmodule: Sales\nfields:\n  - fieldname: total\n    fieldtype: Currency\n"
	component := func(ns, doctypeFile, body, scriptPath string) []PackFile {
		return []PackFile{
			{Path: "doctypes/components/" + ns + "/" + doctypeFile, ContentType: "doctype", Content: body},
			{Path: "scripts/components/" + ns + "/" + scriptPath, ContentType: "script", Content: "return true;"},
		}
	}
	manifest := PackManifest{SchemaVersion: 1, Name: "retail", Version: "1.0.0"}
	t.Run("different doctypes validate", func(t *testing.T) {
		files := append(component("aaaaaaaaaaaaaaaa", "expense.yaml", expense, "Expense/before_save.js"),
			component("bbbbbbbbbbbbbbbb", "cash_movement.yaml", cash, "Cash Movement/before_save.js")...)
		result, err := ValidatePack(manifest, files)
		if err != nil {
			t.Fatal(err)
		}
		if !result.Valid {
			t.Fatalf("composed template rejected: %#v", result.Findings)
		}
	})
	t.Run("same doctype and event conflict", func(t *testing.T) {
		files := append(component("aaaaaaaaaaaaaaaa", "expense.yaml", expense, "Expense/before_save.js"),
			component("bbbbbbbbbbbbbbbb", "expense_copy.yaml", expense, "Expense/before_save.js")...)
		result, err := ValidatePack(manifest, files)
		if err != nil {
			t.Fatal(err)
		}
		for _, finding := range result.Findings {
			if finding.Code == "resource_conflict" && strings.Contains(finding.Message, "before_save") {
				return
			}
		}
		t.Fatalf("want resource_conflict for duplicate Expense before_save, got %#v", result.Findings)
	})
}
