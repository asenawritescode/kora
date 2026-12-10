package tenant

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/asenawritescode/kora/contract"
)

func testCatalog(scope contract.BusinessScope) contract.ApplicationCatalog {
	in := contract.SchemaRef{ID: "sales.input", Version: 1}
	out := contract.SchemaRef{ID: "sales.output", Version: 1}
	return contract.ApplicationCatalog{
		Revision: 7, BusinessScope: scope,
		Modules:              []contract.ApplicationCatalogModule{{ID: "sales.orders", Version: "1.0.0", State: string(contract.ModuleActive)}},
		PublishedQueries:     []contract.ApplicationCatalogQuery{{OwnerModuleID: "sales.orders", Name: "list", Route: "/api/v1/modules/sales.orders/queries/list", InputSchema: in, OutputSchema: out, ScopePolicy: contract.ScopeTenantShared, AllowedFields: []string{"id"}, PageLimit: 20}},
		PublishedProjections: []contract.ApplicationCatalogProjection{{OwnerModuleID: "sales.orders", ID: "history", Route: "/api/v1/modules/sales.orders/projections/history", OutputSchema: out, ScopePolicy: contract.ScopeTenantShared, AllowedFields: []string{"id"}}},
		PublishedOperations:  []contract.ApplicationCatalogOperation{{OperationRef: contract.PublishedOperationRef("sales.orders", "sales.invoice", "issue"), OwnerModuleID: "sales.orders", Capability: "sales.invoice", Operation: "issue", InputSchema: in, OutputSchema: out, Availability: contract.OperationAvailable, Permissions: []string{"invoice.issue"}}},
		Schemas:              []contract.ModuleSchemaDocument{{Ref: in, Schema: json.RawMessage(`{"type":"object"}`)}, {Ref: out, Schema: json.RawMessage(`{"type":"object"}`)}},
		AllowedEntityChoices: []contract.BusinessScope{}, Blockers: []contract.ModuleBlocker{},
	}
}

