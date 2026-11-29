//go:build integration

package engine

import (
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/disposabledb"
	"github.com/asenawritescode/kora/internal/facts"
)

// TestDurableWorkScannerFindsFactRebuildAndDirtyWork proves a cold tenant with
// queued or leased fact work is found now (hasDueTenantWork) and scheduled for
// its lease expiry (durableNextDue).
func TestDurableWorkScannerFindsFactRebuildAndDirtyWork(t *testing.T) {
	for _, tc := range []struct{ driver, key string }{{"mysql", "KORA_DURABLE_SCAN_DISPOSABLE_MYSQL_DSN"}, {"postgres", "KORA_DURABLE_SCAN_DISPOSABLE_POSTGRES_DSN"}} {
		dsn := os.Getenv(tc.key)
		if dsn == "" {
			t.Logf("skip %s: set %s to a disposable database", tc.driver, tc.key)
			continue
		}
		t.Run(tc.driver, func(t *testing.T) {
			database := disposabledb.Open(t, tc.driver, dsn).DB
			dialect := db.Resolve(tc.driver)
			ts := wakeTimestampType(tc.driver)
			for _, ddl := range []string{
				`CREATE TABLE _kora_fact_rebuild_job (id VARCHAR(64) PRIMARY KEY, model VARCHAR(255) NOT NULL, status VARCHAR(32) NOT NULL, lease_until ` + ts + ` NOT NULL)`,
				`CREATE TABLE _kora_fact_dirty (model VARCHAR(255) NOT NULL, business_date DATE NOT NULL, lease_at ` + ts + ` NULL, PRIMARY KEY (model, business_date))`,
			} {
				if _, err := database.ExecContext(t.Context(), ddl); err != nil {
					t.Fatal("create fact fixture table:", err)
				}
			}
			ctx := t.Context()
			if due, err := hasDueTenantWork(ctx, database, dialect, 0); err != nil || due {
				t.Fatalf("empty fact tables due = (%t, %v), want (false, nil)", due, err)
			}
			now := time.Now().UTC()
			insertJob := db.Rebind(dialect, `INSERT INTO _kora_fact_rebuild_job (id,model,status,lease_until) VALUES (?,?,?,?)`)
			insertDirty := db.Rebind(dialect, `INSERT INTO _kora_fact_dirty (model,business_date,lease_at) VALUES (?,?,?)`)
			// A fresh lease is stamped by the database clock, as the refresher does.
			insertFreshLease := db.Rebind(dialect, `INSERT INTO _kora_fact_dirty (model,business_date,lease_at) VALUES (?,?,`+dialect.NowTimestamp()+`)`)
			lease := facts.RefreshLease

			if _, err := database.ExecContext(ctx, insertJob, "job-queued", "Sale", "queued", now); err != nil {
				t.Fatal("insert queued rebuild job:", err)
			}
			if due, err := hasDueTenantWork(ctx, database, dialect, 0); err != nil || !due {
				t.Fatalf("queued rebuild job due = (%t, %v), want (true, nil)", due, err)
			}
			mustExec(t, database, `DELETE FROM _kora_fact_rebuild_job`)

			if _, err := database.ExecContext(ctx, insertDirty, "Sale", "2026-11-28", nil); err != nil {
				t.Fatal("insert unleased dirty marker:", err)
			}
			if due, err := hasDueTenantWork(ctx, database, dialect, 0); err != nil || !due {
				t.Fatalf("unleased dirty marker due = (%t, %v), want (true, nil)", due, err)
			}
			mustExec(t, database, `DELETE FROM _kora_fact_dirty`)

			// A marker leased just now is not claimable; its next due time is the lease expiry.
			if _, err := database.ExecContext(ctx, insertFreshLease, "Sale", "2026-11-28"); err != nil {
				t.Fatal("insert fresh-lease dirty marker:", err)
			}
			if due, err := hasDueTenantWork(ctx, database, dialect, 0); err != nil || due {
				t.Fatalf("fresh-lease dirty marker due now = (%t, %v), want (false, nil)", due, err)
			}
			next, found, nextErr := durableNextDue(ctx, database, dialect)
			if nextErr != nil || !found {
				t.Fatalf("durableNextDue for fresh lease = (%v, %t, %v), want a time", next, found, nextErr)
			}
			if diff := next.Sub(now.Add(lease)); diff < -10*time.Second || diff > 10*time.Second {
				t.Fatalf("durableNextDue = %v, want lease start + %v (about %v)", next, lease, now.Add(lease))
			}
			mustExec(t, database, `DELETE FROM _kora_fact_dirty`)

			// A marker whose lease expired a minute ago is claimable: due now.
			if _, err := database.ExecContext(ctx, insertDirty, "Sale", "2026-11-28", now.Add(-(lease + time.Minute))); err != nil {
				t.Fatal("insert expired-lease dirty marker:", err)
			}
			if due, err := hasDueTenantWork(ctx, database, dialect, 0); err != nil || !due {
				t.Fatalf("expired-lease dirty marker due = (%t, %v), want (true, nil)", due, err)
			}
			mustExec(t, database, `DELETE FROM _kora_fact_dirty`)

			// A running rebuild job is due at its lease expiry.
			jobLease := now.Add(time.Hour)
			if _, err := database.ExecContext(ctx, insertJob, "job-running", "Sale", "running", jobLease); err != nil {
				t.Fatal("insert running rebuild job:", err)
			}
			if due, err := hasDueTenantWork(ctx, database, dialect, 0); err != nil || due {
				t.Fatalf("leased rebuild job due now = (%t, %v), want (false, nil)", due, err)
			}
			next, found, nextErr = durableNextDue(ctx, database, dialect)
			if nextErr != nil || !found {
				t.Fatalf("durableNextDue for running job = (%v, %t, %v), want a time", next, found, nextErr)
			}
			if diff := next.Sub(jobLease); diff < -time.Minute || diff > time.Minute {
				t.Fatalf("durableNextDue = %v, want running job lease %v", next, jobLease)
			}
		})
	}
}

func mustExec(t *testing.T, database *sql.DB, query string) {
	t.Helper()
	if _, err := database.ExecContext(t.Context(), query); err != nil {
		t.Fatal("reset fact fixture:", err)
	}
}
