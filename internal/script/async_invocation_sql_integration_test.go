//go:build integration

package script

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/db"
	_ "github.com/go-sql-driver/mysql"
	_ "github.com/lib/pq"
	_ "github.com/tursodatabase/libsql-client-go/libsql"
)

// TestAsyncHookStoreTransactionsAndRecoveryAcrossDialects must run only against
// fresh disposable databases. It proves the source append rollback, local
// effect/receipt atomicity, stale-fence rejection, retry, and external-outcome
// uncertainty using each supported SQL transport.
func TestAsyncHookStoreTransactionsAndRecoveryAcrossDialects(t *testing.T) {
	cases := []struct {
		name, driver, env string
	}{
		{name: "mysql", driver: "mysql", env: "KORA_ASYNC_HOOK_DISPOSABLE_MYSQL_DSN"},
		{name: "postgres", driver: "postgres", env: "KORA_ASYNC_HOOK_DISPOSABLE_POSTGRES_DSN"},
		{name: "libsql-http", driver: "libsql", env: "KORA_ASYNC_HOOK_DISPOSABLE_LIBSQL_DSN"},
	}
	configured := false
	for _, tc := range cases {
		configured = configured || os.Getenv(tc.env) != ""
	}
	if !configured {
		t.Skip("set KORA_ASYNC_HOOK_DISPOSABLE_{MYSQL,POSTGRES,LIBSQL}_DSN to fresh disposable databases")
	}
	for _, tc := range cases {
		dsn := os.Getenv(tc.env)
		if dsn == "" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			database, err := sql.Open(tc.driver, dsn)
			if err != nil {
				t.Fatal("open disposable database:", err)
			}
			t.Cleanup(func() { _ = database.Close() })
			ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
			defer cancel()
			if err := database.PingContext(ctx); err != nil {
				t.Fatal("ping disposable database:", err)
			}
			dialect := db.Resolve(tc.driver)
			store := &Store{DB: database, Dialect: dialect}
			if err := store.EnsureAsyncHookInvocationSchema(ctx); err != nil {
				t.Fatal("ensure lifecycle invocation schema:", err)
			}

			tenant := contract.TenantID("hook-test-" + contract.NewID())
			source := contract.OperationID(contract.NewOperationID())
			invocation := integrationHookInvocation(tenant, source)
			effectTable := dialect.QuoteIdent("hook_effect_" + contract.NewID())
			if _, err := database.ExecContext(ctx, `CREATE TABLE `+effectTable+` (id VARCHAR(64) PRIMARY KEY)`); err != nil {
				t.Fatal("create disposable local-effect table:", err)
			}
			t.Cleanup(func() { _, _ = database.ExecContext(context.Background(), `DROP TABLE `+effectTable) })

			rollback, err := database.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal("begin source rollback transaction:", err)
			}
			if err := store.AppendAsyncHookTx(ctx, rollback, invocation); err != nil {
				_ = rollback.Rollback()
				t.Fatal("append invocation in source transaction:", err)
			}
			if err := rollback.Rollback(); err != nil {
				t.Fatal("rollback source transaction:", err)
			}
			if got := integrationInvocationCount(t, ctx, database, dialect, tenant); got != 0 {
				t.Fatalf("rolled-back source invocation count = %d, want 0", got)
			}

			appendTx, err := database.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal("begin committed source transaction:", err)
			}
			if err := store.AppendAsyncHookTx(ctx, appendTx, invocation); err != nil {
				_ = appendTx.Rollback()
				t.Fatal("append committed invocation:", err)
			}
			if err := appendTx.Commit(); err != nil {
				t.Fatal("commit source invocation:", err)
			}
			first := integrationClaim(t, ctx, store, tenant, "worker-one")

			// A domain effect and the success receipt are one transaction. A
			// simulated crash before commit must leave neither committed.
			crashedTx, err := store.BeginAsyncHook(ctx, first)
			if err != nil {
				t.Fatal("begin first fenced execution:", err)
			}
			if _, err := crashedTx.ExecContext(ctx, db.Rebind(dialect, `INSERT INTO `+effectTable+` (id) VALUES (?)`), "local-effect"); err != nil {
				_ = crashedTx.Rollback()
				t.Fatal("write local effect:", err)
			}
			if err := store.SucceedAsyncHookTx(ctx, crashedTx, first); err != nil {
				_ = crashedTx.Rollback()
				t.Fatal("write success receipt in local-effect transaction:", err)
			}
			if err := crashedTx.Rollback(); err != nil {
				t.Fatal("simulate crash rollback:", err)
			}
			if got := integrationEffectCount(t, ctx, database, effectTable); got != 0 {
				t.Fatalf("local effects after rollback = %d, want 0", got)
			}
			integrationExpireClaim(t, ctx, database, dialect, tenant, source, invocation.Sequence)
			second := integrationClaim(t, ctx, store, tenant, "worker-two")
			if second.Fence <= first.Fence {
				t.Fatalf("replacement fence = %d, previous = %d", second.Fence, first.Fence)
			}
			if _, err := store.BeginAsyncHook(ctx, first); err == nil {
				t.Fatal("stale worker claim began after replacement fence")
			}
			finishTx, err := store.BeginAsyncHook(ctx, second)
			if err != nil {
				t.Fatal("begin replacement execution:", err)
			}
			if _, err := finishTx.ExecContext(ctx, db.Rebind(dialect, `INSERT INTO `+effectTable+` (id) VALUES (?)`), "local-effect"); err != nil {
				_ = finishTx.Rollback()
				t.Fatal("write replacement local effect:", err)
			}
			if err := store.SucceedAsyncHookTx(ctx, finishTx, second); err != nil {
				_ = finishTx.Rollback()
				t.Fatal("write replacement success receipt:", err)
			}
			if err := finishTx.Commit(); err != nil {
				t.Fatal("commit replacement local effect and receipt:", err)
			}
			if got := integrationEffectCount(t, ctx, database, effectTable); got != 1 {
				t.Fatalf("committed local effect count = %d, want 1", got)
			}
			if got := integrationInvocationStatus(t, ctx, database, dialect, tenant, source, invocation.Sequence); got != "succeeded" {
				t.Fatalf("invocation status = %q, want succeeded", got)
			}
			staleTx, err := database.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal("begin stale receipt check:", err)
			}
			if err := store.SucceedAsyncHookTx(ctx, staleTx, first); err == nil {
				_ = staleTx.Rollback()
				t.Fatal("stale worker receipt was accepted")
			}
			_ = staleTx.Rollback()

			// A retryable provider-free failure can be reclaimed; once an
			// external effect marker is committed, lease expiry becomes uncertain.
			retryInvocation := integrationHookInvocation(tenant, contract.OperationID(contract.NewOperationID()))
			retryTx, err := database.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal("begin retry source transaction:", err)
			}
			if err := store.AppendAsyncHookTx(ctx, retryTx, retryInvocation); err != nil {
				_ = retryTx.Rollback()
				t.Fatal("append retry fixture:", err)
			}
			if err := retryTx.Commit(); err != nil {
				t.Fatal("commit retry fixture:", err)
			}
			retryClaim := integrationClaim(t, ctx, store, tenant, "retry-worker-one")
			if err := store.FinishAsyncHook(ctx, retryClaim, AsyncHookOutcome{Error: "transient", Retry: true}); err != nil {
				t.Fatal("schedule retry:", err)
			}
			integrationMakeDue(t, ctx, database, dialect, tenant, retryInvocation.SourceOperation, retryInvocation.Sequence)
			externalClaim := integrationClaim(t, ctx, store, tenant, "retry-worker-two")
			if err := store.MarkAsyncHookExternalEffect(ctx, externalClaim); err != nil {
				t.Fatal("persist external-effect start marker:", err)
			}
			integrationExpireClaim(t, ctx, database, dialect, tenant, retryInvocation.SourceOperation, retryInvocation.Sequence)
			claims, err := store.ClaimAsyncHooks(ctx, tenant, "retry-worker-three", 1, time.Minute)
			if err != nil {
				t.Fatal("claim after uncertain external effect:", err)
			}
			if len(claims) != 0 {
				t.Fatal("external effect with expired lease was retried automatically")
			}
			if got := integrationInvocationStatus(t, ctx, database, dialect, tenant, retryInvocation.SourceOperation, retryInvocation.Sequence); got != "uncertain" {
				t.Fatalf("expired external invocation status = %q, want uncertain", got)
			}
		})
	}
}