func TestClientAcceptsCustomRoundTripper(t *testing.T) {
	transport := tenantRoundTripperFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Host != "engine.test" {
			return nil, errors.New("unexpected request host")
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"data":{"revision":1,"business_scope":{"tenant_id":"tenant-a","kind":"tenant"},"modules":[],"published_queries":[],"published_projections":[],"published_operations":[],"schemas":[],"allowed_entity_choices":[],"blockers":[]}}`))}, nil
	})
	client, err := NewClient(Config{BaseURL: "https://engine.test", SiteName: "demo", HTTPClient: &http.Client{Transport: transport}, Tokens: TokenSourceFunc(func(context.Context) (string, error) { return "token", nil })})
	if err != nil {
		t.Fatal(err)
	}
	scoped, err := client.WithScope(contract.BusinessScope{TenantID: "tenant-a", Kind: contract.ScopeKindTenant})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scoped.Catalog(context.Background()); err != nil {
		t.Fatal(err)
	}
}

type tenantRoundTripperFunc func(*http.Request) (*http.Response, error)

func (f tenantRoundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestScopedClientUsesCatalogRoutesScopeAndReceiptRecovery(t *testing.T) {
	scope := contract.BusinessScope{TenantID: "tenant-a", Kind: contract.ScopeKindLegalEntity, LegalEntityID: "entity-a"}
	catalog := testCatalog(scope)
	operationRef := contract.PublishedOperationRef("sales.orders", "sales.invoice", "issue")
	var mu sync.Mutex
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer actor-token" || r.Header.Get("X-Kora-Legal-Entity-ID") != "entity-a" {
			t.Errorf("request auth/scope = %q / %q", r.Header.Get("Authorization"), r.Header.Get("X-Kora-Legal-Entity-ID"))
		}
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		var data any
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/s/demo/api/v2/modules/catalog":
			data = catalog
		case r.Method == http.MethodPost && r.URL.Path == "/s/demo/api/v1/modules/sales.orders/queries/list":
			var request contract.PublishedQueryRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Limit != 10 {
				t.Errorf("query request=%+v error=%v", request, err)
			}
			data = contract.QueryResult{Data: json.RawMessage(`{"items":[]}`), AsOf: time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC), Freshness: contract.QueryFresh, SnapshotToken: "snapshot-1", SourceCursor: "cursor-1", SourceRevision: "rev-1"}
		case r.Method == http.MethodGet && r.URL.Path == "/s/demo/api/v1/modules/sales.orders/projections/history":
			data = contract.QueryResult{Data: json.RawMessage(`{"items":[]}`), AsOf: time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC), Freshness: contract.QueryStale}
		case r.Method == http.MethodPost && r.URL.Path == "/s/demo/api/v2/modules/operations/"+operationRef+"/execute":
			var command contract.ExecutePublishedOperation
			if err := json.NewDecoder(r.Body).Decode(&command); err != nil || command.Meta.IdempotencyKey != "intent-1" || r.Header.Get("Idempotency-Key") != "intent-1" {
				t.Errorf("execute request=%+v error=%v", command, err)
			}
			data = contract.OperationReceipt{ExecutionID: "exec-1", OperationRef: operationRef, BusinessScope: scope, Status: contract.ReceiptAccepted, Revision: "7"}
		case r.Method == http.MethodPost && r.URL.Path == "/s/demo/api/v2/module-executions/lookup":
			var lookup contract.LookupPublishedOperation
			if err := json.NewDecoder(r.Body).Decode(&lookup); err != nil || lookup.IdempotencyKey != "intent-1" {
				t.Errorf("lookup=%+v error=%v", lookup, err)
			}
			data = contract.OperationReceipt{ExecutionID: "exec-1", OperationRef: operationRef, BusinessScope: scope, Status: contract.ReceiptOutcomeUnknown, Error: contract.NewError(contract.CodeDependencyUnavailable, "provider result is unknown"), Revision: "7"}
		case r.Method == http.MethodGet && r.URL.Path == "/s/demo/api/v2/module-executions/exec-1":
			data = contract.OperationReceipt{ExecutionID: "exec-1", OperationRef: operationRef, BusinessScope: scope, Status: contract.ReceiptRunning, Revision: "7"}
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer server.Close()
	client, err := NewClient(Config{BaseURL: server.URL, SiteName: "demo", Tokens: TokenSourceFunc(func(context.Context) (string, error) { return "actor-token", nil })})
	if err != nil {
		t.Fatal(err)
	}
	scoped, err := client.WithScope(scope)
	if err != nil {
		t.Fatal(err)
	}
	gotCatalog, err := scoped.Catalog(context.Background())
	if err != nil || gotCatalog.Revision != 7 {
		t.Fatalf("Catalog=%+v err=%v", gotCatalog, err)
	}
	query, err := scoped.PublishedQuery(context.Background(), gotCatalog, "sales.orders", "list", contract.PublishedQueryRequest{Input: json.RawMessage(`{}`), Limit: 10})
	if err != nil || query.Freshness != contract.QueryFresh || query.SnapshotToken != "snapshot-1" || query.SourceCursor != "cursor-1" {
		t.Fatalf("PublishedQuery=%+v err=%v", query, err)
	}
	projection, err := scoped.Projection(context.Background(), gotCatalog, "sales.orders", "history")
	if err != nil || projection.Freshness != contract.QueryStale {
		t.Fatalf("Projection=%+v err=%v", projection, err)
	}
	command := contract.ExecutePublishedOperation{Meta: contract.CommandMeta{IdempotencyKey: "intent-1"}, InputSchema: contract.SchemaRef{ID: "sales.input", Version: 1}, Input: json.RawMessage(`{"amount":1}`)}
	if _, err := scoped.ExecutePublishedOperation(context.Background(), gotCatalog, operationRef, command); err != nil {
		t.Fatal("ExecutePublishedOperation:", err)
	}
	recovered, err := scoped.LookupExecution(context.Background(), gotCatalog, contract.LookupPublishedOperation{OperationRef: operationRef, IdempotencyKey: "intent-1"})
	if err != nil || recovered.Status != contract.ReceiptOutcomeUnknown {
		t.Fatalf("LookupExecution=%+v err=%v", recovered, err)
	}
	byID, err := scoped.Execution(context.Background(), gotCatalog, "exec-1")
	if err != nil || byID.Status != contract.ReceiptRunning {
		t.Fatalf("Execution=%+v err=%v", byID, err)
	}
	if strings.Join(paths, "|") != "GET /s/demo/api/v2/modules/catalog|POST /s/demo/api/v1/modules/sales.orders/queries/list|GET /s/demo/api/v1/modules/sales.orders/projections/history|POST /s/demo/api/v2/modules/operations/"+operationRef+"/execute|POST /s/demo/api/v2/module-executions/lookup|GET /s/demo/api/v2/module-executions/exec-1" {
		t.Fatalf("unexpected request paths: %v", paths)
	}
}

func TestScopedClientRejectsCatalogScopeMismatchAndUnsafeCalls(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scope := contract.BusinessScope{TenantID: "tenant-a", Kind: contract.ScopeKindTenant}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": testCatalog(scope)})
	}))
	defer server.Close()
	client, err := NewClient(Config{BaseURL: server.URL, SiteName: "demo", Tokens: TokenSourceFunc(func(context.Context) (string, error) { return "token", nil })})
	if err != nil {
		t.Fatal(err)
	}
	scoped, err := client.WithScope(contract.BusinessScope{TenantID: "tenant-a", Kind: contract.ScopeKindLegalEntity, LegalEntityID: "entity-a"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scoped.Catalog(context.Background()); err == nil {
		t.Fatal("catalog from another scope accepted")
	}
	catalog := testCatalog(scoped.Scope())
	if _, err := scoped.ExecutePublishedOperation(context.Background(), catalog, "sales.orders~sales.invoice~issue", contract.ExecutePublishedOperation{Meta: contract.CommandMeta{IdempotencyKey: "x"}, InputSchema: contract.SchemaRef{ID: "other", Version: 1}, Input: json.RawMessage(`{}`)}); err == nil {
		t.Fatal("operation with forged input schema was sent")
	}
}

func TestScopedClientEscapesSitePathExactlyOnce(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.URL.EscapedPath(), "/s/tenant%20east/api/v2/modules/catalog"; got != want {
			t.Errorf("escaped request path = %q, want %q", got, want)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": testCatalog(contract.BusinessScope{TenantID: "tenant-a", Kind: contract.ScopeKindTenant})})
	}))
	defer server.Close()
	client, err := NewClient(Config{BaseURL: server.URL, SiteName: "tenant east", Tokens: TokenSourceFunc(func(context.Context) (string, error) { return "actor-token", nil })})
	if err != nil {
		t.Fatal("NewClient:", err)
	}
	scoped, err := client.WithScope(contract.BusinessScope{TenantID: "tenant-a", Kind: contract.ScopeKindTenant})
	if err != nil {
		t.Fatal("WithScope:", err)
	}
	if _, err := scoped.Catalog(context.Background()); err != nil {
		t.Fatal("Catalog:", err)
	}
}

func TestTenantRemoteErrorsRetainHTTPStatusAndEngineCode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"type":"permission.denied","message":"scope denied"}}`))
	}))
	defer server.Close()
	client, err := NewClient(Config{BaseURL: server.URL, SiteName: "demo", Tokens: TokenSourceFunc(func(context.Context) (string, error) { return "token", nil })})
	if err != nil {
		t.Fatal(err)
	}
	scoped, err := client.WithScope(contract.BusinessScope{TenantID: "tenant-a", Kind: contract.ScopeKindTenant})
	if err != nil {
		t.Fatal(err)
	}
	_, err = scoped.Catalog(context.Background())
	var remote *RemoteError
	if !errors.As(err, &remote) || remote.Status != http.StatusForbidden || remote.Body.Type != "permission.denied" {
		t.Fatalf("error=%#v", err)
	}
}

