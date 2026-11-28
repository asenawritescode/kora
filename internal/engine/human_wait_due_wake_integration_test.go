//go:build integration

package engine

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/disposabledb"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/requests"
	requestsql "github.com/asenawritescode/kora/internal/requests/sqlstore"
	"github.com/asenawritescode/kora/internal/site"
	"github.com/asenawritescode/kora/internal/sweep"
	"github.com/asenawritescode/kora/internal/workflow"
	workflowsql "github.com/asenawritescode/kora/internal/workflow/sqlstore"
	"github.com/go-sql-driver/mysql"
)

// TestAPICreatedRequestDueTimeWakesHumanWaitWorker creates a request with a
// due_at through the request store path the API uses. The recovery worker has a
// one-hour sweep, so the request expires at its deadline only if the create
// commit wakes the worker.
func TestAPICreatedRequestDueTimeWakesHumanWaitWorker(t *testing.T) {
	cases := []struct{ driver, key string }{
		{"mysql", "KORA_ENGINE_DUE_WAKE_DISPOSABLE_MYSQL_DSN"},
		{"postgres", "KORA_ENGINE_DUE_WAKE_DISPOSABLE_POSTGRES_DSN"},
	}
	ran := false
	for _, tc := range cases {
		dsn := os.Getenv(tc.key)
		if dsn == "" {
			continue
		}
		ran = true
		t.Run(tc.driver, func(t *testing.T) {
			runAPICreatedDueWakeCase(t, tc.driver, dsn)
		})
	}
	if !ran {
		t.Skip("set KORA_ENGINE_DUE_WAKE_DISPOSABLE_{MYSQL,POSTGRES}_DSN to disposable servers")
	}
}

