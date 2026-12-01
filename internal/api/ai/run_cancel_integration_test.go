//go:build integration

package ai

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	_ "github.com/lib/pq"

	kdb "github.com/asenawritescode/kora/internal/db"
)

// TestRunCancelAcrossDialects checks the run state machine on MySQL and Postgres: a cancelled run is never moved
// by a later progress write, cancelling is idempotent, a finished run refuses cancel, and a reused run id never
// overwrites a stored run. The DSNs name disposable databases.
func TestRunCancelAcrossDialects(t *testing.T) {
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

			suffix := fmt.Sprintf("%x", time.Now().UnixNano())
			cancelled := "cancel-" + suffix
			finished := "finish-" + suffix
			t.Cleanup(func() {
				for _, id := range []string{cancelled, finished} {
					_, _ = database.Exec(kdb.Rebind(dialect, "DELETE FROM _kora_ai_run WHERE id = ?"), id)
				}
			})
			site := "cancel-" + tc.name + "-" + suffix

			if err = InsertRun(ctx, database, RunRecord{ID: cancelled, Site: site, RequestedBy: "alice", Status: string(RunStatusPlanning)}); err != nil {
				t.Fatalf("insert run: %v", err)
			}
			if err = CancelRun(ctx, database, cancelled, "stop it"); err != nil {
				t.Fatalf("cancel open run: %v", err)
			}
			if err = CancelRun(ctx, database, cancelled, "again"); err != nil {
				t.Fatalf("cancel cancelled run should be a no-op: %v", err)
			}
			wasCancelled, err := UpdateRunUnlessCancelled(ctx, database, RunRecord{ID: cancelled, Site: site, Status: string(RunStatusCompleted), OutputMessage: "late"})
			if err != nil {
				t.Fatalf("late progress write: %v", err)
			}
			if !wasCancelled {
				t.Fatalf("late progress write reported the run open, want cancelled")
			}
			got, err := LoadRun(ctx, database, cancelled)
			if err != nil {
				t.Fatalf("load cancelled run: %v", err)
			}
			if got.Status != string(RunStatusCancelled) || got.OutputMessage != "" || got.CancelReason != "stop it" || got.RequestedBy != "alice" {
				t.Fatalf("cancelled run = status %q output %q reason %q by %q, want cancelled, no output, reason kept, requester kept", got.Status, got.OutputMessage, got.CancelReason, got.RequestedBy)
			}

			if err = InsertRun(ctx, database, RunRecord{ID: finished, Site: site, Status: string(RunStatusPlanning)}); err != nil {
				t.Fatalf("insert finished run: %v", err)
			}
			if err = UpsertRun(ctx, database, RunRecord{ID: finished, Site: site, Status: string(RunStatusCompleted)}); err != nil {
				t.Fatalf("complete run: %v", err)
			}
			if err = CancelRun(ctx, database, finished, ""); !errors.Is(err, ErrRunNotCancellable) {
				t.Fatalf("cancel completed run error = %v, want ErrRunNotCancellable", err)
			}

			if err = InsertRun(ctx, database, RunRecord{ID: finished, Site: "intruder", RequestedBy: "mallory", Status: string(RunStatusPlanning)}); !kdb.IsUniqueViolation(err) {
				t.Fatalf("reused run id error = %v, want a unique violation", err)
			}
			again, err := LoadRun(ctx, database, finished)
			if err != nil {
				t.Fatalf("load finished run: %v", err)
			}
			if again.Site != site || again.Status != string(RunStatusCompleted) {
				t.Fatalf("reused id overwrote the run: site %q status %q", again.Site, again.Status)
			}
		})
	}
}
