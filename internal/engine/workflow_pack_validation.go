package engine

import (
	"encoding/json"
	"fmt"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/workflow"
)

type workflowPackSchemas struct {
	base workflow.PayloadSchemaRegistry
}

// WorkflowPackCandidateValidator adds host-owned approval policy lookup to
// the workflow and payload checks used by the offline config-pack importer.
// Approval policy IDs remain tied to the candidate's trigger table.
type WorkflowPackCandidateValidator struct {
	candidate       *workflow.CandidateDefinitionValidator
	policiesByTable map[string]map[string]struct{}
}

func (v *WorkflowPackCandidateValidator) ValidateCandidateWithRecordSchemas(definition contract.WorkflowDefinition, recordSchemas workflow.RecordTriggerSchemaRegistry) contract.ValidationResult {
	if v == nil || v.candidate == nil {
		return contract.ValidationResult{Valid: false, Issues: []contract.ValidationIssue{{Path: "$", Code: "validator_unavailable", Detail: "workflow pack validation is unavailable"}}}
	}
	result := v.candidate.ValidateCandidateWithRecordSchemas(definition, recordSchemas)
	if definition.Trigger != nil {
		available := v.policiesByTable[definition.Trigger.Table]
		for index, step := range definition.Steps {
			policyID := ""
			if step.Human != nil {
				policyID = step.Human.Request.PolicyID
			}
			if policyID == "" {
				continue
			}
			if _, found := available[policyID]; !found {
				result.Issues = append(result.Issues, contract.ValidationIssue{
					Path: fmt.Sprintf("steps[%d].human.request.policy_id", index), Code: "unsupported_approval_policy",
					Detail: "approval policy is not enabled for the selected table",
				})
			}
		}
	}
	result.Valid = len(result.Issues) == 0
	return result
}

func (s workflowPackSchemas) Registered(ref contract.SchemaRef) bool {
	return builtinWorkflowSchema(ref) || s.base != nil && s.base.Registered(ref)
}

func (s workflowPackSchemas) Validate(ref contract.SchemaRef, data json.RawMessage) error {
	if builtinWorkflowSchema(ref) {
		return validateBuiltinWorkflowSchema(ref, data)
	}
	if s.base == nil {
		return fmt.Errorf("workflow schema %s@%d is not registered", ref.ID, ref.Version)
	}
	return s.base.Validate(ref, data)
}

// NewWorkflowPackCandidateValidator validates pack definitions against
// host-owned action and approval registrations. Provider capability
// registrations are tenant-bound and omitted: those require live lease and
// business-scope checks in the assembled tenant runtime.
func NewWorkflowPackCandidateValidator(config *Config) (*WorkflowPackCandidateValidator, error) {
	if config == nil || config.Workflow == nil || config.Workflow.Waits == nil {
		return nil, fmt.Errorf("workflow pack validation requires the host workflow configuration and wait registry")
	}
	workflowConfig := config.Workflow
	registrations := []workflow.ActionRegistration{
		statusWorkflowRegistration(),
		notificationWorkflowRegistration(nil, nil, nil, nil, nil),
	}
	for _, registration := range workflowConfig.Registrations {
		if registration.Capability != nil || registration.ProviderID != "" || registration.BindingRevision != 0 || registration.CallerModuleID != "" || registration.PinnedDispatcher != nil || registration.CapabilityLease != nil || registration.LocalCapabilityLease != nil {
			continue
		}
		registrations = append(registrations, registration)
	}
	catalog, err := workflow.NewActionDefinitionCatalog(registrations)
	if err != nil {
		return nil, fmt.Errorf("build workflow action metadata for config import: %w", err)
	}
	validator, err := workflow.NewCandidateDefinitionValidator(catalog, workflowPackSchemas{base: workflowConfig.Schemas}, workflowConfig.Waits)
	if err != nil {
		return nil, fmt.Errorf("build workflow candidate validator for config import: %w", err)
	}
	policiesByTable := make(map[string]map[string]struct{})
	for policyID, approval := range config.WorkflowApprovals {
		if approval.SubjectKind == "" {
			continue
		}
		if policiesByTable[approval.SubjectKind] == nil {
			policiesByTable[approval.SubjectKind] = make(map[string]struct{})
		}
		policiesByTable[approval.SubjectKind][policyID] = struct{}{}
	}
	return &WorkflowPackCandidateValidator{candidate: validator, policiesByTable: policiesByTable}, nil
}
