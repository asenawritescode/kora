package orm

import (
	"errors"

	"github.com/asenawritescode/kora/internal/tenantcurrency"
)

// SiteCurrency returns the tenant shop currency, read through this TxManager's
// connection: its owner transaction when one is bound, otherwise the database.
func (tx *TxManager) SiteCurrency() (string, error) {
	var q tenantcurrency.Querier
	switch {
	case tx.Transaction != nil:
		q = tx.Transaction
	case tx.DB != nil:
		q = tx.DB
	default:
		return "", errors.New("no database connection to read the shop currency")
	}
	return tenantcurrency.Load(tx.queryContext(), q, tx.Dialect, tx.SiteName)
}
