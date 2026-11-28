package sqlstore

import (
	"context"
	"fmt"
	"time"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/db"
)

// NextDue reports the earliest deadline of a tenant's pending request that has
// not passed yet, using the database clock as ExpireDue does. It reports false
// when no such request is pending.
func (s *Store) NextDue(ctx context.Context, tenant contract.TenantID) (time.Time, bool, error) {
	if _, err := contract.ParseTenantID(string(tenant)); err != nil {
		return time.Time{}, false, err
	}
	query := `SELECT MIN(due_at) FROM _kora_request WHERE tenant_id = ? AND status = ? AND due_at IS NOT NULL AND due_at > ` + s.dialect.NowTimestamp()
	var raw any
	if err := s.database.QueryRowContext(ctx, db.Rebind(s.dialect, query), string(tenant), string(contract.RequestPending)).Scan(&raw); err != nil {
		return time.Time{}, false, fmt.Errorf("load next due request: %w", err)
	}
	if raw == nil {
		return time.Time{}, false, nil
	}
	var stamp db.Timestamp
	if err := stamp.Scan(raw); err != nil {
		return time.Time{}, false, fmt.Errorf("parse next due request: %w", err)
	}
	return stamp.Time, true, nil
}
