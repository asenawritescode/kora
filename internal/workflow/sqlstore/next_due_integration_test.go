//go:build integration

package sqlstore_test

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/site"
	"github.com/asenawritescode/kora/internal/workflow"
	"github.com/asenawritescode/kora/internal/workflow/sqlstore"
	_ "github.com/go-sql-driver/mysql"
	_ "github.com/lib/pq"
)

// TestExecutionWorkerRunsDueAndWokenWorkWithoutSweep drives the real claim
// store with a one-hour safety sweep. A future retry must run at its due time,
// not before, and a committed wake must run work without waiting for a sweep.
func TestExecutionWorkerRunsDueAndWokenWorkWithoutSweep(t *testing.T) {
	for _, tc := range []struct{ driver, env string }{
		{"mysql", "KORA_WORKFLOW_DISPOSABLE_MYSQL_DSN"},
		{"postgres", "KORA_WORKFLOW_DISPOSABLE_POSTGRES_DSN"},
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
			database.SetMaxOpenConns(4)
			dialect := db.Resolve(tc.driver)
			if bootErr := site.BootstrapSystemTables(ctx, database, dialect); bootErr != nil {
				t.Fatal("bootstrap system tables:", bootErr)
			}
			definitions, err := sqlstore.NewDefinitionStore(database, dialect)
			if err != nil {
				t.Fatal(err)
			}
			if ensureErr := definitions.Ensure(ctx); ensureErr != nil {
				t.Fatal("ensure workflow tables:", ensureErr)
			}
			store, err := sqlstore.NewExecutionStore(database, dialect)
			if err != nil {
				t.Fatal(err)
			}

			t.Run("future retry runs at due time", func(t *testing.T) {
				tenant := contract.TenantID("due-" + contract.NewID())
				due := time.Now().UTC().Add(2 * time.Second).Truncate(time.Microsecond)
				insertReadyInstance(t, ctx, database, dialect, tenant, &due)
				ran := make(chan time.Time, 4)
				worker := newSweepOnlyWorker(t, store, tenant, nil, ran)
				runCtx, stop := context.WithCancel(ctx)
				done := make(chan struct{})
				go func() { defer close(done); _ = worker.Run(runCtx) }()
				select {
				case at := <-ran:
					if at.Before(due.Add(-50 * time.Millisecond)) {
						t.Fatalf("retry ran at %v, before due %v", at, due)
					}
					if at.After(due.Add(1500 * time.Millisecond)) {
						t.Fatalf("retry ran at %v, more than 1.5s after due %v", at, due)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("future retry did not run at its due time")
				}
				stop()
				<-done
			})

			t.Run("committed wake runs without sweep", func(t *testing.T) {
				tenant := contract.TenantID("wake-" + contract.NewID())
				wake := make(chan struct{}, 1)
				ran := make(chan time.Time, 4)
				worker := newSweepOnlyWorker(t, store, tenant, wake, ran)
				runCtx, stop := context.WithCancel(ctx)
				done := make(chan struct{})
				go func() { defer close(done); _ = worker.Run(runCtx) }()
				// Let the first, empty pass finish and the worker settle on its sweep.
				time.Sleep(300 * time.Millisecond)
				insertReadyInstance(t, ctx, database, dialect, tenant, nil)
				start := time.Now()
				wake <- struct{}{}
				select {
				case at := <-ran:
					if lat := at.Sub(start); lat > time.Second {
						t.Fatalf("woken work ran after %v, want < 1s", lat)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("woken work did not run without a sweep")
				}
				stop()
				<-done
			})
		})
	}
}

// newSweepOnlyWorker builds a worker whose handler reports each claim's time.
// The worker's sweep is one hour, so only the wake or a due time can run it.
func newSweepOnlyWorker(t *testing.T, store *sqlstore.ExecutionStore, tenant contract.TenantID, wake <-chan struct{}, ran chan<- time.Time) *workflow.ExecutionWorker {
	t.Helper()
	handler := workflow.ClaimHandlerFunc(func(context.Context, workflow.Claim) error {
		// Report every claim; the pass is only needed to observe the timing.
		select {
		case ran <- time.Now().UTC():
		default:
		}
		return nil
	})
	worker, err := workflow.NewExecutionWorker(store, handler, workflow.ExecutionWorkerConfig{
		Tenant: tenant, Owner: contract.NewID(), Concurrency: 1, Batch: 1, Lease: 10 * time.Second,
		PollInterval: time.Hour, Wake: wake,
	}, func(err error) { t.Log("worker pass:", err) })
	if err != nil {
		t.Fatal(err)
	}
	return worker
}

func insertReadyInstance(t *testing.T, ctx context.Context, database *sql.DB, dialect db.Dialect, tenant contract.TenantID, wakeAt *time.Time) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	id := contract.NewID()
	if _, err := database.ExecContext(ctx, db.Rebind(dialect, `INSERT INTO _kora_workflow_instance (id,tenant_id,definition_id,definition_version,subject_kind,subject_id,subject_revision,status,current_step,revision,next_wake_at,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?,1,?,?,?)`), id, string(tenant), "due-flow", 1, "Invoice", "INV-"+id, "1", string(contract.InstanceReady), "approve", wakeAt, now, now); err != nil {
		t.Fatal("insert ready workflow:", err)
	}
}
