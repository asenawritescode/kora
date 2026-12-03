package outbox

import (
	"context"
	"database/sql"
	"reflect"
	"testing"

	"github.com/asenawritescode/kora/contract"
	kdb "github.com/asenawritescode/kora/internal/db"
)

// receiptAndQuarantine is the part of every consumer's due clause that
// excludes received and quarantined events.
const receiptAndQuarantine = `NOT EXISTS (SELECT 1 FROM _kora_outbox_receipt r WHERE r.consumer_name=? AND r.event_id=o.id) AND NOT EXISTS (SELECT 1 FROM _kora_outbox_delivery_failure f WHERE f.consumer_name=? AND f.event_id=o.id AND f.quarantined=TRUE)`

// TestConsumerQueryIsBuiltFromDueClauses pins the dispatch selection for every
// kind of consumer to the statement it had before it was built from per-consumer
// due clauses, and each clause to its consumer's filter.
func TestConsumerQueryIsBuiltFromDueClauses(t *testing.T) {
	d := NewDispatcher(nil, kdb.Resolve("mysql"))
	noop := func(context.Context, contract.EventEnvelope) error { return nil }
	tx := func(context.Context, *sql.Tx, contract.EventEnvelope) error { return nil }
	d.Register("a-all", noop)
	if err := d.RegisterForTypes("b-types", []string{"y.created", "x.created"}, noop); err != nil {
		t.Fatal(err)
	}
	if err := d.RegisterForPatterns("c-pattern", []string{"kora.%.after!_insert"}, noop); err != nil {
		t.Fatal(err)
	}
	if err := d.RegisterTransactionalForTypes("d-tx-types", []string{"z.paid"}, tx); err != nil {
		t.Fatal(err)
	}
	if err := d.RegisterTransactional("e-tx-all", tx); err != nil {
		t.Fatal(err)
	}
	query, args, ok := d.consumerQuery(25)
	// The statement the selection had before it was built from due clauses.
	want := `SELECT o.id FROM _kora_outbox o WHERE (` + receiptAndQuarantine + ` OR  (o.event_type IN (?,?)) AND ` + receiptAndQuarantine + ` OR (o.event_type LIKE ? ESCAPE '!') AND ` + receiptAndQuarantine + ` OR  (o.event_type IN (?)) AND ` + receiptAndQuarantine + ` OR ` + receiptAndQuarantine + `) ORDER BY o.created_at,o.id LIMIT ?`
	wantArgs := []any{"a-all", "a-all", "x.created", "y.created", "b-types", "b-types", "kora.%.after!_insert", "c-pattern", "c-pattern", "z.paid", "d-tx-types", "d-tx-types", "e-tx-all", "e-tx-all", 25}
	if !ok || query != want || !reflect.DeepEqual(args, wantArgs) {
		t.Fatalf("consumer query = (%q, %#v, %t)", query, args, ok)
	}
	for _, tc := range []struct {
		name, clause string
		args         []any
	}{
		{"a-all", receiptAndQuarantine, []any{"a-all", "a-all"}},
		{"b-types", ` (o.event_type IN (?,?)) AND ` + receiptAndQuarantine, []any{"x.created", "y.created", "b-types", "b-types"}},
		{"c-pattern", `(o.event_type LIKE ? ESCAPE '!') AND ` + receiptAndQuarantine, []any{"kora.%.after!_insert", "c-pattern", "c-pattern"}},
		{"d-tx-types", ` (o.event_type IN (?)) AND ` + receiptAndQuarantine, []any{"z.paid", "d-tx-types", "d-tx-types"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clause, args, ok := d.dueClause(tc.name)
			if !ok || clause != tc.clause || !reflect.DeepEqual(args, tc.args) {
				t.Fatalf("due clause = (%q, %#v, %t)", clause, args, ok)
			}
		})
	}
}
