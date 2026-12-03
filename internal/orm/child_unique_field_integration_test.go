//go:build integration

package orm

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/disposabledb"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/policy"
	"github.com/asenawritescode/kora/internal/schema"
)

// A unique child field is unique across every record of the parent type: the
// child table gets the index, a duplicate is the same field error a parent
// field gives, and an activation that cannot build the index because stored
// rows repeat a value is refused before any DDL runs. Run against disposable
// servers: KORA_ORM_DISPOSABLE_MYSQL_DSN and KORA_ORM_DISPOSABLE_POSTGRES_DSN.
func TestUniqueChildField(t *testing.T) {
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
			sale := &doctype.DocType{Name: "Sale", Fields: []doctype.Field{{Fieldname: "lines", Fieldtype: "Table", Options: "Sale Line"}}}
			line := func(unique bool) *doctype.DocType {
				return &doctype.DocType{Name: "Sale Line", IsChildTable: true, Fields: []doctype.Field{
					{Fieldname: "reference", Label: "Line Reference", Fieldtype: "Data", Unique: unique},
				}}
			}
			plan := func(child *doctype.DocType) ([]string, error) {
				registry := doctype.NewRegistry()
				registry.Register(sale)
				registry.Register(child)
				return schema.PlanSnapshotActivation(database.DB, database.Name, dialect, registry, &doctype.ConfigSnapshot{DocTypes: []*doctype.DocType{sale, child}}, "", "rev")
			}
			activate := func(child *doctype.DocType) {
				t.Helper()
				statements, err := plan(child)
				if err != nil {
					t.Fatalf("plan: %v", err)
				}
				if err := schema.ApplySnapshotActivationDDL(context.Background(), database.DB, dialect, statements); err != nil {
					t.Fatalf("apply: %v", err)
				}
				if again, err := plan(child); err != nil || len(again) != 0 {
					t.Fatalf("a second plan still has work to do: %v %v", again, err)
				}
			}
			write := func(child *doctype.DocType, name string, refs ...string) error {
				registry := doctype.NewRegistry()
				registry.Register(sale)
				registry.Register(child)
				manager := &TxManager{DB: database.DB, Registry: registry, Dialect: dialect}
				doc := doctype.NewDocument("Sale")
				doc.Name = name
				var rows []*doctype.Document
				for _, ref := range refs {
					row := doctype.NewDocument("Sale Line")
					row.Set("reference", ref)
					rows = append(rows, row)
				}
				doc.SetTable("lines", rows)
				dbTx, err := database.DB.Begin()
				if err != nil {
					t.Fatal(err)
				}
				if existing, _ := manager.GetDoc(sale, name, ""); existing != nil {
					err = manager.SaveInTxWithScope(dbTx, sale, doc, "u1", policy.RowScope{}, existing)
				} else {
					err = manager.InsertInTx(dbTx, sale, doc, "u1", "u1")
				}
				if err != nil {
					_ = dbTx.Rollback()
					return err
				}
				return dbTx.Commit()
			}
			wantFieldError := func(err error) {
				t.Helper()
				var validation *doctype.ValidationError
				if !errors.Is(err, ErrDuplicate) || !errors.As(err, &validation) || validation.Field != "reference" || !strings.Contains(validation.Message, "line reference") {
					t.Fatalf("duplicate child value: got %v, want ErrDuplicate with a field error on reference", err)
				}
			}

			activate(line(true))
			if err := write(line(true), "S-1", "R-1", "", ""); err != nil {
				t.Fatalf("first sale: %v", err)
			}
			wantFieldError(write(line(true), "S-2", "R-1"))             // another record, on insert
			wantFieldError(write(line(true), "S-1", "R-2", "R-2"))      // the same record, on save
			if err := write(line(true), "S-2", "R-2", ""); err != nil { // blanks never collide
				t.Fatalf("a distinct value was refused: %v", err)
			}

			activate(line(false)) // no longer unique: the index is dropped
			if err := write(line(false), "S-3", "R-1"); err != nil {
				t.Fatalf("a repeated value of a field that is no longer unique: %v", err)
			}
			var duplicates *schema.DuplicateValuesError
			if _, err := plan(line(true)); !errors.As(err, &duplicates) || duplicates.Table != "tabSale__lines" || duplicates.Field != "reference" || duplicates.Values != 1 {
				t.Fatalf("making the field unique again over a repeated value: got %v, want a DuplicateValuesError", err)
			}
		})
	}
}