func TestScopedWorkflowMethodsUseCanonicalContractsAndStableKeys(t *testing.T) {
	scope := contract.BusinessScope{TenantID: "tenant-a", Kind: contract.ScopeKindLegalEntity, LegalEntityID: "entity-a"}
	instance := contract.WorkflowInstance{ID: "workflow-1", Revision: "4", DefinitionID: "sales.approval", DefinitionVersion: 2, Subject: contract.SubjectRef{Kind: "sales.order", ID: "order-1", Revision: "3"}, BusinessScope: scope, Status: contract.InstanceWaiting, CurrentStep: "approval", CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	var cancelKey, reconcileKey string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Kora-Legal-Entity-ID") != scope.LegalEntityID {
			t.Errorf("scope header = %q", r.Header.Get("X-Kora-Legal-Entity-ID"))
		}
		w.Header().Set("Content-Type", "application/json")
		var data any
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/s/demo/api/v2/workflow-instances":
			var command contract.StartWorkflow
			if err := json.NewDecoder(r.Body).Decode(&command); err != nil || command.Meta.IdempotencyKey != "start-1" || command.BusinessScope != scope {
				t.Errorf("start command=%+v err=%v", command, err)
			}
			w.WriteHeader(http.StatusCreated)
			data = instance
		case r.Method == http.MethodGet && r.URL.Path == "/s/demo/api/v2/workflow-instances/workflow-1":
			data = instance
		case r.Method == http.MethodGet && r.URL.Path == "/s/demo/api/v2/workflow-instances":
			data = []contract.WorkflowInstance{instance}
		case r.Method == http.MethodGet && r.URL.Path == "/s/demo/api/v2/workflow-instances/workflow-1/history":
			data = []contract.WorkflowHistoryEntry{{Sequence: 1, StepID: "approval", Kind: "step.started", Status: "waiting", CreatedAt: time.Now().UTC()}}
		case r.Method == http.MethodPost && r.URL.Path == "/s/demo/api/v2/workflow-instances/workflow-1/cancel":
			var command contract.CancelWorkflow
			if err := json.NewDecoder(r.Body).Decode(&command); err != nil {
				t.Error(err)
			}
			cancelKey = string(command.Meta.IdempotencyKey)
			instance.Status = contract.InstanceCancelled
			data = instance
		case r.Method == http.MethodPost && r.URL.Path == "/s/demo/api/v2/workflow-instances/workflow-1/reconcile":
			var command contract.ReconcileWorkflow
			if err := json.NewDecoder(r.Body).Decode(&command); err != nil {
				t.Error(err)
			}
			reconcileKey = string(command.Meta.IdempotencyKey)
			data = instance
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer server.Close()
	client, err := NewClient(Config{BaseURL: server.URL, SiteName: "demo", Tokens: TokenSourceFunc(func(context.Context) (string, error) { return "actor", nil })})
	if err != nil {
		t.Fatal(err)
	}
	scoped, err := client.WithScope(scope)
	if err != nil {
		t.Fatal(err)
	}
	started, err := scoped.StartWorkflow(context.Background(), contract.StartWorkflow{Meta: contract.CommandMeta{IdempotencyKey: "start-1"}, DefinitionID: "sales.approval", DefinitionVersion: 2, Subject: instance.Subject})
	if err != nil || started.ID != instance.ID {
		t.Fatalf("StartWorkflow=%+v err=%v", started, err)
	}
	if _, err := scoped.Workflow(context.Background(), instance.ID); err != nil {
		t.Fatal("Workflow:", err)
	}
	if list, err := scoped.WorkflowInstances(context.Background()); err != nil || len(list) != 1 {
		t.Fatalf("WorkflowInstances=%+v err=%v", list, err)
	}
	if history, err := scoped.WorkflowHistory(context.Background(), instance.ID); err != nil || len(history) != 1 {
		t.Fatalf("WorkflowHistory=%+v err=%v", history, err)
	}
	if _, err := scoped.CancelWorkflow(context.Background(), instance.ID, contract.CancelWorkflow{Meta: contract.CommandMeta{IdempotencyKey: "cancel-1"}, Reason: "operator request"}); err != nil {
		t.Fatal("CancelWorkflow:", err)
	}
	if _, err := scoped.ReconcileWorkflow(context.Background(), instance.ID, contract.ReconcileWorkflow{Meta: contract.CommandMeta{IdempotencyKey: "reconcile-1"}, StepID: "approval", Outcome: contract.ReconcileAbandon, EvidenceRef: "audit:case-1", Reason: "provider evidence unavailable"}); err != nil {
		t.Fatal("ReconcileWorkflow:", err)
	}
	if cancelKey != "cancel-1" || reconcileKey != "reconcile-1" {
		t.Fatalf("stable command keys cancel=%q reconcile=%q", cancelKey, reconcileKey)
	}
}

