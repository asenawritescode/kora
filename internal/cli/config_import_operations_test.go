package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/print"
)

// shelfPack is a config directory with one command, query and print format.
var shelfPack = map[string]string{
	"pack.yaml": "name: shelf\nversion: \"1\"\n",
	"doctypes/bin.yaml": "name: Bin\nmodule_owner_id: shelf.core\nmodule_ownership_mode: crud\nmodule_access: published\nmodule: Shelf\nfields:\n" +
		"  - {fieldname: label, fieldtype: Data, label: Label}\n",
	"commands/add_bin.yaml": "name: add_bin\nnamespace: shelf\nversion: 1\nmodule_owner_id: shelf.core\ncapability: shelf.bins\noperation: add_bin\n" +
		"permission: create\ninput:\n  record: Bin\ntransaction:\n  - create:\n      record: Bin\n      values:\n        label: \"$input.label\"\n",
	"queries/bins.yaml": "name: bins\nmodule_owner_id: shelf.core\ncapability: shelf.lookup\noperation: bins\nsource: Bin\npermission: read\nscope: tenant\nfields: [name, label]\n",
	"print_formats/bin_label.yaml": "name: bin_label\nfor: {operation: shelf.add_bin, doc: Bin}\npaper: thermal_80\n" +
		"queries:\n  all: {query: shelf.core/bins}\ntext: |\n  {{ .doc.name }}\n",
}

// writeShelfPack writes shelfPack with overrides (an empty body drops the file) and returns its directory.
func writeShelfPack(t *testing.T, overrides map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "shelf")
	files := map[string]string{}
	for rel, body := range shelfPack {
		files[rel] = body
	}
	for rel, body := range overrides {
		files[rel] = body
	}
	for rel, body := range files {
		if body == "" {
			continue
		}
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

// The CLI directory import reads commands/, queries/ and print_formats/ with the
// package path's rules, resolves print operations, and fails on invalid files.
func TestAddImportDefinitionsReadsOperations(t *testing.T) {
	none := map[string]string{"pack.yaml": "", "commands/add_bin.yaml": "", "queries/bins.yaml": "", "print_formats/bin_label.yaml": ""}
	tests := []struct {
		name                     string
		overrides                map[string]string
		commands, queries, print int
		modules                  bool
		wantErr                  string
	}{
		{name: "no operation folders", overrides: none},
		{name: "commands, queries and print formats", commands: 1, queries: 1, print: 1, modules: true},
		{name: "invalid print format", overrides: map[string]string{"print_formats/bin_label.yaml": "name: bin_label\n"}, wantErr: print.ErrTemplateInvalid},
		{name: "unknown print query", overrides: map[string]string{"print_formats/bin_label.yaml": strings.Replace(shelfPack["print_formats/bin_label.yaml"], "shelf.core/bins", "shelf.core/nope", 1)}, wantErr: "unknown query"},
		{name: "unpublished print operation", overrides: map[string]string{"print_formats/bin_label.yaml": strings.Replace(shelfPack["print_formats/bin_label.yaml"], "shelf.add_bin", "shelf.nope", 1)}, wantErr: "print.operation_unpublished"},
		{name: "invalid query", overrides: map[string]string{"queries/bins.yaml": "name: bins\nsource: Nope\n"}, wantErr: "parsing queries"},
		{name: "invalid command", overrides: map[string]string{"commands/add_bin.yaml": "name: [\n"}, wantErr: "parsing commands"},
		{name: "queries without pack.yaml", overrides: map[string]string{"pack.yaml": "", "commands/add_bin.yaml": "", "print_formats/bin_label.yaml": ""}, wantErr: "pack.manifest_required"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeShelfPack(t, tc.overrides)
			doctypes, err := doctype.ParseConfigTree(dir)
			if err != nil {
				t.Fatal(err)
			}
			snapshot := &doctype.ConfigSnapshot{DocTypes: doctypes}
			_, err = addImportDefinitions(dir, snapshot)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(snapshot.Commands) != tc.commands || len(snapshot.Queries) != tc.queries || len(snapshot.PrintFormats) != tc.print || (len(snapshot.Modules) > 0) != tc.modules {
				t.Fatalf("commands/queries/print/modules = %d/%d/%d/%d", len(snapshot.Commands), len(snapshot.Queries), len(snapshot.PrintFormats), len(snapshot.Modules))
			}
			if tc.print > 0 {
				f, err := print.Decode(snapshot.PrintFormats[0])
				if err != nil || f.For.Operation != "shelf.core~shelf.bins~add_bin" {
					t.Fatalf("print operation = %q, %v", f.For.Operation, err)
				}
			}
		})
	}
}
