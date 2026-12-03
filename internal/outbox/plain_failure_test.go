package outbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/asenawritescode/kora/contract"
	kdb "github.com/asenawritescode/kora/internal/db"
)

type plainConsumerError struct{}

func (plainConsumerError) Error() string { return "record secret-value rejected" }

// TestDispatcherRecordsPlainWorkerFailure proves a failing plain worker is
// logged once without record contents and recorded as a delivery failure, and
// that a failure to record it stops the pass with an error.
func TestDispatcherRecordsPlainWorkerFailure(t *testing.T) {
	for _, tc := range []struct {
		name      string
		recordErr error
		wantErr   bool
	}{
		{name: "failure recorded", recordErr: nil, wantErr: false},
		{name: "failure not recorded", recordErr: errors.New("disk full"), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			defer slog.SetDefault(previous)
			event := contract.EventEnvelope{ID: "EVT-1", Sequence: "3", Type: "record.updated", Version: 1, Source: "kora.kernel", Site: "tenant-a", Data: json.RawMessage(`{}`)}
			payload, err := json.Marshal(event)
			if err != nil {
				t.Fatal(err)
			}
			dispatcher := NewDispatcher(database, kdb.Resolve("mysql"))
			dispatcher.Register("workflow-record-triggers", func(context.Context, contract.EventEnvelope) error { return plainConsumerError{} })
			mock.ExpectQuery(`SELECT o.id FROM _kora_outbox o`).
				WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(event.ID))
			mock.ExpectQuery(`SELECT payload, source_sequence FROM _kora_outbox WHERE id = \?`).
				WillReturnRows(sqlmock.NewRows([]string{"payload", "source_sequence"}).AddRow(string(payload), int64(3)))
			mock.ExpectQuery(`SELECT COUNT\(\*\) FROM _kora_outbox_receipt`).
				WithArgs("workflow-record-triggers", event.ID).
				WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
			insert := mock.ExpectExec(`INSERT INTO _kora_outbox_delivery_failure .* ON DUPLICATE KEY UPDATE attempts=attempts\+1`).
				WithArgs("workflow-record-triggers", event.ID, event.Site, false, "record secret-value rejected", sqlmock.AnyArg(), 8)
			if tc.recordErr != nil {
				insert.WillReturnError(tc.recordErr)
			} else {
				insert.WillReturnResult(sqlmock.NewResult(1, 1))
			}
			processed, err := dispatcher.Run(context.Background(), 1)
			if processed != 0 || (err != nil) != tc.wantErr {
				t.Fatalf("Run = (%d, %v), want nothing processed and error=%t", processed, err, tc.wantErr)
			}
			if tc.wantErr && !errors.Is(err, tc.recordErr) {
				t.Fatalf("Run error = %v, want the recording failure", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal("unmet SQL expectations:", err)
			}
			text := logs.String()
			if strings.Count(text, "outbox: local consumer failed") != 1 || !strings.Contains(text, "consumer=workflow-record-triggers") || !strings.Contains(text, "error_type=outbox.plainConsumerError") {
				t.Fatalf("log = %q, want one line naming the consumer and error type", text)
			}
			if strings.Contains(text, "secret-value") {
				t.Fatalf("log leaked record contents: %q", text)
			}
		})
	}
}
