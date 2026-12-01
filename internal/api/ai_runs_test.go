package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/orm"
	"github.com/asenawritescode/kora/internal/policy"
)

func TestHandleAIGrantApprovalTransitionsPendingRow(t *testing.T) {
	gin.SetMode(gin.TestMode)

	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer mockDB.Close()

	reg := doctype.NewRegistry()
	handler := NewHandler(reg, &orm.TxManager{DB: mockDB, Registry: reg, Dialect: db.Resolve("mysql")})

	requestedAt := time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC)
	mock.ExpectExec("UPDATE _kora_ai_approval SET state = 'granted', granted_at = \\?, granted_by = \\? WHERE id = \\? AND site = \\? AND actor_principal_id = \\? AND state = 'pending_approval'").
		WithArgs(sqlmock.AnyArg(), "alice", "approval-1", "test.local", "alice").
		WillReturnResult(sqlmock.NewResult(1, 1))
	grantedRows := sqlmock.NewRows([]string{
		"id", "site", "operation_id", "actor_principal_id", "actor_principal_type",
		"tool_name", "state", "target_fingerprint", "argument_hash", "record_version",
		"requested_at", "expires_at", "granted_at", "granted_by", "auth_session_id",
	}).AddRow(
		"approval-1", "test.local", "op-1", "alice", "agent",
		"customer_update", "granted", "fingerprint", "fingerprint", 1,
		requestedAt, nil, time.Date(2026, 8, 13, 11, 0, 0, 0, time.UTC), "alice", "sess-1",
	)
	mock.ExpectQuery("SELECT id, site, operation_id, actor_principal_id, actor_principal_type, tool_name, state, target_fingerprint, argument_hash, record_version, requested_at, expires_at, granted_at, granted_by, auth_session_id FROM _kora_ai_approval WHERE id = \\?").
		WithArgs("approval-1").
		WillReturnRows(grantedRows)
	mock.ExpectQuery("SELECT id, site, requested_by, conversation_id, channel, status, model, provider, current_step_id, summary, input_message, output_message, error_message, cancel_reason, resume_token, created_at, updated_at, completed_at, cancelled_at, retention_expires_at FROM _kora_ai_run WHERE id = \\?").
		WithArgs("op-1").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "site", "requested_by", "conversation_id", "channel", "status", "model", "provider", "current_step_id", "summary", "input_message", "output_message", "error_message", "cancel_reason", "resume_token", "created_at", "updated_at", "completed_at", "cancelled_at", "retention_expires_at",
		}).AddRow("op-1", "test.local", "", "conv-1", "chat", "pending_approval", "gpt-4o", "openai_api_key", "step-1", "summary", "hello", "", "approval required", "", "resume-1", requestedAt, requestedAt, requestedAt, requestedAt, requestedAt))
	mock.ExpectExec("INSERT INTO _kora_ai_run").
		WithArgs(
			"op-1", "test.local", "", "conv-1", "chat", "planning", "gpt-4o", "openai_api_key", "step-1", "summary", "hello", "", "", "", "resume-1", sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
		).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery("SELECT id, site, requested_by, conversation_id, channel, status, model, provider, current_step_id, summary, input_message, output_message, error_message, cancel_reason, resume_token, created_at, updated_at, completed_at, cancelled_at, retention_expires_at FROM _kora_ai_run WHERE id = \\?").
		WithArgs("op-1").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "site", "requested_by", "conversation_id", "channel", "status", "model", "provider", "current_step_id", "summary", "input_message", "output_message", "error_message", "cancel_reason", "resume_token", "created_at", "updated_at", "completed_at", "cancelled_at", "retention_expires_at",
		}).AddRow("op-1", "test.local", "", "conv-1", "chat", "planning", "gpt-4o", "openai_api_key", "step-1", "summary", "hello", "", "", "", "resume-1", requestedAt, requestedAt, requestedAt, requestedAt, requestedAt))

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/ai/approvals/approval-1/grant", strings.NewReader(`{"granted_by":"mallory"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Params = gin.Params{{Key: "id", Value: "approval-1"}}
	c.Set("site_db", mockDB)
	c.Set("site_registry", reg)
	c.Set("site_name", "test.local")
	c.Set("user", "mallory")
	execution, err := policy.NewVerifiedExecution("tenant-stable", contract.ActorContext{
		PrincipalID: "alice", PrincipalType: contract.PrincipalHuman, SubjectUserID: "alice", Site: "test.local",
	})
	if err != nil {
		t.Fatal(err)
	}
	c.Set("policy_execution", execution)

	handler.HandleAIGrantApproval(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"run_status":"planning"`) {
		t.Fatalf("expected run status in response, body=%s", w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet mock expectations: %v", err)
	}
}

func TestHandleAIGrantApprovalRejectsDifferentOwner(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer mockDB.Close()
	reg := doctype.NewRegistry()
	handler := NewHandler(reg, &orm.TxManager{DB: mockDB, Registry: reg, Dialect: db.Resolve("mysql")})
	mock.ExpectExec("UPDATE _kora_ai_approval SET state = 'granted', granted_at = \\?, granted_by = \\? WHERE id = \\? AND site = \\? AND actor_principal_id = \\? AND state = 'pending_approval'").
		WithArgs(sqlmock.AnyArg(), "alice", "approval-foreign", "test.local", "alice").
		WillReturnResult(sqlmock.NewResult(0, 0))
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/ai/approvals/approval-foreign/grant", nil)
	c.Params = gin.Params{{Key: "id", Value: "approval-foreign"}}
	c.Set("site_db", mockDB)
	c.Set("site_registry", reg)
	c.Set("site_name", "test.local")
	execution, err := policy.NewVerifiedExecution("tenant-stable", contract.ActorContext{
		PrincipalID: "alice", PrincipalType: contract.PrincipalHuman, SubjectUserID: "alice", Site: "test.local",
	})
	if err != nil {
		t.Fatal(err)
	}
	c.Set("policy_execution", execution)
	handler.HandleAIGrantApproval(c)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d; body=%s", w.Code, http.StatusNotFound, w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet mock expectations: %v", err)
	}
}

func TestHandleAIListApprovalsRequiresVerifiedExecution(t *testing.T) {
	gin.SetMode(gin.TestMode)
	handler := NewHandler(doctype.NewRegistry(), nil)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/ai/approvals", nil)
	c.Set("user", "attacker")
	c.Set("user_role", "Administrator")
	c.Set("user_roles", []string{"Administrator"})
	handler.HandleAIListApprovals(c)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d; body=%s", w.Code, http.StatusUnauthorized, w.Body.String())
	}
}

func TestHandleAIResumeDoesNotLeakRunSummary(t *testing.T) {
	gin.SetMode(gin.TestMode)

	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer mockDB.Close()

	reg := doctype.NewRegistry()
	handler := NewHandler(reg, &orm.TxManager{DB: mockDB, Registry: reg, Dialect: db.Resolve("mysql")})

	now := time.Date(2026, 8, 13, 12, 0, 0, 0, time.UTC)
	mock.ExpectQuery("SELECT id, site, requested_by, conversation_id, channel, status, model, provider, current_step_id, summary, input_message, output_message, error_message, cancel_reason, resume_token, created_at, updated_at, completed_at, cancelled_at, retention_expires_at FROM _kora_ai_run WHERE id = \\?").
		WithArgs("run-1").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "site", "requested_by", "conversation_id", "channel", "status", "model", "provider", "current_step_id", "summary", "input_message", "output_message", "error_message", "cancel_reason", "resume_token", "created_at", "updated_at", "completed_at", "cancelled_at", "retention_expires_at",
		}).AddRow("run-1", "test.local", "alice", "conv-1", "chat", "planning", "gpt-4o", "openai_api_key", "step-1", "sensitive summary", "hello", "assistant answer", "", "", "resume-1", now, now, now, now, time.Time{}))
	mock.ExpectQuery("SELECT id, site, requested_by, conversation_id, channel, status, model, provider, current_step_id, summary, input_message, output_message, error_message, cancel_reason, resume_token, created_at, updated_at, completed_at, cancelled_at, retention_expires_at FROM _kora_ai_run WHERE id = \\?").
		WithArgs("run-1").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "site", "requested_by", "conversation_id", "channel", "status", "model", "provider", "current_step_id", "summary", "input_message", "output_message", "error_message", "cancel_reason", "resume_token", "created_at", "updated_at", "completed_at", "cancelled_at", "retention_expires_at",
		}).AddRow("run-1", "test.local", "alice", "conv-1", "chat", "planning", "gpt-4o", "openai_api_key", "step-1", "sensitive summary", "hello", "assistant answer", "", "", "resume-1", now, now, now, now, time.Time{}))
	mock.ExpectExec("UPDATE _kora_ai_run").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("SELECT id, site, requested_by, conversation_id, channel, status, model, provider, current_step_id, summary, input_message, output_message, error_message, cancel_reason, resume_token, created_at, updated_at, completed_at, cancelled_at, retention_expires_at FROM _kora_ai_run WHERE id = \\?").
		WithArgs("run-1").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "site", "requested_by", "conversation_id", "channel", "status", "model", "provider", "current_step_id", "summary", "input_message", "output_message", "error_message", "cancel_reason", "resume_token", "created_at", "updated_at", "completed_at", "cancelled_at", "retention_expires_at",
		}).AddRow("run-1", "test.local", "alice", "conv-1", "chat", "planning", "gpt-4o", "openai_api_key", "step-1", "sensitive summary", "hello", "assistant answer", "", "", "resume-2", now, now, now, now, time.Time{}))

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/ai/runs/run-1/resume", bytes.NewBufferString(`{"resume_token":"resume-1"}`))
	c.Params = gin.Params{{Key: "id", Value: "run-1"}}
	c.Set("site_db", mockDB)
	c.Set("site_registry", reg)
	setAIRunCaller(t, c, "alice")

	handler.HandleAIResume(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "sensitive summary") || strings.Contains(w.Body.String(), "assistant answer") {
		t.Fatalf("response leaked run internals: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"resume_token":"resume-2"`) {
		t.Fatalf("expected resume token in response, body=%s", w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet mock expectations: %v", err)
	}
}

