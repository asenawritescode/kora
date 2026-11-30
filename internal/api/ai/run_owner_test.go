package ai

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	kdb "github.com/asenawritescode/kora/internal/db"
)

// runLoadColumns are the columns LoadRun reads, in order.
var runLoadColumns = []string{"id", "site", "requested_by", "conversation_id", "channel", "status", "model", "provider", "current_step_id", "summary", "input_message", "output_message", "error_message", "cancel_reason", "resume_token", "created_at", "updated_at", "completed_at", "cancelled_at", "retention_expires_at"}

func TestLoadOwnedRun(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		site      string // the run's site
		requester string // the run's requested_by
		caller    string // the verified caller
		askSite   string // the site the request is in
		wantFound bool
	}{
		{name: "requester in the run's site", site: "shop", requester: "alice", caller: "alice", askSite: "shop", wantFound: true},
		{name: "another user", site: "shop", requester: "alice", caller: "bob", askSite: "shop"},
		{name: "another site", site: "other", requester: "alice", caller: "alice", askSite: "shop"},
		{name: "legacy run with no requester", site: "shop", requester: "", caller: "alice", askSite: "shop"},
		{name: "no verified caller", site: "shop", requester: "", caller: "", askSite: "shop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock: %v", err)
			}
			defer database.Close()
			ctx := WithDialect(context.Background(), kdb.Resolve("mysql"))
			mock.ExpectQuery(`SELECT id, site, requested_by`).WithArgs("run-1").WillReturnRows(sqlmock.NewRows(runLoadColumns).AddRow(
				"run-1", tc.site, tc.requester, "conv-1", "chat", "planning", "gpt-4o", "openai_api_key", "", "", "hello", "", "", "", "", now, now, nil, nil, nil,
			))
			rec, err := LoadOwnedRun(ctx, database, tc.askSite, tc.caller, "run-1")
			if tc.wantFound {
				if err != nil || rec.ID != "run-1" {
					t.Fatalf("LoadOwnedRun = %+v, %v; want the run", rec, err)
				}
				return
			}
			if !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("LoadOwnedRun error = %v, want sql.ErrNoRows", err)
			}
		})
	}
}
