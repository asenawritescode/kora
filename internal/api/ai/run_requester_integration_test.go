//go:build integration

package ai

import (
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	_ "github.com/lib/pq"

	kdb "github.com/asenawritescode/kora/internal/db"
)

// TestRunRequesterAcrossDialects checks that requested_by is added to a run table created before it existed, and that
// an update never blanks it. The DSNs name disposable databases.
func TestRunRequesterAcrossDialects(t *testing.T) {
	for _, tc := range []struct {
		name string
		dsn  string
	}{
		{name: "mysql", dsn: "KORA_AI_RUNS_MYSQL_DSN"},
		{name: "postgres", dsn: "KORA_AI_RUNS_POSTGRES_DSN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dsn := os.Getenv(tc.dsn)
			if dsn == "" {
				t.Skipf("set %s to a disposable %s database", tc.dsn, tc.name)
			}
			if tc.name == "mysql" {
				dsn = isolatedMySQLDSN(t, dsn)
			}
			database, err := sql.Open(tc.name, dsn)
			if err != nil {
				t.Fatalf("open %s database: %v", tc.name, err)
			}
			t.Cleanup(func() { _ = database.Close() })
			dialect := kdb.Resolve(tc.name)
			ctx := WithDialect(t.Context(), dialect)
			if err = EnsureAIRunTables(ctx, database, dialect); err != nil {
				t.Fatalf("bootstrap %s AI tables: %v", tc.name, err)
			}
			// Simulate a table created before requested_by existed, then bootstrap it again.
			if _, err = database.Exec("ALTER TABLE _kora_ai_run DROP COLUMN requested_by"); err != nil {
				t.Fatalf("drop requested_by to simulate a legacy table: %v", err)
			}
			if err = EnsureAIRunTables(ctx, database, dialect); err != nil {
				t.Fatalf("bootstrap legacy %s AI tables: %v", tc.name, err)
			}
			if err = EnsureAIRunTables(ctx, database, dialect); err != nil {
				t.Fatalf("second bootstrap of %s AI tables: %v", tc.name, err)
			}

			runID := fmt.Sprintf("requester-%s-%x", tc.name, time.Now().UnixNano())
			t.Cleanup(func() {
				_, _ = database.Exec(kdb.Rebind(dialect, "DELETE FROM _kora_ai_run WHERE id = ?"), runID)
			})
			if err = UpsertRun(ctx, database, RunRecord{ID: runID, Site: "requester", RequestedBy: "alice", Status: "planning"}); err != nil {
				t.Fatalf("insert run: %v", err)
			}
			if err = UpsertRun(ctx, database, RunRecord{ID: runID, Site: "requester", Status: "completed"}); err != nil {
				t.Fatalf("update run: %v", err)
			}
			got, err := LoadRun(ctx, database, runID)
			if err != nil {
				t.Fatalf("load run: %v", err)
			}
			if got.RequestedBy != "alice" {
				t.Fatalf("requested_by = %q after update, want alice", got.RequestedBy)
			}
			if got.Status != "completed" {
				t.Fatalf("status = %q, want completed", got.Status)
			}
		})
	}
}