func TestHandleAICancelMarksRunCancelled(t *testing.T) {
	gin.SetMode(gin.TestMode)

	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer mockDB.Close()

	reg := doctype.NewRegistry()
	handler := NewHandler(reg, &orm.TxManager{DB: mockDB, Registry: reg, Dialect: db.Resolve("mysql")})

	now := time.Date(2026, 8, 13, 13, 0, 0, 0, time.UTC)
	mock.ExpectQuery("SELECT id, site, requested_by, conversation_id, channel, status, model, provider, current_step_id, summary, input_message, output_message, error_message, cancel_reason, resume_token, created_at, updated_at, completed_at, cancelled_at, retention_expires_at FROM _kora_ai_run WHERE id = \\?").
		WithArgs("run-1").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "site", "requested_by", "conversation_id", "channel", "status", "model", "provider", "current_step_id", "summary", "input_message", "output_message", "error_message", "cancel_reason", "resume_token", "created_at", "updated_at", "completed_at", "cancelled_at", "retention_expires_at",
		}).AddRow("run-1", "test.local", "alice", "conv-1", "chat", "planning", "gpt-4o", "openai_api_key", "step-1", "summary", "hello", "", "", "", "resume-1", now, now, time.Time{}, time.Time{}, time.Time{}))
	mock.ExpectQuery("SELECT id, site, requested_by, conversation_id, channel, status, model, provider, current_step_id, summary, input_message, output_message, error_message, cancel_reason, resume_token, created_at, updated_at, completed_at, cancelled_at, retention_expires_at FROM _kora_ai_run WHERE id = \\?").
		WithArgs("run-1").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "site", "requested_by", "conversation_id", "channel", "status", "model", "provider", "current_step_id", "summary", "input_message", "output_message", "error_message", "cancel_reason", "resume_token", "created_at", "updated_at", "completed_at", "cancelled_at", "retention_expires_at",
		}).AddRow("run-1", "test.local", "alice", "conv-1", "chat", "planning", "gpt-4o", "openai_api_key", "step-1", "summary", "hello", "", "", "", "resume-1", now, now, time.Time{}, time.Time{}, time.Time{}))
	mock.ExpectExec("UPDATE _kora_ai_run").
		WithArgs("cancelled", "stop here", sqlmock.AnyArg(), sqlmock.AnyArg(), "run-1", "completed", "failed").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery("SELECT id, site, channel, subject_key, title, summary, status, last_run_id, last_message_at, retention_expires_at, created_at, updated_at FROM _kora_ai_conversation WHERE id = \\?").
		WithArgs("conv-1").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "site", "channel", "subject_key", "title", "summary", "status", "last_run_id", "last_message_at", "retention_expires_at", "created_at", "updated_at",
		}).AddRow("conv-1", "test.local", "chat", "subject", "title", "summary", "active", "run-0", time.Time{}, time.Time{}, now, now))
	mock.ExpectExec("INSERT INTO _kora_ai_conversation").
		WithArgs(
			"conv-1", "test.local", "chat", "subject", "title", "summary", "cancelled", "run-1",
			sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
		).
		WillReturnResult(sqlmock.NewResult(1, 1))

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/ai/runs/run-1/cancel", bytes.NewBufferString(`{"reason":"stop here"}`))
	c.Params = gin.Params{{Key: "id", Value: "run-1"}}
	c.Set("site_db", mockDB)
	c.Set("site_registry", reg)
	setAIRunCaller(t, c, "alice")

	handler.HandleAICancel(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"status":"cancelled"`) {
		t.Fatalf("expected cancelled response, body=%s", w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet mock expectations: %v", err)
	}
}

func TestHandleAIRetentionCleanupRemovesExpiredGraph(t *testing.T) {
	gin.SetMode(gin.TestMode)

	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer mockDB.Close()

	reg := doctype.NewRegistry()
	handler := NewHandler(reg, &orm.TxManager{DB: mockDB, Registry: reg, Dialect: db.Resolve("mysql")})

	mock.ExpectBegin()
	mock.ExpectExec("DELETE FROM _kora_ai_audit").
		WillReturnResult(sqlmock.NewResult(0, 4))
	mock.ExpectExec("DELETE FROM _kora_ai_message").
		WillReturnResult(sqlmock.NewResult(0, 3))
	mock.ExpectExec("DELETE FROM _kora_ai_step").
		WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectExec("DELETE FROM _kora_ai_run").
		WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectExec("DELETE FROM _kora_ai_conversation").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/ai/retention/cleanup", nil)
	c.Set("site_db", mockDB)
	c.Set("site_registry", reg)

	handler.HandleAIRetentionCleanup(c)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"removed":12`) {
		t.Fatalf("expected removal count, body=%s", w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet mock expectations: %v", err)
	}
}

