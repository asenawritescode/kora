//go:build integration

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/orm"
	"github.com/asenawritescode/kora/internal/schema"
	ksite "github.com/asenawritescode/kora/internal/site"
	"github.com/gin-gonic/gin"
)

// Listing a child record type over REST returns its rows from every parent table, under
// the parent's read permission, with the list endpoint's paging, total, search and fields.
func TestRESTListOfChildTypeAcrossDialects(t *testing.T) {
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
			site, line, order, ret := "rest-child-list-"+suffix, "Line"+suffix, "Order"+suffix, "Return"+suffix
			registry := doctype.NewRegistry()
			registry.LoadFull([]*doctype.DocType{
				{Name: line, IsChildTable: true, Fields: []doctype.Field{{Fieldname: "item", Fieldtype: "Data", SearchIndex: true}, {Fieldname: "qty", Fieldtype: "Int"}, {Fieldname: "secret", Fieldtype: "Data", Hidden: true}}},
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
			h := NewHandler(registry, &orm.TxManager{DB: database, Registry: registry, Dialect: dialect, SiteName: site})

			list := func(roles []string, query url.Values) *httptest.ResponseRecorder {
				gin.SetMode(gin.TestMode)
				rec := httptest.NewRecorder()
				ctx, _ := gin.CreateTestContext(rec)
				ctx.Request = httptest.NewRequest(http.MethodGet, "/api/v1/resource/"+url.PathEscape(line)+"?"+query.Encode(), nil)
				ctx.Params = gin.Params{{Key: "doctype", Value: line}}
				ctx.Set("site_name", site)
				ctx.Set("site_db", database)
				ctx.Set("site_registry", registry)
				ctx.Set("site_db_type", tc.driver)
				ctx.Set("policy_execution", integrationTestExecution(t, site, "alice", roles))
				h.HandleList(ctx)
				return rec
			}
			type page struct {
				Data []map[string]any `json:"data"`
				Meta struct {
					DocType string `json:"doctype"`
					Total   int    `json:"total"`
				} `json:"meta"`
			}
			read := func(rec *httptest.ResponseRecorder) page {
				t.Helper()
				var p page
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
					t.Fatal(err)
				}
				return p
			}
			keys := func(p page) string {
				out := make([]string, len(p.Data))
				for i, row := range p.Data {
					out[i] = fmt.Sprintf("%v/%v/%v", row["parent"], row["item"], row["qty"])
				}
				return fmt.Sprintf("%d:%s", p.Meta.Total, strings.Join(out, ","))
			}

			for _, c := range []struct {
				name  string
				roles []string
				query url.Values
				want  string
			}{
				{name: "every parent table", roles: []string{"Auditor"}, want: "4:O-1/apple/1,O-1/pear/2,O-2/plum/3,R-1/apple/4"},
				{name: "parent owner scope, unreadable parent left out", roles: []string{"Clerk"}, want: "2:O-1/apple/1,O-1/pear/2"},
				{name: "filter on child and parent columns", roles: []string{"Auditor"}, query: url.Values{"filters": {`[["item","=","apple"],["parenttype","=","` + ret + `"]]`}}, want: "1:R-1/apple/4"},
				{name: "search", roles: []string{"Auditor"}, query: url.Values{"search": {"pl"}}, want: "1:O-2/plum/3"},
				{name: "order and paging keep the total", roles: []string{"Auditor"}, query: url.Values{"order_by": {"qty desc"}, "limit": {"2"}, "offset": {"1"}}, want: "4:O-2/plum/3,O-1/pear/2"},
			} {
				t.Run(c.name, func(t *testing.T) {
					if got := keys(read(list(c.roles, c.query))); got != c.want {
						t.Fatalf("rows = %s, want %s", got, c.want)
					}
				})
			}

			p := read(list([]string{"Auditor"}, url.Values{"filters": {`[["parent","=","R-1"]]`}}))
			row := p.Data[0]
			if p.Meta.DocType != line || row["parenttype"] != ret || row["parentfield"] != "items" || fmt.Sprint(row["idx"]) != "1" {
				t.Fatalf("parent link = %v meta %+v", row, p.Meta)
			}
			if _, hidden := row["secret"]; hidden {
				t.Fatal("hidden child field was returned")
			}
			p = read(list([]string{"Auditor"}, url.Values{"fields": {`["qty","parent"]`}, "filters": {`[["parent","=","R-1"]]`}}))
			if len(p.Data[0]) != 3 || p.Data[0]["parent"] != "R-1" || p.Data[0]["name"] == nil {
				t.Fatalf("fields selection = %v", p.Data[0])
			}
			if rec := list(nil, nil); rec.Code != http.StatusForbidden {
				t.Fatalf("reader of no parent status = %d, want 403", rec.Code)
			}
			if rec := list([]string{"Auditor"}, url.Values{"filters": {`[["qty; DROP TABLE x","=",1]]`}}); rec.Code == http.StatusOK {
				t.Fatal("unknown filter column was accepted")
			}
		})
	}
}
