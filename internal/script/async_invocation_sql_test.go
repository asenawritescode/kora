package script

import (
	"context"
	"database/sql/driver"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/asenawritescode/kora/contract"
	kdb "github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/policy"
)

func TestAsyncHookInvocationSchemaStatementsCoverSupportedDialects(t *testing.T) {
	for _, name := range []string{"mysql", "postgres", "libsql"} {
		t.Run(name, func(t *testing.T) {
			statements, err := AsyncHookInvocationSchemaStatements(kdb.Resolve(name))
			if err != nil || len(statements) == 0 {
				t.Fatalf("schema statements = %q, %v", statements, err)
			}
			joined := strings.Join(statements, "\n")
			for _, required := range []string{"_kora_script_invocation", "external_effect_started", "lease_fence", "payload_json"} {
				if !strings.Contains(joined, required) {
					t.Errorf("%s schema lacks %q", name, required)
				}
			}
		})
	}
}

func TestAppendAsyncHookInvocationUsesSourceTransaction(t *testing.T) {
	database, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal("create SQL mock:", err)
	}
	defer database.Close()
	store := &Store{DB: database, Dialect: kdb.Resolve("mysql")}
	mock.ExpectBegin()
	tx, err := database.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal("begin source transaction:", err)
	}
	query := `INSERT INTO _kora_script_invocation (id, tenant_id, source_operation_id, sequence_no, record_key, status, payload_json, attempts, lease_owner, lease_fence, lease_until, external_effect_started, next_attempt_at, last_error, created_at, updated_at) VALUES (?, ?, ?, ?, ?, 'pending', ?, 0, NULL, 0, NULL, FALSE, CURRENT_TIMESTAMP(6), '', CURRENT_TIMESTAMP(6), CURRENT_TIMESTAMP(6))`
	mock.ExpectExec(regexp.QuoteMeta(query)).WithArgs(sqlmock.AnyArg(), "tenant-a", sqlmock.AnyArg(), uint16(1), sqlmock.AnyArg(), sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(1, 1))
	invocation := AsyncHookInvocation{
		TenantID: "tenant-a", Site: "tenant-a", SourceOperation: contract.OperationID(contract.NewOperationID()), ConfigRevision: 9, Sequence: 1,
		Doctype: "Invoice", Event: EventAfterSave,
		Record:   Record{Name: "after-save", Site: "tenant-a", ScriptType: TypeDocEvent, DocType: "Invoice", Event: EventAfterSave, IsActive: true, TimeoutMs: 1000, Script: "return true"},
		Document: []byte(`{"name":"INV-0001","total":12}`),
		Actor:    contract.ActorContext{PrincipalID: "user-1", PrincipalType: contract.PrincipalHuman, Site: "tenant-a", AuthenticatedAt: time.Now().UTC()},
	}
	if err := store.AppendAsyncHookTx(context.Background(), tx, invocation); err != nil {
		t.Fatal("append async hook invocation:", err)
	}
	mock.ExpectCommit()
	if err := tx.Commit(); err != nil {
		t.Fatal("commit source transaction:", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal("SQL expectations:", err)
	}
}

func TestAppendAsyncHookInvocationRejectsInvalidGrant(t *testing.T) {
	database, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal("create SQL mock:", err)
	}
	defer database.Close()
	mock.ExpectBegin()
	tx, err := database.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal("begin source transaction:", err)
	}
	defer tx.Rollback()
	invocation := AsyncHookInvocation{
		TenantID: "tenant-a", Site: "tenant-a", SourceOperation: contract.OperationID(contract.NewOperationID()), Sequence: 1,
		Doctype: "Invoice", Event: EventAfterSave,
		Record:   Record{Name: "after-save", Site: "tenant-a", ScriptType: TypeDocEvent, TimeoutMs: 1000, Script: "return true"},
		Document: []byte(`{"name":"INV-0001"}`),
		Actor:    contract.ActorContext{PrincipalID: "user-1", PrincipalType: contract.PrincipalHuman, Site: "tenant-a"},
		Grants:   []policy.Grant{{Resource: "Invoice", Operation: "*"}},
	}
	if err := (&Store{DB: database, Dialect: kdb.Resolve("mysql")}).AppendAsyncHookTx(context.Background(), tx, invocation); err == nil {
		t.Fatal("invalid execution grant was persisted")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal("SQL expectations:", err)
	}
}

func TestFinishAsyncHookStatusAndAttempt(t *testing.T) {
	for _, tc := range []struct {
		name       string
		attempt    uint8
		outcome    AsyncHookOutcome
		wantStatus string
		giveBack   int
	}{
		{"busy tenant: retried, attempt given back", MaxAsyncHookAttempts, AsyncHookOutcome{Error: "busy", Retry: true, NotStarted: true}, "pending", 1},
		{"script error: retried", 1, AsyncHookOutcome{Error: "boom", Retry: true}, "pending", 0},
		{"script error on the last attempt: failed", MaxAsyncHookAttempts, AsyncHookOutcome{Error: "boom", Retry: true}, "failed", 0},
		{"success", 1, AsyncHookOutcome{Success: true}, "succeeded", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal("create SQL mock:", err)
			}
			defer database.Close()
			store := &Store{DB: database, Dialect: kdb.Resolve("mysql")}
			claim := AsyncHookClaim{Invocation: AsyncHookInvocation{TenantID: "tenant-a", SourceOperation: "op-1", Sequence: 1}, Owner: "worker", Fence: 2, Attempt: tc.attempt}
			args := []driver.Value{tc.wantStatus, tc.giveBack}
			if tc.wantStatus == "pending" {
				args = append(args, sqlmock.AnyArg())
			}
			args = append(args, tc.outcome.Error, "tenant-a", "op-1", uint16(1), "worker", uint64(2))
			mock.ExpectExec(regexp.QuoteMeta("UPDATE _kora_script_invocation SET status = ?, attempts = attempts - ?")).WithArgs(args...).WillReturnResult(sqlmock.NewResult(0, 1))
			if err := store.FinishAsyncHook(context.Background(), claim, tc.outcome); err != nil {
				t.Fatal(err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal("SQL expectations:", err)
			}
		})
	}
}
