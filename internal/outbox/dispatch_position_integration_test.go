//go:build integration

package outbox

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/db"
)

const (
	positionDeliveredRows = 120_000 // twelve dispatch windows
	positionConsumer      = "position-consumer"
)

// positionFixture is one isolated outbox with a plain consumer whose failures
// the test controls.
type positionFixture struct {
	t          *testing.T
	database   *sql.DB
	driver     string
	dialect    db.QueryDialect
	dispatcher *Dispatcher
	failing    map[string]bool
	delivered  []string
}

// TestDispatchPosition covers the durable per-consumer dispatch position on a
// real MySQL and PostgreSQL database.
func TestDispatchPosition(t *testing.T) {
	for _, tc := range []struct {
		name, env, driver string
		ddl               []string
	}{
		{"mysql", "KORA_OUTBOX_DISPOSABLE_MYSQL_DSN", "mysql", db.OutboxTablesMySQL()},
		{"postgres", "KORA_OUTBOX_DISPOSABLE_POSTGRES_DSN", "postgres", db.OutboxTablesPostgres()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dsn := os.Getenv(tc.env)
			if dsn == "" {
				t.Skipf("set %s to a disposable %s service", tc.env, tc.name)
			}
			for name, scenario := range map[string]func(f *positionFixture){
				"pass examines rows after the position only": scenarioPassIsBounded,
				"failing event holds the position":           scenarioFailingEventHolds,
				"event committed behind the position":        scenarioLateEvent,
				"quarantine replay lowers the position":      scenarioReplayLowers,
			} {
				t.Run(name, func(t *testing.T) {
					database := openIsolatedDatabase(t, tc.driver, dsn)
					database.SetMaxOpenConns(1) // session counters see every dispatch query
					for _, statement := range tc.ddl {
						if _, err := database.Exec(statement); err != nil {
							t.Fatalf("create outbox tables: %v\n%s", err, statement)
						}
					}
					f := &positionFixture{t: t, database: database, driver: tc.driver, dialect: db.Resolve(tc.driver), failing: map[string]bool{}}
					f.dispatcher = NewDispatcher(database, f.dialect)
					f.dispatcher.FailureThreshold = 100
					f.dispatcher.Register(positionConsumer, func(_ context.Context, event contract.EventEnvelope) error {
						if f.failing[event.ID] {
							return errors.New("consumer rejected the event")
						}
						f.delivered = append(f.delivered, event.ID)
						return nil
					})
					scenario(f)
				})
			}
		})
	}
}

// scenarioPassIsBounded drains 120k received events, then checks a pass for
// one new event reads a bounded number of outbox rows.
func scenarioPassIsBounded(f *positionFixture) {
	f.seedReceived(positionDeliveredRows)
	f.drain()
	id := f.append(time.Now().UTC())
	before := f.rowsRead()
	f.run()
	examined := f.rowsRead() - before
	f.t.Logf("%s: one pass over a %d-row outbox read %d rows", f.driver, positionDeliveredRows+1, examined)
	if strings.Join(f.delivered, ",") != id || examined > 500 {
		f.t.Fatalf("delivered %v reading %d rows, want only %s reading a bounded number of rows", f.delivered, examined, id)
	}
}

// scenarioFailingEventHolds checks a failing event keeps the position at it
// while later events are delivered, and is delivered once it succeeds.
func scenarioFailingEventHolds(f *positionFixture) {
	base := time.Now().UTC().Add(-time.Minute)
	first := f.append(base)
	failing := f.append(base.Add(time.Second))
	last := f.append(base.Add(2 * time.Second))
	f.failing[failing] = true
	f.run()
	if got := f.position(); got != failing || strings.Join(f.delivered, ",") != first+","+last {
		f.t.Fatalf("position %s after delivering %v, want it held at the failing event %s", got, f.delivered, failing)
	}
	f.failing[failing] = false
	f.run()
	if got := f.position(); got == failing || len(f.delivered) != 3 || f.delivered[2] != failing {
		f.t.Fatalf("position %s after delivering %v, want the retried event delivered and passed", got, f.delivered)
	}
}

// scenarioLateEvent appends an event whose created_at is before a position
// that already passed it, as a writer copying an older event's time does.
func scenarioLateEvent(f *positionFixture) {
	now := time.Now().UTC()
	f.append(now)
	f.append(now.Add(time.Second))
	f.drain()
	late := f.append(now.Add(-time.Hour))
	f.run()
	if len(f.delivered) != 3 || f.delivered[2] != late {
		f.t.Fatalf("delivered %v, want the late event %s delivered", f.delivered, late)
	}
}

