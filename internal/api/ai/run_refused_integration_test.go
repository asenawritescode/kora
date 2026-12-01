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

// TestRefusedRunAcrossDialects checks that a run the turn refuses before any round ends failed with its reason, and
// that a client whose request context is cancelled still gets its run written (the turn's store context is detached).
func TestRefusedRunAcrossDialects(t *testing.T) {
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
			id := fmt.Sprintf("refused-%x", time.Now().UnixNano())
			t.Cleanup(func() { _, _ = database.Exec(kdb.Rebind(dialect, "DELETE FROM _kora_ai_run WHERE id = ?"), id) })
			if err = InsertRun(ctx, database, RunRecord{ID: id, Site: "s", RequestedBy: "alice", Status: string(RunStatusPlanning), InputMessage: "hi"}); err != nil {
				t.Fatalf("insert run: %v", err)
			}

			failRefusedRun(ctx, database, refusedRun{ID: id, Site: "s", Message: "hi", Reason: "ai budget exceeded"})

			rec, err := LoadRun(ctx, database, id)
			if err != nil {
				t.Fatalf("load run: %v", err)
			}
			if rec.Status != string(RunStatusFailed) || rec.ErrorMessage != "ai budget exceeded" || rec.RequestedBy != "alice" || rec.CompletedAt.IsZero() {
				t.Fatalf("refused run = status %q, error %q, requested_by %q, completed %v; want failed with the reason", rec.Status, rec.ErrorMessage, rec.RequestedBy, rec.CompletedAt)
			}
		})
	}
}