// TestAsyncHookClaimsRunInAppendOrderAcrossDialects proves a tenant's hooks
// are claimed one at a time in append order: a running or retrying hook holds
// back later ones, and a hook refused a script slot keeps its attempts.
func TestAsyncHookClaimsRunInAppendOrderAcrossDialects(t *testing.T) {
	for _, tc := range []struct{ name, driver, env string }{
		{name: "mysql", driver: "mysql", env: "KORA_ASYNC_HOOK_DISPOSABLE_MYSQL_DSN"},
		{name: "postgres", driver: "postgres", env: "KORA_ASYNC_HOOK_DISPOSABLE_POSTGRES_DSN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dsn := os.Getenv(tc.env)
			if dsn == "" {
				t.Skipf("set %s to a fresh disposable database", tc.env)
			}
			database, err := sql.Open(tc.driver, dsn)
			if err != nil {
				t.Fatal("open disposable database:", err)
			}
			t.Cleanup(func() { _ = database.Close() })
			ctx := t.Context()
			dialect := db.Resolve(tc.driver)
			store := &Store{DB: database, Dialect: dialect}
			if err := store.EnsureAsyncHookInvocationSchema(ctx); err != nil {
				t.Fatal("ensure lifecycle invocation schema:", err)
			}
			tenant := contract.TenantID("hook-order-" + contract.NewID())
			var appended []AsyncHookInvocation
			for range 3 {
				invocation := integrationHookInvocation(tenant, contract.OperationID(contract.NewOperationID()))
				tx, err := database.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal("begin source transaction:", err)
				}
				if err := store.AppendAsyncHookTx(ctx, tx, invocation); err != nil {
					_ = tx.Rollback()
					t.Fatal("append invocation:", err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal("commit source transaction:", err)
				}
				appended = append(appended, invocation)
			}
			none := func(why string) {
				t.Helper()
				claims, err := store.ClaimAsyncHooks(ctx, tenant, "other-worker", MaxAsyncHookBatch, time.Minute)
				if err != nil || len(claims) != 0 {
					t.Fatalf("%s: claims = %d, %v; want none", why, len(claims), err)
				}
			}
			first := integrationClaim(t, ctx, store, tenant, "worker")
			if first.Invocation.SourceOperation != appended[0].SourceOperation {
				t.Fatal("first claim is not the oldest hook")
			}
			none("while the oldest hook runs")
			if err := store.FinishAsyncHook(ctx, first, AsyncHookOutcome{Error: "busy", Retry: true, NotStarted: true}); err != nil {
				t.Fatal("give back a hook that never started:", err)
			}
			none("while the oldest hook waits for its retry")
			integrationMakeDue(t, ctx, database, dialect, tenant, first.Invocation.SourceOperation, first.Invocation.Sequence)
			again := integrationClaim(t, ctx, store, tenant, "worker")
			if again.Invocation.SourceOperation != appended[0].SourceOperation || again.Attempt != 1 {
				t.Fatalf("retried claim = %s attempt %d; want the oldest hook, attempt 1", again.Invocation.SourceOperation, again.Attempt)
			}
			for i := range appended {
				claim := again
				if i > 0 {
					claim = integrationClaim(t, ctx, store, tenant, "worker")
				}
				if claim.Invocation.SourceOperation != appended[i].SourceOperation {
					t.Fatalf("claim %d is not hook %d in append order", i, i)
				}
				if err := store.FinishAsyncHook(ctx, claim, AsyncHookOutcome{Success: true}); err != nil {
					t.Fatal("finish hook:", err)
				}
			}
			none("after every hook finished")
		})
	}
}

