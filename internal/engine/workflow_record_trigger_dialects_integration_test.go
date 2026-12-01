//go:build integration

package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/disposabledb"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/expression"
	knet "github.com/asenawritescode/kora/internal/net"
	"github.com/asenawritescode/kora/internal/orm"
	"github.com/asenawritescode/kora/internal/outbox"
	"github.com/asenawritescode/kora/internal/policy"
	"github.com/asenawritescode/kora/internal/schema"
	"github.com/asenawritescode/kora/internal/site"
	"github.com/asenawritescode/kora/internal/workflow"
	workflowsql "github.com/asenawritescode/kora/internal/workflow/sqlstore"
	_ "github.com/go-sql-driver/mysql"
	_ "github.com/lib/pq"
)

// recordTriggerRun is one tenant with a published record-triggered workflow,
// wired like the Engine runtime: ORM writes with an outbox, the trigger
// dispatcher, and the durable worker with the real condition scope and
// notification action. The workflow identity holds only its action grant.
type recordTriggerRun struct {
	database   *sql.DB
	dialect    db.Dialect
	registry   *doctype.Registry
	task       *doctype.DocType
	tenant     contract.TenantID
	bus        *recordingNotificationBus
	action     recordNotificationWorkflowAction
	conditions *tenantWorkflowConditionScope
	instances  *workflow.InstanceService
	store      *workflowsql.InstanceStore
	worker     *workflow.ExecutionWorker
}

