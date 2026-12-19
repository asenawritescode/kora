// Package engineadapter wires the Service Request application policy into the
// domain-neutral Engine tenant assembly.
package engineadapter

import (
	"database/sql"

	"github.com/asenawritescode/kora/internal/application/process"
	"github.com/asenawritescode/kora/internal/application/servicerequest"
	servicerequestsql "github.com/asenawritescode/kora/internal/application/servicerequest/sqlstore"
	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/engine"
	"github.com/asenawritescode/kora/internal/policy"
	"github.com/asenawritescode/kora/internal/requests"
	workflowstore "github.com/asenawritescode/kora/internal/workflow/sqlstore"
)

// Configure registers Service Request's governed approval and role-assignment
// policies while preserving any previously registered domain policy.
func Configure(config *engine.Config) {
	if config == nil {
		return
	}
	previous := config.RequestAuthorizer
	config.RequestAuthorizer = func(database *sql.DB, dialect db.Dialect, registry *doctype.Registry, direct requests.Authorizer) (requests.Authorizer, error) {
		var base requests.Authorizer = direct
		if previous != nil {
			var err error
			base, err = previous(database, dialect, registry, direct)
			if err != nil {
				return nil, err
			}
		}
		store, err := servicerequestsql.New(database, dialect)
		if err != nil {
			return nil, err
		}
		policies, err := workflowstore.NewDefinitionStore(database, dialect)
		if err != nil {
			return nil, err
		}
		return servicerequest.NewRequestAuthorizer(base, store, registry, policies)
	}
	if config.WorkflowApprovals == nil {
		config.WorkflowApprovals = make(map[string]process.WorkflowApproval)
	}
	config.WorkflowApprovals[servicerequest.ApprovalPolicyID] = process.WorkflowApproval{SubjectKind: servicerequest.ServiceRequest, Action: servicerequest.ApprovalAction, RejectAction: servicerequest.RejectAction}
	if config.Workflow != nil {
		config.Workflow.ServiceGrants = append(config.Workflow.ServiceGrants,
			policy.Grant{Resource: servicerequest.ServiceRequest, Operation: "read"},
			policy.Grant{Resource: servicerequest.WorkflowApprovalSubmitGrant, Operation: "submit"},
			policy.Grant{Resource: servicerequest.WorkflowAssignmentSubmitGrant, Operation: "submit"},
		)
	}
}
