//go:build integration

package query

import (
	"context"
	"database/sql"
	"os"
	"testing"

	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
	_ "github.com/go-sql-driver/mysql"
	_ "github.com/lib/pq"
)

// The till queries return the cashier's display name beside the unchanged login id, run from the
// real pos pack on real MySQL and PostgreSQL.
func TestPOSPackPeopleNamesOnRealDatabases(t *testing.T) {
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
			defs := loadPOSDefs(t)
			users, sess, sale := d.QuoteIdent("_kora_user"), d.QuoteIdent("tabTill Session"), d.QuoteIdent("tabSale")
			for _, s := range []string{
				"DROP TABLE IF EXISTS " + sess, "DROP TABLE IF EXISTS " + sale, "DROP TABLE IF EXISTS " + users,
				"CREATE TABLE " + users + " (name VARCHAR(140) PRIMARY KEY, full_name VARCHAR(255) NOT NULL DEFAULT '')" + tail[tc.name],
				"CREATE TABLE " + sess + " (name VARCHAR(40) PRIMARY KEY, shift VARCHAR(40), register VARCHAR(140), location VARCHAR(140), cashier VARCHAR(140), status VARCHAR(20), opening_float VARCHAR(20), expected_cash VARCHAR(20), closing_count VARCHAR(20), left_in_drawer VARCHAR(20), closed_at VARCHAR(30), creation VARCHAR(30))" + tail[tc.name],
				"CREATE TABLE " + sale + " (name VARCHAR(40) PRIMARY KEY, register VARCHAR(140), location VARCHAR(140), till_session VARCHAR(40), customer VARCHAR(140), total VARCHAR(20), status VARCHAR(20), creation VARCHAR(30), owner VARCHAR(140))" + tail[tc.name],
			} {
				if _, execErr := conn.Exec(s); execErr != nil {
					t.Fatal(execErr)
				}
			}
			t.Cleanup(func() {
				for _, tbl := range []string{sess, sale, users} {
					_, _ = conn.Exec("DROP TABLE " + tbl) // best-effort cleanup
				}
			})
			for _, in := range []struct {
				q    string
				args []any
			}{
				{"INSERT INTO " + users + " VALUES (?, ?)", []any{"joseph", "Joseph"}},
				{"INSERT INTO " + sess + " VALUES (?,?,?,?,?,?,?,?,?,?,?,?), (?,?,?,?,?,?,?,?,?,?,?,?)", []any{
					"TS1", "SH1", "R1", "L1", "joseph", "Open", "5", "15", nil, nil, nil, "2026-11-06 08:00:00",
					"TS0", "SH0", "R1", "L1", "joseph", "Closed", "5", "5", "5", "5", "2026-11-05 18:00:00", "2026-11-05 08:00:00"}},
				{"INSERT INTO " + sale + " VALUES (?,?,?,?,?,?,?,?,?)", []any{"S1", "R1", "L1", "TS1", "C1", "10", "Paid", "2026-11-06 09:00:00", "joseph"}},
			} {
				if _, execErr := conn.Exec(db.Rebind(d, in.q), in.args...); execErr != nil {
					t.Fatal(execErr)
				}
			}
			runs := []struct {
				query, field string
				req          Request
				id           string
			}{
				{"my_session", "cashier", Request{Actor: "joseph"}, "TS1"},
				{"last_close", "cashier", Request{FullRead: true, Input: map[string]any{"register": "R1"}}, "TS0"},
				{"x_report_session", "cashier", Request{FullRead: true, Input: map[string]any{"till_session": "TS1"}}, "TS1"},
				{"my_sales", "owner", Request{Actor: "joseph"}, "S1"},
				{"refund_lookup", "owner", Request{FullRead: true, Input: map[string]any{"receipt": "S1", "location": "L1"}}, "S1"},
			}
			for _, r := range runs {
				p, runErr := Run(context.Background(), conn, d, defs[r.query], r.req)
				if runErr != nil || len(p.Rows) != 1 {
					t.Fatalf("%s: %v %v", r.query, p, runErr)
				}
				row := p.Rows[0]
				if row["name"] != r.id || row[r.field] != "joseph" || row[r.field+"_name"] != "Joseph" {
					t.Errorf("%s row = %v, want id joseph and name Joseph", r.query, row)
				}
			}
		})
	}
}

func loadPOSDefs(t *testing.T) map[string]*Definition {
	t.Helper()
	dts, err := doctype.ParseDirectory("../../config/pos/doctypes")
	if err != nil {
		t.Fatal(err)
	}
	reg := doctype.NewRegistry()
	for _, dt := range dts {
		reg.Register(dt)
	}
	defs, err := LoadDir("../../config/pos/queries", reg)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*Definition{}
	for _, def := range defs {
		out[def.Name] = def
	}
	return out
}