// setAIRunCaller sets the site and the verified execution of user, the caller the run routes check ownership against.
func setAIRunCaller(t *testing.T, c *gin.Context, user string) {
	t.Helper()
	c.Set("site_name", "test.local")
	execution, err := policy.NewVerifiedExecution("tenant-stable", contract.ActorContext{
		PrincipalID: user, PrincipalType: contract.PrincipalHuman, SubjectUserID: user, Site: "test.local",
	})
	if err != nil {
		t.Fatal(err)
	}
	c.Set("policy_execution", execution)
}

func TestRunPageParams(t *testing.T) {
	for _, tc := range []struct {
		name       string
		query      string
		wantLimit  int
		wantOffset int
		wantOK     bool
	}{
		{name: "defaults", query: "", wantLimit: 20, wantOffset: 0, wantOK: true},
		{name: "explicit page", query: "limit=5&offset=10", wantLimit: 5, wantOffset: 10, wantOK: true},
		{name: "largest limit", query: "limit=100", wantLimit: 100, wantOK: true},
		{name: "limit above the maximum", query: "limit=101"},
		{name: "limit zero", query: "limit=0"},
		{name: "limit not a number", query: "limit=ten"},
		{name: "empty limit", query: "limit="},
		{name: "negative offset", query: "offset=-1"},
		{name: "offset not a number", query: "offset=x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/ai/runs?"+tc.query, nil)
			limit, offset, ok := runPageParams(c)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if ok && (limit != tc.wantLimit || offset != tc.wantOffset) {
				t.Fatalf("limit, offset = %d, %d; want %d, %d", limit, offset, tc.wantLimit, tc.wantOffset)
			}
		})
	}
}
