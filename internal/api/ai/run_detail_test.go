package ai

import (
	"reflect"
	"strings"
	"testing"
)

func TestRunSources(t *testing.T) {
	for _, tc := range []struct {
		name  string
		steps []RunStep
		want  []RunSource
	}{
		{
			name:  "no steps",
			steps: nil,
			want:  []RunSource{},
		},
		{
			name: "read steps name their record type and name, distinct",
			steps: []RunStep{
				{ToolName: toolFindRecords, InputJSON: `{"record_type":"Item"}`},
				{ToolName: toolFindRecords, InputJSON: `{"record_type":"Item"}`},
				{ToolName: toolGetRecord, InputJSON: `{"record_type":"Customer","name":"CUST-1"}`},
			},
			want: []RunSource{
				{Tool: toolFindRecords, Doctype: "Item"},
				{Tool: toolGetRecord, Doctype: "Customer", Name: "CUST-1"},
			},
		},
		{
			name: "writes are not sources",
			steps: []RunStep{
				{ToolName: toolCreateRecord, InputJSON: `{"record_type":"Item"}`},
				{ToolName: "", InputJSON: `{"record_type":"Item"}`},
			},
			want: []RunSource{},
		},
		{
			name:  "input that is not an object names no record",
			steps: []RunStep{{ToolName: toolGetRecord, InputJSON: `not json`}},
			want:  []RunSource{{Tool: toolGetRecord}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := runSources(tc.steps); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("runSources = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestRunToolReadOnly(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{
		{toolFindRecords, true},
		{toolGetRecord, true},
		{toolDescribeRecord, true},
		{"customer_list", true},
		{"item_get", true},
		{toolCreateRecord, false},
		{toolUpdateRecord, false},
		{"item_delete", false},
		{"", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := runTool(tc.name).readOnly(); got != tc.want {
				t.Fatalf("runTool(%q).readOnly() = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestRunListSummary(t *testing.T) {
	long := strings.Repeat("é", 200)
	for _, tc := range []struct {
		name string
		rec  RunRecord
		want string
	}{
		{name: "summary is used", rec: RunRecord{Summary: "sold 3 bags", InputMessage: "sales?"}, want: "sold 3 bags"},
		{name: "falls back to the question", rec: RunRecord{InputMessage: "sales?"}, want: "sales?"},
		{name: "one line", rec: RunRecord{Summary: "first\n\n  second\tthird"}, want: "first second third"},
		{name: "cut to 160 characters", rec: RunRecord{Summary: long}, want: strings.Repeat("é", 160)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := RunListSummary(tc.rec); got != tc.want {
				t.Fatalf("RunListSummary = %q, want %q", got, tc.want)
			}
		})
	}
}
