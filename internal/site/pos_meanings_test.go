package site

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/query"
)

// TestPOSPackDeclaresMeanings loads the real pos pack and checks that the
// meanings of E1C.B appear in the modules it builds, which are what the module
// manifest and the application catalogue publish.
func TestPOSPackDeclaresMeanings(t *testing.T) {
	snapshot, err := parsePackSnapshot(filepath.Join("..", "..", "config", "pos"))
	if err != nil {
		t.Fatal(err)
	}
	modules := snapshot.Modules
	if err := contract.ValidateModuleSet(modules, func(contract.SchemaRef) bool { return true }); err != nil {
		t.Fatal(err)
	}
	core := modules[0]
	got := map[string]contract.SurfacePresentation{}
	for _, op := range core.PublishedOperations {
		got["command:"+op.Name] = op.Presentation
	}
	for _, q := range core.Queries {
		got["query:"+q.Name] = q.Presentation
	}
	tests := []struct {
		item    string
		meaning string
		values  map[string]map[string]string
	}{
		{"command:record_pay_in", "cash.in", nil},
		{"command:record_pay_out", "cash.out", nil},
		{"command:request_pay_out", "cash.out.request", nil},
		{"command:cancel_pay_out_request", "cash.out.request.cancel", nil},
		{"command:approve_pay_out", "cash.out.request.approve", nil},
		{"command:decline_pay_out", "cash.out.request.decline", nil},
		{"command:record_cash_movement", "cash.move", map[string]map[string]string{"direction": {"In": "in", "Out": "out"}}},
		{"command:close_session", "", map[string]map[string]string{"held.action": {"Keep": "keep", "Void": "void"}}},
		{"query:payments_by_method", "payments.by_method", nil},
		{"query:refunds_by_method", "refunds.by_method", nil},
	}
	for _, tt := range tests {
		t.Run(tt.item, func(t *testing.T) {
			p, ok := got[tt.item]
			if !ok {
				t.Fatal("not published")
			}
			if p.Meaning != tt.meaning {
				t.Errorf("meaning %q, want %q", p.Meaning, tt.meaning)
			}
			gotValues, _ := json.Marshal(p.ValueMeanings)
			wantValues, _ := json.Marshal(tt.values)
			if tt.values == nil {
				wantValues = []byte("null")
			}
			if string(gotValues) != string(wantValues) {
				t.Errorf("value_meanings %s, want %s", gotValues, wantValues)
			}
		})
	}
}

// TestPackBuildRejectsBadMeanings uses neutral tokens: the Engine holds none.
func TestPackBuildRejectsBadMeanings(t *testing.T) {
	withPresentation := func(p string) string {
		return strings.Replace(shiftYAML, "transaction:", "presentation: "+p+"\ntransaction:", 1)
	}
	tests := []struct{ name, yaml, want string }{
		{"bad token", withPresentation(`{meaning: Alpha}`), "catalog.meaning_invalid"},
		{"value path is not an enum", withPresentation(`{value_meanings: {register: {R1: alpha.one}}}`), "catalog.meaning_invalid"},
		{"unknown input", withPresentation(`{value_meanings: {nope: {R1: alpha.one}}}`), "open_shift"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := GeneratePackModules(contract.PackManifest{Name: "shop", Version: "1"}, packCommandFixture(t, tt.yaml))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
	twice := strings.Replace(shiftYAML, "operation: open_shift", "operation: open_shift\npresentation: {meaning: alpha.one}", 1)
	other := strings.NewReplacer("open_shift", "close_shift", "shop.shift_commands", "shop.shift_commands").Replace(twice)
	if _, err := GeneratePackModules(contract.PackManifest{Name: "shop", Version: "1"}, packCommandFixture(t, twice, other)); err == nil || !strings.Contains(err.Error(), "catalog.meaning_duplicate") {
		t.Fatalf("same meaning on two commands: err = %v", err)
	}
	snap := packQueries(t, query.Definition{Name: "recent", ModuleOwnerID: "shop.core", Capability: "shop.sales", Operation: "recent", Source: "Sale", Scope: "tenant", Fields: []string{"name"}, Presentation: map[string]string{"meaning": "alpha.one"}})
	mods, err := GeneratePackModules(contract.PackManifest{Name: "shop", Version: "1"}, snap)
	if err != nil || mods[0].Queries[0].Presentation.Meaning != "alpha.one" {
		t.Fatalf("query meaning not published: %v", err)
	}
}
