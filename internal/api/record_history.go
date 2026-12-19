package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/kernel"
	"github.com/asenawritescode/kora/internal/orm"
	"github.com/gin-gonic/gin"
)

// RecordHistoryEntry is the user-facing activity projection for one record.
// It includes only visible field diffs; command payloads and audit hashes stay
// private to the operation ledger.
type RecordHistoryEntry struct {
	Actor     string                     `json:"actor"`
	Action    string                     `json:"action"`
	CreatedAt string                     `json:"created_at"`
	Summary   string                     `json:"summary,omitempty"`
	Comment   string                     `json:"comment,omitempty"`
	Changes   []RecordHistoryFieldChange `json:"changes"`
}

type RecordHistoryFieldChange struct {
	FieldLabel string `json:"field_label"`
	FieldType  string `json:"field_type"`
	Before     any    `json:"before"`
	After      any    `json:"after"`
}

// HandleRecordHistory returns successful create, update, and delete activity
// for a record only after applying the same read and row-scope checks as GET.
func (h *Handler) HandleRecordHistory(c *gin.Context) {
	doctypeName := c.Param("doctype")
	docName := c.Param("name")
	registry := h.siteRegistry(c)
	dt := registry.Get(doctypeName)
	if dt == nil {
		c.JSON(http.StatusNotFound, ErrorResponse{Error: map[string]string{"message": "Document not found"}})
		return
	}
	scope, forbidden := checkPerm(c, registry, dt.Name, "read")
	if forbidden {
		return
	}
	if _, err := h.siteTx(c).GetDocWithScope(dt, docName, scope); err != nil {
		// Match GET's not-found behavior so history does not reveal records
		// outside the caller's row scope.
		if errors.Is(err, orm.ErrNotFound) {
			c.JSON(http.StatusNotFound, ErrorResponse{Error: map[string]string{"message": "Document not found"}})
		} else {
			internalError(c, "record history access check failed", err)
		}
		return
	}

	limit := 20
	if raw := c.Query("limit"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil {
			limit = parsed
		}
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 100 {
		limit = 100
	}
	database := h.siteTx(c).DB
	query := `SELECT a.actor_user, a.command_name, a.created_at, h.changes_json
		FROM _kora_operation_audit a
		LEFT JOIN _kora_record_history h ON h.site = a.site AND h.operation_id = a.operation_id
			AND h.doctype = a.doctype AND h.doc_name = a.doc_name
		WHERE a.site = ? AND a.doctype = ? AND a.doc_name = ? AND a.status = 'completed'
		AND a.command_name IN ('record.create', 'record.update', 'record.delete')
		ORDER BY a.created_at DESC LIMIT ?`
	rows, err := database.Query(db.Rebind(h.siteDialect(c), query), c.GetString("site_name"), dt.Name, docName, limit)
	if err != nil {
		internalError(c, "record history query failed", err)
		return
	}
	defer rows.Close()
	entries := make([]RecordHistoryEntry, 0)
	visibleFields := make(map[string]doctype.Field, len(dt.Fields))
	for _, field := range dt.DataFields() {
		if !field.Hidden && field.Fieldtype != "Password" {
			visibleFields[field.Fieldname] = field
		}
	}
	for rows.Next() {
		var entry RecordHistoryEntry
		var command string
		var createdAt sql.NullString
		var changesJSON sql.NullString
		if err := rows.Scan(&entry.Actor, &command, &createdAt, &changesJSON); err != nil {
			internalError(c, "record history scan failed", err)
			return
		}
		switch strings.TrimSpace(command) {
		case "record.create":
			entry.Action = "created"
		case "record.update":
			entry.Action = "updated"
		case "record.delete":
			entry.Action = "deleted"
		}
		if createdAt.Valid {
			entry.CreatedAt = createdAt.String
		}
		entry.Changes = make([]RecordHistoryFieldChange, 0)
		if changesJSON.Valid {
			var stored []kernel.RecordFieldChange
			if err := json.Unmarshal([]byte(changesJSON.String), &stored); err != nil {
				internalError(c, "record history decode failed", err)
				return
			}
			for _, change := range stored {
				field, visible := visibleFields[change.Field]
				if !visible {
					continue
				}
				label := strings.TrimSpace(field.Label)
				if label == "" {
					label = field.Fieldname
				}
				entry.Changes = append(entry.Changes, RecordHistoryFieldChange{FieldLabel: label, FieldType: field.Fieldtype, Before: change.Before, After: change.After})
			}
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		internalError(c, "record history iteration failed", err)
		return
	}
	// Approval decisions live in the durable request ledger rather than the
	// document operation ledger. Project their sent and decision events into
	// this record's activity only when the tenant has the request runtime.
	services := RuntimeServiceForContext(c, h.RuntimeServices, c.GetString("site_name"))
	if services.Requests != nil {
		approvalEntries, err := loadApprovalRecordHistory(c, database, h.siteDialect(c), c.GetString("site_id"), dt.Name, docName, limit)
		if err != nil {
			internalError(c, "record approval history query failed", err)
			return
		}
		entries = append(entries, approvalEntries...)
	}
	sort.SliceStable(entries, func(i, j int) bool {
		left, leftOK := parseRecordHistoryTime(entries[i].CreatedAt)
		right, rightOK := parseRecordHistoryTime(entries[j].CreatedAt)
		if leftOK && rightOK {
			return left.After(right)
		}
		return entries[i].CreatedAt > entries[j].CreatedAt
	})
	if len(entries) > limit {
		entries = entries[:limit]
	}
	c.JSON(http.StatusOK, Response{Data: entries})
}

func loadApprovalRecordHistory(c *gin.Context, database *sql.DB, dialect db.Dialect, tenantID, doctypeName, docName string, limit int) ([]RecordHistoryEntry, error) {
	if tenantID == "" || database == nil {
		return nil, nil
	}
	query := `SELECT h.actor_id, h.kind, h.response, h.comment, h.created_at, r.title, r.message
		FROM _kora_request r
		JOIN _kora_request_history h ON h.tenant_id = r.tenant_id AND h.request_id = r.id
		WHERE r.tenant_id = ? AND r.subject_kind = ? AND r.subject_id = ? AND r.kind = 'approval'
		AND h.kind IN ('created', 'responded')
		ORDER BY h.created_at DESC, h.sequence DESC LIMIT ?`
	rows, err := database.QueryContext(c.Request.Context(), db.Rebind(dialect, query), tenantID, doctypeName, docName, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	entries := make([]RecordHistoryEntry, 0)
	for rows.Next() {
		var actor, response, comment sql.NullString
		var kind, createdAt, title, message string
		if err := rows.Scan(&actor, &kind, &response, &comment, &createdAt, &title, &message); err != nil {
			return nil, err
		}
		entry := RecordHistoryEntry{CreatedAt: createdAt, Changes: make([]RecordHistoryFieldChange, 0)}
		if actor.Valid {
			entry.Actor = actor.String
		}
		if comment.Valid {
			entry.Comment = comment.String
		}
		switch {
		case kind == "created":
			entry.Action = "approval_requested"
			entry.Summary = "Approval requested: " + title
			entry.Comment = message
		case kind == "responded" && response.Valid && response.String == "approve":
			entry.Action = "approved"
			entry.Summary = "Approved: " + title
		case kind == "responded" && response.Valid && response.String == "reject":
			entry.Action = "rejected"
			entry.Summary = "Rejected: " + title
		case kind == "responded" && response.Valid && response.String == "return_for_changes":
			entry.Action = "returned_for_changes"
			entry.Summary = "Returned for changes: " + title
		default:
			continue
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

func parseRecordHistoryTime(value string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05"} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}