// TestAsyncHookClaimsOrderPerRecordAcrossDialects proves a record's retrying
// hook holds back only that record's later hooks, and that the schema upgrade
// adds the record key with a queued pre-upgrade hook keeping tenant-wide order.
func TestAsyncHookClaimsOrderPerRecordAcrossDialects(t *testing.T) {
	for _, tc := range []struct{ name, driver, env string }{
		{name: "mysql", driver: "mysql", env: "KORA_ASYNC_HOOK_DISPOSABLE_MYSQL_DSN"},
		{name: "postgres", driver: "postgres", env: "KORA_ASYNC_HOOK_DISPOSABLE_POSTGRES_DSN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dsn := os.Getenv(tc.env)
			if dsn == "" {
				t.Skipf("set %s to a fresh disposable database", tc.env)
			}
			database, err := sql.Open(tc.driver, dsn)
			if err != nil {
				t.Fatal("open disposable database:", err)
			}
			t.Cleanup(func() { _ = database.Close() })
			ctx := t.Context()
			dialect := db.Resolve(tc.driver)
			store := &Store{DB: database, Dialect: dialect}
			// Start from the table as it was before record keys.
			if _, dropErr := database.ExecContext(ctx, `DROP TABLE IF EXISTS _kora_script_invocation`); dropErr != nil {
				t.Fatal(dropErr)
			}
			old, err := AsyncHookInvocationSchemaStatements(dialect)
			if err != nil {
				t.Fatal(err)
			}
			for _, statement := range old {
				if _, createErr := database.ExecContext(ctx, statement); createErr != nil {
					t.Fatal("create pre-upgrade table:", createErr)
				}
			}
			tenant := contract.TenantID("hook-record-" + contract.NewID())
			appendHook := func(record string) AsyncHookInvocation {
				t.Helper()
				invocation := integrationHookInvocation(tenant, contract.OperationID(contract.NewOperationID()))
				invocation.Document = []byte(`{"name":"` + record + `"}`)
				tx, beginErr := database.BeginTx(ctx, nil)
				if beginErr != nil {
					t.Fatal(beginErr)
				}
				if appendErr := store.AppendAsyncHookTx(ctx, tx, invocation); appendErr != nil {
					_ = tx.Rollback()
					t.Fatal("append invocation:", appendErr)
				}
				if commitErr := tx.Commit(); commitErr != nil {
					t.Fatal(commitErr)
				}
				return invocation
			}
			legacy := integrationHookInvocation(tenant, contract.OperationID(contract.NewOperationID()))
			payload, err := json.Marshal(legacy)
			if err != nil {
				t.Fatal(err)
			}
			insertLegacy := `INSERT INTO _kora_script_invocation (id, tenant_id, source_operation_id, sequence_no, status, payload_json, attempts, next_attempt_at, last_error, created_at, updated_at) VALUES (?, ?, ?, 1, 'pending', ?, 0, ` + store.currentTimestamp() + `, '', ` + store.currentTimestamp() + `, ` + store.currentTimestamp() + `)`
			if _, err := database.ExecContext(ctx, db.Rebind(dialect, insertLegacy), "legacy-"+contract.NewID(), string(tenant), string(legacy.SourceOperation), string(payload)); err != nil {
				t.Fatal("queue a pre-upgrade hook:", err)
			}
			for range 2 { // the upgrade is idempotent
				if err := store.EnsureAsyncHookInvocationSchema(ctx); err != nil {
					t.Fatal("upgrade lifecycle invocation schema:", err)
				}
			}
			firstA, secondA, onlyB := appendHook("REC-A"), appendHook("REC-A"), appendHook("REC-B")
			claimOf := func(owner string) AsyncHookClaim {
				t.Helper()
				claims, err := store.ClaimAsyncHooks(ctx, tenant, owner, MaxAsyncHookBatch, time.Minute)
				if err != nil || len(claims) != 1 {
					t.Fatalf("claim async hook = %d, %v; want one claim", len(claims), err)
				}
				return claims[0]
			}
			none := func(why string) {
				t.Helper()
				claims, err := store.ClaimAsyncHooks(ctx, tenant, "worker", MaxAsyncHookBatch, time.Minute)
				if err != nil || len(claims) != 0 {
					t.Fatalf("%s: claims = %d, %v; want none", why, len(claims), err)
				}
			}
			pre := claimOf("worker")
			if pre.Invocation.SourceOperation != legacy.SourceOperation {
				t.Fatal("the pre-upgrade hook did not run first")
			}
			none("a running pre-upgrade hook holds back every record")
			if err := store.FinishAsyncHook(ctx, pre, AsyncHookOutcome{Success: true}); err != nil {
				t.Fatal(err)
			}
			a1 := claimOf("worker")
			if a1.Invocation.SourceOperation != firstA.SourceOperation {
				t.Fatal("record A's first hook is not claimed first")
			}
			if err := store.FinishAsyncHook(ctx, a1, AsyncHookOutcome{Error: "boom", Retry: true, RetryAfter: time.Minute}); err != nil {
				t.Fatal(err)
			}
			b := claimOf("worker")
			if b.Invocation.SourceOperation != onlyB.SourceOperation {
				t.Fatalf("claimed %s while record A retries; want record B's hook, not A's second", b.Invocation.SourceOperation)
			}
			if err := store.FinishAsyncHook(ctx, b, AsyncHookOutcome{Success: true}); err != nil {
				t.Fatal(err)
			}
			none("record A's second hook waits for its first")
			integrationMakeDue(t, ctx, database, dialect, tenant, firstA.SourceOperation, firstA.Sequence)
			for _, want := range []AsyncHookInvocation{firstA, secondA} {
				claim := claimOf("worker")
				if claim.Invocation.SourceOperation != want.SourceOperation {
					t.Fatal("record A's hooks ran out of order")
				}
				if err := store.FinishAsyncHook(ctx, claim, AsyncHookOutcome{Success: true}); err != nil {
					t.Fatal(err)
				}
			}
			none("after every hook finished")
		})
	}
}

