//go:build integration

package site

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/asenawritescode/kora/contract"
	kdb "github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/kernel"
	"github.com/asenawritescode/kora/internal/outbox"
	"github.com/asenawritescode/kora/internal/policy"
	"github.com/asenawritescode/kora/internal/query"
)

func TestPOSZReportAcrossDialects(t *testing.T) {
	for _, tc := range []struct{ driver, env string }{
		{"mysql", "KORA_SITE_DISPOSABLE_MYSQL_DSN"},
		{"postgres", "KORA_SITE_DISPOSABLE_POSTGRES_DSN"},
	} {
		t.Run(tc.driver, func(t *testing.T) {
			dsn := os.Getenv(tc.env)
			if dsn == "" {
				t.Skipf("set %s", tc.env)
			}
			conn, name := posDB(t, tc.driver, dsn)
			runPOSZReport(t, tc.driver, conn, name)
		})
	}
}

// runPOSZReport closes three till sessions and reads the Z report queries: each
// close takes the next Z-NNNN number, a refused close takes none, and the report
// reads the closed till's figures, sales and pay-outs.
func runPOSZReport(t *testing.T, driver string, conn *sql.DB, dbName string) {
	ctx := context.Background()
	dialect := kdb.Resolve(driver)
	if err := BootstrapSystemTables(ctx, conn, dialect); err != nil {
		t.Fatal(err)
	}
	reg := doctype.NewRegistry()
	const siteName = "pos-zreport.example.test"
	if err := ImportConfig(conn, reg, dbName, siteName, filepath.Join("..", "..", "config", "pos"), dialect); err != nil {
		t.Fatal(err)
	}
	cmds := kernel.NewCommandRegistry()
	for _, pack := range []string{"inventory", "pos"} {
		defs, err := kernel.ParseCommandDir(filepath.Join("..", "..", "config", pack, "commands"))
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range defs {
			d.InputSchema = contract.SchemaRef{ID: "pos.zreport." + d.Name + ".in", Version: 1}
			d.OutputSchema = contract.SchemaRef{ID: "pos.zreport." + d.Name + ".out", Version: 1}
			if err := cmds.Register(d); err != nil {
				t.Fatal(err)
			}
		}
	}
	k := kernel.New(dialect, outbox.NewSQLWriter(dialect))
	k.Commands = cmds
	k.CommandSchemas = allowAllPOSSchemas{}
	actor := contract.ActorContext{PrincipalID: "Administrator", PrincipalType: contract.PrincipalHuman, Site: siteName, Roles: posAdminRoles, AuthenticatedAt: time.Now()}
	execution, err := policy.NewVerifiedExecution(contract.TenantID(siteName), actor)
	if err != nil {
		t.Fatal(err)
	}
	scope := contract.BusinessScope{TenantID: contract.TenantID(siteName), Kind: contract.ScopeKindTenant}
	exec := func(command string, payload any) (map[string]any, *contract.Error) {
		raw, _ := json.Marshal(payload)
		oc := kernel.OperationContext{
			Site: siteName, User: "Administrator", UserRole: doctype.AdminRole, Roles: posAdminRoles, Actor: actor,
			Execution: execution, TenantID: contract.TenantID(siteName), BusinessScope: scope, Source: kernel.SourceIntegration,
		}
		if strings.HasPrefix(command, "pos.") {
			me, merr := contract.NewCommandModuleExecution(scope, "pos.core", "pos.core", 1, command, command)
			if merr != nil {
				t.Fatal(merr)
			}
			oc.ModuleExecution = &me
		}
		res, cerr := k.Execute(ctx, conn, reg, kernel.Operation{Command: command, Payload: raw, Context: oc})
		var out map[string]any
		_ = json.Unmarshal(res.Data, &out)
		return out, cerr
	}
	must := func(command string, payload any) map[string]any {
		t.Helper()
		out, cerr := exec(command, payload)
		if cerr != nil {
			t.Fatalf("%s: %+v", command, cerr)
		}
		return out
	}
	table := func(n string) string { return dialect.QuoteIdent(reg.Get(n).RawTableName()) }
	str := func(q string, args ...any) string {
		t.Helper()
		var s sql.NullString
		if err := conn.QueryRow(kdb.Rebind(dialect, q), args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return s.String
	}
	id := func(doc string, data map[string]any) string {
		raw, _ := json.Marshal(data)
		return fmt.Sprint(must(kernel.CommandRecordCreate, kernel.RecordCreatePayload{Doctype: doc, Data: raw})["name"])
	}
	loc := id("Location", map[string]any{"location_name": "Main"})
	register := id("Register", map[string]any{"register_name": "Front", "location": loc, "enabled": 1})
	tea := id("Item", map[string]any{"item_name": "Tea", "uom": "Nos", "price": 100})
	id("Stock Balance", map[string]any{"item": tea, "location": loc, "quantity": 50, "reorder_level": 1})
	pay := posPayments(t, conn, dialect, siteName)
	open := func(float int) (shift, till string) {
		t.Helper()
		out := must("pos.open_session", map[string]any{"data": map[string]any{"register": register, "location": loc, "opening_float": float}})
		shift = fmt.Sprint(out["steps"].([]any)[0].(map[string]any)["name"])
		return shift, str("SELECT name FROM "+table("Till Session")+" WHERE shift = ?", shift)
	}
	sell := func(till string, qty int, payments ...map[string]any) {
		t.Helper()
		must("pos.record_sale", map[string]any{"data": map[string]any{
			"register": register, "till_session": till, "location": loc, "currency": "KES", "payments": payments,
			"items": []map[string]any{{"item": tea, "quantity": qty, "unit_price": 100, "amount": 100 * qty}}}})
	}
	zNumber := func(till string) string {
		return str("SELECT z_number FROM "+table("Till Session")+" WHERE name = ?", till)
	}
	num := func(v any) decimal.Decimal {
		t.Helper()
		d, err := decimal.NewFromString(fmt.Sprint(v))
		if err != nil {
			t.Fatalf("not a number %v: %v", v, err)
		}
		return d
	}
	run := func(name, till string, req query.Request) []map[string]any {
		t.Helper()
		defs, err := query.LoadDir(filepath.Join("..", "..", "config", "pos", "queries"), reg)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range defs {
			if d.Name != name {
				continue
			}
			req.Input, req.Now = map[string]any{"till_session": till}, time.Now()
			pg, err := query.Run(ctx, conn, dialect, d, req)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			return pg.Rows
		}
		t.Fatalf("query %s missing", name)
		return nil
	}
	owner := query.Request{FullRead: true, Actor: "Administrator"}

	// Till 1: 300 cash and 200 card, a 30 transport pay-out and a 40 wages pay-out.
	// Expected cash 500 + 300 - 70 = 730; counted 700, leaving 200 in the drawer.
	shift1, till1 := open(500)
	if got := zNumber(till1); got != "" {
		t.Fatalf("an open till already has Z number %q", got)
	}
	sell(till1, 3, pay("cash", 300))
	card := pay("cash", 200)
	card["method"] = "Card"
	sell(till1, 2, card)
	for _, m := range []map[string]any{{"reason": "Transport", "amount": 30}, {"reason": "Wages", "amount": 40}} {
		m["till_session"] = till1
		must("pos.record_pay_out", map[string]any{"data": m})
	}
	if rows := run("z_report", till1, owner); len(rows) != 0 {
		t.Fatalf("z_report of an open till = %v, want none", rows)
	}
	must("pos.close_session", map[string]any{"data": map[string]any{
		"shift": shift1, "closing_count": 700, "left_in_drawer": 200, "difference_reason": "Wrong change given"}})
	if got := zNumber(till1); got != "Z-0001" {
		t.Fatalf("first Z number = %q, want Z-0001", got)
	}

	rows := run("z_report", till1, owner)
	if len(rows) != 1 {
		t.Fatalf("z_report rows = %v", rows)
	}
	h := rows[0]
	for field, want := range map[string]string{"z_number": "Z-0001", "name": till1, "register": register, "cashier": "Administrator", "difference_reason": "Wrong change given"} {
		if fmt.Sprint(h[field]) != want {
			t.Fatalf("z_report.%s = %v, want %s", field, h[field], want)
		}
	}
	for field, want := range map[string]string{"opening_float": "500", "expected_cash": "730", "closing_count": "700", "variance": "-30", "left_in_drawer": "200", "taken_out": "500"} {
		if !num(h[field]).Equal(decimal.RequireFromString(want)) {
			t.Fatalf("z_report.%s = %v, want %s", field, h[field], want)
		}
	}
	if fmt.Sprint(h["creation"]) == "" || fmt.Sprint(h["closed_at"]) == "" || fmt.Sprint(h["creation"]) == "<nil>" || fmt.Sprint(h["closed_at"]) == "<nil>" {
		t.Fatalf("z_report opened/closed = %v / %v", h["creation"], h["closed_at"])
	}
	sales := run("z_report_sales", till1, owner)
	if len(sales) != 1 || !num(sales[0]["sale_count"]).Equal(decimal.NewFromInt(2)) || !num(sales[0]["gross"]).Equal(decimal.NewFromInt(500)) {
		t.Fatalf("z_report_sales = %v, want 2 sales gross 500", sales)
	}
	payouts := map[string]string{}
	for _, r := range run("z_report_payouts", till1, owner) {
		payouts[fmt.Sprint(r["reason"])] = fmt.Sprintf("%v/%v", r["payout_count"], num(r["total"]))
	}
	if len(payouts) != 2 || payouts["Transport"] != "1/30" || payouts["Wages"] != "1/40" {
		t.Fatalf("z_report_payouts = %v", payouts)
	}
	methods := map[string]string{}
	for _, r := range run("payments_by_method", till1, owner) {
		methods[fmt.Sprint(r["method"])] = fmt.Sprint(num(r["total"]))
	}
	if len(methods) != 2 || methods["Cash"] != "300" || methods["Card"] != "200" {
		t.Fatalf("by method = %v", methods)
	}

	// Till 2 closes with no sales and no pay-outs: the next number and an empty report.
	shift2, till2 := open(200)
	must("pos.close_session", map[string]any{"data": map[string]any{"shift": shift2, "closing_count": 200}})
	if got := zNumber(till2); got != "Z-0002" {
		t.Fatalf("second Z number = %q, want Z-0002", got)
	}
	empty := run("z_report_sales", till2, owner)
	if len(empty) != 1 || !num(empty[0]["sale_count"]).IsZero() {
		t.Fatalf("z_report_sales of a till with no sales = %v", empty)
	}
	if empty[0]["gross"] != nil && !num(empty[0]["gross"]).IsZero() {
		t.Fatalf("empty gross = %v", empty[0]["gross"])
	}
	if rows := run("z_report_payouts", till2, owner); len(rows) != 0 {
		t.Fatalf("z_report_payouts of an untouched till = %v", rows)
	}

	// A refused close (the shift is already closed) takes no number: till 3 is Z-0003.
	if _, cerr := exec("pos.close_session", map[string]any{"data": map[string]any{"shift": shift2, "closing_count": 1}}); cerr == nil {
		t.Fatal("second close of a closed till accepted")
	}
	if n := str("SELECT COUNT(*) FROM " + table("Z Report")); n != "2" {
		t.Fatalf("Z Report rows after a refused close = %s, want 2", n)
	}
	shift3, till3 := open(100)
	must("pos.close_session", map[string]any{"data": map[string]any{"shift": shift3, "closing_count": 100}})
	if got := zNumber(till3); got != "Z-0003" {
		t.Fatalf("third Z number = %q, want Z-0003", got)
	}

	// One Z report per till session, and a cashier who is not this till's owner sees nothing.
	if n := str("SELECT COUNT(DISTINCT till_session) FROM " + table("Z Report")); n != "3" {
		t.Fatalf("distinct tills with a Z report = %s, want 3", n)
	}
	if rows := run("z_report", till1, query.Request{Actor: "cashier-2"}); len(rows) != 0 {
		t.Fatalf("z_report leaked %d rows to another cashier", len(rows))
	}
}
