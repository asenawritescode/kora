package engine

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/asenawritescode/kora/contract"
	kdb "github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/outbox"
)

// TestDispatchPassRetriesFailedSelection proves a failed dispatch selection is
// logged at error level with its message and the consumer, and retried after a
// growing backoff until it succeeds or the worker's context ends, instead of
// waiting for the next write or sweep.
func TestDispatchPassRetriesFailedSelection(t *testing.T) {
	sortErr := errors.New("Error 1038 (HY001): Out of sort memory, consider increasing server sort buffer size")
	for _, tc := range []struct {
		name      string
		failures  int
		stopAfter int // waits before the context ends; -1 never
		wantWaits []time.Duration
		wantErr   bool
	}{
		{name: "recovers after backoff", failures: 2, stopAfter: -1, wantWaits: []time.Duration{time.Second, 2 * time.Second}},
		{name: "stops when context ends", failures: 1, stopAfter: 0, wantWaits: []time.Duration{time.Second}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()
			dispatcher := outbox.NewDispatcher(database, kdb.Resolve("mysql"))
			dispatcher.Register("engine-webhooks-v1", func(context.Context, contract.EventEnvelope) error { return nil })
			for range tc.failures {
				mock.ExpectQuery(`SELECT COALESCE\(MAX\(last_sequence\), 0\) FROM _kora_tenant_event_sequence`).WillReturnError(sortErr)
			}
			if !tc.wantErr {
				mock.ExpectQuery(`SELECT COALESCE\(MAX\(last_sequence\), 0\) FROM _kora_tenant_event_sequence`).WillReturnRows(sqlmock.NewRows([]string{"s"}).AddRow(0))
				mock.ExpectQuery(`FROM _kora_outbox_dispatch_position`).WillReturnRows(sqlmock.NewRows([]string{"consumer_name", "created_at", "event_id", "checked_sequence"}))
				mock.ExpectExec(`INSERT IGNORE INTO _kora_outbox_dispatch_position`).WillReturnResult(sqlmock.NewResult(0, 0))
				mock.ExpectQuery(`FROM _kora_outbox_dispatch_position`).WillReturnRows(sqlmock.NewRows([]string{"consumer_name", "created_at", "event_id", "checked_sequence"}))
			}
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			var waits []time.Duration
			pass := dispatchPass{dispatcher: dispatcher, wait: func(_ context.Context, delay time.Duration) bool {
				waits = append(waits, delay)
				return tc.stopAfter < 0 || len(waits) <= tc.stopAfter
			}}

			processed, err := pass.run(context.Background())
			if processed != 0 || (err != nil) != tc.wantErr || (tc.wantErr && !errors.Is(err, outbox.ErrDispatchSelection)) {
				t.Fatalf("pass = (%d, %v), want error %v", processed, err, tc.wantErr)
			}
			if len(waits) != len(tc.wantWaits) || (len(waits) > 0 && waits[len(waits)-1] != tc.wantWaits[len(tc.wantWaits)-1]) {
				t.Fatalf("backoff waits = %v, want %v", waits, tc.wantWaits)
			}
			text := logs.String()
			if strings.Count(text, "level=ERROR") != tc.failures || !strings.Contains(text, "Out of sort memory") || !strings.Contains(text, "engine-webhooks-v1") {
				t.Fatalf("logs = %q, want %d error lines naming the consumer and the selection error", text, tc.failures)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
