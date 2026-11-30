package ai

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	kdb "github.com/asenawritescode/kora/internal/db"
)

func TestRunStatusTerminal(t *testing.T) {
	for _, tc := range []struct {
		status RunStatus
		want   bool
	}{
		{RunStatusPlanning, false},
		{RunStatusInProgress, false},
		{RunStatusPendingApproval, false},
		{RunStatusPartial, false},
		{RunStatusCompleted, true},
		{RunStatusFailed, true},
		{RunStatusCancelled, true},
		{RunStatus("unknown"), false},
	} {
		t.Run(string(tc.status), func(t *testing.T) {
			if got := tc.status.terminal(); got != tc.want {
				t.Fatalf("%q.terminal() = %v, want %v", tc.status, got, tc.want)
			}
		})
	}
}

func TestUpdateRunUnlessCancelled(t *testing.T) {
	for _, tc := range []struct {
		name          string
		rowsChanged   int64
		storedStatus  string
		wantCancelled bool
		wantRead      bool
	}{
		{name: "open run is updated", rowsChanged: 1, wantCancelled: false},
		{name: "cancelled run is left as it is", rowsChanged: 0, storedStatus: string(RunStatusCancelled), wantCancelled: true, wantRead: true},
		{name: "unchanged open run is not cancelled", rowsChanged: 0, storedStatus: string(RunStatusPlanning), wantCancelled: false, wantRead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock: %v", err)
			}
			defer database.Close()
			ctx := WithDialect(context.Background(), kdb.Resolve("mysql"))
			mock.ExpectExec(`UPDATE _kora_ai_run`).WillReturnResult(sqlmock.NewResult(0, tc.rowsChanged))
			if tc.wantRead {
				mock.ExpectQuery(`SELECT status FROM _kora_ai_run`).WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow(tc.storedStatus))
			}
			cancelled, err := UpdateRunUnlessCancelled(ctx, database, RunRecord{ID: "run-1", Site: "s", Status: string(RunStatusCompleted)})
			if err != nil {
				t.Fatalf("UpdateRunUnlessCancelled: %v", err)
			}
			if cancelled != tc.wantCancelled {
				t.Fatalf("cancelled = %v, want %v", cancelled, tc.wantCancelled)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unexpected statements: %v", err)
			}
		})
	}
}

func TestTrackTurnInterrupt(t *testing.T) {
	for _, tc := range []struct {
		name        string
		interrupt   bool
		afterEnd    bool // the turn has ended before the interrupt
		wantStopped bool
	}{
		{name: "interrupt stops the tracked turn", interrupt: true, wantStopped: true},
		{name: "no interrupt leaves the turn running"},
		// Ending the turn cancels its context; a later interrupt finds nothing registered and must not panic.
		{name: "interrupt after the turn ended is a no-op", interrupt: true, afterEnd: true, wantStopped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runID := "turn-" + tc.name
			turnCtx, endTurn := trackTurn(context.Background(), runID)
			if tc.afterEnd {
				endTurn()
			}
			if tc.interrupt {
				InterruptRun(runID)
			}
			stopped := turnCtx.Err() != nil
			if stopped != tc.wantStopped {
				t.Fatalf("turn stopped = %v, want %v", stopped, tc.wantStopped)
			}
			if !tc.afterEnd {
				endTurn()
			}
		})
	}
}

func TestCancelledOutcomeShape(t *testing.T) {
	outcome := cancelledOutcome("run-9")
	if outcome.Status != 200 {
		t.Fatalf("status = %d, want 200", outcome.Status)
	}
	if outcome.Reply.RunID != "run-9" || outcome.Reply.Status != "cancelled" || outcome.Reply.Reply != "" {
		t.Fatalf("reply = %+v, want run id, status cancelled and no text", outcome.Reply)
	}
}
