//go:build integration

package sqlstore

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/requests"
	_ "github.com/go-sql-driver/mysql"
	_ "github.com/lib/pq"
)

// TestPendingRequestDueTimeDualDialect checks the next-due query against a
// real database: it reports the deadline, expiry does nothing before it, and
// expiry takes the request once the deadline has passed.
func TestPendingRequestDueTimeDualDialect(t *testing.T) {
	for _, tc := range []struct{ driver, env string }{
		{"mysql", "KORA_HUMAN_WAIT_DISPOSABLE_MYSQL_DSN"},
		{"postgres", "KORA_HUMAN_WAIT_DISPOSABLE_POSTGRES_DSN"},
	} {
		t.Run(tc.driver, func(t *testing.T) {
			dsn := os.Getenv(tc.env)
			if dsn == "" {
				t.Skipf("set %s to an isolated disposable database", tc.env)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			database, err := sql.Open(tc.driver, dsn)
			if err != nil {
				t.Fatal("open disposable database:", err)
			}
			defer database.Close()
			dialect := db.Resolve(tc.driver)
			statements, err := SchemaStatements(dialect)
			if err != nil {
				t.Fatal(err)
			}
			outbox := db.OutboxTablesMySQL()
			if tc.driver == "postgres" {
				outbox = db.OutboxTablesPostgres()
			}
			for _, statement := range append(statements, outbox...) {
				if _, execErr := database.ExecContext(ctx, statement); execErr != nil {
					t.Fatalf("apply disposable request schema: %v", execErr)
				}
			}
			store, err := New(database, dialect)
			if err != nil {
				t.Fatal(err)
			}
			tenant := contract.TenantID("tenant-hw")
			now := time.Now().UTC().Truncate(time.Microsecond)
			due := now.Add(2 * time.Second)
			tx, err := database.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			record := requests.RequestRecord{Tenant: tenant, ID: "01K7HUMANWAIT000000000000001", Revision: "1", Kind: contract.RequestReview,
				AssignmentMode: contract.AssignmentAny, Status: contract.RequestPending, Requester: "alice", Title: "Due review",
				Message: "Please review", DueAt: &due, CreatedAt: now, UpdatedAt: now}
			if insertErr := insertRequest(ctx, tx, dialect, record); insertErr != nil {
				_ = tx.Rollback()
				t.Fatal("insert pending request:", insertErr)
			}
			if commitErr := tx.Commit(); commitErr != nil {
				t.Fatal(commitErr)
			}
			next, found, err := store.NextDue(ctx, tenant)
			if err != nil || !found {
				t.Fatalf("NextDue = %v, %v, %v; want the pending deadline", next, found, err)
			}
			if d := next.Sub(due); d < -time.Second || d > time.Second {
				t.Fatalf("NextDue = %v, want within 1s of %v", next, due)
			}
			if n, err := store.ExpireDue(ctx, tenant, 10); err != nil || n != 0 {
				t.Fatalf("ExpireDue before due = %d, %v; want 0", n, err)
			}
			time.Sleep(time.Until(due) + 300*time.Millisecond)
			if n, err := store.ExpireDue(ctx, tenant, 10); err != nil || n != 1 {
				t.Fatalf("ExpireDue after due = %d, %v; want 1", n, err)
			}
			if _, found, err := store.NextDue(ctx, tenant); err != nil || found {
				t.Fatalf("NextDue after expiry found=%v err=%v; want none", found, err)
			}
		})
	}
}
