package doctype

import (
	"encoding/json"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const meaningsYAML = `name: Ticket
module: Desk
status_field: %STATUS%
total_field: %TOTAL%
fields:
  - fieldname: state
    fieldtype: Select
    options: "Open\nWorking\nClosed"
    option_meanings:
%MEANINGS%
  - fieldname: amount
    fieldtype: Currency
  - fieldname: code
    fieldtype: Data
`

func meaningsDoc(status, total, meanings string) []byte {
	r := strings.NewReplacer("%STATUS%", status, "%TOTAL%", total, "%MEANINGS%", meanings)
	return []byte(r.Replace(meaningsYAML))
}

func TestDeclaredMeaningsValidation(t *testing.T) {
	tests := []struct {
		name, status, total, meanings, wantErr string
	}{
		{"valid", "state", "amount", "      Open: start\n      Closed: done", ""},
		{"partial mapping", "state", "amount", "      Working: active", ""},
		{"unknown status field", "phase", "amount", "      Open: start", `status_field "phase" is not a field of this table`},
		{"status not select", "code", "amount", "      Open: start", `status_field "code" must be a Select field, not Data`},
		{"unknown total field", "state", "sum", "      Open: start", `total_field "sum" is not a field of this table`},
		{"total not numeric", "state", "code", "      Open: start", `total_field "code" must be a Currency or Float field, not Data`},
		{"meaning outside enum", "state", "amount", "      Open: begun", `"Open" means "begun"`},
		{"unknown option has line", "state", "amount", "      Open: start\n      Clsed: done", `line 11: unknown key "Clsed" in doctype (did you mean "Closed"?)`},
		{"meanings off the status field", "\"\"", "amount", "      Open: start", "option_meanings is only valid on the table's status_field"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dt, err := ParseYAML(meaningsDoc(tt.status, tt.total, tt.meanings), "ticket.yaml")
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if dt.StatusField != "state" || dt.TotalField != "amount" || len(dt.GetField("state").OptionMeanings) == 0 {
					t.Fatalf("declared keys not parsed: %+v", dt)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestValidateYAMLReportsUnknownOptionWithLine(t *testing.T) {
	syntax, _, err := ValidateYAML(meaningsDoc("state", "amount", "      Clsed: done"))
	if err != nil || len(syntax) != 1 {
		t.Fatalf("syntax = %+v, err = %v", syntax, err)
	}
	if got := syntax[0]; got.Line != 10 || got.Key != "Clsed" || got.Detail != `did you mean "Closed"?` {
		t.Fatalf("syntax error = %+v", got)
	}
}

func TestDeclaredMeaningsRoundTripAndStaySafe(t *testing.T) {
	dt, err := ParseYAML(meaningsDoc("state", "amount", "      Open: start\n      Closed: done"), "ticket.yaml")
	if err != nil {
		t.Fatal(err)
	}
	restored, err := FromSExpr(ToSExpr(&ConfigSnapshot{DocTypes: []*DocType{dt}}))
	if err != nil {
		t.Fatal(err)
	}
	back := restored.DocTypes[0]
	if back.StatusField != "state" || back.TotalField != "amount" || back.GetField("state").OptionMeanings["Closed"] != MeaningDone {
		t.Fatalf("s-expression round trip lost meanings: %+v", back)
	}
	exported, err := yaml.Marshal(dt)
	if err != nil || !strings.Contains(string(exported), "status_field: state") || !strings.Contains(string(exported), "Closed: done") {
		t.Fatalf("YAML export = %s, %v", exported, err)
	}
	wire, err := json.Marshal(dt) // what the doctype API serves the Tables editor
	if err != nil || !strings.Contains(string(wire), `"status_field":"state","total_field":"amount"`) || !strings.Contains(string(wire), `"option_meanings":{"Closed":"done","Open":"start"}`) {
		t.Fatalf("doctype JSON = %s, %v", wire, err)
	}
	bare, err := ParseYAML(meaningsDoc(`""`, `""`, "      {}"), "ticket.yaml")
	if err != nil {
		t.Fatal(err)
	}
	diff := DiffConfigs([]*DocType{bare}, []*DocType{dt})
	if impact := AnalyzeImpactFromChanges(ConvertConfigChanges(diff.Changes, nil, &ConfigSnapshot{DocTypes: []*DocType{dt}})); impact.Tier != TierSafe {
		t.Fatalf("declaring meanings is %s, want safe", impact.Tier)
	}
}
