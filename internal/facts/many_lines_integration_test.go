//go:build integration

package facts

import (
	"context"
	"os"
	"testing"

	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/disposabledb"
	"github.com/asenawritescode/kora/internal/doctype"
)

// paymentSaleFacts is the Sale fact model with a second line table: payments, summed as paid and
// grouped by method.
func paymentSaleFacts() *doctype.DocType {
	dt := saleFacts()
	dt.Fields = append(dt.Fields, doctype.Field{Fieldname: "payments", Fieldtype: "Table", Options: "Sale Payment"})
	dt.Facts.Measures = append(dt.Facts.Measures, doctype.FactMeasure{Field: "payments.amount", Name: "paid"})
	dt.Facts.Dimensions = append(dt.Facts.Dimensions, doctype.FactDimension{Field: "payments.method"})
	return dt
}

// TestRebuildReadsEveryLineTable rebuilds a model whose measures come from two child tables and checks
// that each table's lines land in the line fact table and in the day's summary.
func TestRebuildReadsEveryLineTable(t *testing.T) {
	tests := []struct {
		driver, envVar string
	}{
		{"mysql", "KORA_FACTS_DISPOSABLE_MYSQL_DSN"},
		{"postgres", "KORA_FACTS_DISPOSABLE_POSTGRES_DSN"},
	}
	for _, tc := range tests {
		t.Run(tc.driver, func(t *testing.T) {
			dsn := os.Getenv(tc.envVar)
			if dsn == "" {
				t.Skipf("set %s to run", tc.envVar)
			}
			database := disposabledb.Open(t, tc.driver, dsn)
			dialect := db.Resolve(tc.driver)
			ctx := context.Background()
			seedRebuildSource(t, database.DB, dialect)
			payments := dialect.QuoteIdent("tabSale__payments")
			exec(t, database.DB, dialect, "CREATE TABLE "+payments+" (name VARCHAR(140) NOT NULL PRIMARY KEY, parent VARCHAR(140) NOT NULL, parentfield VARCHAR(140) NOT NULL, method VARCHAR(140) NOT NULL, amount DECIMAL(21,9) NOT NULL)")
			exec(t, database.DB, dialect, "INSERT INTO "+payments+" (name, parent, parentfield, method, amount) VALUES ('PAY-1', 'SAL-00001', 'payments', 'Cash', 1.25), ('PAY-2', 'SAL-00001', 'payments', 'Card', 0.25), ('PAY-3', 'SAL-00002', 'payments', 'Cash', 2.50)")
			reg := doctype.NewRegistry()
			reg.Register(paymentSaleFacts())
			store := &JobStore{DB: database.DB, Dialect: dialect}
			if _, err := store.Enqueue(ctx, "Sale", Window{}); err != nil {
				t.Fatal(err)
			}
			claimed, err := store.Claim(ctx, "Sale", "worker-a")
			if err != nil || claimed == nil {
				t.Fatalf("claim = %+v, %v", claimed, err)
			}
			if err = (&Rebuilder{DB: database.DB, Dialect: dialect, Registry: reg, Site: "test", Store: store}).Run(ctx, claimed); err != nil {
				t.Fatalf("rebuild: %v", err)
			}
			line := dialect.QuoteIdent(factLine)
			if n := countRows(t, database.DB, dialect, "SELECT COUNT(*) FROM "+line+" WHERE deleted = ?", false); n != rebuildSales+3 {
				t.Fatalf("live line rows = %d, want %d item lines and 3 payments", n, rebuildSales)
			}
			if n := countRows(t, database.DB, dialect, "SELECT COUNT(*) FROM "+line+" WHERE line_id = 'PAY-1' AND method = 'Cash' AND paid = 1.25 AND line_amount = 0 AND item = ''"); n != 1 {
				t.Fatalf("payment line PAY-1 rows = %d, want 1 with only its own columns", n)
			}

			refresher := &Refresher{DB: database.DB, Dialect: dialect, Registry: reg, Admission: openLane{}, Owner: "test-refresher"}
			for {
				n, err := refresher.RefreshDue(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if n == 0 {
					break
				}
			}
			summary := dialect.QuoteIdent("_kora_fact_summary_sale")
			if n := countRows(t, database.DB, dialect, "SELECT COUNT(*) FROM "+summary+" WHERE grain = 'method' AND grain_value = 'Cash' AND paid = 3.75"); n != 1 {
				t.Fatalf("summary rows for Cash payments of 3.75 = %d, want 1", n)
			}
			if n := countRows(t, database.DB, dialect, "SELECT COUNT(*) FROM "+summary+" WHERE grain = '' AND paid = 4 AND row_count = ?", rebuildSales); n != 1 {
				t.Fatalf("day total with paid 4 over %d records = %d rows, want 1", rebuildSales, n)
			}
		})
	}
}
