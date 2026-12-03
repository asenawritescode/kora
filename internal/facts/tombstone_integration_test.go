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

// TestDeletesAndRebuildLeaveOnlySourceRecords deletes records with the orm's payload and with an empty
// one, leaves a record whose delete never arrived and a line the source dropped, then rebuilds the whole
// model: live fact rows and summaries must match the source exactly.
func TestDeletesAndRebuildLeaveOnlySourceRecords(t *testing.T) {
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
			reg := doctype.NewRegistry()
			reg.Register(saleFacts())
			seedRebuildSource(t, database.DB, dialect)
			builder := &Builder{DB: database.DB, Dialect: dialect, Registry: reg}
			consume := func(record string, seq int64, op eventstream.EventOp, data, old map[string]any) {
				t.Helper()
				tx, err := database.DB.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				if err = builder.Consume(ctx, tx, saleEventFor(record, seq, op, data, old)); err != nil {
					_ = tx.Rollback()
					t.Fatalf("%s %s: %v", op, record, err)
				}
				if err = tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			live := func(table, record string) int {
				return countRows(t, database.DB, dialect, "SELECT COUNT(*) FROM "+dialect.QuoteIdent(table)+" WHERE record_id = ? AND deleted = ?", record, false)
			}

			gone := sale("2026-11-05", line("G1", "I1", "10"), line("G2", "I2", "20"))
			for i, record := range []string{"GONE-1", "GONE-2", "GONE-3"} {
				consume(record, int64(10+i), eventstream.EventInsert, gone, nil)
			}
			// The orm sends the deleted record as data, with no old data.
			consume("GONE-1", 20, eventstream.EventDelete, gone, nil)
			// A delete whose payload carries nothing still tombstones what is stored.
			consume("GONE-2", 21, eventstream.EventDelete, nil, nil)
			for _, record := range []string{"GONE-1", "GONE-2"} {
				if h, l := live(factHeader, record), live(factLine, record); h != 0 || l != 0 {
					t.Fatalf("%s after delete: %d live headers, %d live lines; want none", record, h, l)
				}
			}
			// A line of a source record that the source no longer has.
			consume("SAL-00001", 22, eventstream.EventInsert, sale("2026-11-18", line("OLD-LINE", "I9", "99")), nil)

			store := &JobStore{DB: database.DB, Dialect: dialect}
			if _, err := store.Enqueue(ctx, "Sale", Window{}); err != nil {
				t.Fatal(err)
			}
			claimed, err := store.Claim(ctx, "Sale", "worker-a")
			if err != nil || claimed == nil {
				t.Fatalf("claim = %+v, %v", claimed, err)
			}
			rebuilder := &Rebuilder{DB: database.DB, Dialect: dialect, Registry: reg, Site: "test", Store: store}
			if err = rebuilder.Run(ctx, claimed); err != nil {
				t.Fatalf("rebuild: %v", err)
			}
			if h, l := live(factHeader, "GONE-3"), live(factLine, "GONE-3"); h != 0 || l != 0 {
				t.Fatalf("GONE-3 after rebuild: %d live headers, %d live lines; want none", h, l)
			}
			for table, want := range map[string]int{factHeader: rebuildSales, factLine: rebuildSales} {
				if n := countRows(t, database.DB, dialect, "SELECT COUNT(*) FROM "+dialect.QuoteIdent(table)+" WHERE deleted = ?", false); n != want {
					t.Fatalf("%s live rows = %d, want %d", table, n, want)
				}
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
			if n := countRows(t, database.DB, dialect, "SELECT COUNT(*) FROM "+summary+" WHERE business_date = ?", "2026-11-05"); n != 0 {
				t.Fatalf("summary rows for the deleted records' day = %d, want 0", n)
			}
			if n := countRows(t, database.DB, dialect, "SELECT COALESCE(SUM(row_count), 0) FROM "+summary+" WHERE grain = ''"); n != rebuildSales {
				t.Fatalf("summary row count = %d, want %d", n, rebuildSales)
			}
			if n := countRows(t, database.DB, dialect, "SELECT COUNT(*) FROM "+summary+" WHERE grain = 'item' AND grain_value = 'I9'"); n != 0 {
				t.Fatalf("summary keeps the dropped line's item: %d rows", n)
			}
		})
	}
}
