package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/api"
	"github.com/asenawritescode/kora/internal/application/process"
	servicerequest "github.com/asenawritescode/kora/internal/application/servicerequest"
	servicerequestsql "github.com/asenawritescode/kora/internal/application/servicerequest/sqlstore"
	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/dbaccess"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/eventstream"
	"github.com/asenawritescode/kora/internal/kernel"
	knet "github.com/asenawritescode/kora/internal/net"
	"github.com/asenawritescode/kora/internal/orm"
	"github.com/asenawritescode/kora/internal/outbox"
	"github.com/asenawritescode/kora/internal/policy"
	"github.com/asenawritescode/kora/internal/requests"
	"github.com/asenawritescode/kora/internal/site"
	"github.com/asenawritescode/kora/internal/workflow"
	workflowsql "github.com/asenawritescode/kora/internal/workflow/sqlstore"
	"github.com/gin-gonic/gin"
)

func TestServiceRequestUrgentWorkflowSurvivesRestartAndClosesRequest(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "service-request.db")
	database := openServiceRequestTestDB(t, dbPath)
	dialect := db.Resolve("libsql")
	tenant := contract.TenantID("tenant-" + strings.ToLower(contract.NewID()))
	siteName := "service-request-workflow.example.test"
	registry := doctype.NewRegistry()
	if err := site.BootstrapSystemTables(t.Context(), database, dialect); err != nil {
		t.Fatal("bootstrap tenant system tables:", err)
	}
	packPath := filepath.Join("..", "..", "config", "servicerequest")
	if err := site.ImportConfigForTenant(database, registry, "main", siteName, string(tenant), packPath, dialect); err != nil {
		t.Fatal("import Service Request config pack:", err)
	}
	seedServiceRequestUsers(t, database, siteName)

	bus := &serviceRequestWorkflowBus{}
	admission := newServiceRequestWorkflowAdmission(t)
	loaded := &knet.LoadedSite{SiteID: string(tenant), Name: siteName, DB: database, Registry: registry}
	worker, _, instances, requestService, domainKernel := assembleServiceRequestWorkflow(t, loaded, dialect, admission, bus)
	serviceRequestID := createServiceRequestThroughTenantAPI(t, loaded, dialect, domainKernel, tenant, "Urgent")

	deniedExecution := serviceRequestWorkflowExecution(t, tenant, siteName, "manager-a", contract.PrincipalHuman, []string{"Service Manager"}, nil)
	if _, err := instances.Start(t.Context(), deniedExecution, contract.StartWorkflow{
		Meta:         contract.CommandMeta{IdempotencyKey: "service-request-start-denied"},
		DefinitionID: "service-request-triage", DefinitionVersion: 1,
		Subject: contract.SubjectRef{Kind: servicerequest.ServiceRequest, ID: serviceRequestID, Revision: "1"},
	}); err == nil {
		t.Fatal("Service Manager started a workflow without current workflow start permission")
	}
	// The verified context carries a stale Administrator snapshot. The actual
	// current tenant membership is Requester and must be the role set used.
	// Deliver the durable record.created event emitted with the request row.
	// This exercises the configured trigger through the same outbox consumer
	// used by tenant runtimes rather than starting the workflow directly.
	startExecution := serviceRequestWorkflowExecution(t, tenant, siteName, "requester-a", contract.PrincipalHuman, []string{doctype.AdminRole}, nil)
	dispatcher := newServiceRequestWorkflowTriggerDispatcher(t, loaded, admission, dialect, instances)
	processed, err := dispatcher.Run(t.Context(), 20)
	if err != nil || processed != 1 {
		t.Fatalf("dispatch Service Request record.created event: processed=%d err=%v", processed, err)
	}
	var instanceID string
	if err := database.QueryRowContext(t.Context(), `SELECT id FROM _kora_workflow_instance WHERE tenant_id=? AND definition_id=? AND subject_id=?`, string(tenant), "service-request-triage", serviceRequestID).Scan(&instanceID); err != nil {
		t.Fatal("load workflow instance started by Service Request trigger:", err)
	}
	parsedInstanceID, err := contract.ParseInstanceID(instanceID)
	if err != nil {
		t.Fatal("parse triggered workflow instance identity:", err)
	}
	instance := contract.WorkflowInstance{ID: parsedInstanceID}
	if processed, err := dispatcher.Run(t.Context(), 20); err != nil || processed != 0 {
		t.Fatalf("redeliver Service Request record.created event: processed=%d err=%v; want idempotent no-op", processed, err)
	}
	if err := runUntilWorkflowStep(t, t.Context(), worker, database, dialect, tenant, instance.ID, "manager_approval"); err != nil {
		t.Fatal("run urgent request to manager approval:", err)
	}
	approvalRequest, approvalAssignment := serviceRequestForStep(t, database, tenant, instance.ID, "manager_approval", "manager-a")
	var managerWaitHistory string
	if err := database.QueryRowContext(t.Context(), `SELECT actor_id FROM _kora_workflow_history WHERE tenant_id=? AND instance_id=? AND kind='step_committed' AND step_id='manager_approval'`, string(tenant), string(instance.ID)).Scan(&managerWaitHistory); err != nil || managerWaitHistory != "kora-workflow-runtime" {
		t.Fatalf("persisted human wait actor=%q err=%v", managerWaitHistory, err)
	}

	// Reopen the tenant database and rebuild the runtime before handling the
	// approval. The SQL workflow definition, instance, request and history are
	// the only recovery state used by the second worker.
	if err := database.Close(); err != nil {
		t.Fatal("close tenant database before restart:", err)
	}
	database = openServiceRequestTestDB(t, dbPath)
	loaded.DB = database
	worker, _, instances, requestService, domainKernel = assembleServiceRequestWorkflow(t, loaded, dialect, admission, bus)
	managerExecution := serviceRequestWorkflowExecution(t, tenant, siteName, "manager-a", contract.PrincipalHuman, []string{"Service Manager"}, nil)
	response := contract.RespondRequest{
		Meta:         contract.CommandMeta{IdempotencyKey: "service-request-approve-1", ExpectedRevision: "1"},
		AssignmentID: approvalAssignment, Response: contract.ResponseApprove, Comment: "Approved urgent request",
	}
	workflowSubjectStore, err := workflowsql.NewInstanceStore(database, dialect)
	if err != nil {
		t.Fatal("construct workflow subject revision store:", err)
	}
	coordinator, err := process.NewCoordinator(requestService, domainKernel, registry,
		serviceRequestWorkflowTransactionOpener(t, tenant, database, admission),
		map[string]process.WorkflowApproval{servicerequest.ApprovalPolicyID: {SubjectKind: servicerequest.ServiceRequest, Action: servicerequest.ApprovalAction, RejectAction: servicerequest.RejectAction}}, workflowSubjectStore)
	if err != nil {
		t.Fatal("construct governed Service Request approval coordinator:", err)
	}
	if _, err := coordinator.ApproveAndApply(t.Context(), managerExecution, approvalRequest, response); err != nil {
		t.Fatal("approve urgent request through current membership policy:", err)
	}
	executionStore, err := workflowsql.NewExecutionStore(database, dialect)
	if err != nil {
		t.Fatal("construct durable workflow execution store:", err)
	}
	if resumed, err := executionStore.ResumeTerminalHumanWaits(t.Context(), tenant, 20); err != nil || resumed != 1 {
		t.Fatalf("resume approved human wait after restart=(%d,%v), want (1,nil)", resumed, err)
	}
	dispatcher = newServiceRequestWorkflowTriggerDispatcher(t, loaded, admission, dialect, instances)
	if err := runUntilWorkflowStep(t, t.Context(), worker, database, dialect, tenant, instance.ID, "agent_assignment"); err != nil {
		t.Fatal("run approved request to Service Agent assignment:", err)
	}
	// Restart again while the assigned work request is pending. The durable
	// assignment, workflow wait, and immutable definition must be enough for a
	// fresh runtime to accept completion and continue the workflow.
	if err := database.Close(); err != nil {
		t.Fatal("close tenant database during assigned work:", err)
	}
	database = openServiceRequestTestDB(t, dbPath)
	loaded.DB = database
	worker, _, instances, requestService, domainKernel = assembleServiceRequestWorkflow(t, loaded, dialect, admission, bus)
	executionStore, err = workflowsql.NewExecutionStore(database, dialect)
	if err != nil {
		t.Fatal("rebuild durable workflow execution store after assigned-work restart:", err)
	}
	dispatcher = newServiceRequestWorkflowTriggerDispatcher(t, loaded, admission, dialect, instances)

	if _, _, err := serviceRequestForStepWithID(t, database, tenant, instance.ID, "agent_assignment", "agent-a"); err != nil {
		t.Fatal("find persisted Service Agent work assignment:", err)
	}
	agentRequest, agentAssignment := serviceRequestForStep(t, database, tenant, instance.ID, "agent_assignment", "agent-a")
	agentExecution := serviceRequestWorkflowExecution(t, tenant, siteName, "agent-a", contract.PrincipalHuman, []string{"Service Agent"}, nil)
	taskKind := contract.RequestTask
	tasks, err := requestService.List(t.Context(), agentExecution, contract.RequestFilter{
		Page: contract.PageRequest{Limit: 10}, View: contract.InboxAction, Kind: &taskKind,
	})
	if err != nil || len(tasks.Items) != 1 || tasks.Items[0].ID != agentRequest || len(tasks.Items[0].AllowedResponses) == 0 {
		t.Fatalf("Service Agent workflow task inbox=%+v err=%v; want assigned task with allowed response", tasks, err)
	}
	if _, err := requestService.Respond(t.Context(), agentExecution, agentRequest, contract.RespondRequest{
		Meta:         contract.CommandMeta{IdempotencyKey: "service-request-complete-1", ExpectedRevision: "1"},
		AssignmentID: agentAssignment, Response: contract.ResponseComplete, Comment: "Work completed",
	}); err != nil {
		t.Fatal("complete assigned Service Request work:", err)
	}
	if resumed, err := executionStore.ResumeTerminalHumanWaits(t.Context(), tenant, 20); err != nil || resumed != 1 {
		t.Fatalf("resume completed work assignment=(%d,%v), want (1,nil)", resumed, err)
	}
	if err := runServiceRequestWorkflowToCompletion(t, t.Context(), worker, dispatcher, database, dialect, tenant, instance.ID, serviceRequestID); err != nil {
		t.Fatal("run Service Request workflow through completion and closure:", err)
	}
	var status string
	if err := database.QueryRowContext(t.Context(), "SELECT status FROM `tabService Request` WHERE name=?", serviceRequestID).Scan(&status); err != nil || status != "Closed" {
		t.Fatalf("final Service Request status=%q err=%v; want Closed", status, err)
	}

	// Exercise the non-urgent branch through the same tenant API and trigger
	// path. It should skip manager approval, mark work In Progress, and then
	// close after the Service Agent completes the assignment.
	normalRequestID := createServiceRequestThroughTenantAPI(t, loaded, dialect, domainKernel, tenant, "Normal")
	if processed, err := dispatcher.Run(t.Context(), 20); err != nil || processed != 1 {
		t.Fatalf("dispatch normal Service Request record.created event: processed=%d err=%v", processed, err)
	}
	var normalInstanceID string
	if err := database.QueryRowContext(t.Context(), `SELECT id FROM _kora_workflow_instance WHERE tenant_id=? AND definition_id=? AND subject_id=?`, string(tenant), "service-request-triage", normalRequestID).Scan(&normalInstanceID); err != nil {
		t.Fatal("load non-urgent Service Request workflow instance:", err)
	}
	normalInstance, err := contract.ParseInstanceID(normalInstanceID)
	if err != nil {
		t.Fatal("parse non-urgent Service Request workflow instance:", err)
	}
	if err := runUntilWorkflowStep(t, t.Context(), worker, database, dialect, tenant, normalInstance, "agent_assignment"); err != nil {
		t.Fatal("run normal Service Request directly to agent assignment:", err)
	}
	var managerApprovalCount int
	if err := database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _kora_request WHERE tenant_id=? AND source_instance_id=? AND source_step_id='manager_approval'`, string(tenant), string(normalInstance)).Scan(&managerApprovalCount); err != nil || managerApprovalCount != 0 {
		t.Fatalf("normal Service Request manager approval requests=%d err=%v; want zero", managerApprovalCount, err)
	}
	if err := database.QueryRowContext(t.Context(), "SELECT status FROM `tabService Request` WHERE name=?", normalRequestID).Scan(&status); err != nil || status != "In Progress" {
		t.Fatalf("normal Service Request status=%q err=%v; want In Progress", status, err)
	}
	normalRequest, normalAssignment := serviceRequestForStep(t, database, tenant, normalInstance, "agent_assignment", "agent-a")
	if _, err := requestService.Respond(t.Context(), agentExecution, normalRequest, contract.RespondRequest{
		Meta:         contract.CommandMeta{IdempotencyKey: "service-request-complete-normal-1", ExpectedRevision: "1"},
		AssignmentID: normalAssignment, Response: contract.ResponseComplete, Comment: "Routine work completed",
	}); err != nil {
		t.Fatal("complete normal Service Request assignment:", err)
	}
	if resumed, err := executionStore.ResumeTerminalHumanWaits(t.Context(), tenant, 20); err != nil || resumed != 1 {
		t.Fatalf("resume normal work assignment=(%d,%v), want (1,nil)", resumed, err)
	}
	if err := runServiceRequestWorkflowToCompletion(t, t.Context(), worker, dispatcher, database, dialect, tenant, normalInstance, normalRequestID); err != nil {
		t.Fatal("complete normal Service Request workflow:", err)
	}
	if err := database.QueryRowContext(t.Context(), "SELECT status FROM `tabService Request` WHERE name=?", normalRequestID).Scan(&status); err != nil || status != "Closed" {
		t.Fatalf("normal Service Request final status=%q err=%v; want Closed", status, err)
	}
	otherRequesterID := createServiceRequestThroughTenantAPIAs(t, loaded, dialect, domainKernel, tenant, "requester-b", "Normal")
	requesterExecution := serviceRequestWorkflowExecution(t, tenant, siteName, "requester-a", contract.PrincipalHuman, []string{"Requester"}, nil)
	listHandler := api.NewHandler(registry, domainKernel.TxManager)
	listRouter := gin.New()
	listRouter.GET("/api/resource/:doctype", func(c *gin.Context) {
		c.Set("site_name", siteName)
		c.Set("site_id", string(tenant))
		c.Set("site_db", database)
		c.Set("site_registry", registry)
		c.Set("site_db_type", dialect.DriverName())
		c.Set("policy_execution", requesterExecution)
		c.Set("user", "requester-a")
		c.Set("user_roles", []string{"Requester"})
		c.Next()
	}, listHandler.HandleList)
	listResponse := httptest.NewRecorder()
	listRouter.ServeHTTP(listResponse, httptest.NewRequest(http.MethodGet, "/api/resource/Service%20Request", nil))
	if listResponse.Code != http.StatusOK {
		t.Fatalf("list own Service Requests: HTTP %d: %s", listResponse.Code, listResponse.Body.String())
	}
	var listed struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(listResponse.Body.Bytes(), &listed); err != nil {
		t.Fatal("decode requester Service Request list:", err)
	}
	listedIDs := make(map[string]bool, len(listed.Data))
	for _, record := range listed.Data {
		if id, ok := record["name"].(string); ok {
			listedIDs[id] = true
		}
	}
	if len(listed.Data) != 2 || !listedIDs[serviceRequestID] || !listedIDs[normalRequestID] || listedIDs[otherRequesterID] {
		t.Fatalf("requester list IDs=%v; want only own request IDs %q and %q", listedIDs, serviceRequestID, normalRequestID)
	}
	entries, err := instances.History(t.Context(), startExecution, instance.ID, 100)
	if err != nil {
		t.Fatal("read authorized workflow history:", err)
	}
	if len(entries) < 8 {
		t.Fatalf("workflow history has %d entries; want approval, work, transitions and completion", len(entries))
	}
	var revisionAdvances int
	var triggerActorRecorded bool
	var managerResolutionActorRecorded bool
	var agentResolutionActorRecorded bool
	for _, entry := range entries {
		if entry.Kind == "started" && entry.ActorID == "requester-a" {
			triggerActorRecorded = true
		}
		if entry.Kind == "human_request_resolved" {
			switch entry.StepID {
			case "manager_approval":
				managerResolutionActorRecorded = entry.ActorID == "manager-a"
			case "agent_assignment":
				agentResolutionActorRecorded = entry.ActorID == "agent-a"
			}
		}
		if entry.Kind == "step_committed" && entry.ActorID != "kora-workflow-runtime" {
			t.Errorf("system step %q actor_id=%q; want Engine workflow identity", entry.StepID, entry.ActorID)
		}
		if entry.Kind == "subject_revision_advanced" || strings.Contains(entry.Detail, "workflow subject revision advanced to") {
			revisionAdvances++
			if entry.Kind == "subject_revision_advanced" && entry.StepID == "manager_approval" && entry.ActorID != "manager-a" {
				t.Errorf("approval subject revision actor_id=%q; want manager-a", entry.ActorID)
			}
		}
	}
	if !triggerActorRecorded {
		t.Error("record-triggered workflow history did not preserve the requester actor")
	}
	if !managerResolutionActorRecorded {
		t.Error("manager approval wait history did not preserve the manager actor")
	}
	if !agentResolutionActorRecorded {
		t.Error("assigned work wait history did not preserve the Service Agent actor")
	}
	finalInstance, err := instances.Get(t.Context(), startExecution, instance.ID)
	if err != nil || finalInstance.Subject.Revision != "4" || revisionAdvances != 3 {
		t.Fatalf("durable subject revision=%q advances=%d err=%v; want revision 4 and three audited advances", finalInstance.Subject.Revision, revisionAdvances, err)
	}
	bus.mu.Lock()
	notifications := append([]eventstream.ChangeEvent(nil), bus.events...)
	bus.mu.Unlock()
	if len(notifications) != 6 {
		t.Fatalf("status notifications=%d; want three transitions for each request", len(notifications))
	}
	for _, notification := range notifications {
		if notification.Operation != eventstream.EventNotification || notification.Data["recipient"] != "requester-a" {
			t.Errorf("notification was not scoped to the requester: %+v", notification)
		}
	}
}

func openServiceRequestTestDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	database, err := sql.Open("sqlite3", "file:"+filepath.ToSlash(path)+"?_busy_timeout=5000&_journal_mode=WAL")
	if err != nil {
		t.Fatal("open SQLite tenant database:", err)
	}
	database.SetMaxOpenConns(1)
	if err := database.PingContext(t.Context()); err != nil {
		_ = database.Close()
		t.Fatal("ping SQLite tenant database:", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

func seedServiceRequestUsers(t *testing.T, database *sql.DB, siteName string) {
	t.Helper()
	for _, user := range []struct{ name, role string }{
		{"requester-a", "Requester"}, {"manager-a", "Service Manager"}, {"agent-a", "Service Agent"},
	} {
		if _, err := database.ExecContext(t.Context(), `INSERT INTO _kora_user (name,site,email,password_hash,full_name,enabled,roles) VALUES (?,?,?,?,?,1,?)`,
			user.name, siteName, user.name+"@example.test", site.PasswordlessPasswordHash, user.name, user.role); err != nil {
			t.Fatalf("seed tenant user %s: %v", user.name, err)
		}
	}
}

func createServiceRequestThroughTenantAPI(t *testing.T, loaded *knet.LoadedSite, dialect db.Dialect, domainKernel *kernel.Kernel, tenant contract.TenantID, priority string) string {
	return createServiceRequestThroughTenantAPIAs(t, loaded, dialect, domainKernel, tenant, "requester-a", priority)
}

func createServiceRequestThroughTenantAPIAs(t *testing.T, loaded *knet.LoadedSite, dialect db.Dialect, domainKernel *kernel.Kernel, tenant contract.TenantID, requester, priority string) string {
	t.Helper()
	handler := api.NewHandler(loaded.Registry, domainKernel.TxManager)
	handler.SiteOutboxes = map[string]outbox.Writer{loaded.Name: outbox.NewSQLWriter(dialect)}
	execution := serviceRequestWorkflowExecution(t, tenant, loaded.Name, requester, contract.PrincipalHuman, []string{"Requester"}, nil)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/api/resource/:doctype", func(c *gin.Context) {
		c.Set("site_name", loaded.Name)
		c.Set("site_id", loaded.SiteID)
		c.Set("site_db", loaded.DB)
		c.Set("site_registry", loaded.Registry)
		c.Set("site_db_type", dialect.DriverName())
		c.Set("policy_execution", execution)
		c.Set("user", requester)
		c.Set("user_role", "Requester")
		c.Set("user_roles", []string{"Requester"})
		c.Next()
	}, handler.HandleCreate)
	label := strings.ToLower(priority)
	payload, err := json.Marshal(map[string]any{
		"requester": requester, "subject": priority + " facility repair",
		"description": "Repair the leaking pipe in the west wing", "priority": priority,
		"due_date": "2030-01-15",
		"items":    []map[string]any{{"item": "Pipe repair kit", "description": "Replacement seal and fittings", "quantity": 2}},
	})
	if err != nil {
		t.Fatal("encode API Service Request:", err)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/resource/Service%20Request", strings.NewReader(string(payload)))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "service-request-create-"+strings.ToLower(requester)+"-"+label)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusCreated {
		t.Fatalf("create Service Request through tenant API: status=%d body=%s", response.Code, response.Body.String())
	}
	var created struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil {
		t.Fatal("decode created Service Request:", err)
	}
	serviceRequestID, _ := created.Data["name"].(string)
	if serviceRequestID == "" {
		t.Fatalf("tenant API response omitted Service Request identity: %s", response.Body.String())
	}
	var storedRequester, subject, description, storedPriority, status, dueDate string
	if err := loaded.DB.QueryRowContext(t.Context(), "SELECT requester,subject,description,priority,status,due_date FROM `tabService Request` WHERE name=?", serviceRequestID).
		Scan(&storedRequester, &subject, &description, &storedPriority, &status, &dueDate); err != nil {
		t.Fatal("read API-created Service Request fields:", err)
	}
	if storedRequester != requester || subject != priority+" facility repair" || description != "Repair the leaking pipe in the west wing" || storedPriority != priority || status != "Submitted" || !strings.HasPrefix(dueDate, "2030-01-15") {
		t.Fatalf("API-created Service Request fields=(%q,%q,%q,%q,%q,%q)", storedRequester, subject, description, storedPriority, status, dueDate)
	}
	var item string
	var quantity float64
	childTable := dialect.QuoteIdent("tabService Request__items")
	if err := loaded.DB.QueryRowContext(t.Context(), `SELECT item,quantity FROM `+childTable+` WHERE parent=? AND parentfield='items' AND parenttype='Service Request'`, serviceRequestID).Scan(&item, &quantity); err != nil {
		t.Fatal("read API-created Request Item child row:", err)
	}
	if item != "Pipe repair kit" || quantity != 2 {
		t.Fatalf("API-created Request Item=(%q,%v); want pipe repair kit, quantity 2", item, quantity)
	}
	return serviceRequestID
}

func assembleServiceRequestWorkflow(t *testing.T, loaded *knet.LoadedSite, dialect db.Dialect, admission *dbaccess.Admission, bus eventstream.Bus) (*workflow.ExecutionWorker, *workflow.Service, *workflow.InstanceService, *requests.Service, *kernel.Kernel) {
	t.Helper()
	requestAuthorizer := func(database *sql.DB, dialect db.Dialect, registry *doctype.Registry, direct requests.Authorizer) (requests.Authorizer, error) {
		store, err := servicerequestsql.New(database, dialect)
		if err != nil {
			return nil, err
		}
		policies, err := workflowsql.NewDefinitionStore(database, dialect)
		if err != nil {
			return nil, err
		}
		return servicerequest.NewRequestAuthorizer(direct, store, registry, policies)
	}
	requestService, _, err := composeRequests(loaded.DB, dialect, loaded.Registry, requestAuthorizer, nil)
	if err != nil {
		t.Fatal("compose Service Request policy:", err)
	}
	domainKernel := kernel.New(dialect, outbox.NewSQLWriter(dialect))
	domainKernel.Commands = kernel.NewCommandRegistry()
	domainKernel.TxManager = &orm.TxManager{DB: loaded.DB, Registry: loaded.Registry, Dialect: dialect, Outbox: domainKernel.Outbox, SiteName: loaded.Name}
	cfg := SelfHostedWorkflowConfig()
	cfg.EventBus = bus
	cfg.ServiceGrants = []policy.Grant{
		{Resource: servicerequest.ServiceRequest, Operation: "read"},
		{Resource: servicerequest.ServiceRequest, Operation: "submit"},
		{Resource: "workflow.status", Operation: "submit"},
		{Resource: "workflow.notification", Operation: "submit"},
		{Resource: servicerequest.WorkflowApprovalSubmitGrant, Operation: "submit"},
		{Resource: servicerequest.WorkflowAssignmentSubmitGrant, Operation: "submit"},
	}
	worker, definitions, instances, err := configureTenantWorkflow(t.Context(), cfg, loaded, tenantWorkflowDeps{dialect: dialect, requests: requestService, admission: admission, domainKernel: domainKernel})
	if err != nil {
		t.Fatal("configure tenant Service Request workflow:", err)
	}
	return worker, definitions, instances, requestService, domainKernel
}

func newServiceRequestWorkflowAdmission(t *testing.T) *dbaccess.Admission {
	t.Helper()
	admission, err := dbaccess.NewAdmission(4, 4, time.Second)
	if err != nil {
		t.Fatal("create tenant work admission:", err)
	}
	return admission
}

func serviceRequestWorkflowExecution(t *testing.T, tenant contract.TenantID, siteName, principal string, kind contract.PrincipalType, roles []string, grants []policy.Grant) policy.Execution {
	t.Helper()
	actor := contract.ActorContext{PrincipalID: principal, PrincipalType: kind, Site: siteName, Roles: roles, AuthenticatedAt: time.Now().UTC()}
	if kind == contract.PrincipalHuman {
		actor.SubjectUserID = principal
	}
	execution, err := policy.NewVerifiedExecutionWithGrants(tenant, actor, grants)
	if err != nil {
		t.Fatal("create verified tenant execution:", err)
	}
	return execution
}

func serviceRequestForStep(t *testing.T, database *sql.DB, tenant contract.TenantID, instance contract.InstanceID, step, principal string) (contract.RequestID, contract.AssignmentID) {
	t.Helper()
	request, assignment, err := serviceRequestForStepWithID(t, database, tenant, instance, step, principal)
	if err != nil {
		t.Fatal(err)
	}
	return request, assignment
}

func serviceRequestForStepWithID(t *testing.T, database *sql.DB, tenant contract.TenantID, instance contract.InstanceID, step, principal string) (contract.RequestID, contract.AssignmentID, error) {
	t.Helper()
	var requestID, assignmentID string
	err := database.QueryRowContext(t.Context(), `SELECT r.id,a.id FROM _kora_request r JOIN _kora_request_assignment a ON a.tenant_id=r.tenant_id AND a.request_id=r.id WHERE r.tenant_id=? AND r.source_instance_id=? AND r.source_step_id=? AND a.assignee_kind='user' AND a.assignee_id=? AND r.status='pending' AND a.status='pending'`,
		string(tenant), string(instance), step, principal).Scan(&requestID, &assignmentID)
	if err != nil {
		return "", "", fmt.Errorf("read %s assignment for %s: %w", step, principal, err)
	}
	parsedRequest, err := contract.ParseRequestID(requestID)
	if err != nil {
		return "", "", err
	}
	parsedAssignment, err := contract.ParseAssignmentID(assignmentID)
	if err != nil {
		return "", "", err
	}
	return parsedRequest, parsedAssignment, nil
}

func runUntilWorkflowStep(t *testing.T, ctx context.Context, worker *workflow.ExecutionWorker, database *sql.DB, dialect db.Dialect, tenant contract.TenantID, instance contract.InstanceID, want contract.StepID) error {
	t.Helper()
	store, err := workflowsql.NewInstanceStore(database, dialect)
	if err != nil {
		return err
	}
	for i := 0; i < 20; i++ {
		current, err := store.GetInstance(ctx, tenant, instance)
		if err != nil {
			return err
		}
		if current.CurrentStep == want && current.Status == contract.InstanceWaiting {
			return nil
		}
		if err := worker.RunOnce(ctx); err != nil {
			return err
		}
	}
	current, err := store.GetInstance(ctx, tenant, instance)
	return fmt.Errorf("workflow did not reach waiting step %q; current=%+v err=%v", want, current, err)
}

func newServiceRequestWorkflowTriggerDispatcher(t *testing.T, loaded *knet.LoadedSite, admission *dbaccess.Admission, dialect db.Dialect, instances *workflow.InstanceService) *outbox.Dispatcher {
	t.Helper()
	dispatcher := outbox.NewDispatcher(loaded.DB, dialect)
	dispatcher.WorkAdmission = admission
	tenant, err := contract.ParseTenantID(loaded.SiteID)
	if err != nil {
		t.Fatal("parse stable tenant identity:", err)
	}
	if err := registerRecordTriggerConsumer(dispatcher, func(ctx context.Context, event contract.EventEnvelope) error {
		_, err := instances.StartFromRecordEvent(ctx, tenant, loaded.Name, event)
		return err
	}); err != nil {
		t.Fatal("register record-trigger test consumer:", err)
	}
	return dispatcher
}

func runServiceRequestWorkflowToCompletion(t *testing.T, ctx context.Context, worker *workflow.ExecutionWorker, dispatcher *outbox.Dispatcher, database *sql.DB, dialect db.Dialect, tenant contract.TenantID, instance contract.InstanceID, serviceRequestID string) error {
	t.Helper()
	store, err := workflowsql.NewInstanceStore(database, dialect)
	if err != nil {
		return err
	}
	for i := 0; i < 100; i++ {
		if _, err := dispatcher.Run(ctx, 100); err != nil {
			return err
		}
		if err := worker.RunOnce(ctx); err != nil {
			return err
		}
		current, err := store.GetInstance(ctx, tenant, instance)
		if err != nil {
			return err
		}
		if current.Status == contract.InstanceCompleted {
			// Let status-triggered instances advance through their terminal step,
			// including notifications enqueued by the final close.
			for j := 0; j < 20; j++ {
				if _, err := dispatcher.Run(ctx, 100); err != nil {
					return err
				}
				if err := worker.RunOnce(ctx); err != nil {
					return err
				}
			}
			return nil
		}
	}
	current, err := store.GetInstance(ctx, tenant, instance)
	var failure string
	_ = database.QueryRowContext(ctx, `SELECT failure FROM _kora_workflow_attempt WHERE tenant_id=? AND instance_id=? ORDER BY started_at DESC LIMIT 1`, string(tenant), string(instance)).Scan(&failure)
	var details []string
	rows, _ := database.QueryContext(ctx, `SELECT step_id,kind,detail FROM _kora_workflow_history WHERE tenant_id=? AND instance_id=? ORDER BY sequence`, string(tenant), string(instance))
	if rows != nil {
		defer rows.Close()
		for rows.Next() {
			var step, kind, detail string
			if rows.Scan(&step, &kind, &detail) == nil {
				details = append(details, step+"/"+kind+":"+detail)
			}
		}
	}
	var status string
	_ = database.QueryRowContext(ctx, "SELECT status FROM `tabService Request` WHERE name=?", serviceRequestID).Scan(&status)
	var audit string
	_ = database.QueryRowContext(ctx, `SELECT COALESCE(error_type,'') FROM _kora_operation_audit WHERE command_name='workflow.status_transition' ORDER BY created_at DESC LIMIT 1`).Scan(&audit)
	return fmt.Errorf("workflow did not complete; current=%+v request_status=%q audit_error=%q failure=%q history=%v err=%v", current, status, audit, failure, details, err)
}

type serviceRequestWorkflowBus struct {
	mu     sync.Mutex
	events []eventstream.ChangeEvent
}

func (b *serviceRequestWorkflowBus) Publish(event eventstream.ChangeEvent) error {
	b.mu.Lock()
	b.events = append(b.events, event)
	b.mu.Unlock()
	return nil
}
func (*serviceRequestWorkflowBus) Subscribe() (<-chan eventstream.ChangeEvent, error) {
	return make(chan eventstream.ChangeEvent), nil
}
func (*serviceRequestWorkflowBus) DrainWAL(func(eventstream.ChangeEvent)) (int, error) { return 0, nil }
func (*serviceRequestWorkflowBus) RotateWAL() (string, error)                          { return "", nil }
func (*serviceRequestWorkflowBus) CommitWALRotation(string) error                      { return nil }
func (*serviceRequestWorkflowBus) Dropped() int64                                      { return 0 }
func (*serviceRequestWorkflowBus) Close() error                                        { return nil }

var _ eventstream.Bus = (*serviceRequestWorkflowBus)(nil)

func serviceRequestWorkflowTransactionOpener(t *testing.T, tenant contract.TenantID, database *sql.DB, admission *dbaccess.Admission) process.TenantTransaction {
	t.Helper()
	opener, err := process.NewTenantTransactionOpener(tenant, database, admission)
	if err != nil {
		t.Fatal("create tenant transaction opener:", err)
	}
	return opener
}
