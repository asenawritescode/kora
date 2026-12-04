//go:build integration

package query

import (
	"context"
	"database/sql"
	"os"
	"testing"

	"github.com/asenawritescode/kora/internal/db"
	_ "github.com/go-sql-driver/mysql"
	_ "github.com/lib/pq"
)

// user_names joins _kora_user on real MySQL and PostgreSQL: names resolve, a missing user or an
// empty full_name reads as null, and the id column is unchanged.
func TestRunUserNamesOnRealDatabases(t *testing.T) {
	tail := map[string]string{"mysql": " ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci", "postgres": ""}
	cases := []struct{ name, driver, env string }{
		{"mysql", "mysql", "KORA_QUERY_TEST_MYSQL_DSN"},
		{"postgres", "postgres", "KORA_QUERY_TEST_POSTGRES_DSN"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dsn := os.Getenv(tc.env)
			if dsn == "" {
				t.Skip("set " + tc.env)
			}
			conn, err := sql.Open(tc.driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			d := db.Resolve(tc.name)
			sess, users := d.QuoteIdent("tabTillSession"), d.QuoteIdent("_kora_user")
			for _, s := range []string{
				"DROP TABLE IF EXISTS " + sess,
				"DROP TABLE IF EXISTS " + users,
				"CREATE TABLE " + users + " (name VARCHAR(140) PRIMARY KEY, full_name VARCHAR(255) NOT NULL DEFAULT '')" + tail[tc.name],
				"CREATE TABLE " + sess + " (name VARCHAR(40) PRIMARY KEY, cashier VARCHAR(140), owner VARCHAR(140), creation VARCHAR(30))" + tail[tc.name],
			} {
				if _, execErr := conn.Exec(s); execErr != nil {
					t.Fatal(execErr)
				}
			}
			t.Cleanup(func() {
				_, _ = conn.Exec("DROP TABLE " + sess)  // best-effort cleanup
				_, _ = conn.Exec("DROP TABLE " + users) // best-effort cleanup
			})
			inserts := []struct {
				q    string
				args []any
			}{
				{"INSERT INTO " + users + " VALUES (?, ?), (?, ?)", []any{"joseph", "Joseph K.", "blank", ""}},
				{"INSERT INTO " + sess + " VALUES (?, ?, ?, ?), (?, ?, ?, ?), (?, ?, ?, ?)", []any{"T1", "joseph", "amina", "1", "T2", "blank", "joseph", "2", "T3", "gone", "joseph", "3"}},
			}
			for _, in := range inserts {
				if _, execErr := conn.Exec(db.Rebind(d, in.q), in.args...); execErr != nil {
					t.Fatal(execErr)
				}
			}
			def := &Definition{Name: "sessions", Source: "TillSession", Fields: []string{"name", "cashier", "owner"}, UserNames: []string{"cashier", "owner"},
				Limit: 5, OwnerField: "owner", Sort: []Sort{{Field: "creation"}}}
			p, err := Run(context.Background(), conn, d, def, Request{FullRead: true})
			if err != nil {
				t.Fatal(err)
			}
			want := []map[string]any{
				{"name": "T1", "cashier": "joseph", "owner": "amina", "cashier_name": "Joseph K.", "owner_name": nil},
				{"name": "T2", "cashier": "blank", "owner": "joseph", "cashier_name": nil, "owner_name": "Joseph K."},
				{"name": "T3", "cashier": "gone", "owner": "joseph", "cashier_name": nil, "owner_name": "Joseph K."},
			}
			if len(p.Rows) != len(want) {
				t.Fatalf("rows = %v", p.Rows)
			}
			for i, w := range want {
				for k, v := range w {
					if p.Rows[i][k] != v {
						t.Errorf("row %d %s = %v, want %v", i, k, p.Rows[i][k], v)
					}
				}
			}
			// The owner fence still binds to the qualified column.
			p, err = Run(context.Background(), conn, d, def, Request{Actor: "amina"})
			if err != nil || len(p.Rows) != 1 || p.Rows[0]["name"] != "T1" {
				t.Fatalf("owner fence: %v %v", p, err)
			}
		})
	}
}