func integrationHookInvocation(tenant contract.TenantID, source contract.OperationID) AsyncHookInvocation {
	site := string(tenant)
	return AsyncHookInvocation{
		TenantID: tenant, Site: site, SourceOperation: source, ConfigRevision: 1, Sequence: 1,
		Doctype: "Task", Event: EventAfterSave,
		Record: Record{Name: "task-after-save", Site: site, ScriptType: TypeDocEvent,
			DocType: "Task", Event: EventAfterSave, IsActive: true, TimeoutMs: 1000, Script: "return true"},
		Document: []byte(`{"name":"TASK-1"}`),
		Actor: contract.ActorContext{PrincipalID: "worker-user", PrincipalType: contract.PrincipalHuman,
			Site: site, AuthenticatedAt: time.Now().UTC()},
	}
}

func integrationClaim(t *testing.T, ctx context.Context, store *Store, tenant contract.TenantID, owner string) AsyncHookClaim {
	t.Helper()
	claims, err := store.ClaimAsyncHooks(ctx, tenant, owner, 1, time.Minute)
	if err != nil || len(claims) != 1 {
		t.Fatalf("claim async hook = %d, %v; want one claim", len(claims), err)
	}
	return claims[0]
}

func integrationInvocationCount(t *testing.T, ctx context.Context, database *sql.DB, dialect db.Dialect, tenant contract.TenantID) int {
	t.Helper()
	var count int
	if err := database.QueryRowContext(ctx, db.Rebind(dialect, `SELECT COUNT(*) FROM _kora_script_invocation WHERE tenant_id = ?`), string(tenant)).Scan(&count); err != nil {
		t.Fatal("count lifecycle invocation rows:", err)
	}
	return count
}

