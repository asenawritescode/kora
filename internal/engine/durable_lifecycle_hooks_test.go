package engine

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/asenawritescode/kora/contract"
	kdb "github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/script"
)

type durableLifecycleHookRunner struct {
	called  bool
	request script.ExecuteRequest
}

func (r *durableLifecycleHookRunner) Execute(_ context.Context, request script.ExecuteRequest) (*script.ExecuteResult, error) {
	r.called, r.request = true, request
	return &script.ExecuteResult{}, nil
}
func (*durableLifecycleHookRunner) Validate(string) error { return nil }
func (*durableLifecycleHookRunner) Close() error          { return nil }

type panicDurableLifecycleHookRunner struct{}

func (panicDurableLifecycleHookRunner) Execute(context.Context, script.ExecuteRequest) (*script.ExecuteResult, error) {
	panic("runner failure")
}
func (panicDurableLifecycleHookRunner) Validate(string) error { return nil }
func (panicDurableLifecycleHookRunner) Close() error          { return nil }

func TestDurableLifecycleHookRunnerPanicBecomesRecoverableFailure(t *testing.T) {
	_, err := executeDurableLifecycleHookSafely(panicDurableLifecycleHookRunner{}, context.Background(), script.ExecuteRequest{})
	if err == nil || err.Error() != "lifecycle hook panic: runner failure" {
		t.Fatalf("panic result error = %v, want recoverable lifecycle hook error", err)
	}
}

func TestProcessOneDurableLifecycleHookCommitsFencedReceipt(t *testing.T) {
	database, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal("create SQL mock:", err)
	}
	defer database.Close()
	store := &script.Store{DB: database, Dialect: kdb.Resolve("mysql")}
	actor := contract.ActorContext{
		PrincipalID: "user-1", SubjectUserID: "alice@example.test", PrincipalType: contract.PrincipalHuman,
		Site: "tenant-a", Roles: []string{doctype.AdminRole}, AuthenticatedAt: time.Now().UTC(),
	}
	invocation := script.AsyncHookInvocation{
		TenantID: "tenant-a", Site: "tenant-a", SourceOperation: contract.OperationID(contract.NewOperationID()),
		ConfigRevision: 8, Sequence: 1, Doctype: "Task", Event: script.EventAfterSave,
		Record: script.Record{Name: "task-after-save", Site: "tenant-a", ScriptType: script.TypeDocEvent,
			DocType: "Task", Event: script.EventAfterSave, IsActive: true, TimeoutMs: 5000, Script: "return true"},
		Document: json.RawMessage(`{"name":"TASK-1","title":"New"}`),
		Actor:    actor,
	}
	payload, err := json.Marshal(invocation)
	if err != nil {
		t.Fatal("encode invocation fixture:", err)
	}
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE _kora_script_invocation SET status = 'uncertain'").WithArgs("tenant-a").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(regexp.QuoteMeta("FROM _kora_script_invocation WHERE tenant_id = ? AND status IN ('pending', 'running') ORDER BY created_at, source_operation_id, sequence_no LIMIT ?")).
		WithArgs("tenant-a", uint16(script.MaxAsyncHookBatch)).WillReturnRows(sqlmock.NewRows([]string{"id", "payload_json", "attempts", "lease_fence", "due"}).AddRow("invocation-id", payload, 0, 0, 1))
	mock.ExpectExec("UPDATE _kora_script_invocation SET status = 'running'").WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), "invocation-id", "tenant-a", uint64(0)).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id FROM _kora_script_invocation").WithArgs("tenant-a", string(invocation.SourceOperation), uint16(1), sqlmock.AnyArg(), uint64(1)).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("invocation-id"))
	mock.ExpectQuery("SELECT name, site, script_type, doctype, event, method_path").WillReturnRows(sqlmock.NewRows([]string{"name"}))
	mock.ExpectExec("UPDATE _kora_script_invocation SET status = 'succeeded'").WithArgs("tenant-a", string(invocation.SourceOperation), uint16(1), sqlmock.AnyArg(), uint64(1)).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	mock.ExpectExec("INSERT INTO _kora_script_execution").WithArgs(sqlmock.AnyArg(), "tenant-a", "task-after-save", string(script.TypeDocEvent), "Task", "TASK-1", string(script.EventAfterSave), "alice@example.test", sqlmock.AnyArg(), "success", "").WillReturnResult(sqlmock.NewResult(1, 1))

	registry := doctype.NewRegistry()
	registry.Register(&doctype.DocType{Name: "Task"})
	runner := &durableLifecycleHookRunner{}
	worked, err := processOneDurableLifecycleHook(context.Background(), &lifecycleHookPass{
		LifecycleHookWorker: LifecycleHookWorker{Runner: runner, Store: store, DB: database, Registry: registry, Site: "tenant-a"},
		dialect:             kdb.Resolve("mysql"), tenant: "tenant-a", owner: "worker-1",
	})
	if err != nil || !worked {
		t.Fatalf("process durable lifecycle invocation = (%t, %v), want (true, nil)", worked, err)
	}
	if !runner.called || runner.request.Provider == nil || runner.request.Script != invocation.Record.Script || runner.request.Document["title"] != "New" || runner.request.User != actor.SubjectUserID {
		t.Fatalf("worker did not execute frozen authorized invocation with provider: %+v", runner.request)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal("SQL expectations:", err)
	}
}

func TestLifecycleHookFailureOutcome(t *testing.T) {
	for _, tc := range []struct {
		name            string
		err             error
		externalStarted bool
		want            script.AsyncHookOutcome
	}{
		{"script error is retried", errors.New("boom"), false, script.AsyncHookOutcome{Error: "boom", Retry: true}},
		{"busy tenant keeps the attempt", script.ErrTenantCapacity, false, script.AsyncHookOutcome{Error: script.ErrTenantCapacity.Error(), Retry: true, NotStarted: true}},
		{"external effect is uncertain", errors.New("boom"), true, script.AsyncHookOutcome{Error: "boom", Uncertain: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := lifecycleHookFailure(tc.err, tc.externalStarted); got != tc.want {
				t.Fatalf("outcome = %+v, want %+v", got, tc.want)
			}
		})
	}
}
