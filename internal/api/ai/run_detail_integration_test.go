//go:build integration

package ai

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"

	_ "github.com/lib/pq"

	kdb "github.com/asenawritescode/kora/internal/db"
)

// TestRunDetailAcrossDialects checks one run's detail on MySQL and Postgres: its steps in order, progress, audit events,
// the distinct records it read, its approvals, and that another user gets no run. The DSNs name disposable databases.
func TestRunDetailAcrossDialects(t *testing.T) {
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
			site, runID := "detail-"+tc.name+"-"+suffix, "detail-run-"+suffix
			t.Cleanup(func() {
				for _, query := range []string{
					"DELETE FROM _kora_ai_run WHERE id = ?",
					"DELETE FROM _kora_ai_step WHERE run_id = ?",
					"DELETE FROM _kora_ai_task WHERE run_id = ?",
					"DELETE FROM _kora_ai_audit WHERE run_id = ?",
					"DELETE FROM _kora_ai_approval WHERE operation_id = ?",
				} {
					_, _ = database.Exec(kdb.Rebind(dialect, query), runID)
				}
			})

			if err = InsertRun(ctx, database, RunRecord{ID: runID, Site: site, RequestedBy: "alice", Status: string(RunStatusCompleted), InputMessage: "how many items?", OutputMessage: "Two.", Model: "gpt-4o"}); err != nil {
				t.Fatalf("insert run: %v", err)
			}
			steps := []StepRecord{
				{ID: runID + "-s1", Site: site, RunID: runID, StepKey: "round-1", Status: "completed", ToolName: toolFindRecords, InputJSON: `{"record_type":"Item"}`},
				{ID: runID + "-s2", Site: site, RunID: runID, StepKey: "round-2", Status: "completed", ToolName: toolFindRecords, InputJSON: `{"record_type":"Item"}`},
				{ID: runID + "-s3", Site: site, RunID: runID, StepKey: "round-3", Status: "failed", ToolName: toolCreateRecord, ErrorMessage: "boom", InputJSON: `{"record_type":"Item"}`},
			}
			for _, step := range steps {
				if err = UpsertStep(ctx, database, step); err != nil {
					t.Fatalf("insert step %s: %v", step.ID, err)
				}
			}
			for _, task := range []TaskRecord{
				{ID: runID + "-t1", Site: site, RunID: runID, Kind: "round", Title: "Round 1", Status: "done"},
				{ID: runID + "-t2", Site: site, RunID: runID, Kind: "round", Title: "Round 2", Status: "queued"},
			} {
				if err = UpsertTask(ctx, database, task); err != nil {
					t.Fatalf("insert task: %v", err)
				}
			}
			if err = RecordAudit(ctx, database, AuditEvent{Site: site, RunID: runID, Kind: "model_attempt", Name: "gpt-4o", Status: "completed", Details: map[string]any{"secret": "not shown"}}); err != nil {
				t.Fatalf("record audit: %v", err)
			}
			if err = UpsertApproval(ctx, database, ApprovalRecord{ID: runID + "-a1", Site: site, OperationID: runID, ToolName: toolCreateRecord, State: "granted", RequestedAt: time.Now().UTC(), GrantedAt: time.Now().UTC(), GrantedBy: "carol"}); err != nil {
				t.Fatalf("insert approval: %v", err)
			}

			detail, err := LoadRunDetail(ctx, database, site, "alice", runID)
			if err != nil {
				t.Fatalf("load detail: %v", err)
			}
			if got := stepIDs(detail.Steps); !reflect.DeepEqual(got, []string{runID + "-s1", runID + "-s2", runID + "-s3"}) {
				t.Fatalf("steps = %v, want them in start order", got)
			}
			if detail.Progress != (RunProgress{Total: 2, Done: 1}) {
				t.Fatalf("progress = %+v, want 2 tasks with 1 done", detail.Progress)
			}
			if len(detail.Events) != 1 || detail.Events[0].Kind != "model_attempt" {
				t.Fatalf("events = %+v, want the one model attempt", detail.Events)
			}
			if want := []RunSource{{Tool: toolFindRecords, Doctype: "Item"}}; !reflect.DeepEqual(detail.Sources, want) {
				t.Fatalf("sources = %+v, want %+v (distinct reads only)", detail.Sources, want)
			}
			if len(detail.Approvals) != 1 || detail.Approvals[0].GrantedBy != "carol" || detail.Approvals[0].State != "granted" {
				t.Fatalf("approvals = %+v, want carol's granted approval", detail.Approvals)
			}
			if !reflect.DeepEqual(detail.ApprovedBy, []string{"carol"}) {
				t.Fatalf("approved by = %v, want [carol]", detail.ApprovedBy)
			}

			if _, err = LoadRunDetail(ctx, database, site, "mallory", runID); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("another user's detail error = %v, want sql.ErrNoRows", err)
			}
			if _, err = LoadRunDetail(ctx, database, "elsewhere", "alice", runID); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("another site's detail error = %v, want sql.ErrNoRows", err)
			}
		})
	}
}

func stepIDs(steps []RunStep) []string {
	ids := make([]string, 0, len(steps))
	for _, step := range steps {
		ids = append(ids, step.ID)
	}
	return ids
}
