package sqlstore

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/application/servicerequest"
	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
	_ "github.com/mattn/go-sqlite3"
)

func TestStoreReadsTenantScopedRoleAndServiceRequestSnapshot(t *testing.T) {
	database, err := sql.Open("sqlite3", t.TempDir()+"/requests.db")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	dialect := db.Resolve("libsql")
	for _, statement := range []string{
		`CREATE TABLE _kora_auth_revision (id INTEGER PRIMARY KEY, policy_revision INTEGER NOT NULL, membership_revision INTEGER NOT NULL)`,
		`INSERT INTO _kora_auth_revision (id, policy_revision, membership_revision) VALUES (1, 5, 9)`,
		`CREATE TABLE _kora_user (name TEXT NOT NULL, site TEXT NOT NULL, enabled BOOLEAN NOT NULL, roles TEXT, PRIMARY KEY(site, name))`,
		`INSERT INTO _kora_user (name, site, enabled, roles) VALUES ('manager-a', 'tenant-a.test', 1, 'Service Manager,Service Agent'), ('manager-like', 'tenant-a.test', 1, 'Service Manager Assistant'), ('manager-b', 'tenant-b.test', 1, 'Service Manager')`,
	} {
		if _, err := database.Exec(statement); err != nil {
			t.Fatalf("setup SQL %q: %v", statement, err)
		}
	}
	registry := doctype.NewRegistry()
	dt := &doctype.DocType{Name: servicerequest.ServiceRequest, Fields: []doctype.Field{
		{Fieldname: "requester", Fieldtype: "Data"},
		{Fieldname: "priority", Fieldtype: "Data"},
		{Fieldname: "status", Fieldtype: "Data"},
	}}
	registry.Register(dt)
	table := dialect.QuoteIdent(dt.RawTableName())
	_, err = database.Exec(fmt.Sprintf(`CREATE TABLE %s (requester TEXT, priority TEXT, status TEXT, name TEXT PRIMARY KEY, owner TEXT, creation TEXT, modified TEXT, modified_by TEXT, doc_status INTEGER, revision INTEGER NOT NULL)`, table))
	if err != nil {
		t.Fatal("create Service Request table:", err)
	}
	_, err = database.Exec(fmt.Sprintf(`INSERT INTO %s (requester, priority, status, name, owner, creation, modified, modified_by, doc_status, revision) VALUES ('requester-a','Urgent','Submitted','SR-1','requester-a','now','now','requester-a',0,7)`, table))
	if err != nil {
		t.Fatal("insert Service Request:", err)
	}
	store, err := New(database, dialect)
	if err != nil {
		t.Fatal(err)
	}
	policyRevision, membershipRevision, err := store.AuthorizationRevisions(context.Background())
	if err != nil || policyRevision != "5" || membershipRevision != "9" {
		t.Fatalf("revisions=%q,%q err=%v", policyRevision, membershipRevision, err)
	}
	roles, active, err := store.UserRoles(context.Background(), "tenant-a.test", "manager-a")
	if err != nil || !active || len(roles) != 2 || roles[0] != "Service Manager" {
		t.Fatalf("manager roles=%v active=%v err=%v", roles, active, err)
	}
	users, err := store.UsersWithRoles(context.Background(), "tenant-a.test", []string{"Service Manager"}, 10)
	if err != nil || len(users) != 1 || users[0].Principal != "manager-a" {
		t.Fatalf("tenant manager set=%+v err=%v", users, err)
	}
	subject := contract.SubjectRef{Kind: servicerequest.ServiceRequest, ID: "SR-1", Revision: "7"}
	document, owner, err := store.Subject(context.Background(), registry, subject)
	if err != nil || owner != "requester-a" || document.GetString("status") != "Submitted" {
		t.Fatalf("subject=%+v owner=%q err=%v", document, owner, err)
	}
	if _, _, err := store.Subject(context.Background(), registry, contract.SubjectRef{Kind: "Other", ID: "SR-1", Revision: "7"}); err == nil {
		t.Fatal("store accepted a different subject kind")
	}
}
