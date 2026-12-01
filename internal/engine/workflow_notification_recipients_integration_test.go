//go:build integration

package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/disposabledb"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/eventstream"
	"github.com/asenawritescode/kora/internal/orm"
	"github.com/asenawritescode/kora/internal/policy"
	"github.com/asenawritescode/kora/internal/schema"
	"github.com/asenawritescode/kora/internal/site"
	"github.com/asenawritescode/kora/internal/workflow"
	_ "github.com/go-sql-driver/mysql"
	_ "github.com/lib/pq"
)

// recordingNotificationBus keeps the in-app notifications a run publishes.
type recordingNotificationBus struct {
	mu     sync.Mutex
	events []eventstream.ChangeEvent
}

func (b *recordingNotificationBus) Publish(event eventstream.ChangeEvent) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.events = append(b.events, event)
	return nil
}

func (b *recordingNotificationBus) Subscribe() (<-chan eventstream.ChangeEvent, error) {
	return nil, errors.New("subscribe is not used by notification tests")
}
func (b *recordingNotificationBus) Dropped() int64 { return 0 }
func (b *recordingNotificationBus) Close() error   { return nil }

func (b *recordingNotificationBus) recipients() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	names := make([]string, 0, len(b.events))
	for _, event := range b.events {
		names = append(names, event.Data["recipient"].(string))
	}
	return strings.Join(names, ",")
}

// TestWorkflowNotificationRecipientsOnRealRecord inserts a real Task record and
// runs notification.send with record_creator and role recipients against the
// tenant's _kora_user table, on each dialect.
func TestWorkflowNotificationRecipientsOnRealRecord(t *testing.T) {
	for _, tc := range []struct{ dialect, key string }{
		{"mysql", "KORA_WORKFLOW_RECIPIENTS_DISPOSABLE_MYSQL_DSN"},
		{"postgres", "KORA_WORKFLOW_RECIPIENTS_DISPOSABLE_POSTGRES_DSN"},
	} {
		t.Run(tc.dialect, func(t *testing.T) {
			dsn := strings.TrimSpace(os.Getenv(tc.key))
			if dsn == "" {
				t.Skipf("set %s to a disposable %s DSN", tc.key, tc.dialect)
			}
			ctx := context.Background()
			database := disposabledb.Open(t, tc.dialect, dsn)
			d := db.Resolve(tc.dialect)
			if err := site.BootstrapSystemTables(ctx, database.DB, d); err != nil {
				t.Fatal(err)
			}
			dt := &doctype.DocType{Name: "Task", Module: "T", Fields: []doctype.Field{{Fieldname: "title", Fieldtype: "Data", Label: "Title"}}}
			registry := doctype.NewRegistry()
			registry.LoadFull([]*doctype.DocType{dt}, []*doctype.Role{{Name: "Accountant"}}, nil)
			if err := schema.MigrateSiteFromRegistry(database.DB, "", registry, d); err != nil {
				t.Fatal(err)
			}
			seedNotificationUsers(t, database.DB, d)
			name := insertNotificationTask(t, database.DB, registry, d, dt)

			bus := &recordingNotificationBus{}
			action := recordNotificationWorkflowAction{database: database.DB, registry: registry, dialect: d, bus: bus, directory: siteUserDirectory{database: database.DB, dialect: d}}
			execution, err := policy.NewVerifiedExecution("tenant-a", contract.ActorContext{PrincipalID: "ana@example.test", PrincipalType: contract.PrincipalHuman, Site: "shop"})
			if err != nil {
				t.Fatal(err)
			}
			actionContext := workflow.ActionContext{Execution: execution, Subject: contract.SubjectRef{Kind: "Task", ID: name}}

			input := workflow.ActionInput{Data: json.RawMessage(`{"channel":"in_app","state_field":"title","recipients":[{"kind":"record_creator"},{"kind":"role","name":"Accountant"}]}`)}
			if _, execErr := action.Execute(ctx, actionContext, input); execErr != nil {
				t.Fatalf("execute: %v", execErr)
			}
			// Ana created the record and holds Accountant; Ben holds Accountant; Cy is disabled; Dee is not an Accountant.
			if got := bus.recipients(); got != "ana@example.test,ben@example.test" {
				t.Fatalf("in-app recipients = %q, want ana and ben once each", got)
			}

			empty := workflow.ActionInput{Data: json.RawMessage(`{"channel":"in_app","state_field":"title","recipients":[{"kind":"role","name":"Nobody"}]}`)}
			_, err = action.Execute(ctx, actionContext, empty)
			var contractErr *contract.Error
			if !errors.As(err, &contractErr) || contractErr.Type != contract.CodeRecipientEmpty || !strings.Contains(contractErr.Message, `role "Nobody"`) {
				t.Fatalf("empty recipients error = %v, want recipient.empty naming the role", err)
			}
		})
	}
}

func seedNotificationUsers(t *testing.T, database *sql.DB, d db.Dialect) {
	t.Helper()
	users := []struct {
		name, email, roles string
		enabled            bool
	}{
		{"ana@example.test", "ana@example.test", "Accountant", true},
		{"ben@example.test", "ben@example.test", "Accountant", true},
		{"cy@example.test", "cy@example.test", "Accountant", false},
		{"dee@example.test", "dee@example.test", "Sales", true},
	}
	for _, user := range users {
		if _, err := database.Exec(db.Rebind(d, `INSERT INTO _kora_user (name, site, email, password_hash, full_name, enabled, roles) VALUES (?, ?, ?, ?, ?, ?, ?)`), user.name, "shop", user.email, "x", user.name, db.BoolParam(d, user.enabled), user.roles); err != nil {
			t.Fatal(err)
		}
	}
}

func insertNotificationTask(t *testing.T, database *sql.DB, registry *doctype.Registry, d db.Dialect, dt *doctype.DocType) string {
	t.Helper()
	tx := &orm.TxManager{DB: database, Registry: registry, Dialect: d, SiteName: "shop"}
	doc := doctype.NewDocument("Task")
	doc.Set("title", "Invoice 1")
	dbTx, err := database.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.PrepareInsert(dbTx, dt, doc); err != nil {
		_ = dbTx.Rollback()
		t.Fatal(err)
	}
	if err := tx.InsertInTx(dbTx, dt, doc, "ana@example.test", "ana@example.test"); err != nil {
		_ = dbTx.Rollback()
		t.Fatal(err)
	}
	if err := dbTx.Commit(); err != nil {
		t.Fatal(err)
	}
	return doc.Name
}
