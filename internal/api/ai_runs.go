package api

import (
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/asenawritescode/kora/internal/api/ai"
	"github.com/asenawritescode/kora/internal/orm"
	"github.com/gin-gonic/gin"
)

type aiCancelRequest struct {
	Reason string `json:"reason"`
}

type aiResumeRequest struct {
	ResumeToken string `json:"resume_token"`
}

// aiRunListItem is one run in GET /api/v1/ai/runs.
type aiRunListItem struct {
	ID          string     `json:"id"`
	Status      string     `json:"status"`
	CreatedAt   time.Time  `json:"created_at"`
	CompletedAt *time.Time `json:"completed_at"`
	CancelledAt *time.Time `json:"cancelled_at"`
	Summary     string     `json:"summary"`
	AskedBy     string     `json:"asked_by"`
	ApprovedBy  []string   `json:"approved_by"`
}

const (
	runListDefaultLimit = 20
	runListMaxLimit     = 100
)

// runPageParams reads limit and offset of the run list. Absent values take the defaults. A value that is not an
// integer, a limit outside 1..100 and a negative offset are refused.
func runPageParams(c *gin.Context) (limit, offset int, ok bool) {
	limit = runListDefaultLimit
	if raw, present := c.GetQuery("limit"); present {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > runListMaxLimit {
			return 0, 0, false
		}
		limit = n
	}
	if raw, present := c.GetQuery("offset"); present {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return 0, 0, false
		}
		offset = n
	}
	return limit, offset, true
}

// HandleAIListRuns lists the verified caller's AI runs in this site, newest first, one page at a time.
func (h *Handler) HandleAIListRuns(c *gin.Context) {
	owner, verified := requestUserID(c)
	if !verified {
		writeError(c, http.StatusUnauthorized, "auth.execution_required", "Verified execution identity is required.", nil)
		return
	}
	limit, offset, ok := runPageParams(c)
	if !ok {
		writeError(c, http.StatusBadRequest, "ai_run.invalid_page", "limit must be 1 to 100 and offset must be 0 or more.", nil)
		return
	}
	tx := h.siteTx(c)
	if err := ai.EnsureAIRunTables(c.Request.Context(), tx.DB, tx.Dialect); err != nil {
		writeError(c, http.StatusInternalServerError, "ai_run.failed", err.Error(), nil)
		return
	}
	ctx := ai.WithDialect(c.Request.Context(), tx.Dialect)
	site := c.GetString("site_name")
	runs, total, err := ai.ListOwnedRuns(ctx, tx.DB, site, owner, limit, offset)
	if err != nil {
		writeError(c, http.StatusInternalServerError, "ai_run.failed", err.Error(), nil)
		return
	}
	ids := make([]string, 0, len(runs))
	for _, rec := range runs {
		ids = append(ids, rec.ID)
	}
	approvals, err := ai.ApprovedByRuns(ctx, tx.DB, site, ids)
	if err != nil {
		writeError(c, http.StatusInternalServerError, "ai_run.failed", err.Error(), nil)
		return
	}
	items := make([]aiRunListItem, 0, len(runs))
	for _, rec := range runs {
		items = append(items, aiRunListItem{
			ID:          rec.ID,
			Status:      rec.Status,
			CreatedAt:   rec.CreatedAt,
			CompletedAt: ai.RunTimes(rec.CompletedAt),
			CancelledAt: ai.RunTimes(rec.CancelledAt),
			Summary:     ai.RunListSummary(rec),
			AskedBy:     rec.RequestedBy,
			ApprovedBy:  approvedOrEmpty(approvals[rec.ID]),
		})
	}
	c.JSON(http.StatusOK, Response{Data: items, Meta: &Meta{Total: total}})
}

// approvedOrEmpty keeps approved_by a JSON array when a run has no granted approval.
func approvedOrEmpty(users []string) []string {
	if users == nil {
		return []string{}
	}
	return users
}

