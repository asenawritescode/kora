package workflow

import "github.com/asenawritescode/kora/contract"

// SubjectRead is a workflow instance's permission to read exactly its own
// subject record: the table and record id that started it. It is not a table
// grant and carries none of the starter's permissions, so any other record,
// in the same table or another, is denied.
type SubjectRead struct {
	subject contract.SubjectRef
}

// NewSubjectRead returns the read permission of a workflow whose subject is
// subject.
func NewSubjectRead(subject contract.SubjectRef) SubjectRead {
	return SubjectRead{subject: subject}
}

// Authorize allows a read of record id in table only when it is the subject.
func (r SubjectRead) Authorize(table, id string) error {
	if r.subject.Kind == "" || r.subject.ID == "" || table != r.subject.Kind || id != r.subject.ID {
		return contract.NewError(contract.CodePermissionDenied, "a workflow may read only its own subject record")
	}
	return nil
}