func TestScopedReconciliationMethodsPreserveCanonicalReportsAndActions(t *testing.T) {
	scope := contract.BusinessScope{TenantID: "tenant-a", Kind: contract.ScopeKindLegalEntity, LegalEntityID: "entity-a"}
	var runRequest contract.BusinessReconciliationRunRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Kora-Legal-Entity-ID") != "entity-a" {
			t.Errorf("scope header = %q", r.Header.Get("X-Kora-Legal-Entity-ID"))
		}
		w.Header().Set("Content-Type", "application/json")
		var data any
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/s/demo/api/v1/modules/reconciliation/findings":
			data = contract.BusinessReconciliationSummary{Scope: scope, UnresolvedBusinessFindings: 2}
		case r.Method == http.MethodPost && r.URL.Path == "/s/demo/api/v1/modules/reconciliation/runs":
			if err := json.NewDecoder(r.Body).Decode(&runRequest); err != nil {
				t.Error(err)
			}
			data = contract.BusinessRun{TenantID: scope.TenantID, OwnerModuleID: "finance.reconciliation", ID: runRequest.RunID, RuleID: runRequest.RuleID, Version: 3, Scope: scope, Complete: false, Cursors: contract.BusinessRunCursor{Source: "source-cursor"}, Watermarks: contract.BusinessRunWatermarks{SourceSnapshot: "snapshot-1"}, Findings: []contract.BusinessFinding{{ID: "finding-1", Kind: contract.FindingUnknownOutcome, Key: "invoice-1", State: contract.BusinessFindingOpen}}, CreatedAt: time.Now().UTC()}
		case r.Method == http.MethodGet && r.URL.Path == "/s/demo/api/v1/modules/reconciliation/runs/finance.reconciliation/invoices/run-1":
			data = contract.BusinessRun{TenantID: scope.TenantID, OwnerModuleID: "finance.reconciliation", ID: "run-1", RuleID: "invoices", Version: 3, Scope: scope, Complete: true, Findings: []contract.BusinessFinding{}, CreatedAt: time.Now().UTC()}
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/waive"):
			var request contract.BusinessFindingDecision
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			data = contract.BusinessFindingActionResult{FindingID: request.FindingID, Action: contract.BusinessFindingActionWaived}
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/repair"):
			var request contract.BusinessFindingDecision
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			data = contract.BusinessFindingActionResult{FindingID: request.FindingID, Action: contract.BusinessFindingActionRepaired}
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer server.Close()
	client, err := NewClient(Config{BaseURL: server.URL, SiteName: "demo", Tokens: TokenSourceFunc(func(context.Context) (string, error) { return "actor", nil })})
	if err != nil {
		t.Fatal(err)
	}
	scoped, err := client.WithScope(scope)
	if err != nil {
		t.Fatal(err)
	}
	summary, err := scoped.BusinessReconciliationSummary(context.Background())
	if err != nil || summary.UnresolvedBusinessFindings != 2 {
		t.Fatalf("summary=%+v err=%v", summary, err)
	}
	run, err := scoped.RunBusinessReconciliation(context.Background(), contract.BusinessReconciliationRunRequest{OwnerModuleID: "finance.reconciliation", RuleID: "invoices", RunID: "run-1"})
	if err != nil || run.Complete || run.Cursors.Source != "source-cursor" || run.Watermarks.SourceSnapshot != "snapshot-1" || len(run.Findings) != 1 {
		t.Fatalf("run=%+v err=%v", run, err)
	}
	if runRequest.RunID != "run-1" {
		t.Fatalf("run request=%+v", runRequest)
	}
	if _, err := scoped.BusinessReconciliationRun(context.Background(), "finance.reconciliation", "invoices", "run-1"); err != nil {
		t.Fatal("read report:", err)
	}
	if result, err := scoped.WaiveBusinessFinding(context.Background(), "finance.reconciliation", "invoices", "run-1", contract.BusinessFindingDecision{FindingID: "finding-1", Reason: "evidence reviewed"}); err != nil || result.Action != contract.BusinessFindingActionWaived {
		t.Fatalf("waiver=%+v err=%v", result, err)
	}
	if result, err := scoped.RepairBusinessFinding(context.Background(), "finance.reconciliation", "invoices", "run-1", contract.BusinessFindingDecision{FindingID: "finding-1"}); err != nil || result.Action != contract.BusinessFindingActionRepaired {
		t.Fatalf("repair=%+v err=%v", result, err)
	}
}

