//go:build integration

package orm

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/disposabledb"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/schema"
)

// A child list filtered on parent reads the matching rows through the child table's
// parent index, which activation creates for new and existing child tables, instead of
// scanning every row of every parent table. 2,000 parents x 15 rows. Run against
// disposable servers: KORA_ORM_DISPOSABLE_MYSQL_DSN and KORA_ORM_DISPOSABLE_POSTGRES_DSN.
func TestChildListUsesParentIndex(t *testing.T) {
	const parents, rowsPerParent = 2000, 15
	for _, c := range []struct{ driver, env, explain, scan string }{
		{"mysql", "KORA_ORM_DISPOSABLE_MYSQL_DSN", "EXPLAIN FORMAT=TREE ", "Table scan on tabSale__lines"},
		{"postgres", "KORA_ORM_DISPOSABLE_POSTGRES_DSN", "EXPLAIN ", `Seq Scan on "tabSale__lines"`},
	} {
		t.Run(c.driver, func(t *testing.T) {
			dsn := strings.TrimSpace(os.Getenv(c.env))
			if dsn == "" {
				t.Skip("set " + c.env + " to a disposable server")
			}
			database := disposabledb.Open(t, c.driver, dsn)
			dialect := db.Resolve(c.driver)
			line := &doctype.DocType{Name: "Sale Line", IsChildTable: true, Fields: []doctype.Field{{Fieldname: "item", Fieldtype: "Data"}}}
			sale := &doctype.DocType{Name: "Sale", Fields: []doctype.Field{{Fieldname: "lines", Fieldtype: "Table", Options: line.Name}}}
			refund := &doctype.DocType{Name: "Refund", Fields: []doctype.Field{{Fieldname: "items", Fieldtype: "Table", Options: line.Name}}}
			index := db.GeneratedIndex{Kind: db.PlainIndex, Table: "tabSale__lines", Field: "parent"}.Name(db.LimitOf(dialect))
			registry := doctype.NewRegistry()
			for _, dt := range []*doctype.DocType{line, sale, refund} {
				registry.Register(dt)
			}
			activate := func(wantIndex bool) {
				t.Helper()
				snapshot := &doctype.ConfigSnapshot{DocTypes: []*doctype.DocType{line, sale, refund}}
				statements, err := schema.PlanSnapshotActivation(database.DB, database.Name, dialect, registry, snapshot, "", "rev")
				if err != nil {
					t.Fatalf("plan: %v", err)
				}
				if got := strings.Contains(strings.Join(statements, ";"), index); got != wantIndex {
					t.Fatalf("plan creates the parent index = %v, want %v: %v", got, wantIndex, statements)
				}
				if err = schema.ApplySnapshotActivationDDL(context.Background(), database.DB, dialect, statements); err != nil {
					t.Fatalf("apply: %v", err)
				}
			}
			activate(true)
			// An existing child table without the index gets it at the next activation.
			if _, err := database.DB.Exec(dialect.DropIndex("tabSale__lines", index)); err != nil {
				t.Fatal(err)
			}
			activate(true)
			activate(false)
			seedChildRows(t, database.DB, dialect, "tabSale__lines", sale.Name, "lines", parents, rowsPerParent)
			seedChildRows(t, database.DB, dialect, "tabRefund__items", refund.Name, "items", 1, 2)
			for _, table := range []string{"tabSale__lines", "tabRefund__items"} {
				if _, err := database.DB.Exec("ANALYZE TABLE " + dialect.QuoteIdent(table)); c.driver == "mysql" && err != nil {
					t.Fatal(err)
				}
				if _, err := database.DB.Exec("ANALYZE " + dialect.QuoteIdent(table)); c.driver == "postgres" && err != nil {
					t.Fatal(err)
				}
			}

			manager := &TxManager{DB: database.DB, Registry: registry, Dialect: dialect}
			q := ChildListQuery{
				Parents: []ChildParent{{DocType: sale, Field: "lines"}, {DocType: refund, Field: "items"}},
				Filters: `[["parent","=","P-01000"]]`, Limit: 20,
			}
			_, query, args, err := manager.childListSQL(line, childListColumns(line), q)
			if err != nil {
				t.Fatal(err)
			}
			plan := explain(t, database.DB, c.explain+db.Rebind(dialect, query), append(args, q.Limit, q.Offset)...)
			t.Logf("plan:\n%s", plan)
			if !strings.Contains(plan, index) || strings.Contains(plan, c.scan) {
				t.Fatalf("filtered child list does not use the parent index:\n%s", plan)
			}

			start := time.Now()
			docs, total, err := manager.GetChildList(line, q)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("parent-filtered child list over %d rows: %s", parents*rowsPerParent+2, time.Since(start))
			if total != rowsPerParent || len(docs) != rowsPerParent || fmt.Sprint(docs[rowsPerParent-1].Fields["item"]) != "P-01000/14" {
				t.Fatalf("filtered list = %d rows of %d, last %v", len(docs), total, docs[len(docs)-1].Fields)
			}
			// Paging across both tables: per-branch limits keep the union's order and total.
			docs, total, err = manager.GetChildList(line, ChildListQuery{Parents: q.Parents, OrderBy: "parenttype asc, parent asc, idx asc", Limit: 3, Offset: 1})
			if err != nil {
				t.Fatal(err)
			}
			got := make([]string, len(docs))
			for i, d := range docs {
				got[i] = fmt.Sprintf("%v:%v", d.Fields["parenttype"], d.Fields["item"])
			}
			if total != parents*rowsPerParent+2 || strings.Join(got, ",") != "Refund:P-00000/1,Sale:P-00000/0,Sale:P-00000/1" {
				t.Fatalf("page = %v of %d", got, total)
			}
		})
	}
}

// seedChildRows writes rowsPerParent rows for each of parents parent records into table.
func seedChildRows(t *testing.T, database *sql.DB, dialect db.Dialect, table, parentType, field string, parents, rowsPerParent int) {
	t.Helper()
	const columns = 11
	names := []string{"name", "owner", "creation", "modified", "modified_by", "doc_status", "idx", "parent", "parentfield", "parenttype", "item"}
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = dialect.QuoteIdent(n)
	}
	row := "(" + strings.TrimSuffix(strings.Repeat("?, ", columns), ", ") + ")"
	now := time.Now()
	var marks []string
	var args []any
	flush := func() {
		if len(marks) == 0 {
			return
		}
		query := fmt.Sprintf("INSERT INTO %s (%s) VALUES %s", dialect.QuoteIdent(table), strings.Join(quoted, ", "), strings.Join(marks, ", ")) //nolint:gosec // identifiers quoted by the dialect
		if _, err := database.Exec(db.Rebind(dialect, query), args...); err != nil {
			t.Fatal(err)
		}
		marks, args = marks[:0], args[:0]
	}
	for p := range parents {
		parent := fmt.Sprintf("P-%05d", p)
		for i := range rowsPerParent {
			marks = append(marks, row)
			args = append(args, fmt.Sprintf("%s-%s-%d", table, parent, i), "u1", now, now, "u1", 0, i, parent, field, parentType, fmt.Sprintf("%s/%d", parent, i))
		}
		if len(marks) >= 500 {
			flush()
		}
	}
	flush()
}

// explain returns the query plan as text, one line per plan row.
func explain(t *testing.T, database *sql.DB, query string, args ...any) string {
	t.Helper()
	rows, err := database.Query(query, args...)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var line string
		if err = rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, line)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(lines, "\n")
}
