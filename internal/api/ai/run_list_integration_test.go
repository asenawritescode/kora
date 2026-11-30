//go:build integration

package ai

import (
	"database/sql"
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"

	_ "github.com/lib/pq"

	kdb "github.com/asenawritescode/kora/internal/db"
)

// TestRunListAcrossDialects checks the run list on MySQL and Postgres: only the caller's runs in the site, newest
// first, paged with a total, and approved_by from the granted approvals of the page. The DSNs name disposable databases.
func TestRunListAcrossDialects(t *testing.T) {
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
			site, elsewhere := "list-"+tc.name+"-"+suffix, "elsewhere-"+suffix
			ids := []string{"list-1-" + suffix, "list-2-" + suffix, "list-3-" + suffix}
			other := "list-other-" + suffix
			t.Cleanup(func() {
				for _, id := range append(ids, other) {
					_, _ = database.Exec(kdb.Rebind(dialect, "DELETE FROM _kora_ai_run WHERE id = ?"), id)
					_, _ = database.Exec(kdb.Rebind(dialect, "DELETE FROM _kora_ai_approval WHERE operation_id = ?"), id)
				}
			})

			// Three runs of alice, oldest first; one of bob; one of alice in another site.
			for _, rec := range []RunRecord{
				{ID: ids[0], Site: site, RequestedBy: "alice", Status: string(RunStatusCompleted), Summary: "first\n  question"},
				{ID: ids[1], Site: site, RequestedBy: "alice", Status: string(RunStatusCompleted), InputMessage: "second question"},
				{ID: ids[2], Site: site, RequestedBy: "alice", Status: string(RunStatusPlanning), InputMessage: "third question"},
				{ID: other + "-bob", Site: site, RequestedBy: "bob", Status: string(RunStatusPlanning)},
				{ID: other, Site: elsewhere, RequestedBy: "alice", Status: string(RunStatusPlanning)},
			} {
				if err = InsertRun(ctx, database, rec); err != nil {
					t.Fatalf("insert run %s: %v", rec.ID, err)
				}
			}
			t.Cleanup(func() {
				_, _ = database.Exec(kdb.Rebind(dialect, "DELETE FROM _kora_ai_run WHERE id = ?"), other+"-bob")
			})

			now := time.Now().UTC()
			// carol granted twice (counted once), dave once; erin's approval is still pending.
			for i, grant := range []struct{ run, by, state string }{
				{ids[1], "carol", "granted"}, {ids[1], "carol", "granted"}, {ids[1], "dave", "granted"}, {ids[0], "erin", "pending_approval"},
			} {
				if err = UpsertApproval(ctx, database, ApprovalRecord{ID: fmt.Sprintf("appr-%d-%s-%x", i, suffix, now.UnixNano()), Site: site, OperationID: grant.run, ToolName: "create", State: grant.state, GrantedAt: now, GrantedBy: grant.by, RequestedAt: now}); err != nil {
					t.Fatalf("insert approval: %v", err)
				}
			}

			page, total, err := ListOwnedRuns(ctx, database, RunPage{Site: site, Owner: "alice", Limit: 2})
			if err != nil {
				t.Fatalf("list first page: %v", err)
			}
			if total != 3 || !sameRunIDs(page, ids[2], ids[1]) {
				t.Fatalf("first page = %v total %d, want newest two of three", runIDsOf(page), total)
			}
			rest, total, err := ListOwnedRuns(ctx, database, RunPage{Site: site, Owner: "alice", Limit: 2, Offset: 2})
			if err != nil {
				t.Fatalf("list second page: %v", err)
			}
			if total != 3 || !sameRunIDs(rest, ids[0]) {
				t.Fatalf("second page = %v total %d, want the oldest run", runIDsOf(rest), total)
			}
			if got := RunListSummary(page[1]); got != "second question" {
				t.Fatalf("summary of run without summary = %q, want its input message", got)
			}
			if got := RunListSummary(rest[0]); got != "first question" {
				t.Fatalf("summary = %q, want one line of the summary", got)
			}

			approved, err := ApprovedByRuns(ctx, database, site, ids)
			if err != nil {
				t.Fatalf("approved by: %v", err)
			}
			if want := []string{"carol", "dave"}; !reflect.DeepEqual(approved[ids[1]], want) {
				t.Fatalf("approved by %s = %v, want %v (distinct, granted only)", ids[1], approved[ids[1]], want)
			}
			if _, pending := approved[ids[0]]; pending {
				t.Fatalf("pending approval counted as approved: %v", approved[ids[0]])
			}

			bob, _, err := ListOwnedRuns(ctx, database, RunPage{Site: site, Owner: "bob", Limit: 20})
			if err != nil || len(bob) != 1 {
				t.Fatalf("bob's runs = %v, %v; want only his one run", runIDsOf(bob), err)
			}
		})
	}
}

func runIDsOf(runs []RunRecord) []string {
	ids := make([]string, 0, len(runs))
	for _, rec := range runs {
		ids = append(ids, rec.ID)
	}
	return ids
}

func sameRunIDs(runs []RunRecord, want ...string) bool {
	return reflect.DeepEqual(runIDsOf(runs), want)
}
