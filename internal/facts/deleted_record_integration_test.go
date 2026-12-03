//go:build integration

package facts

import (
	"context"
	"database/sql"
	"os"
	"testing"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/disposabledb"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/eventstream"
	"github.com/asenawritescode/kora/internal/outbox"
)

// TestDispatchSettlesSavesOfDeletedRecords delivers, through the outbox dispatcher, save events of
// records on the creation axis that were deleted before delivery. The payload does not carry the
// creation column, so those saves have no business date: each must settle with a receipt and no
// delivery failure, and the record's delete event must still tombstone what earlier events stored.
func TestDispatchSettlesSavesOfDeletedRecords(t *testing.T) {
	for _, tc := range []struct{ driver, envVar string }{
		{"mysql", "KORA_FACTS_DISPOSABLE_MYSQL_DSN"},
		{"postgres", "KORA_FACTS_DISPOSABLE_POSTGRES_DSN"},
	} {
		t.Run(tc.driver, func(t *testing.T) {
			dsn := os.Getenv(tc.envVar)
			if dsn == "" {
				t.Skipf("set %s to run", tc.envVar)
			}
			database := disposabledb.Open(t, tc.driver, dsn).DB
			dialect := db.Resolve(tc.driver)
			ctx := context.Background()
			tables := db.OutboxTablesMySQL()
			if tc.driver == "postgres" {
				tables = db.OutboxTablesPostgres()
			}
			sale := dialect.QuoteIdent("tabSale")
			tables = append(tables,
				"CREATE TABLE "+sale+" (name VARCHAR(140) NOT NULL PRIMARY KEY, owner VARCHAR(140) NOT NULL, creation TIMESTAMP NOT NULL)",
				"CREATE TABLE _kora_site_setting (site VARCHAR(140) NOT NULL, setting_key VARCHAR(140) NOT NULL, setting_value VARCHAR(140) NOT NULL, PRIMARY KEY (site, setting_key))")
			for _, stmt := range tables {
				exec(t, database, dialect, stmt)
			}
			model := saleFacts()
			model.Facts.Time = "creation"
			reg := doctype.NewRegistry()
			reg.Register(model)
			builder := &Builder{DB: database, Dialect: dialect, Registry: reg}
			dispatcher := outbox.NewDispatcher(database, dialect)
			if err := dispatcher.RegisterTransactionalForTypes(ConsumerName, EventTypes(reg), builder.Consume); err != nil {
				t.Fatal(err)
			}
			writer := outbox.NewSQLWriter(dialect)
			write := func(record string, op eventstream.EventOp, change func(*sql.Tx)) {
				t.Helper()
				tx, err := database.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback() }()
				change(tx)
				event := saleEventFor(record, 0, op, map[string]any{"total": "10", "status": "Paid", "register": "R1"}, nil)
				event.ID, event.Source, event.Sequence, event.BusinessScope = contract.NewEventID(), "kora.kernel", "", contract.BusinessScope{}
				if err := writer.Append(ctx, tx, event); err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			insert := func(record string) func(*sql.Tx) {
				return func(tx *sql.Tx) {
					if _, err := tx.ExecContext(ctx, db.Rebind(dialect, "INSERT INTO "+sale+" (name, owner, creation) VALUES (?, ?, ?)"), record, "u1", "2026-11-05 10:00:00"); err != nil {
						t.Fatal(err)
					}
				}
			}
			remove := func(record string) func(*sql.Tx) {
				return func(tx *sql.Tx) {
					if _, err := tx.ExecContext(ctx, db.Rebind(dialect, "DELETE FROM "+sale+" WHERE name = ?"), record); err != nil {
						t.Fatal(err)
					}
				}
			}
			unchanged := func(*sql.Tx) {}
			dispatch := func(want int) {
				t.Helper()
				processed, err := dispatcher.Run(ctx, 25)
				if err != nil || processed != want {
					t.Fatalf("dispatch = (%d, %v), want (%d, nil)", processed, err, want)
				}
			}
			live := func(record string, deleted bool) int {
				return countRows(t, database, dialect, "SELECT COUNT(*) FROM "+dialect.QuoteIdent(factHeader)+" WHERE record_id = ? AND deleted = ?", record, db.BoolParam(dialect, deleted))
			}

			// SAL-OLD is stored, then updated and deleted before the next delivery.
			write("SAL-OLD", eventstream.EventInsert, insert("SAL-OLD"))
			dispatch(1)
			if live("SAL-OLD", false) != 1 {
				t.Fatal("SAL-OLD was not stored")
			}
			write("SAL-OLD", eventstream.EventUpdate, unchanged)
			write("SAL-OLD", eventstream.EventDelete, remove("SAL-OLD"))
			// SAL-GONE is created, updated and deleted before any delivery; SAL-KEEP stays.
			write("SAL-GONE", eventstream.EventInsert, insert("SAL-GONE"))
			write("SAL-GONE", eventstream.EventUpdate, unchanged)
			write("SAL-GONE", eventstream.EventDelete, remove("SAL-GONE"))
			write("SAL-KEEP", eventstream.EventInsert, insert("SAL-KEEP"))
			dispatch(6)

			if n := countRows(t, database, dialect, "SELECT COUNT(*) FROM _kora_outbox_delivery_failure"); n != 0 {
				t.Fatalf("delivery failures = %d, want 0", n)
			}
			if n := countRows(t, database, dialect, "SELECT COUNT(*) FROM _kora_outbox_receipt WHERE consumer_name = ?", ConsumerName); n != 7 {
				t.Fatalf("receipts = %d, want 7", n)
			}
			if live("SAL-OLD", false) != 0 || live("SAL-OLD", true) != 1 {
				t.Fatal("the delete of SAL-OLD did not tombstone its stored row")
			}
			if n := live("SAL-GONE", false); n != 0 {
				t.Fatalf("SAL-GONE live rows = %d, want 0", n)
			}
			if live("SAL-KEEP", false) != 1 {
				t.Fatal("SAL-KEEP was not stored")
			}
		})
	}
}
