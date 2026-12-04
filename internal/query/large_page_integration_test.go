//go:build integration

package query

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"

	"github.com/asenawritescode/kora/internal/db"
)

// A query declaring limit 500 serves 600 rows as one page of 500 and one of 100,
// in order, with no repeat, on real MySQL and PostgreSQL.
func TestRunLargePageOnRealDatabases(t *testing.T) {
	cases := []struct{ name, env, create string }{
		{"mysql", "KORA_QUERY_TEST_MYSQL_DSN", "CREATE TABLE `tabBigRow` (name VARCHAR(40) PRIMARY KEY, owner VARCHAR(40))"},
		{"postgres", "KORA_QUERY_TEST_POSTGRES_DSN", `CREATE TABLE "tabBigRow" (name VARCHAR(40) PRIMARY KEY, owner VARCHAR(40))`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dsn := os.Getenv(tc.env)
			if dsn == "" {
				t.Skip("set " + tc.env)
			}
			conn, err := sql.Open(tc.name, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			d := db.Resolve(tc.name)
			tbl := d.QuoteIdent("tabBigRow")
			_, _ = conn.Exec("DROP TABLE " + tbl)
			if _, err := conn.Exec(tc.create); err != nil {
				t.Fatal(err)
			}
			defer func() { _, _ = conn.Exec("DROP TABLE " + tbl) }() // best-effort cleanup of a scratch table
			ins := db.Rebind(d, "INSERT INTO "+tbl+" VALUES (?,?)")
			for i := 0; i < 600; i++ {
				if _, err := conn.Exec(ins, fmt.Sprintf("R%04d", i), "u"); err != nil {
					t.Fatal(err)
				}
			}
			list := &Definition{Name: "big", Source: "BigRow", Fields: []string{"name"}, Limit: 500, Sort: []Sort{{Field: "name"}}}
			var sizes []int
			seen := map[any]bool{}
			req := Request{FullRead: true}
			for pages := 0; pages < 4; pages++ {
				p, err := Run(context.Background(), conn, d, list, req)
				if err != nil {
					t.Fatal(err)
				}
				sizes = append(sizes, len(p.Rows))
				for _, r := range p.Rows {
					if seen[r["name"]] {
						t.Fatalf("repeated row %v", r["name"])
					}
					seen[r["name"]] = true
				}
				if p.Next == nil {
					break
				}
				req.Cursor = p.Next
			}
			if len(sizes) != 2 || sizes[0] != 500 || sizes[1] != 100 || len(seen) != 600 {
				t.Fatalf("page sizes = %v, rows = %d", sizes, len(seen))
			}
		})
	}
}