// scenarioReplayLowers quarantines an event, lets the position pass it, then
// replays it.
func scenarioReplayLowers(f *positionFixture) {
	f.dispatcher.FailureThreshold = 1
	base := time.Now().UTC().Add(-time.Minute)
	poisoned := f.append(base)
	f.append(base.Add(time.Second))
	f.failing[poisoned] = true
	f.drain()
	if got := f.position(); got == poisoned || len(f.delivered) != 1 {
		f.t.Fatalf("position %s after delivering %v, want it past the quarantined event", got, f.delivered)
	}
	f.failing[poisoned] = false
	if err := f.dispatcher.ReplayQuarantined(context.Background(), "tenant-a", positionConsumer, poisoned, func(context.Context, string, string, string) error { return nil }); err != nil {
		f.t.Fatal("replay quarantined event:", err)
	}
	f.run()
	if len(f.delivered) != 2 || f.delivered[1] != poisoned {
		f.t.Fatalf("delivered %v, want the replayed event %s delivered", f.delivered, poisoned)
	}
}

func (f *positionFixture) run() int {
	f.t.Helper()
	processed, err := f.dispatcher.Run(context.Background(), 25)
	if err != nil {
		f.t.Fatal("dispatch pass:", err)
	}
	return processed
}

// drain runs passes until the position stops moving.
func (f *positionFixture) drain() {
	f.t.Helper()
	previous := "-"
	for range positionDeliveredRows/dispatchWindow + 10 {
		f.run()
		current := f.position()
		if current == previous {
			return
		}
		previous = current
	}
	f.t.Fatal("dispatch position never settled")
}

func (f *positionFixture) append(occurred time.Time) string {
	f.t.Helper()
	tx, err := f.database.Begin()
	if err != nil {
		f.t.Fatal("begin append:", err)
	}
	event := contract.EventEnvelope{ID: contract.NewEventID(), Type: "record.updated", Version: 1, Source: "engine", Site: "tenant-a",
		AggregateType: "record", AggregateID: "R-1", OccurredAt: occurred, Data: json.RawMessage(`{}`)}
	if err := NewSQLWriter(f.dialect).Append(context.Background(), tx, event); err != nil {
		_ = tx.Rollback()
		f.t.Fatal("append event:", err)
	}
	if err := tx.Commit(); err != nil {
		f.t.Fatal("commit append:", err)
	}
	return event.ID
}

func (f *positionFixture) position() string {
	f.t.Helper()
	var id string
	if err := f.database.QueryRow(db.Rebind(f.dialect, `SELECT event_id FROM _kora_outbox_dispatch_position WHERE consumer_name = ?`), positionConsumer).Scan(&id); err != nil {
		f.t.Fatal("read dispatch position:", err)
	}
	return id
}

// seedReceived inserts n events an hour old, each with a receipt, and sets the
// tenant sequence after them.
func (f *positionFixture) seedReceived(n int) {
	f.t.Helper()
	base := time.Now().UTC().Add(-time.Hour)
	payload := `{"id":"seed","type":"record.updated","version":1,"source":"engine","site":"tenant-a","occurred_at":"2026-01-01T00:00:00Z","data":{}}`
	for from := 0; from < n; from += 1000 {
		marks := make([]string, 0, 1000)
		args := make([]any, 0, 4000)
		for i := from; i < min(from+1000, n); i++ {
			marks = append(marks, "(?, 'tenant-a', ?, 'record.updated', ?, ?)")
			args = append(args, fmt.Sprintf("SEED%022d", i), int64(i+1), payload, base.Add(time.Duration(i)*time.Microsecond))
		}
		f.exec(`INSERT INTO _kora_outbox (id, site, source_sequence, event_type, payload, created_at) VALUES `+strings.Join(marks, ","), args...)
	}
	f.exec(`INSERT INTO _kora_outbox_receipt (consumer_name, event_id, site) SELECT ?, id, site FROM _kora_outbox`, positionConsumer)
	f.exec(`INSERT INTO _kora_tenant_event_sequence (id, last_sequence) VALUES (1, ?)`, int64(n))
	if f.driver == "postgres" {
		f.exec(`ANALYZE`)
	} else {
		f.exec(`ANALYZE TABLE _kora_outbox, _kora_outbox_receipt`)
	}
}

func (f *positionFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.database.Exec(db.Rebind(f.dialect, query), args...); err != nil {
		f.t.Fatalf("%s: %v", query[:min(len(query), 60)], err)
	}
}

// rowsRead returns a counter of rows the session's statements read: MySQL
// handler reads, or PostgreSQL tuples read from the outbox and its receipts.
func (f *positionFixture) rowsRead() int64 {
	f.t.Helper()
	query := `SELECT SUM(variable_value) FROM performance_schema.session_status WHERE variable_name IN ('Handler_read_first','Handler_read_key','Handler_read_next','Handler_read_prev','Handler_read_rnd_next')`
	if f.driver == "postgres" {
		if _, err := f.database.Exec(`SELECT pg_stat_force_next_flush()`); err != nil {
			f.t.Fatal("flush statistics:", err)
		}
		query = `SELECT SUM(COALESCE(seq_tup_read, 0) + COALESCE(idx_tup_fetch, 0)) FROM pg_stat_user_tables WHERE relname IN ('_kora_outbox', '_kora_outbox_receipt') AND schemaname = current_schema()`
	}
	var n float64
	if err := f.database.QueryRow(query).Scan(&n); err != nil {
		f.t.Fatal("read row counters:", err)
	}
	return int64(n)
}