type aiApprovalListItem struct {
	ID                 string    `json:"id"`
	OperationID        string    `json:"operation_id"`
	ActorPrincipalID   string    `json:"actor_principal_id"`
	ActorPrincipalType string    `json:"actor_principal_type"`
	ToolName           string    `json:"tool_name"`
	State              string    `json:"state"`
	TargetFingerprint  string    `json:"target_fingerprint"`
	ArgumentHash       string    `json:"argument_hash"`
	RecordVersion      int       `json:"record_version"`
	RequestedAt        time.Time `json:"requested_at"`
	ExpiresAt          time.Time `json:"expires_at"`
	GrantedAt          time.Time `json:"granted_at"`
	GrantedBy          string    `json:"granted_by"`
	AuthSessionID      string    `json:"auth_session_id"`
}

// ownedRun resolves a run the verified caller asked for in this site. It writes the answer and reports false when the
// run is not theirs: another user, another site, a run with no requester, or no run at all.
func ownedRun(c *gin.Context, tx *orm.TxManager, runID string) (ai.RunRecord, bool) {
	owner, verified := requestUserID(c)
	if !verified {
		writeError(c, http.StatusUnauthorized, "auth.execution_required", "Verified execution identity is required.", nil)
		return ai.RunRecord{}, false
	}
	rec, err := ai.LoadOwnedRun(c.Request.Context(), tx.DB, c.GetString("site_name"), owner, runID)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(c, http.StatusNotFound, "ai_run.not_found", "AI run not found.", nil)
		return ai.RunRecord{}, false
	}
	if err != nil {
		writeError(c, http.StatusInternalServerError, "ai_run.failed", err.Error(), nil)
		return ai.RunRecord{}, false
	}
	return rec, true
}

// HandleAICancel marks a durable AI run as cancelled. Only the run's requester can cancel it. A cancelled run answers
// again with the same status; a completed or failed run answers 409.
func (h *Handler) HandleAICancel(c *gin.Context) {
	tx := h.siteTx(c)
	var req aiCancelRequest
	_ = c.ShouldBindJSON(&req)
	rec, ok := ownedRun(c, tx, c.Param("id"))
	if !ok {
		return
	}
	ctx := ai.WithDialect(c.Request.Context(), tx.Dialect)
	if err := ai.CancelRun(ctx, tx.DB, rec.ID, req.Reason); err != nil {
		if errors.Is(err, ai.ErrRunNotCancellable) {
			writeError(c, http.StatusConflict, "ai_run.not_cancellable", "A completed or failed AI run cannot be cancelled.", nil)
			return
		}
		writeError(c, http.StatusInternalServerError, "ai_run.failed", err.Error(), nil)
		return
	}
	ai.InterruptRun(rec.ID)
	c.JSON(http.StatusOK, Response{Data: aiCancelResponse{RunID: rec.ID, Status: "cancelled"}})
}

// HandleAIResume transitions a durable AI run back into planning if it is not terminal. Only the run's requester can
// resume it.
func (h *Handler) HandleAIResume(c *gin.Context) {
	tx := h.siteTx(c)
	var req aiResumeRequest
	_ = c.ShouldBindJSON(&req)
	rec, ok := ownedRun(c, tx, c.Param("id"))
	if !ok {
		return
	}
	ctx := ai.WithDialect(c.Request.Context(), tx.Dialect)
	rec, err := ai.ResumeRun(ctx, tx.DB, rec.ID, req.ResumeToken)
	if err != nil {
		writeError(c, http.StatusNotFound, "ai_run.not_found", err.Error(), nil)
		return
	}
	c.JSON(http.StatusOK, Response{Data: aiResumeResponse{
		RunID:       rec.ID,
		Status:      rec.Status,
		ResumeToken: rec.ResumeToken,
	}})
}