// TestRecordUpdateRunsConditionAndNotifiesOnEachDialect covers #909, #910 and
// #911 on the real path: a status change to Cancelled starts the workflow, the
// condition reads its own subject without a table grant, notification.send
// reaches the creator and the role, and a failing consumer is recorded.
func TestRecordUpdateRunsConditionAndNotifiesOnEachDialect(t *testing.T) {
	for _, tc := range []struct{ dialect, key string }{
		{"mysql", "KORA_WORKFLOW_TRIGGER_DISPOSABLE_MYSQL_DSN"},
		{"postgres", "KORA_WORKFLOW_TRIGGER_DISPOSABLE_POSTGRES_DSN"},
	} {
		t.Run(tc.dialect, func(t *testing.T) {
			dsn := strings.TrimSpace(os.Getenv(tc.key))
			if dsn == "" {
				t.Skipf("set %s to a disposable %s DSN", tc.key, tc.dialect)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			run := newRecordTriggerRun(ctx, t, tc.dialect, dsn)
			name := run.writeTask(ctx, t, "ana@example.test", "", "Open")
			run.writeTask(ctx, t, "ana@example.test", name, "Cancelled")

			dispatcher := outbox.NewDispatcher(run.database, run.dialect)
			if err := registerRecordTriggerConsumer(dispatcher, func(eventCtx context.Context, event contract.EventEnvelope) error {
				_, err := run.instances.StartFromRecordEvent(eventCtx, run.tenant, "shop", event)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if processed, err := dispatcher.Run(ctx, 10); err != nil || processed != 2 {
				t.Fatalf("dispatch record events: processed=%d err=%v", processed, err)
			}
			instance := run.finish(ctx, t, name)
			if instance.Status != contract.InstanceCompleted {
				t.Fatalf("instance = %+v, want completed", instance)
			}
			if got := run.bus.recipients(); got != "ana@example.test,ben@example.test" {
				t.Fatalf("in-app recipients = %q, want the creator and the other Accountant", got)
			}
			if got := run.count(ctx, t, `SELECT COUNT(*) FROM _kora_outbox_receipt WHERE consumer_name = ?`, "workflow-record-triggers"); got != 2 {
				t.Fatalf("trigger receipts = %d, want one per record event", got)
			}
			if got := run.count(ctx, t, `SELECT COUNT(*) FROM _kora_outbox_delivery_failure WHERE consumer_name = ?`, "workflow-record-triggers"); got != 0 {
				t.Fatalf("trigger delivery failures = %d, want none", got)
			}

			run.denyOtherRecord(ctx, t, name)

			failing := outbox.NewDispatcher(run.database, run.dialect)
			failing.Register("forced-failure", func(context.Context, contract.EventEnvelope) error { return errors.New("forced consumer failure") })
			if processed, err := failing.Run(ctx, 10); err != nil || processed != 0 {
				t.Fatalf("failing dispatch: processed=%d err=%v", processed, err)
			}
			events := run.count(ctx, t, `SELECT COUNT(*) FROM _kora_outbox`)
			if got := run.count(ctx, t, `SELECT COUNT(*) FROM _kora_outbox_delivery_failure WHERE consumer_name = ? AND attempts = 1 AND last_error = 'forced consumer failure'`, "forced-failure"); got == 0 || got != events {
				t.Fatalf("recorded forced failures = %d, want one per outbox event (%d)", got, events)
			}
		})
	}
}

func newRecordTriggerRun(ctx context.Context, t *testing.T, dialectName, dsn string) *recordTriggerRun {
	t.Helper()
	database := disposabledb.Open(t, dialectName, dsn).DB
	d := db.Resolve(dialectName)
	if err := site.BootstrapSystemTables(ctx, database, d); err != nil {
		t.Fatal(err)
	}
	task := &doctype.DocType{Name: "Task", Module: "T", Fields: []doctype.Field{{Fieldname: "title", Fieldtype: "Data"}, {Fieldname: "status", Fieldtype: "Select", Options: "Open\nCancelled"}}}
	registry := doctype.NewRegistry()
	registry.LoadFull([]*doctype.DocType{task}, []*doctype.Role{{Name: "Accountant"}}, nil)
	if err := schema.MigrateSiteFromRegistry(database, "", registry, d); err != nil {
		t.Fatal(err)
	}
	seedNotificationUsers(t, database, d)
	run := &recordTriggerRun{database: database, dialect: d, registry: registry, task: task, tenant: contract.TenantID("tenant-" + contract.NewID()), bus: &recordingNotificationBus{}}
	definitions, err := workflowsql.NewDefinitionStore(database, d)
	if err != nil {
		t.Fatal(err)
	}
	if err := definitions.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	definition := contract.WorkflowDefinition{
		ID: "task-cancelled", Version: 1, Entry: "is-cancelled",
		Trigger: &contract.RecordTrigger{Kind: "record.updated", Table: "Task", WatchedFields: []string{"status"}},
		Steps: []contract.StepDefinition{
			{ID: "is-cancelled", Kind: contract.StepCondition, Condition: &contract.ConditionSpec{Field: &contract.FieldCondition{Field: "status", Operator: "equals", Value: json.RawMessage(`"Cancelled"`)}, IfTrue: "notify", IfFalse: "finish"}},
			{ID: "notify", Kind: contract.StepAction, Action: &contract.ActionSpec{Name: "notification.send", Version: 1, InputSchema: notificationWorkflowInputSchema.ID, Input: json.RawMessage(`{"channel":"in_app","state_field":"status","recipients":[{"kind":"record_creator"},{"kind":"role","name":"Accountant"}]}`), Next: "finish"}},
			{ID: "finish", Kind: contract.StepEnd, End: &contract.EndSpec{Outcome: "complete"}},
		},
	}
	if _, err := definitions.PublishDefinition(ctx, run.tenant, definition, "workflow-admin", "publish-task-cancelled", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	run.store, err = workflowsql.NewInstanceStore(database, d)
	if err != nil {
		t.Fatal(err)
	}
	registration := notificationWorkflowRegistration(nil, database, registry, d, run.bus)
	run.action = registration.External.(recordNotificationWorkflowAction)
	catalog := workflow.NewCatalog()
	if err := catalog.Register(registration); err != nil {
		t.Fatal(err)
	}
	if err := catalog.Freeze(); err != nil {
		t.Fatal(err)
	}
	schemas := tenantWorkflowSchemas{base: selfHostedWorkflowSchemas{}, registry: registry, bus: true}
	run.instances, err = workflow.NewInstanceService(definitions, run.store, recordTriggerIntegrationAuthorizer{}, catalog, schemas, selfHostedWorkflowWaitFields{}, time.Now, nil)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := newEngineWorkflowIdentity(run.tenant, "shop", []policy.Grant{registration.RequiredGrant})
	if err != nil {
		t.Fatal(err)
	}
	run.conditions, err = newTenantWorkflowConditionScope(&knet.LoadedSite{SiteID: string(run.tenant), Name: "shop", DB: database, Registry: registry}, d)
	if err != nil {
		t.Fatal(err)
	}
	execution, err := workflowsql.NewExecutionStore(database, d)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := workflow.NewDefinitionClaimHandler(execution, run.store, definitions, catalog, schemas, identity, run.conditions, expression.NewTreeEvaluator(), nil)
	if err != nil {
		t.Fatal(err)
	}
	run.worker, err = workflow.NewExecutionWorker(execution, handler, workflow.ExecutionWorkerConfig{Tenant: run.tenant, Owner: contract.NewID(), Concurrency: 1, Batch: 1, Lease: 10 * time.Second, PollInterval: time.Second}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// writeTask inserts a Task as user (name empty) or sets its status, through
// the ORM write path with the outbox and the tenant business scope the kernel
// stamps on every operation.
func (r *recordTriggerRun) writeTask(ctx context.Context, t *testing.T, user, name, status string) string {
	t.Helper()
	actor := contract.ActorContext{PrincipalID: user, PrincipalType: contract.PrincipalHuman, Site: "shop", AuthenticatedAt: time.Now().UTC()}
	tx := &orm.TxManager{DB: r.database, Registry: r.registry, Dialect: r.dialect, SiteName: "shop", Context: ctx, Outbox: outbox.NewSQLWriter(r.dialect),
		BusinessScope: contract.BusinessScope{TenantID: r.tenant, Kind: contract.ScopeKindTenant}, EventOrigin: &orm.EventOrigin{Actor: actor}}
	dbTx, err := r.database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dbTx.Rollback() }()
	doc := doctype.NewDocument("Task")
	if name == "" {
		doc.Set("title", "Invoice follow-up")
		doc.Set("status", status)
		if err := tx.PrepareInsert(dbTx, r.task, doc); err != nil {
			t.Fatal(err)
		}
		if err := tx.InsertInTx(dbTx, r.task, doc, user, user); err != nil {
			t.Fatal(err)
		}
	} else {
		old, err := tx.GetDoc(r.task, name, "")
		if err != nil {
			t.Fatal(err)
		}
		doc.Name, doc.Revision, doc.DocStatus = old.Name, old.Revision, old.DocStatus
		for field, value := range old.Fields {
			doc.Set(field, value)
		}
		doc.Set("status", status)
		if err := tx.SaveInTx(dbTx, r.task, doc, user, "", old); err != nil {
			t.Fatal(err)
		}
	}
	if err := dbTx.Commit(); err != nil {
		t.Fatal(err)
	}
	return doc.Name
}

// finish runs worker passes until the record's instance leaves the running
// states, and returns it.
func (r *recordTriggerRun) finish(ctx context.Context, t *testing.T, name string) contract.WorkflowInstance {
	t.Helper()
	var id string
	if err := r.database.QueryRowContext(ctx, db.Rebind(r.dialect, `SELECT id FROM _kora_workflow_instance WHERE tenant_id = ? AND subject_id = ?`), string(r.tenant), name).Scan(&id); err != nil {
		t.Fatal("record update started no workflow instance:", err)
	}
	var instance contract.WorkflowInstance
	for pass := 0; pass < 6; pass++ {
		if err := r.worker.RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
		var err error
		if instance, err = r.store.GetInstance(ctx, r.tenant, contract.InstanceID(id)); err != nil {
			t.Fatal(err)
		}
		if instance.Status == contract.InstanceCompleted || instance.Status == contract.InstanceFailed {
			break
		}
	}
	return instance
}

// denyOtherRecord proves the subject read covers exactly the subject: another
// Task of the same table is refused by the condition and notification reads.
func (r *recordTriggerRun) denyOtherRecord(ctx context.Context, t *testing.T, subject string) {
	t.Helper()
	other := r.writeTask(ctx, t, "dee@example.test", "", "Open")
	read := workflow.NewSubjectRead(contract.SubjectRef{Kind: "Task", ID: subject, Revision: "2"})
	var typed *contract.Error
	if _, err := r.action.loadNotificationRecord(ctx, read, r.task, other); !errors.As(err, &typed) || typed.Type != contract.CodePermissionDenied {
		t.Fatalf("notification read of another record = %v, want permission denied", err)
	}
	if _, err := r.conditions.readSubject(ctx, read, r.task, other, contract.BusinessScope{TenantID: r.tenant, Kind: contract.ScopeKindTenant}); !errors.As(err, &typed) || typed.Type != contract.CodePermissionDenied {
		t.Fatalf("condition read of another record = %v, want permission denied", err)
	}
	if _, err := r.conditions.readSubject(ctx, read, r.task, subject, contract.BusinessScope{TenantID: r.tenant, Kind: contract.ScopeKindTenant}); err != nil {
		t.Fatalf("condition read of the subject = %v, want allowed", err)
	}
}

func (r *recordTriggerRun) count(ctx context.Context, t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := r.database.QueryRowContext(ctx, db.Rebind(r.dialect, query), args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
