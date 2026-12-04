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
)

// TestPOSHeldCloseAcrossDialects closes a till with held sales on it: the cashier's
// keep or void for each listed sale is stamped on the sale, a sale not listed stays
// held, and a list that names a sale which is not Held on the till's register, or
// that is already paid, refuses the whole close.
func TestPOSHeldCloseAcrossDialects(t *testing.T) {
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
			runPOSHeldClose(t, tc.driver, conn, name)
		})
	}
}

func runPOSHeldClose(t *testing.T, driver string, conn *sql.DB, dbName string) {
	ctx := context.Background()
	dialect := kdb.Resolve(driver)
	if err := BootstrapSystemTables(ctx, conn, dialect); err != nil {
		t.Fatal(err)
	}
	reg := doctype.NewRegistry()
	const siteName = "pos-held-close.example.test"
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
			d.InputSchema = contract.SchemaRef{ID: "pos.heldclose." + d.Name + ".in", Version: 1}
			d.OutputSchema = contract.SchemaRef{ID: "pos.heldclose." + d.Name + ".out", Version: 1}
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
	// exec runs one POS command; key, when set, is the device's idempotency key.
	exec := func(command, key string, payload any) (map[string]any, *contract.Error) {
		raw, _ := json.Marshal(payload)
		oc := kernel.OperationContext{
			Site: siteName, User: "Administrator", UserRole: doctype.AdminRole, Roles: posAdminRoles, Actor: actor,
			Execution: execution, TenantID: contract.TenantID(siteName), BusinessScope: scope, Source: kernel.SourceIntegration,
			IdempotencyKey: key,
		}
		me, merr := contract.NewCommandModuleExecution(scope, "pos.core", "pos.core", 1, command, command)
		if merr != nil {
			t.Fatal(merr)
		}
		oc.ModuleExecution = &me
		res, cerr := k.Execute(ctx, conn, reg, kernel.Operation{Command: command, Payload: raw, Context: oc})
		var out map[string]any
		_ = json.Unmarshal(res.Data, &out)
		return out, cerr
	}
	must := func(command string, payload any) map[string]any {
		t.Helper()
		out, cerr := exec(command, "", payload)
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
	money := func(q string, args ...any) string {
		d, err := decimal.NewFromString(str(q, args...))
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return d.String()
	}
	front := id("Register", map[string]any{"register_name": "Front", "location": loc, "enabled": 1})
	back := id("Register", map[string]any{"register_name": "Back", "location": loc, "enabled": 1})
	tea := id("Item", map[string]any{"item_name": "Tea", "uom": "Nos", "price": 100})
	id("Stock Balance", map[string]any{"item": tea, "location": loc, "quantity": 50, "reorder_level": 1})
	payCash := posPayments(t, conn, dialect, siteName)

	// open starts a till on a register and reserves its numbers; hold and pay use the till they are given.
	type till struct {
		register, shift, name, prefix string
		first                         int64
	}
	open := func(register string) till {
		out := must("pos.open_session", map[string]any{"data": map[string]any{"register": register, "location": loc, "opening_float": 500}})
		tl := till{register: register, shift: fmt.Sprint(out["steps"].([]any)[0].(map[string]any)["name"])}
		tl.name = str("SELECT name FROM "+table("Till Session")+" WHERE shift = ?", tl.shift)
		must("pos.reserve_numbers", map[string]any{"data": map[string]any{"till_session": tl.name}})
		if err := conn.QueryRow(kdb.Rebind(dialect, "SELECT prefix, first_number FROM _kora_number_block WHERE owner = ?"), tl.name).Scan(&tl.prefix, &tl.first); err != nil {
			t.Fatal(err)
		}
		return tl
	}
	number := func(tl till, n int) string { return fmt.Sprintf("%s%05d", tl.prefix, tl.first+int64(n)) }
	hold := func(tl till, n int) string {
		t.Helper()
		num := number(tl, n)
		must("pos.hold_sale", map[string]any{"data": map[string]any{
			"register": tl.register, "till_session": tl.name, "location": loc, "sale_number": num,
			"held_name": "07:55 AM", "held_at": "2026-11-18 07:55:00", "held_by": "Joseph K.",
			"items": []map[string]any{{"item": tea, "quantity": 1, "unit_price": 100, "amount": 100}},
		}})
		return num
	}
	pay := func(tl till, num string) {
		t.Helper()
		must("pos.record_sale", map[string]any{"data": map[string]any{
			"register": tl.register, "till_session": tl.name, "location": loc, "sale_number": num, "currency": "KES",
			"items":    []map[string]any{{"item": tea, "quantity": 1, "unit_price": 100, "amount": 100}},
			"payments": []map[string]any{payCash("cash", 100)},
		}})
	}
	choose := func(pairs ...string) []map[string]any {
		var out []map[string]any
		for i := 0; i < len(pairs); i += 2 {
			out = append(out, map[string]any{"sale": pairs[i], "action": pairs[i+1]})
		}
		return out
	}
	closeTill := func(tl till, held []map[string]any) *contract.Error {
		data := map[string]any{"shift": tl.shift, "closing_count": 600}
		if held != nil {
			data["held"] = held
		}
		_, cerr := exec("pos.close_session", "", map[string]any{"data": data})
		return cerr
	}
	status := func(num string) string { return str("SELECT status FROM "+table("Sale")+" WHERE name = ?", num) }
	stamp := func(num string) string {
		return str("SELECT COALESCE(held_close_action, '') FROM "+table("Sale")+" WHERE name = ?", num) + "/" +
			str("SELECT COALESCE(held_closed_session, '') FROM "+table("Sale")+" WHERE name = ?", num)
	}
	refusal := "Only a held sale of this till's register can be kept or voided at close"

	// The back register holds one sale and closes without a list: its sale stays held, unstamped.
	back1 := open(back)
	heldBack := hold(back1, 0)
	if cerr := closeTill(back1, nil); cerr != nil {
		t.Fatalf("close with no held list: %+v", cerr)
	}
	if status(heldBack) != "Held" || stamp(heldBack) != "/" {
		t.Fatalf("unlisted held sale = %s %s, want Held and unstamped", status(heldBack), stamp(heldBack))
	}

	front1 := open(front)
	var held [6]string
	for n := range held {
		held[n] = hold(front1, n)
	}
	pay(front1, held[5])
	stockBefore := money("SELECT quantity FROM "+table("Stock Balance")+" WHERE item = ? AND location = ?", tea, loc)
	cashBefore := money("SELECT expected_cash FROM "+table("Till Session")+" WHERE name = ?", front1.name)

	// A paid sale, another register's held sale, and a sale that does not exist each refuse the whole close.
	for name, list := range map[string][]map[string]any{
		"already paid":   choose(held[0], "Void", held[5], "Keep"),
		"other register": choose(held[0], "Void", heldBack, "Void"),
		"unknown sale":   choose(held[0], "Void", "SALE-NOPE", "Keep"),
		"already voided": choose(held[0], "Void", held[0], "Void"),
	} {
		if cerr := closeTill(front1, list); cerr == nil || !strings.Contains(cerr.Message, refusal) {
			t.Fatalf("%s: close = %+v, want the refusal %q", name, cerr, refusal)
		}
		if st := str("SELECT status FROM "+table("Till Session")+" WHERE name = ?", front1.name); st != "Open" {
			t.Fatalf("%s: till status = %s, want Open", name, st)
		}
		if status(held[0]) != "Held" || stamp(held[0]) != "/" || status(heldBack) != "Held" || status(held[5]) != "Paid" || stamp(held[5]) != "/" {
			t.Fatalf("%s: a refused close changed a sale", name)
		}
	}

	// Void one, keep one, leave the rest unlisted.
	if cerr := closeTill(front1, choose(held[0], "Void", held[1], "Keep")); cerr != nil {
		t.Fatalf("close with a keep and a void: %+v", cerr)
	}
	if st := str("SELECT status FROM "+table("Till Session")+" WHERE name = ?", front1.name); st != "Closed" {
		t.Fatalf("till status = %s, want Closed", st)
	}
	for _, c := range []struct{ sale, status, stamp string }{
		{held[0], "Void", "Voided/" + front1.name},
		{held[1], "Held", "Kept/" + front1.name},
		{held[2], "Held", "/"},
		{held[3], "Held", "/"},
		{held[5], "Paid", "/"},
	} {
		if status(c.sale) != c.status || stamp(c.sale) != c.stamp {
			t.Fatalf("sale %s = %s %s, want %s %s", c.sale, status(c.sale), stamp(c.sale), c.status, c.stamp)
		}
	}
	// Voiding takes no stock and no cash.
	if got := money("SELECT quantity FROM "+table("Stock Balance")+" WHERE item = ? AND location = ?", tea, loc); got != stockBefore {
		t.Fatalf("stock = %s, want %s unchanged", got, stockBefore)
	}
	if got := money("SELECT expected_cash FROM "+table("Till Session")+" WHERE name = ?", front1.name); got != cashBefore {
		t.Fatalf("expected cash = %s, want %s unchanged", got, cashBefore)
	}

}
