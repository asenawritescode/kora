//go:build integration

package api

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/asenawritescode/kora/internal/script"
)

// A before_save script that creates a record whose type has its own before_save
// runs that nested script in its own tenant slot. With one slot per tenant and
// no waiters, a nested script that asked for a second slot would be refused
// ("script tenant concurrency capacity") and the outer save rolled back.
func TestPackScriptsNestedSaveRunsInTheCallersSlot(t *testing.T) {
	pack := writeNestedSlotPack(t)
	eachPackDialect(t, []string{pack}, func(admin *packFixture) {
		budget, err := script.NewBudgetedRunner(admin.handler.ScriptRunner, script.BudgetConfig{PerTenant: 1, MaxWaiters: 0, MaxTenants: 1, Wait: time.Second, DefaultTimeout: 5 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		admin.handler.ScriptRunner = budget
		admin.create("Slot Parent", `{"title":"outer"}`)
		if got := admin.count("tabSlot Child", "label = ?", "stamped by child hook"); got != 1 {
			t.Fatalf("children stamped by their own hook = %d, want 1", got)
		}
		if snapshot := budget.Snapshot(); snapshot.Active != 0 {
			t.Fatalf("slots held after the save: %+v", snapshot)
		}
	})
}

func writeNestedSlotPack(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"doctypes/slot-parent.yaml": "name: Slot Parent\nmodule: Slots\nfields:\n  - fieldname: title\n    fieldtype: Data\n    label: Title\n",
		"doctypes/slot-child.yaml":  "name: Slot Child\nmodule: Slots\nfields:\n  - fieldname: label\n    fieldtype: Data\n    label: Label\n",
		"scripts/Slot Parent/before_save.js": `var doc = __kora_event__.doc;
kora.createDoc("Slot Child", {label: "from parent"});
return {doc: doc};
`,
		"scripts/Slot Child/before_save.js": `var doc = __kora_event__.doc;
doc.label = "stamped by child hook";
return {doc: doc};
`,
	}
	for rel, body := range files {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}
