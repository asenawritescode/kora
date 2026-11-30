package ai

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"
	"github.com/oklog/ulid/v2"

	kdb "github.com/asenawritescode/kora/internal/db"
)

func TestChooseRunID(t *testing.T) {
	validID := ulid.Make().String()
	for _, tc := range []struct {
		name      string
		requested string
		exists    bool // a run with the requested id is stored
		wantCode  string
		wantQuery bool
	}{
		{name: "empty id gets a fresh ulid without a lookup"},
		{name: "invalid id is refused before any lookup", requested: "not-a-ulid", wantCode: "ai_run.invalid_id"},
		{name: "short id is refused", requested: "01ARZ3NDEK", wantCode: "ai_run.invalid_id"},
		{name: "new id is accepted", requested: validID, wantQuery: true},
		{name: "id of a stored run is a conflict", requested: validID, exists: true, wantCode: "ai_run.duplicate_id", wantQuery: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock: %v", err)
			}
			defer database.Close()
			ctx := WithDialect(context.Background(), kdb.Resolve("mysql"))
			if tc.wantQuery {
				count := 0
				if tc.exists {
					count = 1
				}
				mock.ExpectQuery(`SELECT COUNT`).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(count))
			}
			got, err := chooseRunID(ctx, database, tc.requested)
			if err != nil {
				var refusal runIDError
				if !errors.As(err, &refusal) || refusal.Code != tc.wantCode {
					t.Fatalf("chooseRunID(%q) error = %v, want code %q", tc.requested, err, tc.wantCode)
				}
				if tc.wantCode == "" {
					t.Fatalf("chooseRunID(%q) unexpected error %v", tc.requested, err)
				}
			} else if tc.wantCode != "" {
				t.Fatalf("chooseRunID(%q) = %q, want code %q", tc.requested, got, tc.wantCode)
			}
			if err == nil && tc.requested != "" && got != tc.requested {
				t.Fatalf("chooseRunID(%q) = %q, want the requested id", tc.requested, got)
			}
			if err == nil && tc.requested == "" {
				if _, parseErr := ulid.ParseStrict(got); parseErr != nil {
					t.Fatalf("generated run id %q is not a ULID: %v", got, parseErr)
				}
			}
			if mockErr := mock.ExpectationsWereMet(); mockErr != nil {
				t.Fatalf("unexpected queries: %v", mockErr)
			}
		})
	}
}

func TestRunIDFailureStatus(t *testing.T) {
	for _, tc := range []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{name: "invalid id", err: runIDError{Status: http.StatusBadRequest, Code: "ai_run.invalid_id", Message: "run_id must be a ULID."}, wantStatus: http.StatusBadRequest, wantCode: "ai_run.invalid_id"},
		{name: "duplicate id", err: runIDError{Status: http.StatusConflict, Code: "ai_run.duplicate_id", Message: "taken"}, wantStatus: http.StatusConflict, wantCode: "ai_run.duplicate_id"},
		{name: "unique violation on insert is a conflict", err: &mysql.MySQLError{Number: 1062}, wantStatus: http.StatusConflict, wantCode: "ai_run.duplicate_id"},
		{name: "other store error is a server error", err: errors.New("connection reset"), wantStatus: http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outcome := runIDFailure(tc.err)
			if outcome.Status != tc.wantStatus {
				t.Fatalf("status = %d, want %d", outcome.Status, tc.wantStatus)
			}
			errBody, ok := outcome.Failure["error"].(gin.H)
			if !ok {
				t.Fatalf("failure body = %#v", outcome.Failure)
			}
			if code, _ := errBody["code"].(string); code != tc.wantCode {
				t.Fatalf("code = %q, want %q", code, tc.wantCode)
			}
		})
	}
}