func TestScopedClientKeepsConcurrentEntityScopesIsolated(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entity := r.Header.Get("X-Kora-Legal-Entity-ID")
		if entity != "entity-a" && entity != "entity-b" {
			t.Errorf("missing entity header: %q", entity)
		}
		scope := contract.BusinessScope{TenantID: "tenant-a", Kind: contract.ScopeKindLegalEntity, LegalEntityID: entity}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": testCatalog(scope)})
	}))
	defer server.Close()
	client, err := NewClient(Config{BaseURL: server.URL, SiteName: "demo", Tokens: TokenSourceFunc(func(context.Context) (string, error) { return "actor", nil })})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for _, entity := range []string{"entity-a", "entity-b"} {
		entity := entity
		wg.Add(1)
		go func() {
			defer wg.Done()
			scoped, err := client.WithScope(contract.BusinessScope{TenantID: "tenant-a", Kind: contract.ScopeKindLegalEntity, LegalEntityID: entity})
			if err != nil {
				t.Error(err)
				return
			}
			catalog, err := scoped.Catalog(context.Background())
			if err != nil || catalog.BusinessScope.LegalEntityID != entity {
				t.Errorf("entity %s got catalog scope %+v, err %v", entity, catalog.BusinessScope, err)
			}
		}()
	}
	wg.Wait()
}

