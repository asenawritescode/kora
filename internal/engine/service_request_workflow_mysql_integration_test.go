//go:build integration

package engine

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/application/process"
	servicerequest "github.com/asenawritescode/kora/internal/application/servicerequest"
	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/eventstream"
	knet "github.com/asenawritescode/kora/internal/net"
	"github.com/asenawritescode/kora/internal/site"
	workflowsql "github.com/asenawritescode/kora/internal/workflow/sqlstore"
	"github.com/go-sql-driver/mysql"
)

// This exercises the complete packaged Service Request flow using MySQL as the
// tenant store, including process restarts while approval and work are pending.
func TestMySQLServiceRequestWorkflowSurvivesRestartAndClosesRequest(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("KORA_CONFIG_DISPOSABLE_MYSQL_DSN"))
	if dsn == "" {
		t.Skip("set KORA_CONFIG_DISPOSABLE_MYSQL_DSN to a disposable loopback MySQL service")
	}
	database, databaseName := isolatedDB(t, "mysql", dsn)
	database.SetMaxOpenConns(8)
	if err := database.PingContext(t.Context()); err != nil {
		t.Fatal("ping isolated MySQL database:", err)
	}
	dialect := db.Resolve("mysql")
	ctx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
	defer cancel()
	if err := site.BootstrapSystemTablesContext(ctx, database, dialect); err != nil {
		t.Fatal("bootstrap MySQL tenant system tables:", err)
	}
	tenant := contract.TenantID("tenant-" + strings.ToLower(contract.NewID()))
	siteName := fmt.Sprintf("service-request-%s.example.test", strings.ToLower(contract.NewID()))
	registry := doctype.NewRegistry()
	if err := site.ImportConfigForTenant(database, registry, databaseName, siteName, string(tenant), "../../config/servicerequest", dialect); err != nil {
		t.Fatal("import Service Request pack into MySQL tenant:", err)
	}
	seedServiceRequestUsers(t, database, siteName)
	bus := &serviceRequestWorkflowBus{}
	admission := newServiceRequestWorkflowAdmission(t)
	loaded := &knet.LoadedSite{SiteID: string(tenant), Name: siteName, DB: database, Registry: registry, DBType: "mysql"}
	worker, _, instances, requestService, domainKernel := assembleServiceRequestWorkflow(t, loaded, dialect, admission, bus)
	requestID := createServiceRequestThroughTenantAPI(t, loaded, dialect, domainKernel, tenant, "Urgent")
	startExecution := serviceRequestWorkflowExecution(t, tenant, siteName, "requester-a", contract.PrincipalHuman, []string{doctype.AdminRole}, nil)
	dispatcher := newServiceRequestWorkflowTriggerDispatcher(t, loaded, admission, dialect, instances)
	if processed, err := dispatcher.Run(ctx, 20); err != nil || processed != 1 {
		t.Fatalf("dispatch MySQL record.created event: processed=%d err=%v", processed, err)
	}
	var rawInstanceID string
	if err := database.QueryRowContext(ctx, `SELECT id FROM _kora_workflow_instance WHERE tenant_id=? AND definition_id=? AND subject_id=?`, string(tenant), "service-request-triage", requestID).Scan(&rawInstanceID); err != nil {
		t.Fatal("read MySQL workflow instance identity:", err)
	}
	instance, err := contract.ParseInstanceID(rawInstanceID)
	if err != nil {
		t.Fatal("parse MySQL workflow instance identity:", err)
	}
	if err := runUntilWorkflowStep(t, ctx, worker, database, dialect, tenant, instance, "manager_approval"); err != nil {
		t.Fatal("run MySQL urgent workflow to manager approval:", err)
	}
	approvalRequest, approvalAssignment := serviceRequestForStep(t, database, tenant, instance, "manager_approval", "manager-a")
	if err := database.Close(); err != nil {
		t.Fatal("close MySQL tenant before approval restart:", err)
	}
	database = reopenServiceRequestMySQL(t, dsn, databaseName)
	loaded.DB = database
	worker, _, instances, requestService, domainKernel = assembleServiceRequestWorkflow(t, loaded, dialect, admission, bus)
	managerExecution := serviceRequestWorkflowExecution(t, tenant, siteName, "manager-a", contract.PrincipalHuman, []string{"Service Manager"}, nil)
	instanceStore, err := workflowsql.NewInstanceStore(database, dialect)
	if err != nil {
		t.Fatal("open MySQL workflow subject revision store:", err)
	}
	coordinator, err := process.NewCoordinator(requestService, domainKernel, registry,
		serviceRequestWorkflowTransactionOpener(t, tenant, database, admission),
		map[string]process.WorkflowApproval{servicerequest.ApprovalPolicyID: {SubjectKind: servicerequest.ServiceRequest, Action: servicerequest.ApprovalAction, RejectAction: servicerequest.RejectAction}}, instanceStore)
	if err != nil {
		t.Fatal("construct MySQL governed approval coordinator:", err)
	}
	if _, err := coordinator.ApproveAndApply(ctx, managerExecution, approvalRequest, contract.RespondRequest{
		Meta:         contract.CommandMeta{IdempotencyKey: "service-request-mysql-approve", ExpectedRevision: "1"},
		AssignmentID: approvalAssignment, Response: contract.ResponseApprove, Comment: "Approved urgent work",
	}); err != nil {
		t.Fatal("approve urgent request after MySQL restart:", err)
	}
	executionStore, err := workflowsql.NewExecutionStore(database, dialect)
	if err != nil {
		t.Fatal("open MySQL workflow execution store:", err)
	}
	if resumed, err := executionStore.ResumeTerminalHumanWaits(ctx, tenant, 20); err != nil || resumed != 1 {
		t.Fatalf("resume approval after MySQL restart=(%d,%v); want (1,nil)", resumed, err)
	}
	dispatcher = newServiceRequestWorkflowTriggerDispatcher(t, loaded, admission, dialect, instances)
	if err := runUntilWorkflowStep(t, ctx, worker, database, dialect, tenant, instance, "agent_assignment"); err != nil {
		t.Fatal("run approved MySQL workflow to agent assignment:", err)
	}
	agentRequest, agentAssignment := serviceRequestForStep(t, database, tenant, instance, "agent_assignment", "agent-a")
	if err := database.Close(); err != nil {
		t.Fatal("close MySQL tenant before work restart:", err)
	}
	database = reopenServiceRequestMySQL(t, dsn, databaseName)
	loaded.DB = database
	worker, _, instances, requestService, domainKernel = assembleServiceRequestWorkflow(t, loaded, dialect, admission, bus)
	executionStore, err = workflowsql.NewExecutionStore(database, dialect)
	if err != nil {
		t.Fatal("reopen MySQL workflow execution store:", err)
	}
	dispatcher = newServiceRequestWorkflowTriggerDispatcher(t, loaded, admission, dialect, instances)
	agentExecution := serviceRequestWorkflowExecution(t, tenant, siteName, "agent-a", contract.PrincipalHuman, []string{"Service Agent"}, nil)
	if _, err := requestService.Respond(ctx, agentExecution, agentRequest, contract.RespondRequest{
		Meta:         contract.CommandMeta{IdempotencyKey: "service-request-mysql-complete", ExpectedRevision: "1"},
		AssignmentID: agentAssignment, Response: contract.ResponseComplete, Comment: "Work completed",
	}); err != nil {
		t.Fatal("complete assigned request after MySQL restart:", err)
	}
	if resumed, err := executionStore.ResumeTerminalHumanWaits(ctx, tenant, 20); err != nil || resumed != 1 {
		t.Fatalf("resume completed work after MySQL restart=(%d,%v); want (1,nil)", resumed, err)
	}
	dispatcher = newServiceRequestWorkflowTriggerDispatcher(t, loaded, admission, dialect, instances)
	if err := runServiceRequestWorkflowToCompletion(t, ctx, worker, dispatcher, database, dialect, tenant, instance, requestID); err != nil {
		t.Fatal("complete MySQL Service Request workflow:", err)
	}
	var status string
	if err := database.QueryRowContext(ctx, "SELECT status FROM `tabService Request` WHERE name=?", requestID).Scan(&status); err != nil || status != "Closed" {
		t.Fatalf("MySQL Service Request status=%q err=%v; want Closed", status, err)
	}
	entries, err := instances.History(ctx, startExecution, instance, 100)
	if err != nil {
		t.Fatal("read MySQL workflow history:", err)
	}
	var triggerActor, managerActor bool
	for _, entry := range entries {
		if entry.Kind == "started" && entry.ActorID == "requester-a" {
			triggerActor = true
		}
		if entry.Kind == "subject_revision_advanced" && entry.StepID == "manager_approval" && entry.ActorID == "manager-a" {
			managerActor = true
		}
	}
	if !triggerActor || !managerActor {
		t.Fatalf("MySQL workflow history lost actor context: requester=%t manager=%t entries=%+v", triggerActor, managerActor, entries)
	}
	bus.mu.Lock()
	notifications := append([]eventstream.ChangeEvent(nil), bus.events...)
	bus.mu.Unlock()
	if len(notifications) != 3 {
		t.Fatalf("MySQL status notifications=%d; want three requester updates", len(notifications))
	}
	for _, notification := range notifications {
		if notification.Operation != eventstream.EventNotification || notification.Data["recipient"] != "requester-a" {
			t.Errorf("MySQL notification escaped requester scope: %+v", notification)
		}
	}
}

