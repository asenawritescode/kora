//go:build integration

package facts

import (
	"context"
	"os"
	"testing"

	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/disposabledb"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/eventstream"
)

// TestBuilderMarksLineTableOnOlderTables starts from fact tables created before the line_table column, then
// consumes a sale with lines in two tables: the column is added, primary lines leave it empty, and the
// second table's lines name their table.
func TestBuilderMarksLineTableOnOlderTables(t *testing.T) {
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
			dt := paymentSaleFacts()
			for _, stmt := range DDL(dialect, dt) {
				exec(t, database.DB, dialect, stmt)
			}
			for _, table := range []string{factHeader, factLine} {
				exec(t, database.DB, dialect, "ALTER TABLE "+dialect.QuoteIdent(table)+" DROP COLUMN "+dialect.QuoteIdent(doctype.LineTableColumn))
			}
			reg := doctype.NewRegistry()
			reg.Register(dt)
			data := sale("2026-11-18", line("L1", "I1", "5"))
			data["payments"] = []any{map[string]any{"name": "PAY-1", "method": "Cash", "amount": "5"}}
			tx, err := database.DB.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err = (&Builder{DB: database.DB, Dialect: dialect, Registry: reg}).Consume(ctx, tx, saleEvent(1, eventstream.EventInsert, data, nil)); err != nil {
				_ = tx.Rollback()
				t.Fatalf("consume: %v", err)
			}
			if err = tx.Commit(); err != nil {
				t.Fatal(err)
			}
			for id, want := range map[string]string{"L1": "", "PAY-1": "payments"} {
				if n := countRows(t, database.DB, dialect, "SELECT COUNT(*) FROM "+dialect.QuoteIdent(factLine)+" WHERE line_id = ? AND line_table = ?", id, want); n != 1 {
					t.Fatalf("line %s with line_table %q: %d rows, want 1", id, want, n)
				}
			}
		})
	}
}