func integrationEffectCount(t *testing.T, ctx context.Context, database *sql.DB, table string) int {
	t.Helper()
	var count int
	if err := database.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&count); err != nil {
		t.Fatal("count local effects:", err)
	}
	return count
}

func integrationInvocationStatus(t *testing.T, ctx context.Context, database *sql.DB, dialect db.Dialect, tenant contract.TenantID, source contract.OperationID, sequence uint16) string {
	t.Helper()
	var status string
	query := db.Rebind(dialect, `SELECT status FROM _kora_script_invocation WHERE tenant_id = ? AND source_operation_id = ? AND sequence_no = ?`)
	if err := database.QueryRowContext(ctx, query, string(tenant), string(source), sequence).Scan(&status); err != nil {
		t.Fatal("read lifecycle invocation status:", err)
	}
	return status
}

func integrationExpireClaim(t *testing.T, ctx context.Context, database *sql.DB, dialect db.Dialect, tenant contract.TenantID, source contract.OperationID, sequence uint16) {
	t.Helper()
	query := db.Rebind(dialect, `UPDATE _kora_script_invocation SET lease_until = '2000-01-01 00:00:00' WHERE tenant_id = ? AND source_operation_id = ? AND sequence_no = ?`)
	if _, err := database.ExecContext(ctx, query, string(tenant), string(source), sequence); err != nil {
		t.Fatal("expire lifecycle hook lease:", err)
	}
}

func integrationMakeDue(t *testing.T, ctx context.Context, database *sql.DB, dialect db.Dialect, tenant contract.TenantID, source contract.OperationID, sequence uint16) {
	t.Helper()
	query := db.Rebind(dialect, `UPDATE _kora_script_invocation SET next_attempt_at = '2000-01-01 00:00:00' WHERE tenant_id = ? AND source_operation_id = ? AND sequence_no = ?`)
	if _, err := database.ExecContext(ctx, query, string(tenant), string(source), sequence); err != nil {
		t.Fatal("make retryable lifecycle hook due:", err)
	}
}
