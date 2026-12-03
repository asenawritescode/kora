//go:build integration

package orm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/disposabledb"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/schema"
)

// Generated index names longer than the database allows (64 characters on
// MySQL, 63 bytes on Postgres) are bounded: activation succeeds, a second
// plan is empty, a duplicate is the field's error and the index is dropped
// when the field stops being unique. Run against disposable servers:
// KORA_ORM_DISPOSABLE_MYSQL_DSN and KORA_ORM_DISPOSABLE_POSTGRES_DSN.
func TestLongGeneratedIndexNames(t *testing.T) {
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
			types := func(unique bool) []*doctype.DocType {
				return []*doctype.DocType{
					{Name: "Quarterly Supplier Reconciliation Entry", Fields: []doctype.Field{
						{Fieldname: "external_reference_number", Label: "External Reference", Fieldtype: "Data", Unique: unique},
						{Fieldname: "counterparty_display_name", Fieldtype: "Data", SearchIndex: true},
						{Fieldname: "lines", Fieldtype: "Table", Options: "Reconciliation Entry Line"},
					}},
					{Name: "Reconciliation Entry Line", IsChildTable: true, Fields: []doctype.Field{
						{Fieldname: "line_reference_code", Label: "Line Code", Fieldtype: "Data", Unique: unique},
					}},
				}
			}
			parent, child := types(true)[0].RawTableName(), types(true)[0].RawChildTableName("lines")
			plan := func(dts []*doctype.DocType) []string {
				t.Helper()
				registry := doctype.NewRegistry()
				for _, dt := range dts {
					registry.Register(dt)
				}
				statements, err := schema.PlanSnapshotActivation(database.DB, database.Name, dialect, registry, &doctype.ConfigSnapshot{DocTypes: dts}, "", "rev")
				if err != nil {
					t.Fatalf("plan: %v", err)
				}
				return statements
			}
			activate := func(dts []*doctype.DocType) {
				t.Helper()
				if err := schema.ApplySnapshotActivationDDL(context.Background(), database.DB, dialect, plan(dts)); err != nil {
					t.Fatalf("apply: %v", err)
				}
				if again := plan(dts); len(again) != 0 {
					t.Fatalf("a second plan still has work to do: %v", again)
				}
			}
			uniqueNames := func(table, column string) []string {
				t.Helper()
				live, err := schema.LoadLiveSchema(database.DB, database.Name, dialect)
				if err != nil {
					t.Fatal(err)
				}
				return live[table].Columns[column].UniqueIndexNames
			}
			written := 0
			write := func(dts []*doctype.DocType, ref, line string) error {
				written++
				registry := doctype.NewRegistry()
				for _, dt := range dts {
					registry.Register(dt)
				}
				manager := &TxManager{DB: database.DB, Registry: registry, Dialect: dialect}
				doc := doctype.NewDocument(dts[0].Name)
				doc.Name = fmt.Sprintf("E-%d", written)
				doc.Set("external_reference_number", ref)
				row := doctype.NewDocument(dts[1].Name)
				row.Set("line_reference_code", line)
				doc.SetTable("lines", []*doctype.Document{row})
				dbTx, err := database.DB.Begin()
				if err != nil {
					t.Fatal(err)
				}
				if err := manager.InsertInTx(dbTx, dts[0], doc, "u1", "u1"); err != nil {
					_ = dbTx.Rollback()
					return err
				}
				return dbTx.Commit()
			}
			wantFieldError := func(err error, field string) {
				t.Helper()
				var validation *doctype.ValidationError
				if !errors.Is(err, ErrDuplicate) || !errors.As(err, &validation) || validation.Field != field {
					t.Fatalf("duplicate value: got %v, want ErrDuplicate with a field error on %s", err, field)
				}
			}

			activate(types(true))
			limit := db.LimitOf(dialect)
			for _, index := range []db.GeneratedIndex{
				{Kind: db.UniqueIndex, Table: parent, Field: "external_reference_number"},
				{Kind: db.UniqueIndex, Table: child, Field: "line_reference_code"},
			} {
				names := uniqueNames(index.Table, index.Field)
				if len(index.Table)+len(index.Field)+4 <= 64 || len(names) != 1 || names[0] != index.Name(limit) {
					t.Fatalf("unique index of %s.%s: got %v, want one named %q", index.Table, index.Field, names, index.Name(limit))
				}
			}
			if err := write(types(true), "R-1", "L-1"); err != nil {
				t.Fatalf("first record: %v", err)
			}
			wantFieldError(write(types(true), "R-1", "L-2"), "external_reference_number")
			wantFieldError(write(types(true), "R-2", "L-1"), "line_reference_code")

			activate(types(false)) // no longer unique: both indexes are dropped
			if names := append(uniqueNames(parent, "external_reference_number"), uniqueNames(child, "line_reference_code")...); len(names) != 0 {
				t.Fatalf("unique indexes left after the fields stopped being unique: %v", names)
			}
			if err := write(types(false), "R-1", "L-1"); err != nil {
				t.Fatalf("a repeated value of fields that are no longer unique: %v", err)
			}
		})
	}
}
