//go:build integration

package facts

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/disposabledb"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/eventstream"
)

// TestReservedDimensionLeavesFactTablesInPlace syncs a valid model and stores a fact, then syncs a revision
// that drops a measure and declares a dimension named like a fixed column. The sync must skip that model without DDL, keeping
// its tables and rows, and the builder must refuse its events with a clear error.
func TestReservedDimensionLeavesFactTablesInPlace(t *testing.T) {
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
			syncWith := func(dt *doctype.DocType) error {
				reg := doctype.NewRegistry()
				reg.Register(dt)
				return (&ModelSync{DB: database.DB, Dialect: dialect, Registry: reg, Owner: "worker-1"}).Sync(ctx)
			}
			mustSync(t, syncWith(saleFacts()))
			valid := doctype.NewRegistry()
			valid.Register(saleFacts())
			tx, err := database.DB.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err = (&Builder{DB: database.DB, Dialect: dialect, Registry: valid}).Consume(ctx, tx, saleEvent(1, eventstream.EventInsert, sale("2026-11-18", line("L1", "I1", "5")), nil)); err != nil {
				t.Fatal(err)
			}
			if err = tx.Commit(); err != nil {
				t.Fatal(err)
			}

			bad := saleFacts()
			bad.Facts.Dimensions = append(bad.Facts.Dimensions, doctype.FactDimension{Field: "status"})
			// Dropping a measure makes the revision recreate the tables, the path that used to drop them.
			bad.Facts.Measures = bad.Facts.Measures[:1]
			mustSync(t, syncWith(bad))
			for _, table := range []string{factHeader, factLine} {
				if n := countRows(t, database.DB, dialect, "SELECT COUNT(*) FROM "+dialect.QuoteIdent(table)+" WHERE record_id = ?", "SAL-1"); n != 1 {
					t.Fatalf("%s rows after the skipped sync = %d, want 1", table, n)
				}
			}

			reg := doctype.NewRegistry()
			reg.Register(bad)
			tx, err = database.DB.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			err = (&Builder{DB: database.DB, Dialect: dialect, Registry: reg}).Consume(ctx, tx, saleEvent(2, eventstream.EventInsert, sale("2026-11-18"), nil))
			if err == nil || !strings.Contains(err.Error(), "status_field") {
				t.Fatalf("consume with a reserved dimension = %v, want an error naming status_field", err)
			}
		})
	}
}
