//go:build integration

package site

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	kdb "github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
)

// dirScriptRow is the stored shape of one imported script row.
type dirScriptRow struct {
	scriptType, docType, event, owner, body string
	active                                  bool
}

// readDirScripts returns site's script rows by name.
func readDirScripts(t *testing.T, conn *sql.DB, dialect kdb.Dialect, site string) map[string]dirScriptRow {
	t.Helper()
	rows, err := conn.Query(kdb.Rebind(dialect, `SELECT name, script_type, doctype, event, owner_pack, script, is_active FROM _kora_script WHERE site = ?`), site)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]dirScriptRow{}
	for rows.Next() {
		var name string
		var r dirScriptRow
		if err := rows.Scan(&name, &r.scriptType, &r.docType, &r.event, &r.owner, &r.body, &r.active); err != nil {
			t.Fatal(err)
		}
		out[name] = r
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// A config directory's scripts/ folder imports like a package's: bound and library
// rows, active and owned; re-import keeps the rows and a changed file updates its body.
func TestConfigDirImportLoadsScripts(t *testing.T) {
	const hook = "var doc = __kora_event__.doc; return {doc: doc};"
	const lib = "function money(x) { return x; }"
	forEachScriptDialect(t, func(t *testing.T, conn *sql.DB, dbName string, dialect kdb.Dialect) {
		const site = "dir-scripts.example.test"
		dir := writeConfigDir(t, "shop", map[string]string{
			"doctypes/shift_report.yaml":          shiftReportDoctype,
			"scripts/Shift Report/before_save.js": hook,
			"scripts/lib/money.js":                lib,
		})
		importDir := func() map[string]dirScriptRow {
			t.Helper()
			if err := ImportConfig(conn, doctype.NewRegistry(), dbName, site, dir, dialect); err != nil {
				t.Fatalf("import: %v", err)
			}
			return readDirScripts(t, conn, dialect, site)
		}
		want := map[string]dirScriptRow{
			"shop__Shift_Report_before_save": {scriptType: "doc_event", docType: "Shift Report", event: "before_save", owner: "shop", body: hook, active: true},
			"lib_money":                      {scriptType: "library", owner: "shop", body: lib, active: true},
		}
		check := func(step string, got map[string]dirScriptRow) {
			t.Helper()
			if len(got) != len(want) {
				t.Fatalf("%s: rows = %v, want %v", step, got, want)
			}
			for name, w := range want {
				if got[name] != w {
					t.Fatalf("%s: %s = %+v, want %+v", step, name, got[name], w)
				}
			}
		}
		check("first import", importDir())
		check("re-import", importDir())

		const changed = "var doc = __kora_event__.doc; doc.note = 'x'; return {doc: doc};"
		if err := os.WriteFile(filepath.Join(dir, "scripts", "Shift Report", "before_save.js"), []byte(changed), 0o644); err != nil {
			t.Fatal(err)
		}
		r := want["shop__Shift_Report_before_save"]
		r.body = changed
		want["shop__Shift_Report_before_save"] = r
		check("changed body", importDir())
	})
}

// A config directory without scripts/ creates no script rows.
func TestConfigDirImportWithoutScriptsCreatesNone(t *testing.T) {
	forEachScriptDialect(t, func(t *testing.T, conn *sql.DB, dbName string, dialect kdb.Dialect) {
		const site = "dir-no-scripts.example.test"
		dir := writeConfigDir(t, "shop", map[string]string{"doctypes/shift_report.yaml": shiftReportDoctype})
		if err := ImportConfig(conn, doctype.NewRegistry(), dbName, site, dir, dialect); err != nil {
			t.Fatalf("import: %v", err)
		}
		if got := readDirScripts(t, conn, dialect, site); len(got) != 0 {
			t.Fatalf("rows = %v, want none", got)
		}
	})
}
