package doctype

import (
	"testing"

	"github.com/asenawritescode/kora/contract"
)

func TestConfigDiffFull_NilDoctypesIsSafe(t *testing.T) {
	diff := &ConfigDiffFull{
		SectionChanges: []SectionChange{{Section: "views", Change: "modified", Name: "POS"}},
	}
	if got := diff.Summary(); got != "0 added, 0 removed, 0 changed (0 breaking), 1 section changes" {
		t.Fatalf("Summary() = %q", got)
	}
	if got := diff.BreakingChanges(); got != nil {
		t.Fatalf("BreakingChanges() = %#v, want nil", got)
	}
}

func TestDiffFullSnapshotsIncludesModifiedAccessSections(t *testing.T) {
	before := &ConfigSnapshot{
		Roles:       []*Role{{Name: "Shop Staff", WorkspaceAccess: true}},
		Permissions: []*Permission{{Doctype: "Stock Count", Role: "Shop Staff", Read: true, Create: true}},
	}
	after := &ConfigSnapshot{
		Roles:       []*Role{{Name: "Shop Staff", WorkspaceAccess: true, Description: "Prepares draft counts"}},
		Permissions: []*Permission{{Doctype: "Stock Count", Role: "Shop Staff", Read: true, Create: true, Write: true}},
	}

	diff := DiffFullSnapshots(before, after)
	if got, want := len(diff.SectionChanges), 2; got != want {
		t.Fatalf("section change count = %d, want %d: %#v", got, want, diff.SectionChanges)
	}
	want := []SectionChange{
		{Section: "permissions", Change: "modified", Name: "Stock Count|Shop Staff", Details: `Permission "Stock Count|Shop Staff" updated`},
		{Section: "roles", Change: "modified", Name: "Shop Staff", Details: `role "Shop Staff" updated`},
	}
	for i := range want {
		if diff.SectionChanges[i] != want[i] {
			t.Fatalf("section change[%d] = %#v, want %#v", i, diff.SectionChanges[i], want[i])
		}
	}
	if got, want := diff.Summary(), "0 added, 0 removed, 0 changed (0 breaking), 2 section changes"; got != want {
		t.Fatalf("Summary() = %q, want %q", got, want)
	}
}

func TestDiffFullSnapshotsIncludesWorkflowDefinitionChanges(t *testing.T) {
	before := &ConfigSnapshot{}
	after := &ConfigSnapshot{WorkflowDefinitions: []contract.WorkflowDefinition{{
		ID: "service-request-triage", Version: 1, Entry: "finish",
		Steps: []contract.StepDefinition{{ID: "finish", Kind: contract.StepEnd, End: &contract.EndSpec{Outcome: "closed"}}},
	}}}
	diff := DiffFullSnapshots(before, after)
	if len(diff.SectionChanges) != 1 || diff.SectionChanges[0] != (SectionChange{
		Section: "workflow_definitions", Change: "added", Name: "service-request-triage",
		Details: `Workflow definition "service-request-triage" added`,
	}) {
		t.Fatalf("workflow config change was not surfaced for review: %#v", diff.SectionChanges)
	}
	updated := *after
	updated.WorkflowDefinitions = append([]contract.WorkflowDefinition(nil), after.WorkflowDefinitions...)
	updated.WorkflowDefinitions[0].Version = 2
	updatedDiff := DiffFullSnapshots(after, &updated)
	if len(updatedDiff.SectionChanges) != 1 || updatedDiff.SectionChanges[0].Change != "modified" {
		t.Fatalf("workflow revision change was not surfaced: %#v", updatedDiff.SectionChanges)
	}
}