// HandleAIGrantApproval transitions a durable approval row from pending_approval to granted.
func (h *Handler) HandleAIGrantApproval(c *gin.Context) {
	grantedBy, verified := requestUserID(c)
	if !verified {
		writeError(c, http.StatusUnauthorized, "auth.execution_required", "Verified execution identity is required.", nil)
		return
	}
	tx := h.siteTx(c)
	approvalID := c.Param("id")
	ctx := ai.WithDialect(c.Request.Context(), tx.Dialect)
	rec, err := ai.GrantApprovalForOwner(ctx, tx.DB, c.GetString("site_name"), approvalID, grantedBy)
	if err != nil {
		writeError(c, http.StatusNotFound, "ai_run.not_found", err.Error(), nil)
		return
	}
	run, err := ai.MarkRunPlanning(ctx, tx.DB, rec.OperationID)
	if err != nil {
		writeError(c, http.StatusInternalServerError, "ai_run.failed", err.Error(), nil)
		return
	}
	c.JSON(http.StatusOK, Response{Data: aiGrantApprovalResponse{
		ApprovalID: rec.ID,
		State:      rec.State,
		GrantedBy:  rec.GrantedBy,
		RunID:      run.ID,
		RunStatus:  run.Status,
	}})
}

// HandleAIListApprovals returns approval rows for the current site.
func (h *Handler) HandleAIListApprovals(c *gin.Context) {
	ownerID, verified := requestUserID(c)
	if !verified {
		writeError(c, http.StatusUnauthorized, "auth.execution_required", "Verified execution identity is required.", nil)
		return
	}
	tx := h.siteTx(c)
	if err := ai.EnsureAIRunTables(c.Request.Context(), tx.DB, tx.Dialect); err != nil {
		writeError(c, http.StatusInternalServerError, "ai_run.failed", err.Error(), nil)
		return
	}
	state := c.Query("state")
	if state == "" {
		state = "pending_approval"
	}
	rows, err := tx.DB.QueryContext(c.Request.Context(), h.siteQuery(c, `
SELECT id, operation_id, actor_principal_id, actor_principal_type, tool_name, state, target_fingerprint, argument_hash, record_version, requested_at, expires_at, granted_at, granted_by, auth_session_id
FROM _kora_ai_approval
WHERE site = ? AND actor_principal_id = ? AND state = ?
ORDER BY requested_at DESC`), c.GetString("site_name"), ownerID, state)
	if err != nil {
		writeError(c, http.StatusInternalServerError, "ai_run.failed", err.Error(), nil)
		return
	}
	defer rows.Close()
	items := make([]aiApprovalListItem, 0)
	for rows.Next() {
		var item aiApprovalListItem
		var expiresAt, grantedAt sql.NullTime
		if err := rows.Scan(&item.ID, &item.OperationID, &item.ActorPrincipalID, &item.ActorPrincipalType, &item.ToolName, &item.State, &item.TargetFingerprint, &item.ArgumentHash, &item.RecordVersion, &item.RequestedAt, &expiresAt, &grantedAt, &item.GrantedBy, &item.AuthSessionID); err != nil {
			writeError(c, http.StatusInternalServerError, "ai_run.failed", err.Error(), nil)
			return
		}
		if expiresAt.Valid {
			item.ExpiresAt = expiresAt.Time
		}
		if grantedAt.Valid {
			item.GrantedAt = grantedAt.Time
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		writeError(c, http.StatusInternalServerError, "ai_run.failed", err.Error(), nil)
		return
	}
	c.JSON(http.StatusOK, Response{Data: items})
}

// HandleAIRetentionCleanup removes expired AI conversations, runs, messages, and steps.
func (h *Handler) HandleAIRetentionCleanup(c *gin.Context) {
	tx := h.siteTx(c)
	ctx := ai.WithDialect(c.Request.Context(), tx.Dialect)
	removed, err := ai.CleanupExpired(ctx, tx.DB, time.Now().UTC())
	if err != nil {
		writeError(c, http.StatusInternalServerError, "ai_run.failed", err.Error(), nil)
		return
	}
	c.JSON(http.StatusOK, Response{Data: aiRetentionCleanupResponse{Removed: removed}})
}
