package site

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/asenawritescode/kora/internal/doctype"
)

const shiftReportDoctype = "name: Shift Report\nmodule: Shop\nfields:\n  - fieldname: note\n    fieldtype: Data\n"

// writeConfigDir writes files (path relative to the directory) under a new directory named name.
func writeConfigDir(t *testing.T, name string, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	for rel, body := range files {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestParseConfigDirScripts(t *testing.T) {
	bound := doctype.ScriptSnapshot{Name: "shop__Shift_Report_before_save", ScriptType: "doc_event", DocType: "Shift Report", Event: "before_save", OwnerPack: "shop"}
	tests := []struct {
		name    string
		dir     string
		files   map[string]string
		want    []doctype.ScriptSnapshot
		wantErr string
	}{
		{name: "no scripts folder", dir: "shop", files: map[string]string{"doctypes/shift_report.yaml": shiftReportDoctype}},
		{name: "bound, library and flat scripts", dir: "shop", files: map[string]string{
			"doctypes/shift_report.yaml":          shiftReportDoctype,
			"scripts/Shift Report/before_save.js": "return {doc: __kora_event__.doc};",
			"scripts/lib/money.js":                "function money(x) { return x; }",
			"scripts/rules.js":                    "// unbound",
		}, want: []doctype.ScriptSnapshot{
			bound,
			{Name: "lib_money", ScriptType: "library", OwnerPack: "shop"},
			{Name: "shop__rules", ScriptType: "doc_event", OwnerPack: "shop"},
		}},
		{name: "pack.yaml name owns the scripts", dir: "shop", files: map[string]string{
			"pack.yaml":                           "name: shop\nversion: 1.0.0\n",
			"doctypes/shift_report.yaml":          shiftReportDoctype,
			"scripts/Shift Report/before_save.js": "return {doc: __kora_event__.doc};",
		}, want: []doctype.ScriptSnapshot{bound}},
		{name: "non-js file rejected", dir: "shop", files: map[string]string{
			"doctypes/shift_report.yaml":     shiftReportDoctype,
			"scripts/Shift Report/notes.txt": "x",
		}, wantErr: "script files must be .js"},
		{name: "binding to an undefined DocType rejected", dir: "shop", files: map[string]string{
			"scripts/Shift Report/before_save.js": "return {};",
		}, wantErr: "pack.script_binding_undefined"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeConfigDir(t, tc.dir, tc.files)
			docTypes, err := doctype.ParseConfigTree(dir)
			if err != nil {
				t.Fatal(err)
			}
			scripts, bodies, err := ParseConfigDirScripts(dir, docTypes)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(scripts) != len(tc.want) {
				t.Fatalf("got %d scripts, want %d", len(scripts), len(tc.want))
			}
			for i, w := range tc.want {
				got := scripts[i]
				if got.Name != w.Name || got.ScriptType != w.ScriptType || got.DocType != w.DocType || got.Event != w.Event || got.OwnerPack != w.OwnerPack || !got.IsActive {
					t.Fatalf("script %d = %+v, want %+v active", i, *got, w)
				}
				if bodies[got.ScriptHash] == "" {
					t.Fatalf("script %s has no body by hash", got.Name)
				}
			}
		})
	}
}
