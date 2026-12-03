package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/asenawritescode/kora/internal/doctype"
)

// The CLI directory import adds the scripts/ folder and its bodies to the snapshot it activates.
func TestAddImportDefinitionsReadsScripts(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "shop")
	const body = "return {doc: __kora_event__.doc};"
	if err := os.MkdirAll(filepath.Join(dir, "scripts", "Shift Report"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "scripts", "Shift Report", "before_save.js"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	snapshot := &doctype.ConfigSnapshot{DocTypes: []*doctype.DocType{{Name: "Shift Report"}}}
	bodies, err := addImportDefinitions(dir, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Scripts) != 1 {
		t.Fatalf("scripts = %d, want 1", len(snapshot.Scripts))
	}
	got := snapshot.Scripts[0]
	if got.Name != "shop__Shift_Report_before_save" || got.DocType != "Shift Report" || got.Event != "before_save" || got.OwnerPack != "shop" || !got.IsActive || bodies[got.ScriptHash] != body {
		t.Fatalf("script = %+v, body %q", *got, bodies[got.ScriptHash])
	}
}
