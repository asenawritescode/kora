//go:build integration

package api

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/asenawritescode/kora/contract"
	kdb "github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/orm"
	"github.com/asenawritescode/kora/internal/policy"
	"github.com/asenawritescode/kora/internal/schema"
	ksite "github.com/asenawritescode/kora/internal/site"
)

// A script listing a child record type reads its rows from every parent table, under the
// parent's read permission, with filters on child and parent-link columns.
func TestScriptGetListOfChildTypeAcrossDialects(t *testing.T) {
	for _, tc := range []struct{ driver, env string }{
		{"mysql", "KORA_API_LIVE_MYSQL_DSN"},
		{"postgres", "KORA_API_LIVE_POSTGRES_DSN"},
	} {
		t.Run(tc.driver, func(t *testing.T) {
			dsn := os.Getenv(tc.env)
			if dsn == "" {
				t.Skipf("set %s to a disposable %s database", tc.env, tc.driver)
			}
			database, dialect := openKernelDialectDatabase(t, tc.driver, dsn)
			if err := ksite.BootstrapSystemTables(context.Background(), database, dialect); err != nil {
				t.Fatal(err)
			}
			suffix := fmt.Sprintf("%x", time.Now().UnixNano())
			site, line, order, ret := "child-list-"+suffix, "Line"+suffix, "Order"+suffix, "Return"+suffix
			registry := doctype.NewRegistry()
			registry.LoadFull([]*doctype.DocType{
				{Name: line, IsChildTable: true, Fields: []doctype.Field{{Fieldname: "item", Fieldtype: "Data"}, {Fieldname: "qty", Fieldtype: "Int"}, {Fieldname: "secret", Fieldtype: "Data", Hidden: true}}},
				{Name: order, Fields: []doctype.Field{{Fieldname: "lines", Fieldtype: "Table", Options: line}}},
				{Name: ret, Fields: []doctype.Field{{Fieldname: "items", Fieldtype: "Table", Options: line}}},
			}, []*doctype.Role{{Name: "Clerk"}, {Name: "Auditor"}}, []*doctype.Permission{
				{Doctype: order, Role: "Clerk", Read: true, IfOwner: true},
				{Doctype: order, Role: "Auditor", Read: true},
				{Doctype: ret, Role: "Auditor", Read: true},
			})
			cleanupKernelDialectRecords(t, database, dialect, site, line, order, ret)
			if err := schema.MigrateSiteFromRegistry(database, site, registry, dialect); err != nil {
				t.Fatal(err)
			}
			seedChildListRows(t, database, dialect, registry, []childListSeed{
				{order, "O-1", "alice", "lines", []string{"apple:1", "pear:2"}},
				{order, "O-2", "bob", "lines", []string{"plum:3"}},
				{ret, "R-1", "alice", "items", []string{"apple:4"}},
			})

			list := func(roles []string, filters map[string]any, orderBy string, limit, offset int) ([]map[string]any, error) {
				actor := contract.ActorContext{PrincipalID: "alice", SubjectUserID: "alice", PrincipalType: contract.PrincipalHuman, Site: site, Roles: roles, AuthenticatedAt: time.Now()}
				execution, err := policy.NewVerifiedExecution(contract.TenantID(site), actor)
				if err != nil {
					t.Fatal(err)
				}
				tx := &orm.TxManager{DB: database, Registry: registry, Dialect: dialect, SiteName: site, Execution: execution, CurrentUser: "alice"}
				return NewScriptProvider(tx, registry, site, nil, nil).GetList(line, filters, orderBy, limit, offset)
			}
			keys := func(rows []map[string]any) string {
				out := make([]string, len(rows))
				for i, row := range rows {
					out[i] = fmt.Sprintf("%v/%v/%v", row["parent"], row["item"], row["qty"])
				}
				return strings.Join(out, ",")
			}

			for _, c := range []struct {
				name    string
				roles   []string
				filters map[string]any
				orderBy string
				limit   int
				offset  int
				want    string
			}{
				{name: "every parent table", roles: []string{"Auditor"}, want: "O-1/apple/1,O-1/pear/2,O-2/plum/3,R-1/apple/4"},
				{name: "parent owner scope, unreadable parent left out", roles: []string{"Clerk"}, want: "O-1/apple/1,O-1/pear/2"},
				{name: "child field filter", roles: []string{"Auditor"}, filters: map[string]any{"item": "apple"}, want: "O-1/apple/1,R-1/apple/4"},
				{name: "parent filter", roles: []string{"Auditor"}, filters: map[string]any{"parent": "O-2"}, want: "O-2/plum/3"},
				{name: "parenttype and parentfield filter", roles: []string{"Auditor"}, filters: map[string]any{"parenttype": ret, "parentfield": "items"}, want: "R-1/apple/4"},
				{name: "order, limit and offset", roles: []string{"Auditor"}, orderBy: "qty desc", limit: 2, offset: 1, want: "O-2/plum/3,O-1/pear/2"},
			} {
				t.Run(c.name, func(t *testing.T) {
					rows, err := list(c.roles, c.filters, c.orderBy, c.limit, c.offset)
					if err != nil {
						t.Fatal(err)
					}
					if got := keys(rows); got != c.want {
						t.Fatalf("rows = %s, want %s", got, c.want)
					}
				})
			}

			rows, err := list([]string{"Auditor"}, map[string]any{"parent": "R-1"}, "", 0, 0)
			if err != nil || len(rows) != 1 || rows[0]["parenttype"] != ret || rows[0]["parentfield"] != "items" {
				t.Fatalf("parent link = %v %v", rows, err)
			}
			if _, hidden := rows[0]["secret"]; hidden {
				t.Fatal("hidden child field was returned")
			}
			if _, err := list(nil, nil, "", 0, 0); err == nil {
				t.Fatal("reader of no parent was not refused")
			}
			if _, err := list([]string{"Auditor"}, map[string]any{"qty; DROP TABLE x": 1}, "", 0, 0); err == nil {
				t.Fatal("unknown filter column was accepted")
			}
		})
	}
}

type childListSeed struct {
	parentType, parent, owner, field string
	rows                             []string // item:qty
}

func seedChildListRows(t *testing.T, database *sql.DB, dialect kdb.Dialect, registry *doctype.Registry, seeds []childListSeed) {
	t.Helper()
	for _, seed := range seeds {
		parentDT := registry.Get(seed.parentType)
		if _, err := database.Exec(kdb.Rebind(dialect, "INSERT INTO "+dialect.QuoteIdent(parentDT.RawTableName())+" (name, owner) VALUES (?, ?)"), seed.parent, seed.owner); err != nil {
			t.Fatal(err)
		}
		insert := kdb.Rebind(dialect, "INSERT INTO "+dialect.QuoteIdent(parentDT.RawChildTableName(seed.field))+
			" (name, owner, idx, parent, parentfield, parenttype, item, qty, secret) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'x')")
		for i, row := range seed.rows {
			item, qty, _ := strings.Cut(row, ":")
			if _, err := database.Exec(insert, fmt.Sprintf("%s-%d", seed.parent, i+1), seed.owner, i+1, seed.parent, seed.field, seed.parentType, item, qty); err != nil {
				t.Fatal(err)
			}
		}
	}
}
