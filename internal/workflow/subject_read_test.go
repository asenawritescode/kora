package workflow

import (
	"errors"
	"testing"

	"github.com/asenawritescode/kora/contract"
)

func TestSubjectReadAllowsOnlyTheSubjectRecord(t *testing.T) {
	subject := contract.SubjectRef{Kind: "Task", ID: "TASK-1", Revision: "2"}
	for _, tc := range []struct {
		name      string
		subject   contract.SubjectRef
		table, id string
		allowed   bool
	}{
		{"own subject", subject, "Task", "TASK-1", true},
		{"other record of the table", subject, "Task", "TASK-2", false},
		{"same id in another table", subject, "Invoice", "TASK-1", false},
		{"empty request", subject, "", "", false},
		{"no subject", contract.SubjectRef{}, "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := NewSubjectRead(tc.subject).Authorize(tc.table, tc.id)
			if tc.allowed != (err == nil) {
				t.Fatalf("Authorize(%q, %q) = %v, want allowed=%t", tc.table, tc.id, err, tc.allowed)
			}
			var typed *contract.Error
			if err != nil && (!errors.As(err, &typed) || typed.Type != contract.CodePermissionDenied) {
				t.Fatalf("denial = %v, want permission denied", err)
			}
		})
	}
}
