//go:build integration

package orm

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/disposabledb"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/policy"
	"github.com/asenawritescode/kora/internal/schema"
)

// Field names that are SQL reserved words work like any other: activation
// creates the tables and indexes, and records save, load, list, filter and sort.
// Run against disposable servers: KORA_ORM_DISPOSABLE_MYSQL_DSN and
// KORA_ORM_DISPOSABLE_POSTGRES_DSN.
func TestReservedWordFieldNames(t *testing.T) {
	for _, c := range []struct{ driver, env string }{
		{"mysql", "KORA_ORM_DISPOSABLE_MYSQL_DSN"},
		{"postgres", "KORA_ORM_DISPOSABLE_POSTGRES_DSN"},
	} {
		t.Run(c.driver, func(t *testing.T) {
			dsn := strings.TrimSpace(os.Getenv(c.env))
			if dsn == "" {
				t.Skip("set " + c.env + " to a disposable server")
			}
			database := disposabledb.Open(t, c.driver, dsn)
			dialect := db.Resolve(c.driver)
			entry, line := reservedWordDocTypes()
			registry := doctype.NewRegistry()
			registry.Register(entry)
			registry.Register(line)
			snapshot := &doctype.ConfigSnapshot{DocTypes: []*doctype.DocType{entry, line}}
			plan, err := schema.PlanSnapshotActivation(database.DB, database.Name, dialect, registry, snapshot, "", "rev")
			if err != nil {
				t.Fatalf("plan: %v", err)
			}
			if err := schema.ApplySnapshotActivationDDL(context.Background(), database.DB, dialect, plan); err != nil {
				t.Fatalf("apply: %v", err)
			}
			manager := &TxManager{DB: database.DB, Registry: registry, Dialect: dialect}
			site := reservedWordSite{t: t, db: database.DB, manager: manager, entry: entry}
			site.run()
		})
	}
}

func reservedWordDocTypes() (entry, line *doctype.DocType) {
	line = &doctype.DocType{Name: "Entry Line", IsChildTable: true, Fields: []doctype.Field{
		{Fieldname: "key", Fieldtype: "Data"},
		{Fieldname: "order", Fieldtype: "Int"},
		{Fieldname: "group", Fieldtype: "Int", Computed: "order * 2"},
	}}
	entry = &doctype.DocType{Name: "Entry", SortField: "order", SortOrder: "asc", Fields: []doctype.Field{
		{Fieldname: "show", Fieldtype: "Data", Unique: true},
		{Fieldname: "group", Fieldtype: "Data", SearchIndex: true},
		{Fieldname: "order", Fieldtype: "Int"},
		{Fieldname: "select", Fieldtype: "Data"},
		{Fieldname: "key", Fieldtype: "Int", Computed: "SUM(lines.group)"},
		{Fieldname: "lines", Fieldtype: "Table", Options: "Entry Line"},
	}}
	return entry, line
}

type reservedWordSite struct {
	t       *testing.T
	db      *sql.DB
	manager *TxManager
	entry   *doctype.DocType
}

func (s reservedWordSite) run() {
	t := s.t
	for i, group := range []string{"b", "a", "b"} {
		doc := doctype.NewDocument("Entry")
		doc.Name = fmt.Sprintf("E-%d", i+1)
		doc.Set("show", fmt.Sprintf("S%d", i+1))
		doc.Set("group", group)
		doc.Set("order", i+1)
		doc.Set("select", "x")
		row := doctype.NewDocument("Entry Line")
		row.Set("key", "k")
		row.Set("order", i+1)
		doc.SetTable("lines", []*doctype.Document{row})
		s.write(func(tx *sql.Tx) error { return s.manager.InsertInTx(tx, s.entry, doc, "u1", "u1") })
	}

	old, err := s.manager.GetDoc(s.entry, "E-1", "")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	doc, _ := s.manager.GetDoc(s.entry, "E-1", "")
	doc.Set("select", "y")
	doc.GetTable("lines")[0].Set("order", 5)
	s.write(func(tx *sql.Tx) error {
		return s.manager.SaveInTxWithScope(tx, s.entry, doc, "u1", policy.RowScope{}, old)
	})
	saved, err := s.manager.GetDoc(s.entry, "E-1", "")
	if err != nil {
		t.Fatalf("get after save: %v", err)
	}
	if got := fmt.Sprint(saved.Get("select")); got != "y" {
		t.Fatalf("select = %q after save, want y", got)
	}
	if got := fmt.Sprint(saved.Get("key")); got != "10" {
		t.Fatalf("key (computed from child group) = %q, want 10", got)
	}

	docs, total, err := s.manager.GetListWithScope(s.entry, `[["group","=","b"],["order",">",0]]`, "order desc", 10, 0, policy.RowScope{}, nil, "b")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if total != 2 || len(docs) != 2 || docs[0].Name != "E-3" || docs[1].Name != "E-1" {
		t.Fatalf("list filtered on group, sorted by order desc = %d %v, want E-3, E-1", total, names(docs))
	}
	if _, _, err = s.manager.GetListWithScope(s.entry, "", "", 10, 0, policy.RowScope{}, []string{"show", "select"}, ""); err != nil {
		t.Fatalf("list with default sort and requested fields: %v", err)
	}
	matched, err := s.manager.MatchingNamesLocked(s.entry, `[["show","=","S2"]]`, policy.RowScope{}, 5)
	if err != nil || len(matched) != 1 || matched[0] != "E-2" {
		t.Fatalf("locked match on show = %v, %v; want [E-2]", matched, err)
	}

	duplicate := doctype.NewDocument("Entry")
	duplicate.Name = "E-9"
	duplicate.Set("show", "S2")
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.manager.InsertInTx(tx, s.entry, duplicate, "u1", "u1"); err == nil || !strings.Contains(err.Error(), "show") {
		t.Fatalf("a duplicate show was not refused by the unique index: %v", err)
	}
}

func (s reservedWordSite) write(op func(*sql.Tx) error) {
	s.t.Helper()
	tx, err := s.db.Begin()
	if err != nil {
		s.t.Fatal(err)
	}
	if err := op(tx); err != nil {
		_ = tx.Rollback()
		s.t.Fatalf("write: %v", err)
	}
	if err := tx.Commit(); err != nil {
		s.t.Fatal(err)
	}
}

func names(docs []*doctype.Document) []string {
	out := make([]string, 0, len(docs))
	for _, d := range docs {
		out = append(out, d.Name)
	}
	return out
}
