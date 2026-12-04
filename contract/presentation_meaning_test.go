package contract

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

const meaningInputSchema = `{"type":"object","properties":{"dir":{"type":"string","enum":["A","B","C"]},"free":{"type":"string"},"rows":{"type":"array","items":{"type":"object","properties":{"act":{"type":"string","enum":["X","Y"]}}}}}}`

// meaningModule publishes two operations and two queries, each with the given
// presentation, so a rule can be tried on any pair.
func meaningModule(ops, queries [2]SurfacePresentation) ModuleDescriptor {
	in, out := SchemaRef{ID: "alpha.in", Version: 1}, SchemaRef{ID: "alpha.out", Version: 1}
	qin, qout := SchemaRef{ID: "alpha.qin", Version: 1}, SchemaRef{ID: "alpha.qout", Version: 1}
	m := ModuleDescriptor{ID: "alpha.core", Version: "1.0.0",
		Schemas: []ModuleSchemaDocument{{Ref: in, Schema: json.RawMessage(meaningInputSchema)}, {Ref: out, Schema: json.RawMessage(`{"type":"object"}`)}, {Ref: qin, Schema: json.RawMessage(`{"type":"object"}`)}, {Ref: qout, Schema: json.RawMessage(`{"type":"object"}`)}},
		Provides: []CapabilityOffer{
			{Name: "alpha.cmds", Contract: out, Operations: []OperationSpec{{Name: "one", Input: in, Output: out, Effect: EffectLocal}, {Name: "two", Input: in, Output: out, Effect: EffectLocal}}},
			{Name: "alpha.reads", Contract: qout, Operations: []OperationSpec{{Name: "first", Input: qin, Output: qout, Effect: EffectQuery}, {Name: "second", Input: qin, Output: qout, Effect: EffectQuery}}},
		}}
	for i, name := range []string{"one", "two"} {
		m.PublishedOperations = append(m.PublishedOperations, PublishedOperation{Name: name, Capability: "alpha.cmds", Operation: name, ScopePolicy: ScopeTenantShared, AllowedCallers: []ModuleID{"alpha.app"}, Presentation: ops[i]})
	}
	for i, name := range []string{"first", "second"} {
		m.Queries = append(m.Queries, PublishedQuery{OwnerModuleID: "alpha.core", Name: name, Capability: "alpha.reads", Operation: name, InputSchema: qin, OutputSchema: qout, ScopePolicy: ScopeTenantShared, AllowedFields: []string{"id"}, PageLimit: 10, Presentation: queries[i]})
	}
	return m
}

func TestMeaningTokenShape(t *testing.T) {
	tests := []struct {
		token string
		ok    bool
	}{
		{"alpha", true}, {"alpha.one", true}, {"a_b.c2.d", true}, {strings.Repeat("a", 80), true},
		{"Alpha", false}, {"1a", false}, {"a..b", false}, {"a.", false}, {".a", false}, {"a-b", false}, {"a b", false}, {strings.Repeat("a", 81), false},
	}
	for _, tt := range tests {
		t.Run(tt.token, func(t *testing.T) {
			err := SurfacePresentation{Meaning: tt.token}.validateMeanings()
			if (err == nil) != tt.ok || err != nil && !strings.Contains(err.Error(), ErrMeaningInvalid) {
				t.Fatalf("err=%v, want ok=%v with %s", err, tt.ok, ErrMeaningInvalid)
			}
		})
	}
}

func manyMeanings(paths, values int) map[string]map[string]string {
	out := map[string]map[string]string{}
	for p := 0; p < paths; p++ {
		vals := map[string]string{}
		for v := 0; v < values; v++ {
			vals[fmt.Sprintf("v%d", v)] = fmt.Sprintf("t.n%d", v)
		}
		out[fmt.Sprintf("p%d", p)] = vals
	}
	return out
}

