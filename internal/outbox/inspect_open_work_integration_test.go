//go:build integration

package outbox

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/db"
)

// TestInspectOpenWorkWithWidePayloads checks module inspection on events whose
// payloads exceed a small MySQL sort buffer: open and quarantined events are
// reported without sorting their payloads.
func TestInspectOpenWorkWithWidePayloads(t *testing.T) {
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
				cfg.Params["sort_buffer_size"] = "32768"
				dsn = cfg.FormatDSN()
			}
			database := openIsolatedDatabase(t, tc.driver, dsn)
			for _, statement := range tc.ddl {
				if _, err := database.Exec(statement); err != nil {
					t.Fatalf("create outbox tables: %v\n%s", err, statement)
				}
			}
			dialect := db.Resolve(tc.driver)
			wide := strings.Repeat("w", 256<<10)
			insert := func(id, status, source string, created time.Time) {
				event := contract.EventEnvelope{ID: id, Type: "record.updated", Version: 1, Source: source, Site: "tenant-a", OccurredAt: created, Data: json.RawMessage(`{"pad":"` + wide + `"}`)}
				payload, err := json.Marshal(event)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := database.Exec(db.Rebind(dialect, `INSERT INTO _kora_outbox (id, site, event_type, payload, status, created_at) VALUES (?, 'tenant-a', 'record.updated', ?, ?, ?)`), id, string(payload), status, created); err != nil {
					t.Fatal("insert event:", err)
				}
			}
			base := time.Now().UTC().Add(-time.Hour)
			for i, id := range []string{"EVT-OPEN-1", "EVT-OPEN-2", "EVT-OTHER"} {
				source := "billing.ar"
				if id == "EVT-OTHER" {
					source = "sales.orders"
				}
				insert(id, string(StatusPending), source, base.Add(time.Duration(i)*time.Second))
			}
			insert("EVT-QUARANTINED", string(StatusPublished), "billing.ar", base)
			if _, err := database.Exec(db.Rebind(dialect, `INSERT INTO _kora_outbox_delivery_failure (consumer_name, event_id, site, attempts, quarantined, last_error) VALUES ('c', 'EVT-QUARANTINED', 'tenant-a', 8, ?, 'failed')`), true); err != nil {
				t.Fatal("insert quarantined delivery:", err)
			}
			blockers, err := InspectOpenWork(context.Background(), database, dialect, "tenant-a", "billing.ar", 10)
			if err != nil {
				t.Fatal("inspect open work:", err)
			}
			if len(blockers) != 2 || blockers[0].Count != 2 || strings.Join(blockers[0].Examples, ",") != "EVT-OPEN-1,EVT-OPEN-2" ||
				blockers[1].Code != "event_delivery_quarantined" || strings.Join(blockers[1].Examples, ",") != "EVT-QUARANTINED" {
				t.Fatalf("blockers = %+v", blockers)
			}
		})
	}
}