func TestMySQLServiceRequestApprovalRetriesAfterManagerMembershipAppears(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("KORA_CONFIG_DISPOSABLE_MYSQL_DSN"))
	if dsn == "" {
		t.Skip("set KORA_CONFIG_DISPOSABLE_MYSQL_DSN to a disposable loopback MySQL service")
	}
	database, databaseName := isolatedDB(t, "mysql", dsn)
	database.SetMaxOpenConns(8)
	if err := database.PingContext(t.Context()); err != nil {
		t.Fatal("ping isolated MySQL database:", err)
	}
	dialect := db.Resolve("mysql")
	ctx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
	defer cancel()
	if err := site.BootstrapSystemTablesContext(ctx, database, dialect); err != nil {
		t.Fatal("bootstrap MySQL tenant system tables:", err)
	}
	tenant := contract.TenantID("tenant-" + strings.ToLower(contract.NewID()))
	siteName := fmt.Sprintf("service-request-retry-%s.example.test", strings.ToLower(contract.NewID()))
	registry := doctype.NewRegistry()
	if err := site.ImportConfigForTenant(database, registry, databaseName, siteName, string(tenant), "../../config/servicerequest", dialect); err != nil {
		t.Fatal("import Service Request pack into MySQL tenant:", err)
	}
	seedServiceRequestUsers(t, database, siteName)
	if _, err := database.ExecContext(ctx, `UPDATE _kora_user SET roles='Requester' WHERE site=? AND name='manager-a'`, siteName); err != nil {
		t.Fatal("remove initial manager role:", err)
	}
	bus := &serviceRequestWorkflowBus{}
	admission := newServiceRequestWorkflowAdmission(t)
	loaded := &knet.LoadedSite{SiteID: string(tenant), Name: siteName, DB: database, Registry: registry, DBType: "mysql"}
	worker, _, instances, _, domainKernel := assembleServiceRequestWorkflow(t, loaded, dialect, admission, bus)
	requestID := createServiceRequestThroughTenantAPI(t, loaded, dialect, domainKernel, tenant, "Urgent")
	dispatcher := newServiceRequestWorkflowTriggerDispatcher(t, loaded, admission, dialect, instances)
	if processed, err := dispatcher.Run(ctx, 20); err != nil || processed != 1 {
		t.Fatalf("dispatch MySQL record.created event: processed=%d err=%v", processed, err)
	}
	var rawInstanceID string
	if err := database.QueryRowContext(ctx, `SELECT id FROM _kora_workflow_instance WHERE tenant_id=? AND definition_id=? AND subject_id=?`, string(tenant), "service-request-triage", requestID).Scan(&rawInstanceID); err != nil {
		t.Fatal("read workflow instance identity:", err)
	}
	instance, err := contract.ParseInstanceID(rawInstanceID)
	if err != nil {
		t.Fatal("parse workflow instance identity:", err)
	}
	// Run the urgent condition, then fail authorization while no distinct
	// Service Manager is eligible. The owner cannot approve their own request.
	if err := worker.RunOnce(ctx); err != nil {
		t.Fatal("run urgent condition:", err)
	}
	if err := worker.RunOnce(ctx); err == nil {
		t.Fatal("human approval step succeeded without an eligible manager")
	}
	instanceStore, err := workflowsql.NewInstanceStore(database, dialect)
	if err != nil {
		t.Fatal("create workflow instance store:", err)
	}
	current, err := instanceStore.GetInstance(ctx, tenant, instance)
	if err != nil {
		t.Fatal("read failed approval instance:", err)
	}
	if current.Status != contract.InstanceRetrying || current.NextWakeAt == nil || !current.NextWakeAt.After(time.Now().UTC()) {
		t.Fatalf("failed approval was not durably delayed: %+v", current)
	}
	// A worker poll before the persisted wake time must not reclaim the claim.
	if err := worker.RunOnce(ctx); err != nil {
		t.Fatal("poll before retry wake:", err)
	}
	var approvalCount int
	if err := database.QueryRowContext(ctx, `SELECT COUNT(*) FROM _kora_request WHERE tenant_id=? AND source_instance_id=? AND source_step_id='manager_approval'`, string(tenant), string(instance)).Scan(&approvalCount); err != nil || approvalCount != 0 {
		t.Fatalf("approval requests before retry=%d err=%v; want none", approvalCount, err)
	}
	// Simulate an Engine restart while the failed claim is waiting for its
	// durable retry time. The wake time and history must come from MySQL.
	if err := database.Close(); err != nil {
		t.Fatal("close MySQL tenant before delayed approval retry:", err)
	}
	database = reopenServiceRequestMySQL(t, dsn, databaseName)
	loaded.DB = database
	worker, _, instances, _, _ = assembleServiceRequestWorkflow(t, loaded, dialect, admission, bus)
	instanceStore, err = workflowsql.NewInstanceStore(database, dialect)
	if err != nil {
		t.Fatal("reopen workflow instance store:", err)
	}
	if _, err := database.ExecContext(ctx, `UPDATE _kora_user SET roles='Service Manager' WHERE site=? AND name='manager-a'`, siteName); err != nil {
		t.Fatal("add an eligible manager:", err)
	}
	if _, err := database.ExecContext(ctx, `UPDATE _kora_auth_revision SET membership_revision=membership_revision+1 WHERE id=1`); err != nil {
		t.Fatal("advance membership revision:", err)
	}
	if wait := time.Until(*current.NextWakeAt); wait > 0 {
		select {
		case <-ctx.Done():
			t.Fatal("wait for durable workflow retry:", ctx.Err())
		case <-time.After(wait + 25*time.Millisecond):
		}
	}
	if err := worker.RunOnce(ctx); err != nil {
		t.Fatal("retry approval after manager membership update:", err)
	}
	current, err = instanceStore.GetInstance(ctx, tenant, instance)
	if err != nil || current.Status != contract.InstanceWaiting || current.CurrentStep != "manager_approval" {
		t.Fatalf("approval retry state=%+v err=%v; want waiting at manager_approval", current, err)
	}
	var assignee string
	if err := database.QueryRowContext(ctx, `SELECT a.assignee_id FROM _kora_request r JOIN _kora_request_assignment a ON a.tenant_id=r.tenant_id AND a.request_id=r.id WHERE r.tenant_id=? AND r.source_instance_id=? AND r.source_step_id='manager_approval' AND r.status='pending' AND a.status='pending'`, string(tenant), string(instance)).Scan(&assignee); err != nil || assignee != "manager-a" {
		t.Fatalf("retry approval assignee=%q err=%v; want manager-a", assignee, err)
	}
	history, err := instanceStore.ListHistory(ctx, tenant, instance, 100)
	if err != nil {
		t.Fatal("read retry history:", err)
	}
	var retryRecorded bool
	for _, entry := range history {
		if entry.Kind == "retry_scheduled" && entry.StepID == "manager_approval" && entry.ActorID == "kora-workflow-runtime" && strings.Contains(entry.Detail, "no active Service Manager") {
			retryRecorded = true
		}
	}
	if !retryRecorded {
		t.Fatalf("workflow history did not explain the delayed retry: %+v", history)
	}
}

func reopenServiceRequestMySQL(t *testing.T, dsn, databaseName string) *sql.DB {
	t.Helper()
	config, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal("parse disposable MySQL DSN for restart:", err)
	}
	config.DBName = databaseName
	database, err := sql.Open("mysql", config.FormatDSN())
	if err != nil {
		t.Fatal("reopen isolated MySQL tenant:", err)
	}
	database.SetMaxOpenConns(8)
	if err := database.PingContext(t.Context()); err != nil {
		_ = database.Close()
		t.Fatal("ping restarted MySQL tenant:", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

var _ eventstream.Bus = (*serviceRequestWorkflowBus)(nil)