func TestModuleMeaningRules(t *testing.T) {
	p := func(meaning string) SurfacePresentation { return SurfacePresentation{Meaning: meaning} }
	vm := func(path string, values map[string]string) SurfacePresentation {
		return SurfacePresentation{ValueMeanings: map[string]map[string]string{path: values}}
	}
	registered := func(SchemaRef) bool { return true }
	tests := []struct {
		name    string
		ops     [2]SurfacePresentation
		queries [2]SurfacePresentation
		want    string
	}{
		{name: "no meanings"},
		{name: "distinct operations", ops: [2]SurfacePresentation{p("alpha.one"), p("alpha.two")}},
		{name: "same token on an operation and a query", ops: [2]SurfacePresentation{p("alpha.one"), {}}, queries: [2]SurfacePresentation{p("alpha.one"), {}}},
		{name: "bad token", ops: [2]SurfacePresentation{p("Bad"), {}}, want: ErrMeaningInvalid},
		{name: "duplicate operations", ops: [2]SurfacePresentation{p("alpha.one"), p("alpha.one")}, want: ErrMeaningDuplicate},
		{name: "duplicate queries", queries: [2]SurfacePresentation{p("alpha.one"), p("alpha.one")}, want: ErrMeaningDuplicate},
		{name: "enum input", ops: [2]SurfacePresentation{vm("dir", map[string]string{"A": "alpha.a", "B": "alpha.b"}), {}}},
		{name: "list field", ops: [2]SurfacePresentation{vm("rows.act", map[string]string{"X": "alpha.x"}), {}}},
		{name: "same value tokens on two operations", ops: [2]SurfacePresentation{vm("dir", map[string]string{"A": "alpha.a"}), vm("dir", map[string]string{"A": "alpha.a"})}},
		{name: "not an enum input", ops: [2]SurfacePresentation{vm("free", map[string]string{"x": "alpha.x"}), {}}, want: ErrMeaningInvalid},
		{name: "unknown input", ops: [2]SurfacePresentation{vm("nope", map[string]string{"x": "alpha.x"}), {}}, want: ErrMeaningInvalid},
		{name: "not a list", ops: [2]SurfacePresentation{vm("dir.act", map[string]string{"X": "alpha.x"}), {}}, want: ErrMeaningInvalid},
		{name: "value outside the enum", ops: [2]SurfacePresentation{vm("dir", map[string]string{"Z": "alpha.z"}), {}}, want: ErrMeaningInvalid},
		{name: "one token for two values", ops: [2]SurfacePresentation{vm("dir", map[string]string{"A": "alpha.a", "B": "alpha.a"}), {}}, want: ErrMeaningInvalid},
		{name: "bad value token", ops: [2]SurfacePresentation{vm("dir", map[string]string{"A": "A!"}), {}}, want: ErrMeaningInvalid},
		{name: "bad path", ops: [2]SurfacePresentation{vm("a.b.c", map[string]string{"A": "alpha.a"}), {}}, want: ErrMeaningInvalid},
		{name: "value meanings on a query", queries: [2]SurfacePresentation{vm("dir", map[string]string{"A": "alpha.a"}), {}}, want: ErrMeaningInvalid},
		{name: "sixteen paths", ops: [2]SurfacePresentation{{ValueMeanings: manyMeanings(16, 1)}, {}}, want: ErrMeaningInvalid + ": value_meanings \"p0\" is not an enum"},
		{name: "seventeen paths", ops: [2]SurfacePresentation{{ValueMeanings: manyMeanings(17, 1)}, {}}, want: "more than 16"},
		{name: "sixty-five values", ops: [2]SurfacePresentation{{ValueMeanings: manyMeanings(1, 65)}, {}}, want: "1 to 64"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := meaningModule(tt.ops, tt.queries).Validate(registered)
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err=%v, want %q", err, tt.want)
			}
		})
	}
}

func TestCatalogMeaningRules(t *testing.T) {
	catalog := func(ops, queries [2]SurfacePresentation) ApplicationCatalog {
		in, out := SchemaRef{ID: "alpha.in", Version: 1}, SchemaRef{ID: "alpha.out", Version: 1}
		c := ApplicationCatalog{BusinessScope: BusinessScope{TenantID: "t", Kind: ScopeKindTenant}, Revision: 1,
			Modules: []ApplicationCatalogModule{{ID: "alpha.core", Version: "1.0.0", State: string(ModuleActive)}},
			Schemas: []ModuleSchemaDocument{{Ref: in, Schema: json.RawMessage(`{"type":"object"}`)}, {Ref: out, Schema: json.RawMessage(`{"type":"object"}`)}}}
		for i, name := range []string{"one", "two"} {
			c.PublishedOperations = append(c.PublishedOperations, ApplicationCatalogOperation{OperationRef: PublishedOperationRef("alpha.core", "alpha.cmds", name), OwnerModuleID: "alpha.core", Capability: "alpha.cmds", Operation: name, InputSchema: in, OutputSchema: out, Availability: OperationAvailable, Permissions: []string{"write"}, Presentation: ops[i]})
		}
		for i, name := range []string{"first", "second"} {
			c.PublishedQueries = append(c.PublishedQueries, ApplicationCatalogQuery{OwnerModuleID: "alpha.core", Name: name, Capability: "alpha.reads", Route: "/api/v1/modules/alpha.core/queries/" + name, InputSchema: in, OutputSchema: out, ScopePolicy: ScopeTenantShared, AllowedFields: []string{"id"}, PageLimit: 10, Presentation: queries[i]})
		}
		return c
	}
	p := func(meaning string) SurfacePresentation { return SurfacePresentation{Meaning: meaning} }
	tests := []struct {
		name    string
		ops     [2]SurfacePresentation
		queries [2]SurfacePresentation
		want    string
	}{
		{name: "none"},
		{name: "distinct", ops: [2]SurfacePresentation{p("alpha.one"), p("alpha.two")}, queries: [2]SurfacePresentation{p("alpha.one"), p("alpha.two")}},
		{name: "bad token", ops: [2]SurfacePresentation{p("Bad"), {}}, want: "invalid or duplicate published operation"},
		{name: "duplicate operations", ops: [2]SurfacePresentation{p("alpha.one"), p("alpha.one")}, want: ErrMeaningDuplicate},
		{name: "duplicate queries", queries: [2]SurfacePresentation{p("alpha.one"), p("alpha.one")}, want: ErrMeaningDuplicate},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := catalog(tt.ops, tt.queries).Validate()
			if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Fatalf("err=%v, want %q", err, tt.want)
			}
		})
	}
}

func TestMeaningKeysAreOmittedWhenAbsent(t *testing.T) {
	raw, err := json.Marshal(SurfacePresentation{Title: "T"})
	if err != nil || string(raw) != `{"title":"T"}` {
		t.Fatalf("got %s, %v", raw, err)
	}
	var old SurfacePresentation
	if err = json.Unmarshal([]byte(`{"title":"T","layout":"form"}`), &old); err != nil || old.Meaning != "" || old.ValueMeanings != nil {
		t.Fatalf("old manifest: %+v %v", old, err)
	}
	raw, err = json.Marshal(SurfacePresentation{Meaning: "alpha.one", ValueMeanings: map[string]map[string]string{"dir": {"A": "alpha.a"}}})
	if err != nil || string(raw) != `{"meaning":"alpha.one","value_meanings":{"dir":{"A":"alpha.a"}}}` {
		t.Fatalf("got %s, %v", raw, err)
	}
}
