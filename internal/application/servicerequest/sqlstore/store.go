// Package sqlstore implements tenant-backed membership and subject reads for
// the Service Request approval policy. It makes no authorization decisions.
package sqlstore

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/application/servicerequest"
	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/orm"
	requestsql "github.com/asenawritescode/kora/internal/requests/sqlstore"
)

type Store struct {
	database *sql.DB
	dialect  db.Dialect
	members  *requestsql.DirectTaskAuthorizer
}

func New(database *sql.DB, dialect db.Dialect) (*Store, error) {
	if database == nil || dialect == nil {
		return nil, fmt.Errorf("Service Request approval store requires database and dialect")
	}
	members, err := requestsql.NewDirectTaskAuthorizer(database, dialect)
	if err != nil {
		return nil, err
	}
	return &Store{database: database, dialect: dialect, members: members}, nil
}

var _ servicerequest.ApprovalStore = (*Store)(nil)

func (s *Store) AuthorizationRevisions(ctx context.Context) (contract.Revision, contract.Revision, error) {
	if ctx == nil {
		return "", "", contract.NewError(contract.CodeValidationFailed, "Service Request revisions require a context")
	}
	var policyRevision, membershipRevision int64
	if err := s.database.QueryRowContext(ctx, db.Rebind(s.dialect, `SELECT policy_revision, membership_revision FROM _kora_auth_revision WHERE id = 1`)).Scan(&policyRevision, &membershipRevision); err != nil {
		return "", "", fmt.Errorf("read Service Request authorization revisions: %w", err)
	}
	if policyRevision < 1 || membershipRevision < 1 {
		return "", "", contract.NewError(contract.CodeInternal, "tenant authorization revision is invalid")
	}
	return contract.Revision(fmt.Sprint(policyRevision)), contract.Revision(fmt.Sprint(membershipRevision)), nil
}

func (s *Store) UserRoles(ctx context.Context, site string, principal contract.PrincipalID) ([]string, bool, error) {
	if ctx == nil || strings.TrimSpace(site) == "" || principal == "" {
		return nil, false, contract.NewError(contract.CodeValidationFailed, "Service Request membership lookup is invalid")
	}
	var enabled bool
	var raw string
	err := s.database.QueryRowContext(ctx, db.Rebind(s.dialect, `SELECT enabled, COALESCE(roles, '') FROM _kora_user WHERE site = ? AND name = ?`), site, string(principal)).Scan(&enabled, &raw)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read current Service Request membership: %w", err)
	}
	roles := make([]string, 0)
	for _, role := range strings.Split(raw, ",") {
		if role = strings.TrimSpace(role); role != "" {
			roles = append(roles, role)
		}
	}
	return roles, enabled, nil
}

func (s *Store) UsersWithRoles(ctx context.Context, site string, roles []string, limit int) ([]servicerequest.UserRoles, error) {
	users, err := s.members.UsersWithRoles(ctx, site, roles, limit)
	if err != nil {
		return nil, err
	}
	result := make([]servicerequest.UserRoles, len(users))
	for i, user := range users {
		result[i] = servicerequest.UserRoles{Principal: user.Principal, Roles: user.Roles}
	}
	return result, nil
}

func (s *Store) Subject(ctx context.Context, registry *doctype.Registry, reference contract.SubjectRef) (*doctype.Document, string, error) {
	if ctx == nil || registry == nil || reference.Kind != servicerequest.ServiceRequest || reference.ID == "" {
		return nil, "", contract.NewError(contract.CodeValidationFailed, "Service Request subject lookup is invalid")
	}
	dt := registry.Get(reference.Kind)
	if dt == nil || dt.Name != servicerequest.ServiceRequest {
		return nil, "", contract.NewError(contract.CodeNotFound, "Service Request subject is unavailable")
	}
	tx := &orm.TxManager{DB: s.database, Registry: registry, Dialect: s.dialect, Context: ctx}
	document, err := tx.GetDoc(dt, reference.ID, "")
	if err != nil {
		return nil, "", contract.NewError(contract.CodeNotFound, "Service Request subject is unavailable")
	}
	query := `SELECT ` + s.dialect.QuoteIdent("owner") + ` FROM ` + s.dialect.QuoteIdent(dt.RawTableName()) + ` WHERE ` + s.dialect.QuoteIdent("name") + ` = ?`
	var owner string
	if err := s.database.QueryRowContext(ctx, db.Rebind(s.dialect, query), reference.ID).Scan(&owner); err != nil {
		return nil, "", fmt.Errorf("read Service Request owner: %w", err)
	}
	return document, owner, nil
}
