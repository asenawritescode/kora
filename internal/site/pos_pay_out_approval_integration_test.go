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

	"github.com/asenawritescode/kora/contract"
	kdb "github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/kernel"
	"github.com/asenawritescode/kora/internal/outbox"
	"github.com/asenawritescode/kora/internal/policy"
	"github.com/asenawritescode/kora/internal/query"
)

// TestPOSPayOutApprovalAcrossDialects answers pay-out requests on both dialects:
// approving moves the cash once by the stored amount, declining moves nothing,
// a Cashier cannot answer, a second answer, a closed till and a short drawer
// are refused.
func TestPOSPayOutApprovalAcrossDialects(t *testing.T) {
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
			runPOSPayOutApproval(t, tc.driver, conn, name)
		})
	}
}

func runPOSPayOutApproval(t *testing.T, driver string, conn *sql.DB, dbName string) {
	ctx := context.Background()
	dialect := kdb.Resolve(driver)
	if err := BootstrapSystemTables(ctx, conn, dialect); err != nil {
		t.Fatal(err)
	}
	reg := doctype.NewRegistry()
	const siteName = "pos-pay-out-approval.example.test"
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
			d.InputSchema = contract.SchemaRef{ID: "pos.pay-out-approval." + d.Name + ".in", Version: 1}
			d.OutputSchema = contract.SchemaRef{ID: "pos.pay-out-approval." + d.Name + ".out", Version: 1}
			if err := cmds.Register(d); err != nil {
				t.Fatal(err)
			}
		}
	}
	k := kernel.New(dialect, outbox.NewSQLWriter(dialect))
	k.Commands = cmds
	k.CommandSchemas = allowAllPOSSchemas{}
	scope := contract.BusinessScope{TenantID: contract.TenantID(siteName), Kind: contract.ScopeKindTenant}
	// as runs a command for one user holding one role.
	as := func(user, role string) func(string, any) (map[string]any, *contract.Error) {
		actor := contract.ActorContext{PrincipalID: user, PrincipalType: contract.PrincipalHuman, Site: siteName, Roles: []string{role}, AuthenticatedAt: time.Now()}
		execution, err := policy.NewVerifiedExecution(contract.TenantID(siteName), actor)
		if err != nil {
			t.Fatal(err)
		}
		return func(command string, payload any) (map[string]any, *contract.Error) {
			raw, _ := json.Marshal(payload)
			oc := kernel.OperationContext{
				Site: siteName, User: user, UserRole: role, Roles: actor.Roles, Actor: actor,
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
	}
	admin, cashier, manager, owner := as("Administrator", doctype.AdminRole), as("cashier1", "Cashier"), as("manager1", "Manager"), as("owner1", "Owner")
	must := func(run func(string, any) (map[string]any, *contract.Error), command string, payload any) map[string]any {
		t.Helper()
		out, cerr := run(command, payload)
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
	create := func(doc string, data map[string]any) string {
		raw, _ := json.Marshal(data)
		return fmt.Sprint(must(admin, kernel.CommandRecordCreate, kernel.RecordCreatePayload{Doctype: doc, Data: raw})["name"])
	}
	loc := create("Location", map[string]any{"location_name": "Main"})
	register := create("Register", map[string]any{"register_name": "Front", "location": loc, "enabled": 1})
	opened := must(cashier, "pos.open_session", map[string]any{"data": map[string]any{"register": register, "location": loc, "opening_float": 500}})
	shift := fmt.Sprint(opened["steps"].([]any)[0].(map[string]any)["name"])
	till := str("SELECT name FROM "+table("Till Session")+" WHERE shift = ?", shift)

	number := func(column string) float64 {
		var f float64
		if _, err := fmt.Sscan(str("SELECT "+column+" FROM "+table("Till Session")+" WHERE name = ?", till), &f); err != nil {
			t.Fatalf("%s: %v", column, err)
		}
		return f
	}
	want := func(label, column string, v float64) {
		t.Helper()
		if got := number(column); got != v {
			t.Fatalf("%s: %s = %v, want %v", label, column, got, v)
		}
	}
	movement := func(name, column string) string {
		return str("SELECT "+column+" FROM "+table("Cash Movement")+" WHERE name = ?", name)
	}
	ask := func(amount int) string {
		t.Helper()
		out := must(cashier, "pos.request_pay_out", map[string]any{"data": map[string]any{
			"till_session": till, "reason": "Stock purchase", "amount": amount, "note": "asking"}})
		return fmt.Sprint(out["steps"].([]any)[0].(map[string]any)["name"])
	}
	answer := func(run func(string, any) (map[string]any, *contract.Error), command, name string, extra map[string]any) *contract.Error {
		data := map[string]any{"movement": name}
		for key, v := range extra {
			data[key] = v
		}
		_, cerr := run("pos."+command, map[string]any{"data": data})
		return cerr
	}
	rows := func(name string, input map[string]any) []map[string]any {
		t.Helper()
		defs, err := query.LoadDir(filepath.Join("..", "..", "config", "pos", "queries"), reg)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range defs {
			if d.Name != name {
				continue
			}
			pg, err := query.Run(ctx, conn, dialect, d, query.Request{FullRead: true, Actor: "owner1", Now: time.Now(), Input: input})
			if err != nil {
				t.Fatal(err)
			}
			return pg.Rows
		}
		t.Fatalf("query %s missing", name)
		return nil
	}

	// A request for more than the drawer holds is refused on approval and stays waiting.
	big := ask(1500)
	want("open", "expected_cash", 500)
	if cerr := answer(manager, "approve_pay_out", big, nil); cerr == nil || !strings.Contains(cerr.Message, "would fall below") {
		t.Fatalf("approving more than the drawer holds: %+v", cerr)
	}
	if got := movement(big, "status"); got != "Waiting" {
		t.Fatalf("status after refused approval = %q, want Waiting", got)
	}
	want("not enough cash", "payout_count", 0)

	// A Cashier cannot approve or decline, whoever asked.
	must(cashier, "pos.record_pay_in", map[string]any{"data": map[string]any{"till_session": till, "reason": "Owner added cash", "amount": 2000, "note": "float"}})
	want("after pay-in", "expected_cash", 2500)
	for _, command := range []string{"approve_pay_out", "decline_pay_out"} {
		if cerr := answer(cashier, command, big, nil); cerr == nil {
			t.Fatalf("a Cashier ran %s", command)
		}
	}
	if got := movement(big, "status"); got != "Waiting" {
		t.Fatalf("status after cashier attempts = %q, want Waiting", got)
	}

	// The owner's list names the waiting request.
	waiting := rows("waiting_pay_outs", map[string]any{})
	if len(waiting) != 1 || fmt.Sprint(waiting[0]["name"]) != big || fmt.Sprint(waiting[0]["register"]) != register ||
		fmt.Sprint(waiting[0]["till_session"]) != till || fmt.Sprint(waiting[0]["cashier"]) != "cashier1" ||
		!strings.HasPrefix(fmt.Sprint(waiting[0]["amount"]), "1500") || fmt.Sprint(waiting[0]["reason"]) != "Stock purchase" {
		t.Fatalf("waiting_pay_outs = %v", waiting)
	}
	if _, ok := waiting[0]["cashier_name"]; !ok {
		t.Fatalf("waiting_pay_outs lacks cashier_name: %v", waiting[0])
	}

	// A Manager approves: the cash moves once, by the stored amount, whatever the call says.
	if cerr := answer(manager, "approve_pay_out", big, map[string]any{"amount": 1}); cerr != nil {
		t.Fatalf("approve: %+v", cerr)
	}
	want("approved", "expected_cash", 1000)
	want("approved", "payout_count", 1)
	want("approved", "payout_total", 1500)
	if got := movement(big, "status"); got != "Approved" {
		t.Fatalf("status = %q, want Approved", got)
	}
	if got := movement(big, "decided_by"); got != "manager1" {
		t.Fatalf("decided_by = %q, want manager1", got)
	}
	if got := movement(big, "decided_at"); got == "" {
		t.Fatal("decided_at not set")
	}
	if got := rows("waiting_pay_outs", map[string]any{}); len(got) != 0 {
		t.Fatalf("waiting_pay_outs after approval = %v", got)
	}

	// A second answer, either way, is refused and nothing moves again.
	for _, command := range []string{"approve_pay_out", "decline_pay_out"} {
		if cerr := answer(owner, command, big, nil); cerr == nil {
			t.Fatalf("second %s was not refused", command)
		}
	}
	want("second answer", "expected_cash", 1000)
	want("second answer", "payout_count", 1)
	want("second answer", "payout_total", 1500)

	// The Owner declines: no cash moves and the decision is stored for the till.
	small := ask(1200)
	if cerr := answer(owner, "decline_pay_out", small, map[string]any{"note": "Not today"}); cerr != nil {
		t.Fatalf("decline: %+v", cerr)
	}
	want("declined", "expected_cash", 1000)
	want("declined", "payout_count", 1)
	for column, v := range map[string]string{"status": "Declined", "decided_by": "owner1", "decision_note": "Not today"} {
		if got := movement(small, column); got != v {
			t.Fatalf("%s = %q, want %q", column, got, v)
		}
	}
	if got := movement(small, "decided_at"); got == "" {
		t.Fatal("decided_at not set on decline")
	}
	if cerr := answer(owner, "approve_pay_out", small, nil); cerr == nil {
		t.Fatal("approving a declined request was not refused")
	}
	asked := rows("pay_out_requests", map[string]any{"till_session": till})
	if len(asked) != 2 {
		t.Fatalf("pay_out_requests = %v, want 2 rows", asked)
	}
	for _, row := range asked {
		if _, ok := row["decided_by_name"]; !ok {
			t.Fatalf("pay_out_requests lacks decided_by_name: %v", row)
		}
	}

	// A request whose till has closed cannot be approved. The till is closed
	// directly here: close_session itself refuses while a request waits.
	late := ask(100)
	if _, err := conn.Exec(kdb.Rebind(dialect, "UPDATE "+table("Till Session")+" SET status = ? WHERE name = ?"), "Closed", till); err != nil {
		t.Fatal(err)
	}
	if cerr := answer(owner, "approve_pay_out", late, nil); cerr == nil || !strings.Contains(cerr.Message+string(cerr.Details), "The till is closed") {
		t.Fatalf("approving on a closed till: %+v", cerr)
	}
	if got := movement(late, "status"); got != "Waiting" {
		t.Fatalf("status after refused approval on closed till = %q, want Waiting", got)
	}
	want("closed till", "expected_cash", 1000)
	want("closed till", "payout_count", 1)
}
