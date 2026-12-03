package doctype

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestSnapshotReferencesRejectInvalidFacts checks that activation rejects a fact model whose columns
// the fact tables cannot hold, and names status_field for a status dimension.
func TestSnapshotReferencesRejectInvalidFacts(t *testing.T) {
	record := func(f *FactModel) *DocType {
		return &DocType{Name: "Order", Fields: []Field{
			{Fieldname: "posting_date", Fieldtype: "Date"}, {Fieldname: "total", Fieldtype: "Currency"},
			{Fieldname: "status", Fieldtype: "Select", Options: "Open\nClosed"}, {Fieldname: "region", Fieldtype: "Data"},
		}, Facts: f}
	}
	measures := []FactMeasure{{Field: "total"}}
	tests := []struct {
		name  string
		facts *FactModel
		want  string // a substring of the first finding's message; "" means no finding
		bad   bool   // CheckColumns fails
	}{
		{"status dimension", &FactModel{Time: "posting_date", Measures: measures, Dimensions: []FactDimension{{Field: "status"}}}, "set status_field", true},
		{"reserved measure name", &FactModel{Time: "posting_date", Measures: []FactMeasure{{Field: "total", Name: "row_count"}}}, "reserved", true},
		{"duplicate column", &FactModel{Time: "posting_date", Measures: measures, Dimensions: []FactDimension{{Field: "region"}, {Field: "region"}}}, "more than once", true},
		{"status field", &FactModel{Time: "posting_date", Measures: measures, StatusField: "status"}, "", false},
		{"generated model is not checked", &FactModel{Time: "posting_date", Measures: measures, Dimensions: []FactDimension{{Field: "status"}}, Generated: true}, "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			findings := factFindings([]*DocType{record(tc.facts)}, func(string) *DocType { return nil })
			switch {
			case tc.want == "" && len(findings) > 0:
				t.Fatalf("findings = %+v, want none", findings)
			case tc.want != "" && (len(findings) == 0 || !strings.Contains(findings[0].Message, tc.want)):
				t.Fatalf("findings = %+v, want a message with %q", findings, tc.want)
			}
			if err := tc.facts.CheckColumns(); (err != nil) != tc.bad {
				t.Fatalf("CheckColumns = %v, want an error: %v", err, tc.bad)
			}
			snapshot := &ConfigSnapshot{DocTypes: []*DocType{record(tc.facts)}}
			if got := ValidateSnapshotReferences(snapshot, nil); (len(got) > 0) != (tc.want != "") {
				t.Fatalf("ValidateSnapshotReferences = %+v", got)
			}
		})
	}
}

// TestConfigPackFactsPassActivation checks every config pack's fact models pass the activation check.
func TestConfigPackFactsPassActivation(t *testing.T) {
	dirs, err := filepath.Glob(filepath.Join("..", "..", "config", "*", "doctypes"))
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	more, _ := filepath.Glob(filepath.Join("..", "..", "config", "*", "*", "doctypes"))
	for _, dir := range append(dirs, more...) {
		pack := filepath.Dir(dir)
		doctypes, err := ParseConfigTree(pack)
		if err != nil {
			t.Fatalf("%s: %v", pack, err)
		}
		byName := map[string]*DocType{}
		for _, dt := range doctypes {
			byName[dt.Name] = dt
			if dt.Facts != nil {
				checked++
			}
		}
		for _, finding := range factFindings(doctypes, func(name string) *DocType { return byName[name] }) {
			t.Errorf("%s: %s: %s", pack, finding.Path, finding.Message)
		}
	}
	if checked == 0 {
		t.Fatal("no config pack declares a fact model")
	}
}
