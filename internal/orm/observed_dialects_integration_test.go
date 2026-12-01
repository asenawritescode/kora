//go:build integration

package orm

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/disposabledb"
	"github.com/asenawritescode/kora/internal/doctype"
)

func TestLiveObserveAcrossDialects(t *testing.T) {
	for _, tc := range []struct{ driver, env, decimal string }{
		{"mysql", "KORA_CONFIG_DISPOSABLE_MYSQL_DSN", "DECIMAL(18,6)"},
		{"postgres", "KORA_CONFIG_DISPOSABLE_POSTGRES_DSN", "NUMERIC(18,6)"},
	} {
		t.Run(tc.driver, func(t *testing.T) {
			dsn := strings.TrimSpace(os.Getenv(tc.env))
			if dsn == "" {
				t.Skipf("set %s to a disposable database", tc.env)
			}
			database := disposabledb.Open(t, tc.driver, dsn).DB
			dialect := db.Resolve(tc.driver)
			dt := &doctype.DocType{Name: "Ticket", Module: "Desk", Fields: []doctype.Field{
				{Fieldname: "state", Fieldtype: "Select", Options: "Open\nClosed"},
				{Fieldname: "amount", Fieldtype: "Currency"},
				{Fieldname: "secret", Fieldtype: "Select", Options: "A", Hidden: true},
				{Fieldname: "note", Fieldtype: "Data"},
			}}
			table := dialect.QuoteIdent(dt.RawTableName())
			if _, err := database.Exec(fmt.Sprintf("CREATE TABLE %s (name VARCHAR(140) PRIMARY KEY, creation TIMESTAMP NOT NULL, state VARCHAR(140), amount %s, secret VARCHAR(140), note VARCHAR(140))", table, tc.decimal)); err != nil {
				t.Fatal(err)
			}
			insert := db.Rebind(dialect, fmt.Sprintf("INSERT INTO %s (name, creation, state, amount, secret) VALUES (?, %s, ?, ?, 'A')", table, dialect.NowMinusSeconds()))
			seed := func(name string, ageSeconds int, state string, amount float64) {
				if _, err := database.Exec(insert, name, ageSeconds, state, amount); err != nil {
					t.Fatal(err)
				}
			}
			for i := 1; i <= 3; i++ {
				seed(fmt.Sprintf("OLD-%d", i), 100*24*3600, "Expired", 9000) // outside 90 days
				seed(fmt.Sprintf("STALE-%d", i), 10*24*3600, "Stale", 8000)  // inside 90 days, beyond the 500 newest
			}
			for i := 1; i <= 500; i++ {
				state := "Open"
				if i%4 == 0 {
					state = "Closed"
				}
				seed(fmt.Sprintf("NEW-%03d", i), 60+i, state, float64(i))
			}
			observed, err := Observe(context.Background(), database, dialect, dt)
			if err != nil {
				t.Fatal(err)
			}
			if observed.Records != 500 {
				t.Fatalf("records = %d, want the 500 newest", observed.Records)
			}
			if counts := observed.Fields["state"].OptionCounts; len(counts) != 2 || counts["Open"] != 375 || counts["Closed"] != 125 {
				t.Fatalf("option counts = %v", counts)
			}
			amount := observed.Fields["amount"]
			if amount.P50 == nil || *amount.P50 != 250 || amount.P75 == nil || *amount.P75 != 375 {
				t.Fatalf("amount percentiles = %+v", amount)
			}
			if _, found := observed.Fields["secret"]; found {
				t.Fatal("hidden field was observed")
			}
			if _, found := observed.Fields["note"]; found || len(observed.Fields) != 2 {
				t.Fatalf("fields = %v", observed.Fields)
			}
		})
	}
}