func TestScopedClientHonorsCancellationBodyLimitAndStrictReceiptDecode(t *testing.T) {
	t.Run("cancellation", func(t *testing.T) {
		started := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-r.Context().Done()
		}))
		defer server.Close()
		client, err := NewClient(Config{BaseURL: server.URL, SiteName: "demo", Tokens: TokenSourceFunc(func(context.Context) (string, error) { return "actor", nil })})
		if err != nil {
			t.Fatal(err)
		}
		scoped, err := client.WithScope(contract.BusinessScope{TenantID: "tenant-a", Kind: contract.ScopeKindTenant})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { _, err := scoped.Catalog(ctx); done <- err }()
		<-started
		cancel()
		if err := <-done; err == nil {
			t.Fatal("cancelled request succeeded")
		}
	})

	t.Run("body limit", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"data":` + strings.Repeat(" ", maxResponseBytes+1) + `}`))
		}))
		defer server.Close()
		client, err := NewClient(Config{BaseURL: server.URL, SiteName: "demo", Tokens: TokenSourceFunc(func(context.Context) (string, error) { return "actor", nil })})
		if err != nil {
			t.Fatal(err)
		}
		scoped, err := client.WithScope(contract.BusinessScope{TenantID: "tenant-a", Kind: contract.ScopeKindTenant})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := scoped.Catalog(context.Background()); err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("oversized response error = %v", err)
		}
	})

	t.Run("strict receipt decoding", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"data":{"execution_id":"exec-1","operation_ref":"sales~sales.invoice~issue","business_scope":{"tenant_id":"tenant-a","kind":"tenant"},"status":"accepted","revision":"1","unexpected":true}}`))
		}))
		defer server.Close()
		client, err := NewClient(Config{BaseURL: server.URL, SiteName: "demo", Tokens: TokenSourceFunc(func(context.Context) (string, error) { return "actor", nil })})
		if err != nil {
			t.Fatal(err)
		}
		scoped, err := client.WithScope(contract.BusinessScope{TenantID: "tenant-a", Kind: contract.ScopeKindTenant})
		if err != nil {
			t.Fatal(err)
		}
		var receipt contract.OperationReceipt
		if err := scoped.do(context.Background(), http.MethodGet, "/api/v2/module-executions/exec-1", nil, http.StatusOK, &receipt); err == nil {
			t.Fatal("receipt with unknown field accepted")
		}
	})
}
