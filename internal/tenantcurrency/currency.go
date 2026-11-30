// Package tenantcurrency reads the shop currency a tenant stores in _kora_site_setting.
package tenantcurrency

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/asenawritescode/kora/internal/db"
)

// Key is the _kora_site_setting key that holds the shop currency.
const Key = "currency"

// Default is the shop currency when the tenant stores none.
const Default = "KES"

// Supported maps each allowed tenant currency to its ISO 4217 minor units
// (decimal places). Currency affects financial display across a tenant, so
// arbitrary values must not reach the UI.
var Supported = map[string]int{
	"AUD": 2, "CAD": 2, "CHF": 2, "CNY": 2, "EUR": 2, "GBP": 2,
	"GHS": 2, "INR": 2, "JPY": 0, "KES": 2, "NGN": 2, "RWF": 0,
	"TZS": 2, "UGX": 0, "USD": 2, "ZAR": 2,
}

// Querier reads one row. *sql.DB and *sql.Tx both satisfy it.
type Querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Load returns the site's stored shop currency, or Default when none is stored
// or the stored value is empty.
func Load(ctx context.Context, q Querier, dialect db.QueryDialect, site string) (string, error) {
	var stored string
	err := q.QueryRowContext(ctx, db.Rebind(dialect, "SELECT setting_value FROM _kora_site_setting WHERE site = ? AND setting_key = ?"), site, Key).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && stored == "") {
		return Default, nil
	}
	if err != nil {
		return "", fmt.Errorf("read shop currency: %w", err)
	}
	return stored, nil
}
