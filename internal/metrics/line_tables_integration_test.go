//go:build integration

package metrics

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/disposabledb"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/eventstream"
	"github.com/asenawritescode/kora/internal/facts"
	"github.com/asenawritescode/kora/internal/outbox"
	"github.com/asenawritescode/kora/internal/tenanttime"
)

// twoTableOrders are Order types with an items table and a payments table; both child tables have a kind
// field, so the payments one is a renamed dimension. Expected on 18 Nov: items Goods 30, Service 5;
// payments Cash 20, Card 15, and Cash with the Main account 20 (one hop through the account); orders paid
// in cash 1, by card 2.
func twoTableOrders() []*doctype.DocType {
	return []*doctype.DocType{
		{Name: "Order", Fields: []doctype.Field{
			{Fieldname: "posting_date", Fieldtype: "Date"},
			{Fieldname: "items", Fieldtype: "Table", Options: "Order Item"},
			{Fieldname: "payments", Fieldtype: "Table", Options: "Order Payment"},
		}, Facts: &doctype.FactModel{Time: "posting_date", Lines: "items",
			Measures: []doctype.FactMeasure{{Field: "items.amount", Name: "item_amount"}, {Field: "payments.amount", Name: "paid"}},
			Dimensions: []doctype.FactDimension{{Field: "items.kind"}, {Field: "payments.kind", Name: "pay_kind"},
				{Field: "payments.account"}}}},
		{Name: "Order Item", IsChildTable: true, Fields: []doctype.Field{
			{Fieldname: "kind", Fieldtype: "Select", Options: "Goods\nService"}, {Fieldname: "amount", Fieldtype: "Currency"}}},
		{Name: "Order Payment", IsChildTable: true, Fields: []doctype.Field{
			{Fieldname: "kind", Fieldtype: "Select", Options: "Cash\nCard"}, {Fieldname: "amount", Fieldtype: "Currency"},
			{Fieldname: "account", Fieldtype: "Link", Options: "Account"}}},
		{Name: "Account", Fields: []doctype.Field{{Fieldname: "bank", Fieldtype: "Data"}}},
	}
}

// TestLineTableDimensionsAcrossDialects groups each line table's sum by its own dimensions: the primary
// table, a renamed dimension of the second table, and a path through the second table's Link.
func TestLineTableDimensionsAcrossDialects(t *testing.T) {
	tests := []struct {
		driver, envVar string
	}{
		{"mysql", "KORA_METRICS_DISPOSABLE_MYSQL_DSN"},
		{"postgres", "KORA_METRICS_DISPOSABLE_POSTGRES_DSN"},
	}
	for _, tc := range tests {
		t.Run(tc.driver, func(t *testing.T) {
			dsn := os.Getenv(tc.envVar)
			if dsn == "" {
				t.Skipf("set %s to run", tc.envVar)
			}
			database := disposabledb.Open(t, tc.driver, dsn)
			dialect := db.Resolve(tc.driver)
			ctx := context.Background()
			dts := twoTableOrders()
			for _, stmt := range []string{
				"CREATE TABLE " + dialect.QuoteIdent("tabOrder") + " (name VARCHAR(140) NOT NULL PRIMARY KEY, owner VARCHAR(140) NOT NULL, creation TIMESTAMP NOT NULL)",
				"CREATE TABLE " + dialect.QuoteIdent("tabAccount") + " (name VARCHAR(140) NOT NULL PRIMARY KEY, bank VARCHAR(140) NOT NULL)",
				"INSERT INTO " + dialect.QuoteIdent("tabAccount") + " (name, bank) VALUES ('A1', 'Main'), ('A2', 'Other')",
				"CREATE TABLE _kora_site_setting (site VARCHAR(140) NOT NULL, setting_key VARCHAR(140) NOT NULL, setting_value VARCHAR(140) NOT NULL, PRIMARY KEY (site, setting_key))",
			} {
				if _, err := database.DB.ExecContext(ctx, stmt); err != nil {
					t.Fatalf("setup %q: %v", stmt, err)
				}
			}
			writeTwoTableOrders(t, database.DB, dialect, dts[0])
			cat, names, err := NewCatalog(nil, dts).WithAdHoc([]AdHoc{{Model: "Order", Agg: aggSum, Field: "item_amount"}, {Model: "Order", Agg: aggSum, Field: "paid"}, {Model: "Order", Agg: aggCount}})
			if err != nil {
				t.Fatal(err)
			}
			engine := Engine{DB: database.DB, Dialect: dialect, Catalog: cat}
			day := tenanttime.Date{Year: 2026, Month: 11, Day: 18}
			cases := []struct {
				metric, dim string
				want        map[string]string
			}{
				{names[0], "items.kind", map[string]string{"Goods": "30", "Service": "5"}},
				{names[1], "payments.pay_kind", map[string]string{"Cash": "20", "Card": "15"}},
				{names[1], "payments.account.bank", map[string]string{"Main": "20", "Other": "15"}},
				{names[2], "payments.pay_kind", map[string]string{"Cash": "1", "Card": "2"}},
			}
			for _, c := range cases {
				res, err := engine.Query(ctx, Query{Metrics: []string{c.metric}, Dimensions: []string{c.dim}, From: day, To: day,
					Grain: GrainRange, Scope: Scope{Joinable: map[string]bool{"Account": true}}})
				if err != nil {
					t.Fatalf("%s: %v", c.dim, err)
				}
				got := map[string]string{}
				for _, row := range res.Rows {
					got[fmt.Sprint(row.Group[0])] = row.Values[0].Decimal.String()
				}
				if fmt.Sprint(got) != fmt.Sprint(c.want) {
					t.Errorf("%s = %v, want %v", c.dim, got, c.want)
				}
			}
		})
	}
}

// writeTwoTableOrders consumes two orders through the fact builder, each an insert event with both tables.
func writeTwoTableOrders(t *testing.T, conn *sql.DB, dialect db.Dialect, dt *doctype.DocType) {
	t.Helper()
	ctx := context.Background()
	reg := doctype.NewRegistry()
	reg.Register(dt)
	builder := &facts.Builder{DB: conn, Dialect: dialect, Registry: reg}
	row := func(name string, fields ...any) map[string]any {
		m := map[string]any{"name": name}
		for i := 0; i+1 < len(fields); i += 2 {
			m[fields[i].(string)] = fields[i+1]
		}
		return m
	}
	orders := []map[string]any{
		{"posting_date": "2026-11-18",
			"items":    []any{row("I1", "kind", "Goods", "amount", "20"), row("I2", "kind", "Service", "amount", "5")},
			"payments": []any{row("P1", "kind", "Cash", "amount", "20", "account", "A1"), row("P2", "kind", "Card", "amount", "5", "account", "A2")}},
		{"posting_date": "2026-11-18",
			"items":    []any{row("I3", "kind", "Goods", "amount", "10")},
			"payments": []any{row("P3", "kind", "Card", "amount", "10", "account", "A2")}},
	}
	for i, data := range orders {
		event := contract.EventEnvelope{
			ID: fmt.Sprintf("evt-%d", i+1), Type: outbox.EventTypeName("Order", eventstream.EventInsert),
			Sequence: contract.Revision(fmt.Sprint(i + 1)), Site: "test", OccurredAt: time.Date(2026, 11, 18, 9, 0, 0, 0, time.UTC),
			Data: contract.MustEncodeData(map[string]any{"table": "Order", "record_id": fmt.Sprintf("ORD-%d", i+1), "data": data}),
		}
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := builder.Consume(ctx, tx, event); err != nil {
			_ = tx.Rollback()
			t.Fatalf("consume order %d: %v", i+1, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
}