func runAPICreatedDueWakeCase(t *testing.T, driver, dsn string) {
	ctx := t.Context()
	if driver == "mysql" {
		// Timestamp columns are scanned as time.Time only with parseTime.
		config, err := mysql.ParseDSN(dsn)
		if err != nil {
			t.Fatal("parse MySQL DSN:", err)
		}
		config.ParseTime = true
		dsn = config.FormatDSN()
	}
	database := disposabledb.Open(t, driver, dsn).DB
	dialect := db.Resolve(driver)
	if err := site.BootstrapSystemTables(ctx, database, dialect); err != nil {
		t.Fatal("bootstrap system tables:", err)
	}
	outboxTables := db.OutboxTablesPostgres()
	if driver == "mysql" {
		outboxTables = db.OutboxTablesMySQL()
	}
	workflowSchema, err := workflowsql.ExecutionSchemaStatements(dialect)
	if err != nil {
		t.Fatal("build workflow schema:", err)
	}
	requestSchema, err := requestsql.SchemaStatements(dialect)
	if err != nil {
		t.Fatal("build request schema:", err)
	}
	for _, statement := range append(append(outboxTables, workflowSchema...), requestSchema...) {
		if _, err = database.ExecContext(ctx, statement); err != nil {
			t.Fatalf("create schema: %v\n%s", err, statement)
		}
	}
	executionStore, err := workflowsql.NewExecutionStore(database, dialect)
	if err != nil {
		t.Fatal(err)
	}

	// The request service composes the store the API uses; its create commit is the wake source.
	wake := sweep.NewWake()
	registry := doctype.NewRegistry()
	registry.LoadFull(nil, nil, nil)
	_, store, err := composeRequests(database, dialect, registry, nil, wake)
	if err != nil {
		t.Fatal("compose request store:", err)
	}

	tenant := contract.TenantID("due-" + contract.NewID())
	recovery := tenantHumanWaitRecoveryStore{requests: store, workflows: executionStore}
	worker, err := workflow.NewHumanWaitRecoveryWorker(recovery, tenant, 25, time.Hour, func(passErr error) {
		t.Errorf("recovery pass failed: %v", passErr)
	})
	if err != nil {
		t.Fatal(err)
	}
	worker.Wake = wake.Subscribe()
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Run(runCtx)
	}()
	defer func() { stop(); <-done }()
	// The first sweep starts at a random offset of up to 10 s (sweep startupOffsetMax). Waiting past
	// that bound guarantees the first pass has run and found nothing, so the worker sleeps on its one-hour sweep.
	time.Sleep(10*time.Second + 500*time.Millisecond)

	created := time.Now().UTC()
	due := created.Add(3 * time.Second)
	requestID := contract.RequestID(contract.NewID())
	var policyRevision, membershipRevision int64
	if err = database.QueryRowContext(ctx, `SELECT policy_revision, membership_revision FROM _kora_auth_revision WHERE id = 1`).Scan(&policyRevision, &membershipRevision); err != nil {
		t.Fatal("read authorization revisions:", err)
	}
	change := apiDueCreateCommit(tenant, requestID, created, due)
	change.ExpectedPolicyRevision = contract.Revision(strconv.FormatInt(policyRevision, 10))
	change.ExpectedMembershipRevision = contract.Revision(strconv.FormatInt(membershipRevision, 10))
	change.Assignments[0].MembershipRevision = change.ExpectedMembershipRevision
	if _, err = store.Create(ctx, change); err != nil {
		t.Fatal("create request with due_at:", err)
	}

	deadline := time.Now().Add(15 * time.Second)
	for {
		var status string
		if err := database.QueryRowContext(ctx, db.Rebind(dialect, `SELECT status FROM _kora_request WHERE tenant_id=? AND id=?`), string(tenant), string(requestID)).Scan(&status); err != nil {
			t.Fatal("read request status:", err)
		}
		if status == string(contract.RequestExpired) {
			if elapsed := time.Since(created); elapsed < 2500*time.Millisecond || elapsed > 8*time.Second {
				t.Fatalf("request expired after %s, want near its 3s due_at", elapsed)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("request status = %s 15s after create with a 3s due_at; the create commit did not wake the recovery worker", status)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// apiDueCreateCommit mirrors the commit the request service builds for a
// submission that carries a due_at, with one assignee and one created event.
func apiDueCreateCommit(tenant contract.TenantID, id contract.RequestID, now, due time.Time) requests.CreateCommit {
	actor := contract.PrincipalID("requester-1")
	request := requests.RequestRecord{
		Tenant: tenant, ID: id, Revision: "1", Kind: contract.RequestReview, AssignmentMode: contract.AssignmentAny,
		Status: contract.RequestPending, Requester: actor, Title: "Due review", Message: "Review before the deadline",
		DueAt: &due, CreatedAt: now, UpdatedAt: now,
	}
	assignment := requests.AssignmentRecord{
		ID: contract.AssignmentID(contract.NewID()), RequestID: id, Principal: "reviewer-1",
		OriginalTarget: contract.Assignee{Kind: contract.AssigneeUser, ID: "reviewer-1"},
		Stage:          1, Status: contract.AssignmentPending,
		AllowedResponses: []contract.ResponseKind{contract.ResponseComplete, contract.ResponseReturn}, MembershipRevision: "0",
	}
	createdBy := actor
	return requests.CreateCommit{
		Identity: requests.WriteIdentity{
			Tenant: tenant, Actor: actor, Operation: "request.submit",
			IdempotencyKey: contract.IdempotencyKey("due-" + contract.NewID()), CommandDigest: strings.Repeat("a", 64),
		},
		Request: request, ExpectedPolicyRevision: "0", ExpectedMembershipRevision: "0",
		Assignments: []requests.AssignmentRecord{assignment},
		History:     contract.RequestHistoryEntry{Sequence: "1", Kind: contract.HistoryCreated, Actor: &createdBy, At: now},
		Events: []contract.EventEnvelope{{
			ID: contract.NewEventID(), Type: "request.created", Version: 1,
			Source: "engine", Site: "due-wake", AggregateType: "request", AggregateID: string(id),
			OccurredAt: now, Data: json.RawMessage(`{"request_id":"` + string(id) + `"}`),
		}},
	}
}
