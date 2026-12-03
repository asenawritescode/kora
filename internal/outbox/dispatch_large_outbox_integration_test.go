//go:build integration

package outbox

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/db"
)

const (
	largeOutboxRows       = 50_000
	largeOutboxPending    = 10
	largeOutboxConsumer   = "large-outbox-consumer"
	largeOutboxSortBuffer = "32768" // the MySQL minimum; one wide payload no longer fits
)

// TestDispatchOnLargeOutbox seeds 50k events, most already received, with
// payloads wider than a small MySQL sort buffer. The dispatcher must still
// deliver the unreceived events oldest first: the selection may not sort rows
// that carry their payload.
func TestDispatchOnLargeOutbox(t *testing.T) {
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
			if tc.driver == "mysql" {
				cfg, err := mysql.ParseDSN(dsn)
				if err != nil {
					t.Fatal("parse MySQL DSN:", err)
				}
				if cfg.Params == nil {
					cfg.Params = map[string]string{}
				}
				cfg.Params["sort_buffer_size"] = largeOutboxSortBuffer
				dsn = cfg.FormatDSN()
			}
			database := openIsolatedDatabase(t, tc.driver, dsn)
			for _, statement := range tc.ddl {
				if _, err := database.Exec(statement); err != nil {
					t.Fatalf("create outbox tables: %v\n%s", err, statement)
				}
			}
			dialect := db.Resolve(tc.driver)
			want := seedLargeOutbox(t, database, dialect)
			var got []string
			dispatcher := NewDispatcher(database, dialect)
			dispatcher.Register(largeOutboxConsumer, func(_ context.Context, event contract.EventEnvelope) error {
				got = append(got, event.ID)
				return nil
			})
			// Each pass examines one dispatch window from the consumer's position.
			started := time.Now()
			passes := 0
			for len(got) < largeOutboxPending && passes < largeOutboxRows/dispatchWindow+2 {
				if _, err := dispatcher.Run(context.Background(), 25); err != nil {
					t.Fatalf("dispatch on a %d-row outbox: %v", largeOutboxRows, err)
				}
				passes++
			}
			t.Logf("%s: %d dispatch passes over %d rows took %s", tc.name, passes, largeOutboxRows, time.Since(started))
			if strings.Join(got, ",") != strings.Join(want, ",") {
				t.Fatalf("delivered %v, want %v oldest first", got, want)
			}
			if processed, err := dispatcher.Run(context.Background(), 25); err != nil || processed != 0 {
				t.Fatalf("second pass = (%d, %v), want nothing left", processed, err)
			}
		})
	}
}

// seedLargeOutbox inserts largeOutboxRows events with ~1 KiB payloads, every
// thousandth one 256 KiB, and receipts for all but the newest
// largeOutboxPending. The pending rows are inserted newest first, so only the
// created_at order delivers them as returned.
func seedLargeOutbox(t *testing.T, database *sql.DB, dialect db.QueryDialect) []string {
	t.Helper()
	base := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Millisecond)
	ids := make([]string, largeOutboxRows)
	for i := range ids {
		ids[i] = contract.NewEventID()
	}
	small := strings.Repeat("x", 1<<10)
	wide := strings.Repeat("y", 256<<10)
	insert := func(from, to int) {
		marks := make([]string, 0, to-from)
		args := make([]any, 0, (to-from)*5)
		for i := from; i < to; i++ {
			pad := small
			if i%1000 == 0 || i == largeOutboxRows-largeOutboxPending {
				pad = wide
			}
			event := contract.EventEnvelope{ID: ids[i], Type: "record.updated", Version: 1, Source: "engine", Site: "tenant-a",
				AggregateType: "record", AggregateID: ids[i], OccurredAt: base, Data: json.RawMessage(`{"pad":"` + pad + `"}`)}
			payload, err := json.Marshal(event)
			if err != nil {
				t.Fatal("marshal event:", err)
			}
			marks = append(marks, "(?, 'tenant-a', ?, 'record.updated', 'record', ?, 'published', ?, ?)")
			args = append(args, ids[i], int64(i+1), ids[i], string(payload), base.Add(time.Duration(i)*time.Millisecond))
		}
		query := `INSERT INTO _kora_outbox (id, site, source_sequence, event_type, aggregate_type, aggregate_id, status, payload, created_at) VALUES ` + strings.Join(marks, ",")
		if _, err := database.Exec(db.Rebind(dialect, query), args...); err != nil {
			t.Fatalf("seed outbox rows %d-%d: %v", from, to, err)
		}
	}
	for i := largeOutboxRows - 1; i >= largeOutboxRows-largeOutboxPending; i-- {
		insert(i, i+1)
	}
	for from := 0; from < largeOutboxRows-largeOutboxPending; from += 500 {
		insert(from, min(from+500, largeOutboxRows-largeOutboxPending))
	}
	if _, err := database.Exec(db.Rebind(dialect, `INSERT INTO _kora_outbox_receipt (consumer_name, event_id, site)
		SELECT ?, id, site FROM _kora_outbox WHERE source_sequence <= ?`), largeOutboxConsumer, int64(largeOutboxRows-largeOutboxPending)); err != nil {
		t.Fatal("seed receipts:", err)
	}
	return ids[largeOutboxRows-largeOutboxPending:]
}
