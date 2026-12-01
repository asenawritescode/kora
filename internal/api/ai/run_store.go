package ai

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	kdb "github.com/asenawritescode/kora/internal/db"
	"github.com/go-sql-driver/mysql"
	"github.com/oklog/ulid/v2"
)

// RunStatus is the state of an AI run. A cancelled run never leaves cancelled, and a completed or failed run is terminal.
type RunStatus string

// Run states. Terminal states are listed by RunStatus.terminal.
const (
	RunStatusPlanning        RunStatus = "planning"
	RunStatusInProgress      RunStatus = "in_progress"
	RunStatusPendingApproval RunStatus = "pending_approval"
	RunStatusPartial         RunStatus = "partial"
	RunStatusCompleted       RunStatus = "completed"
	RunStatusFailed          RunStatus = "failed"
	RunStatusCancelled       RunStatus = "cancelled"
)

// ErrRunNotCancellable is the refusal of cancelling a run that already completed or failed.
var ErrRunNotCancellable = errors.New("ai run is not cancellable")

// terminal reports whether the run has ended for good.
func (s RunStatus) terminal() bool {
	return s == RunStatusCompleted || s == RunStatusFailed || s == RunStatusCancelled
}

// LoadOwnedRun loads a run only when it belongs to site and owner asked it. Any other run, and a run with no requester
// (a row from before requested_by existed), answers sql.ErrNoRows, so run ids do not leak across users or sites.
func LoadOwnedRun(ctx context.Context, db *sql.DB, site, owner, runID string) (RunRecord, error) {
	rec, err := LoadRun(ctx, db, runID)
	if err != nil {
		return RunRecord{}, err
	}
	if owner == "" || rec.Site != site || rec.RequestedBy != owner {
		return RunRecord{}, sql.ErrNoRows
	}
	return rec, nil
}

// ConversationRecord is the durable server-side chat conversation state.
type ConversationRecord struct {
	ID                 string
	Site               string
	Channel            string
	SubjectKey         string
	Title              string
	Summary            string
	Status             string
	LastRunID          string
	LastMessageAt      time.Time
	RetentionExpiresAt time.Time
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// RunRecord is the durable state of one AI run.
type RunRecord struct {
	ID   string
	Site string
	// RequestedBy is the user who asked the run. It is written once, on insert, and never changed by an update.
	RequestedBy        string
	ConversationID     string
	Channel            string
	Status             string
	Model              string
	Provider           string
	CurrentStepID      string
	Summary            string
	InputMessage       string
	OutputMessage      string
	ErrorMessage       string
	CancelReason       string
	ResumeToken        string
	CreatedAt          time.Time
	UpdatedAt          time.Time
	CompletedAt        time.Time
	CancelledAt        time.Time
	RetentionExpiresAt time.Time
}

type ApprovalRecord struct {
	ID                 string
	Site               string
	OperationID        string
	ActorPrincipalID   string
	ActorPrincipalType string
	ToolName           string
	State              string
	TargetFingerprint  string
	ArgumentHash       string
	RecordVersion      int
	RequestedAt        time.Time
	ExpiresAt          time.Time
	GrantedAt          time.Time
	GrantedBy          string
	AuthSessionID      string
}

// TaskRecord is one tracked unit of work inside an AI run.
type TaskRecord struct {
	ID             string
	Site           string
	RunID          string
	ConversationID string
	ParentTaskID   string
	Kind           string
	Title          string
	Description    string
	Status         string
	SortOrder      int
	Notes          string
	CreatedAt      time.Time
	UpdatedAt      time.Time
	CompletedAt    time.Time
}

func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC()
}

func timeFromNull(t sqlTime) time.Time {
	if !t.Valid {
		return time.Time{}
	}
	return t.Time
}

func EnsureAIRunTables(ctx context.Context, db *sql.DB, dialects ...kdb.Dialect) error {
	if db == nil {
		return nil
	}
	dialect := bootstrapDialect(ctx, dialects)
	ctx = WithDialect(ctx, dialect)
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS _kora_ai_conversation (
			id VARCHAR(255) PRIMARY KEY,
			site VARCHAR(255) NOT NULL DEFAULT '',
			channel VARCHAR(255) NOT NULL DEFAULT 'chat',
			subject_key VARCHAR(255) NOT NULL DEFAULT '',
			title VARCHAR(255) NOT NULL DEFAULT '',
			summary VARCHAR(255) NOT NULL DEFAULT '',
			status VARCHAR(255) NOT NULL DEFAULT 'active',
			last_run_id VARCHAR(255) NOT NULL DEFAULT '',
			last_message_at DATETIME,
			retention_expires_at DATETIME,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX idx_ai_conversation_site ON _kora_ai_conversation (site, updated_at)`,
		`CREATE INDEX idx_ai_conversation_subject ON _kora_ai_conversation (site, subject_key)`,
		`CREATE TABLE IF NOT EXISTS _kora_ai_run (
			id VARCHAR(255) PRIMARY KEY,
			site VARCHAR(255) NOT NULL DEFAULT '',
			conversation_id VARCHAR(255) NOT NULL DEFAULT '',
			channel VARCHAR(255) NOT NULL DEFAULT 'chat',
			status VARCHAR(255) NOT NULL DEFAULT 'planning',
			model VARCHAR(255) NOT NULL DEFAULT '',
			provider VARCHAR(255) NOT NULL DEFAULT '',
			current_step_id VARCHAR(255) NOT NULL DEFAULT '',
			summary VARCHAR(255) NOT NULL DEFAULT '',
			input_message LONGTEXT NOT NULL,
			output_message LONGTEXT NOT NULL,
			error_message VARCHAR(255) NOT NULL DEFAULT '',
			cancel_reason VARCHAR(255) NOT NULL DEFAULT '',
			resume_token VARCHAR(255) NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			completed_at DATETIME,
			cancelled_at DATETIME,
			retention_expires_at DATETIME
		)`,
		`CREATE INDEX idx_ai_run_site ON _kora_ai_run (site, updated_at)`,
		`CREATE INDEX idx_ai_run_conversation ON _kora_ai_run (conversation_id, updated_at)`,
		`CREATE INDEX idx_ai_run_status ON _kora_ai_run (site, status)`,
		// The column is added here for new and existing tables alike. Re-running the bootstrap on a table that has
		// it fails with a duplicate-column error, which is tolerated. The index follows the column.
		`ALTER TABLE _kora_ai_run ADD COLUMN requested_by VARCHAR(255) NOT NULL DEFAULT ''`,
		`CREATE INDEX idx_ai_run_requester ON _kora_ai_run (site, requested_by, created_at)`,
		`CREATE TABLE IF NOT EXISTS _kora_ai_message (
			id VARCHAR(255) PRIMARY KEY,
			site VARCHAR(255) NOT NULL DEFAULT '',
			conversation_id VARCHAR(255) NOT NULL DEFAULT '',
			run_id VARCHAR(255) NOT NULL DEFAULT '',
			role VARCHAR(255) NOT NULL DEFAULT '',
			content LONGTEXT NOT NULL,
			message_kind VARCHAR(255) NOT NULL DEFAULT 'message',
			step_id VARCHAR(255) NOT NULL DEFAULT '',
			sequence INTEGER NOT NULL DEFAULT 0,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX idx_ai_message_conversation ON _kora_ai_message (conversation_id, sequence)`,
		`CREATE INDEX idx_ai_message_run ON _kora_ai_message (run_id, sequence)`,
		`CREATE TABLE IF NOT EXISTS _kora_ai_step (
			id VARCHAR(255) PRIMARY KEY,
			site VARCHAR(255) NOT NULL DEFAULT '',
			run_id VARCHAR(255) NOT NULL DEFAULT '',
			conversation_id VARCHAR(255) NOT NULL DEFAULT '',
			step_key VARCHAR(255) NOT NULL DEFAULT '',
			status VARCHAR(255) NOT NULL DEFAULT 'planning',
			summary VARCHAR(255) NOT NULL DEFAULT '',
			tool_name VARCHAR(255) NOT NULL DEFAULT '',
			input_json LONGTEXT NOT NULL,
			output_json LONGTEXT NOT NULL,
			error_message VARCHAR(255) NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX idx_ai_step_run ON _kora_ai_step (run_id, created_at)`,
		`CREATE INDEX idx_ai_step_conversation ON _kora_ai_step (conversation_id, created_at)`,
		`CREATE TABLE IF NOT EXISTS _kora_ai_task (
			id VARCHAR(255) PRIMARY KEY,
			site VARCHAR(255) NOT NULL DEFAULT '',
			run_id VARCHAR(255) NOT NULL DEFAULT '',
			conversation_id VARCHAR(255) NOT NULL DEFAULT '',
			parent_task_id VARCHAR(255) NOT NULL DEFAULT '',
			kind VARCHAR(255) NOT NULL DEFAULT 'task',
			title VARCHAR(255) NOT NULL DEFAULT '',
			description VARCHAR(255) NOT NULL DEFAULT '',
			status VARCHAR(255) NOT NULL DEFAULT 'queued',
			sort_order INTEGER NOT NULL DEFAULT 0,
			notes VARCHAR(255) NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			completed_at DATETIME
		)`,
		`CREATE INDEX idx_ai_task_run ON _kora_ai_task (run_id, status, sort_order)`,
		`CREATE INDEX idx_ai_task_conversation ON _kora_ai_task (conversation_id, updated_at)`,
		`CREATE TABLE IF NOT EXISTS _kora_ai_approval (
			id VARCHAR(255) PRIMARY KEY,
			site VARCHAR(255) NOT NULL DEFAULT '',
			operation_id VARCHAR(255) NOT NULL DEFAULT '',
			actor_principal_id VARCHAR(255) NOT NULL DEFAULT '',
			actor_principal_type VARCHAR(255) NOT NULL DEFAULT '',
			tool_name VARCHAR(255) NOT NULL DEFAULT '',
			state VARCHAR(255) NOT NULL DEFAULT 'pending_approval',
			target_fingerprint VARCHAR(255) NOT NULL DEFAULT '',
			argument_hash VARCHAR(255) NOT NULL DEFAULT '',
			record_version INTEGER NOT NULL DEFAULT 0,
			requested_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			expires_at DATETIME,
			granted_at DATETIME,
			granted_by VARCHAR(255) NOT NULL DEFAULT '',
			auth_session_id VARCHAR(255) NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX idx_ai_approval_site ON _kora_ai_approval (site, requested_at)`,
		`CREATE INDEX idx_ai_approval_operation ON _kora_ai_approval (operation_id, state)`,
		`CREATE TABLE IF NOT EXISTS _kora_ai_audit (
			id VARCHAR(255) PRIMARY KEY,
			site VARCHAR(255) NOT NULL DEFAULT '',
			run_id VARCHAR(255) NOT NULL DEFAULT '',
			step_id VARCHAR(255) NOT NULL DEFAULT '',
			conversation_id VARCHAR(255) NOT NULL DEFAULT '',
			kind VARCHAR(255) NOT NULL DEFAULT '',
			name VARCHAR(255) NOT NULL DEFAULT '',
			status VARCHAR(255) NOT NULL DEFAULT '',
			user_id VARCHAR(255) NOT NULL DEFAULT '',
			session_id VARCHAR(255) NOT NULL DEFAULT '',
			correlation_id VARCHAR(255) NOT NULL DEFAULT '',
			idempotency_key VARCHAR(255) NOT NULL DEFAULT '',
			details LONGTEXT NOT NULL,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX idx_ai_audit_site_run ON _kora_ai_audit (site, run_id, created_at)`,
		`CREATE TABLE IF NOT EXISTS _kora_ai_usage (
			id VARCHAR(255) PRIMARY KEY,
			site VARCHAR(255) NOT NULL DEFAULT '',
			organization_id VARCHAR(255) NOT NULL DEFAULT '',
			user_id VARCHAR(255) NOT NULL DEFAULT '',
			model VARCHAR(255) NOT NULL DEFAULT '',
			provider VARCHAR(255) NOT NULL DEFAULT '',
			run_id VARCHAR(255) NOT NULL DEFAULT '',
			step_id VARCHAR(255) NOT NULL DEFAULT '',
			channel VARCHAR(255) NOT NULL DEFAULT '',
			attempt INTEGER NOT NULL DEFAULT 1,
			status VARCHAR(255) NOT NULL DEFAULT 'completed',
			tokens LONGTEXT,
			latency_ms INTEGER NOT NULL DEFAULT 0,
			occurred_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			retry_of VARCHAR(255) NOT NULL DEFAULT '',
			attribution LONGTEXT
		)`,
		`CREATE INDEX idx_ai_usage_site ON _kora_ai_usage (site, occurred_at)`,
		`CREATE INDEX idx_ai_usage_run ON _kora_ai_usage (run_id)`,
		`CREATE INDEX idx_ai_usage_step ON _kora_ai_usage (step_id)`,
		`CREATE TABLE IF NOT EXISTS _kora_ai_budget_reservation (
			id VARCHAR(255) PRIMARY KEY,
			site VARCHAR(255) NOT NULL DEFAULT '',
			model VARCHAR(255) NOT NULL DEFAULT '',
			requested_tokens INTEGER NOT NULL DEFAULT 0,
			consumed_tokens INTEGER NOT NULL DEFAULT 0,
			status VARCHAR(255) NOT NULL DEFAULT 'reserved',
			note VARCHAR(255) NOT NULL DEFAULT '',
			reserved_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			released_at DATETIME
		)`,
		`CREATE INDEX idx_ai_budget_res_site ON _kora_ai_budget_reservation (site, model, status)`,
	}
	for _, stmt := range stmts {
		switch dialect.DriverName() {
		case "postgres":
			stmt = strings.ReplaceAll(stmt, "LONGTEXT", "TEXT")
			stmt = strings.ReplaceAll(stmt, "DATETIME", "TIMESTAMP")
		case "libsql":
			stmt = strings.ReplaceAll(stmt, "LONGTEXT", "TEXT")
			stmt = strings.ReplaceAll(stmt, "DATETIME", "TEXT")
		}
		if _, err := (aiSQL{db}).ExecContext(ctx, stmt); err != nil && !isDuplicateSchemaError(err) {
			return err
		}
	}
	return nil
}

// bootstrapDialect is the first dialect given, else the one bound to ctx.
func bootstrapDialect(ctx context.Context, dialects []kdb.Dialect) kdb.Dialect {
	if len(dialects) > 0 && dialects[0] != nil {
		return dialects[0]
	}
	return dialectFromContext(ctx)
}

// isDuplicateSchemaError reports whether err says an index or column the bootstrap adds already exists.
func isDuplicateSchemaError(err error) bool {
	if err == nil {
		return false
	}
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) && (mysqlErr.Number == 1061 || mysqlErr.Number == 1060) {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "already exists") || strings.Contains(message, "duplicate key name") || strings.Contains(message, "duplicate column")
}

func UpsertConversation(ctx context.Context, db *sql.DB, rec ConversationRecord) error {
	if db == nil {
		return nil
	}
	now := time.Now().UTC()
	if rec.ID == "" {
		rec.ID = ulid.Make().String()
	}
	if rec.Channel == "" {
		rec.Channel = chatChannel
	}
	_, err := (aiSQL{db}).ExecContext(ctx, `
INSERT INTO _kora_ai_conversation (
	id, site, channel, subject_key, title, summary, status, last_run_id, last_message_at, retention_expires_at, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	site=excluded.site,
	channel=excluded.channel,
	subject_key=excluded.subject_key,
	title=excluded.title,
	summary=excluded.summary,
	status=excluded.status,
	last_run_id=excluded.last_run_id,
	last_message_at=excluded.last_message_at,
	retention_expires_at=excluded.retention_expires_at,
	updated_at=excluded.updated_at`,
		rec.ID, rec.Site, rec.Channel, rec.SubjectKey, rec.Title, rec.Summary, rec.Status, rec.LastRunID, nullTime(rec.LastMessageAt), nullTime(rec.RetentionExpiresAt), now, now,
	)
	return err
}

func LoadConversation(ctx context.Context, db *sql.DB, site, subjectKey string) (ConversationRecord, error) {
	if db == nil {
		return ConversationRecord{}, fmt.Errorf("conversation store unavailable")
	}
	var rec ConversationRecord
	var lastMessageAt, retentionExpiresAt, createdAt, updatedAt sqlTime
	err := (aiSQL{db}).QueryRowContext(ctx, `
SELECT id, site, channel, subject_key, title, summary, status, last_run_id, last_message_at, retention_expires_at, created_at, updated_at
FROM _kora_ai_conversation
WHERE site = ? AND subject_key = ?
ORDER BY updated_at DESC
LIMIT 1`, site, subjectKey).Scan(
		&rec.ID, &rec.Site, &rec.Channel, &rec.SubjectKey, &rec.Title, &rec.Summary, &rec.Status, &rec.LastRunID,
		&lastMessageAt, &retentionExpiresAt, &createdAt, &updatedAt,
	)
	if err != nil {
		return ConversationRecord{}, err
	}
	rec.LastMessageAt = timeFromNull(lastMessageAt)
	rec.RetentionExpiresAt = timeFromNull(retentionExpiresAt)
	rec.CreatedAt = timeFromNull(createdAt)
	rec.UpdatedAt = timeFromNull(updatedAt)
	return rec, nil
}

func LoadConversationByID(ctx context.Context, db *sql.DB, conversationID string) (ConversationRecord, error) {
	if db == nil {
		return ConversationRecord{}, fmt.Errorf("conversation store unavailable")
	}
	var rec ConversationRecord
	var lastMessageAt, retentionExpiresAt, createdAt, updatedAt sqlTime
	err := (aiSQL{db}).QueryRowContext(ctx, `
SELECT id, site, channel, subject_key, title, summary, status, last_run_id, last_message_at, retention_expires_at, created_at, updated_at
FROM _kora_ai_conversation
WHERE id = ?`, conversationID).Scan(
		&rec.ID, &rec.Site, &rec.Channel, &rec.SubjectKey, &rec.Title, &rec.Summary, &rec.Status, &rec.LastRunID,
		&lastMessageAt, &retentionExpiresAt, &createdAt, &updatedAt,
	)
	if err != nil {
		return ConversationRecord{}, err
	}
	rec.LastMessageAt = timeFromNull(lastMessageAt)
	rec.RetentionExpiresAt = timeFromNull(retentionExpiresAt)
	rec.CreatedAt = timeFromNull(createdAt)
	rec.UpdatedAt = timeFromNull(updatedAt)
	return rec, nil
}

// runInsertColumns and runInsertPlaceholders name the columns of a run row, shared by InsertRun and UpsertRun.
const (
	runInsertColumns      = "id, site, requested_by, conversation_id, channel, status, model, provider, current_step_id, summary, input_message, output_message, error_message, cancel_reason, resume_token, created_at, updated_at, completed_at, cancelled_at, retention_expires_at"
	runInsertPlaceholders = "?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?"
)

func runInsertArgs(rec RunRecord, now time.Time) []any {
	return []any{rec.ID, rec.Site, rec.RequestedBy, rec.ConversationID, rec.Channel, rec.Status, rec.Model, rec.Provider, rec.CurrentStepID, rec.Summary, rec.InputMessage, rec.OutputMessage, rec.ErrorMessage, rec.CancelReason, rec.ResumeToken, now, now, nullTime(rec.CompletedAt), nullTime(rec.CancelledAt), nullTime(rec.RetentionExpiresAt)}
}

// InsertRun stores rec as a new run. Unlike UpsertRun it never touches an existing run: a reused id fails with a
// unique violation (kdb.IsUniqueViolation).
func InsertRun(ctx context.Context, db *sql.DB, rec RunRecord) error {
	if db == nil {
		return fmt.Errorf("run store unavailable")
	}
	if rec.Channel == "" {
		rec.Channel = chatChannel
	}
	_, err := (aiSQL{db}).ExecContext(ctx, "INSERT INTO _kora_ai_run ("+runInsertColumns+") VALUES ("+runInsertPlaceholders+")", runInsertArgs(rec, time.Now().UTC())...)
	return err
}

// runExists reports whether a run with runID is stored, in any site.
func runExists(ctx context.Context, db *sql.DB, runID string) (bool, error) {
	var count int
	err := (aiSQL{db}).QueryRowContext(ctx, `SELECT COUNT(1) FROM _kora_ai_run WHERE id = ?`, runID).Scan(&count)
	return count > 0, err
}

// UpdateRunUnlessCancelled stores the mutable columns of rec on the run rec.ID, unless the run is cancelled. The
// requested_by column is never touched. It reports whether the run is cancelled, so the turn can stop.
func UpdateRunUnlessCancelled(ctx context.Context, db *sql.DB, rec RunRecord) (bool, error) {
	if db == nil {
		return false, fmt.Errorf("run store unavailable")
	}
	if rec.Channel == "" {
		rec.Channel = chatChannel
	}
	result, err := (aiSQL{db}).ExecContext(ctx, `
UPDATE _kora_ai_run
SET site = ?, conversation_id = ?, channel = ?, status = ?, model = ?, provider = ?, current_step_id = ?, summary = ?,
	input_message = ?, output_message = ?, error_message = ?, cancel_reason = ?, resume_token = ?, updated_at = ?,
	completed_at = ?, cancelled_at = ?, retention_expires_at = ?
WHERE id = ? AND status <> ?`,
		rec.Site, rec.ConversationID, rec.Channel, rec.Status, rec.Model, rec.Provider, rec.CurrentStepID, rec.Summary,
		rec.InputMessage, rec.OutputMessage, rec.ErrorMessage, rec.CancelReason, rec.ResumeToken, time.Now().UTC(),
		nullTime(rec.CompletedAt), nullTime(rec.CancelledAt), nullTime(rec.RetentionExpiresAt),
		rec.ID, string(RunStatusCancelled),
	)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if changed > 0 {
		return false, nil
	}
	// Nothing changed: either the run is cancelled, or the values were already stored.
	return runIsCancelled(ctx, db, rec.ID)
}

// saveRunProgress writes the progress of a turn's run through UpdateRunUnlessCancelled. A failed write is logged and
// not returned: the turn already has its answer, and a cancelled run is left as it is.
func saveRunProgress(ctx context.Context, db *sql.DB, rec RunRecord) {
	if _, err := UpdateRunUnlessCancelled(ctx, db, rec); err != nil {
		slog.Warn("AI run progress not saved", "run", rec.ID, "error", err)
	}
}

// runIsCancelled reads whether the run is cancelled. It reads with a context that cannot be cancelled, so an interrupted
// turn can still learn why it stopped.
func runIsCancelled(ctx context.Context, db *sql.DB, runID string) (bool, error) {
	var status string
	err := (aiSQL{db}).QueryRowContext(context.WithoutCancel(ctx), `SELECT status FROM _kora_ai_run WHERE id = ?`, runID).Scan(&status)
	return RunStatus(status) == RunStatusCancelled, err
}

// UpsertRun stores rec, replacing the mutable columns of an existing run with the same id. The requested_by column
// is written on insert only.
func UpsertRun(ctx context.Context, db *sql.DB, rec RunRecord) error {
	if db == nil {
		return nil
	}
	now := time.Now().UTC()
	if rec.ID == "" {
		rec.ID = ulid.Make().String()
	}
	if rec.Channel == "" {
		rec.Channel = chatChannel
	}
	_, err := (aiSQL{db}).ExecContext(ctx, "INSERT INTO _kora_ai_run ("+runInsertColumns+") VALUES ("+runInsertPlaceholders+`)
ON CONFLICT(id) DO UPDATE SET
	site=excluded.site,
	conversation_id=excluded.conversation_id,
	channel=excluded.channel,
	status=excluded.status,
	model=excluded.model,
	provider=excluded.provider,
	current_step_id=excluded.current_step_id,
	summary=excluded.summary,
	input_message=excluded.input_message,
	output_message=excluded.output_message,
	error_message=excluded.error_message,
	cancel_reason=excluded.cancel_reason,
	resume_token=excluded.resume_token,
	updated_at=excluded.updated_at,
	completed_at=excluded.completed_at,
	cancelled_at=excluded.cancelled_at,
	retention_expires_at=excluded.retention_expires_at`, runInsertArgs(rec, now)...)
	return err
}

// rowScanner is the part of *sql.Row and *sql.Rows that scanRunRecord reads a run from.
type rowScanner interface {
	Scan(dest ...any) error
}

// scanRunRecord reads one run row in the column order of runColumns.
func scanRunRecord(row rowScanner) (RunRecord, error) {
	var rec RunRecord
	var createdAt, updatedAt, completedAt, cancelledAt, retentionExpiresAt sqlTime
	err := row.Scan(
		&rec.ID, &rec.Site, &rec.RequestedBy, &rec.ConversationID, &rec.Channel, &rec.Status, &rec.Model, &rec.Provider, &rec.CurrentStepID, &rec.Summary, &rec.InputMessage, &rec.OutputMessage, &rec.ErrorMessage, &rec.CancelReason, &rec.ResumeToken, &createdAt, &updatedAt, &completedAt, &cancelledAt, &retentionExpiresAt,
	)
	if err != nil {
		return RunRecord{}, err
	}
	rec.CreatedAt = timeFromNull(createdAt)
	rec.UpdatedAt = timeFromNull(updatedAt)
	rec.CompletedAt = timeFromNull(completedAt)
	rec.CancelledAt = timeFromNull(cancelledAt)
	rec.RetentionExpiresAt = timeFromNull(retentionExpiresAt)
	return rec, nil
}

// runColumns are the run columns every run read selects, in scanRunRecord's order.
const runColumns = "id, site, requested_by, conversation_id, channel, status, model, provider, current_step_id, summary, input_message, output_message, error_message, cancel_reason, resume_token, created_at, updated_at, completed_at, cancelled_at, retention_expires_at"

// LoadRun returns the stored run runID. A run that does not exist answers sql.ErrNoRows.
func LoadRun(ctx context.Context, db *sql.DB, runID string) (RunRecord, error) {
	if db == nil {
		return RunRecord{}, fmt.Errorf("run store unavailable")
	}
	return scanRunRecord((aiSQL{db}).QueryRowContext(ctx, "SELECT "+runColumns+" FROM _kora_ai_run WHERE id = ?", runID))
}

// MessageRecord is one durable transcript entry. A zero Kind means "message"
// and a non-positive Sequence means 1.
type MessageRecord struct {
	Site           string
	ConversationID string
	RunID          string
	Role           string
	Content        string
	Kind           string
	StepID         string
	Sequence       int
}

// AppendMessage stores msg at its explicit Sequence.
func AppendMessage(ctx context.Context, db *sql.DB, msg MessageRecord) error {
	if db == nil {
		return nil
	}
	kind, sequence := msg.Kind, msg.Sequence
	if kind == "" {
		kind = "message"
	}
	if sequence <= 0 {
		sequence = 1
	}
	_, err := (aiSQL{db}).ExecContext(ctx, `
INSERT INTO _kora_ai_message (id, site, conversation_id, run_id, role, content, message_kind, step_id, sequence, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ulid.Make().String(), msg.Site, msg.ConversationID, msg.RunID, msg.Role, msg.Content, kind, msg.StepID, sequence, time.Now().UTC(),
	)
	return err
}

// ListConversationMessages returns the durable user-visible transcript in order.
func ListConversationMessages(ctx context.Context, db *sql.DB, site, conversationID string) ([]ChatMessage, error) {
	rows, err := (aiSQL{db}).QueryContext(ctx, `
SELECT role, content, run_id
FROM _kora_ai_message
WHERE site = ? AND conversation_id = ? AND message_kind IN ('message', 'summary')
ORDER BY sequence, created_at, id`, site, conversationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	messages := make([]ChatMessage, 0)
	for rows.Next() {
		var message ChatMessage
		if err := rows.Scan(&message.Role, &message.Content, &message.RunID); err != nil {
			return nil, err
		}
		messages = append(messages, message)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return messages, nil
}

// AppendConversationMessage assigns the next sequence inside the tenant's
// conversation so refreshes and multiple turns preserve transcript order. The
// Sequence field of msg is replaced by the assigned value.
func AppendConversationMessage(ctx context.Context, db *sql.DB, msg MessageRecord) error {
	var sequence int
	if err := (aiSQL{db}).QueryRowContext(ctx, `
SELECT COALESCE(MAX(sequence), 0) + 1
FROM _kora_ai_message
WHERE site = ? AND conversation_id = ?`, msg.Site, msg.ConversationID).Scan(&sequence); err != nil {
		return err
	}
	msg.Sequence = sequence
	return AppendMessage(ctx, db, msg)
}

// StepRecord is one run step as stored by UpsertStep. An empty ID is replaced
// with a fresh ULID.
type StepRecord struct {
	ID             string
	Site           string
	RunID          string
	ConversationID string
	StepKey        string
	Status         string
	Summary        string
	ToolName       string
	InputJSON      string
	OutputJSON     string
	ErrorMessage   string
}

// UpsertStep inserts step or updates the stored row with the same ID.
func UpsertStep(ctx context.Context, db *sql.DB, step StepRecord) error {
	if db == nil {
		return nil
	}
	now := time.Now().UTC()
	if step.ID == "" {
		step.ID = ulid.Make().String()
	}
	_, err := (aiSQL{db}).ExecContext(ctx, `
INSERT INTO _kora_ai_step (
	id, site, run_id, conversation_id, step_key, status, summary, tool_name, input_json, output_json, error_message, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	site=excluded.site,
	run_id=excluded.run_id,
	conversation_id=excluded.conversation_id,
	step_key=excluded.step_key,
	status=excluded.status,
	summary=excluded.summary,
	tool_name=excluded.tool_name,
	input_json=excluded.input_json,
	output_json=excluded.output_json,
	error_message=excluded.error_message,
	updated_at=excluded.updated_at`,
		step.ID, step.Site, step.RunID, step.ConversationID, step.StepKey, step.Status, step.Summary, step.ToolName, step.InputJSON, step.OutputJSON, step.ErrorMessage, now, now,
	)
	return err
}

func UpsertTask(ctx context.Context, db *sql.DB, rec TaskRecord) error {
	if db == nil {
		return nil
	}
	now := time.Now().UTC()
	if rec.ID == "" {
		rec.ID = ulid.Make().String()
	}
	_, err := (aiSQL{db}).ExecContext(ctx, `
INSERT INTO _kora_ai_task (
	id, site, run_id, conversation_id, parent_task_id, kind, title, description, status, sort_order, notes, created_at, updated_at, completed_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	site=excluded.site,
	run_id=excluded.run_id,
	conversation_id=excluded.conversation_id,
	parent_task_id=excluded.parent_task_id,
	kind=excluded.kind,
	title=excluded.title,
	description=excluded.description,
	status=excluded.status,
	sort_order=excluded.sort_order,
	notes=excluded.notes,
	updated_at=excluded.updated_at,
	completed_at=excluded.completed_at`,
		rec.ID, rec.Site, rec.RunID, rec.ConversationID, rec.ParentTaskID, rec.Kind, rec.Title, rec.Description, rec.Status, rec.SortOrder, rec.Notes, now, now, nullTime(rec.CompletedAt),
	)
	return err
}

func ListRunTasks(ctx context.Context, db *sql.DB, runID string) ([]TaskRecord, error) {
	if db == nil {
		return nil, nil
	}
	rows, err := (aiSQL{db}).QueryContext(ctx, `
SELECT id, site, run_id, conversation_id, parent_task_id, kind, title, description, status, sort_order, notes, created_at, updated_at, completed_at
FROM _kora_ai_task
WHERE run_id = ?
ORDER BY sort_order ASC, created_at ASC`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TaskRecord
	for rows.Next() {
		var rec TaskRecord
		var created, updated, completed sqlTime
		if err := rows.Scan(&rec.ID, &rec.Site, &rec.RunID, &rec.ConversationID, &rec.ParentTaskID, &rec.Kind, &rec.Title, &rec.Description, &rec.Status, &rec.SortOrder, &rec.Notes, &created, &updated, &completed); err != nil {
			return nil, err
		}
		rec.CreatedAt = timeFromNull(created)
		rec.UpdatedAt = timeFromNull(updated)
		rec.CompletedAt = timeFromNull(completed)
		out = append(out, rec)
	}
	return out, rows.Err()
}

func MarkTaskStatus(ctx context.Context, db *sql.DB, taskID, status, notes string) error {
	if db == nil || taskID == "" {
		return nil
	}
	now := time.Now().UTC()
	var completed any
	if strings.EqualFold(status, "done") || strings.EqualFold(status, "completed") {
		completed = now
	}
	_, err := (aiSQL{db}).ExecContext(ctx, `
UPDATE _kora_ai_task
SET status = COALESCE(NULLIF(?, ''), status),
	notes = COALESCE(NULLIF(?, ''), notes),
	updated_at = ?,
	completed_at = COALESCE(?, completed_at)
WHERE id = ?`, status, notes, now, completed, taskID)
	return err
}

// RunScope names the tenant, run and conversation that new rows belong to.
type RunScope struct {
	Site           string
	RunID          string
	ConversationID string
}

// QueueFollowUpTasks stores tasks under scope, defaulting an empty Status to
// "queued" and an empty Kind to "task".
func QueueFollowUpTasks(ctx context.Context, db *sql.DB, scope RunScope, tasks []TaskRecord) error {
	for i := range tasks {
		tasks[i].Site = scope.Site
		tasks[i].RunID = scope.RunID
		tasks[i].ConversationID = scope.ConversationID
		if tasks[i].Status == "" {
			tasks[i].Status = "queued"
		}
		if tasks[i].Kind == "" {
			tasks[i].Kind = "task"
		}
		if err := UpsertTask(ctx, db, tasks[i]); err != nil {
			return err
		}
	}
	return nil
}

// StepUpdate carries the step fields UpdateStepStatus changes. An empty field
// leaves the stored value as it is.
type StepUpdate struct {
	Status       string
	Summary      string
	ToolName     string
	InputJSON    string
	OutputJSON   string
	ErrorMessage string
}

// UpdateStepStatus applies the non-empty fields of upd to the step stepID.
func UpdateStepStatus(ctx context.Context, db *sql.DB, stepID string, upd StepUpdate) error {
	if db == nil || stepID == "" {
		return nil
	}
	_, err := (aiSQL{db}).ExecContext(ctx, `
UPDATE _kora_ai_step
SET status = COALESCE(NULLIF(?, ''), status),
	summary = COALESCE(NULLIF(?, ''), summary),
	tool_name = COALESCE(NULLIF(?, ''), tool_name),
	input_json = COALESCE(NULLIF(?, ''), input_json),
	output_json = COALESCE(NULLIF(?, ''), output_json),
	error_message = COALESCE(NULLIF(?, ''), error_message),
	updated_at = ?
WHERE id = ?`,
		upd.Status, upd.Summary, upd.ToolName, upd.InputJSON, upd.OutputJSON, upd.ErrorMessage, time.Now().UTC(), stepID,
	)
	return err
}

func ListRunSteps(ctx context.Context, db *sql.DB, runID string) ([]string, error) {
	if db == nil {
		return nil, nil
	}
	rows, err := (aiSQL{db}).QueryContext(ctx, `
SELECT COALESCE(summary, '')
FROM _kora_ai_step
WHERE run_id = ?
ORDER BY created_at ASC`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var summary string
		if err := rows.Scan(&summary); err != nil {
			return nil, err
		}
		if summary != "" {
			out = append(out, summary)
		}
	}
	return out, rows.Err()
}

func SummarizeRun(ctx context.Context, db *sql.DB, runID string) error {
	rec, err := LoadRun(ctx, db, runID)
	if err != nil {
		return err
	}
	summaries, err := ListRunSteps(ctx, db, runID)
	if err != nil {
		return err
	}
	summary := rec.Summary
	if len(summaries) > 0 {
		summary = strings.Join(summaries, " | ")
	}
	if summary == "" {
		summary = rec.OutputMessage
	}
	if summary == "" {
		summary = rec.InputMessage
	}
	rec.Summary = summary
	_, err = UpdateRunUnlessCancelled(ctx, db, rec)
	return err
}

func UpsertApproval(ctx context.Context, db *sql.DB, rec ApprovalRecord) error {
	if db == nil {
		return nil
	}
	if rec.ID == "" {
		rec.ID = ulid.Make().String()
	}
	now := time.Now().UTC()
	if rec.RequestedAt.IsZero() {
		rec.RequestedAt = now
	}
	_, err := (aiSQL{db}).ExecContext(ctx, `
INSERT INTO _kora_ai_approval (
	id, site, operation_id, actor_principal_id, actor_principal_type, tool_name, state, target_fingerprint, argument_hash, record_version, requested_at, expires_at, granted_at, granted_by, auth_session_id
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	site=excluded.site,
	operation_id=excluded.operation_id,
	actor_principal_id=excluded.actor_principal_id,
	actor_principal_type=excluded.actor_principal_type,
	tool_name=excluded.tool_name,
	state=excluded.state,
	target_fingerprint=excluded.target_fingerprint,
	argument_hash=excluded.argument_hash,
	record_version=excluded.record_version,
	requested_at=excluded.requested_at,
	expires_at=excluded.expires_at,
	granted_at=excluded.granted_at,
	granted_by=excluded.granted_by,
	auth_session_id=excluded.auth_session_id`,
		rec.ID, rec.Site, rec.OperationID, rec.ActorPrincipalID, rec.ActorPrincipalType, rec.ToolName, rec.State, rec.TargetFingerprint, rec.ArgumentHash, rec.RecordVersion, rec.RequestedAt, nullTime(rec.ExpiresAt), nullTime(rec.GrantedAt), rec.GrantedBy, rec.AuthSessionID,
	)
	return err
}

func LoadApproval(ctx context.Context, db *sql.DB, approvalID string) (ApprovalRecord, error) {
	if db == nil {
		return ApprovalRecord{}, fmt.Errorf("approval store unavailable")
	}
	var rec ApprovalRecord
	var requestedAt, expiresAt, grantedAt sqlTime
	err := (aiSQL{db}).QueryRowContext(ctx, `
SELECT id, site, operation_id, actor_principal_id, actor_principal_type, tool_name, state, target_fingerprint, argument_hash, record_version, requested_at, expires_at, granted_at, granted_by, auth_session_id
FROM _kora_ai_approval
WHERE id = ?`, approvalID).Scan(
		&rec.ID, &rec.Site, &rec.OperationID, &rec.ActorPrincipalID, &rec.ActorPrincipalType, &rec.ToolName, &rec.State, &rec.TargetFingerprint, &rec.ArgumentHash, &rec.RecordVersion, &requestedAt, &expiresAt, &grantedAt, &rec.GrantedBy, &rec.AuthSessionID,
	)
	if err != nil {
		return ApprovalRecord{}, err
	}
	rec.RequestedAt = timeFromNull(requestedAt)
	rec.ExpiresAt = timeFromNull(expiresAt)
	rec.GrantedAt = timeFromNull(grantedAt)
	return rec, nil
}

func approvalFingerprint(toolName string, args map[string]any) string {
	h := sha256.New()
	_, _ = h.Write([]byte(toolName))
	_, _ = h.Write([]byte("|"))
	b, _ := json.Marshal(args)
	_, _ = h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

// ApprovalTarget identifies one tool call, by its arguments, within an
// operation (an AI run) of a tenant.
type ApprovalTarget struct {
	Site        string
	OperationID string
	ToolName    string
	Args        map[string]any
}

func (t ApprovalTarget) fingerprint() string {
	return approvalFingerprint(t.ToolName, t.Args)
}

// ApprovalRequest asks for a durable approval of Target on behalf of an actor.
type ApprovalRequest struct {
	Target        ApprovalTarget
	ActorID       string
	ActorType     string
	RecordVersion int
}

// EnsureApprovalPending records req as awaiting approval.
func EnsureApprovalPending(ctx context.Context, db *sql.DB, req ApprovalRequest) error {
	return UpsertApproval(ctx, db, ApprovalRecord{
		Site:               req.Target.Site,
		OperationID:        req.Target.OperationID,
		ActorPrincipalID:   req.ActorID,
		ActorPrincipalType: req.ActorType,
		ToolName:           req.Target.ToolName,
		State:              "pending_approval",
		TargetFingerprint:  req.Target.fingerprint(),
		ArgumentHash:       req.Target.fingerprint(),
		RecordVersion:      req.RecordVersion,
		RequestedAt:        time.Now().UTC(),
	})
}

// HasGrantedApproval reports whether target has a granted approval.
func HasGrantedApproval(ctx context.Context, db *sql.DB, target ApprovalTarget) (bool, error) {
	if db == nil {
		return false, nil
	}
	fp := target.fingerprint()
	var count int
	err := (aiSQL{db}).QueryRowContext(ctx, `
SELECT COUNT(1)
FROM _kora_ai_approval
WHERE site = ? AND operation_id = ? AND tool_name = ? AND state = 'granted' AND target_fingerprint = ?`,
		target.Site, target.OperationID, target.ToolName, fp).Scan(&count)
	return count > 0, err
}

func GrantApproval(ctx context.Context, db *sql.DB, approvalID, grantedBy string) (ApprovalRecord, error) {
	rec, err := LoadApproval(ctx, db, approvalID)
	if err != nil {
		return ApprovalRecord{}, err
	}
	if !strings.EqualFold(rec.State, "pending_approval") {
		return ApprovalRecord{}, fmt.Errorf("approval is not pending")
	}
	now := time.Now().UTC()
	rec.State = "granted"
	rec.GrantedAt = now
	rec.GrantedBy = grantedBy
	if err := UpsertApproval(ctx, db, rec); err != nil {
		return ApprovalRecord{}, err
	}
	return LoadApproval(ctx, db, approvalID)
}

// GrantApprovalForOwner atomically grants a pending AI execution approval only
// when it belongs to the verified owner in the current tenant. The conditional
// update avoids a read/modify/write race and prevents a caller who learns an
// approval ID from granting another owner's execution.
func GrantApprovalForOwner(ctx context.Context, db *sql.DB, site, approvalID, ownerID string) (ApprovalRecord, error) {
	if db == nil {
		return ApprovalRecord{}, fmt.Errorf("approval store unavailable")
	}
	if site == "" || approvalID == "" || ownerID == "" {
		return ApprovalRecord{}, sql.ErrNoRows
	}
	result, err := (aiSQL{db}).ExecContext(ctx, `
UPDATE _kora_ai_approval
SET state = 'granted', granted_at = ?, granted_by = ?
WHERE id = ? AND site = ? AND actor_principal_id = ? AND state = 'pending_approval'`,
		time.Now().UTC(), ownerID, approvalID, site, ownerID)
	if err != nil {
		return ApprovalRecord{}, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return ApprovalRecord{}, err
	}
	if changed != 1 {
		return ApprovalRecord{}, sql.ErrNoRows
	}
	rec, err := LoadApproval(ctx, db, approvalID)
	if err != nil {
		return ApprovalRecord{}, err
	}
	if rec.Site != site || rec.ActorPrincipalID != ownerID || !strings.EqualFold(rec.State, "granted") {
		return ApprovalRecord{}, sql.ErrNoRows
	}
	return rec, nil
}

// GrantApprovalForOperation grants the newest pending approval for target.
func GrantApprovalForOperation(ctx context.Context, db *sql.DB, target ApprovalTarget, grantedBy string) (ApprovalRecord, error) {
	if db == nil {
		return ApprovalRecord{}, fmt.Errorf("approval store unavailable")
	}
	fp := target.fingerprint()
	var approvalID string
	err := (aiSQL{db}).QueryRowContext(ctx, `
SELECT id
FROM _kora_ai_approval
WHERE site = ? AND operation_id = ? AND tool_name = ? AND state = 'pending_approval' AND target_fingerprint = ?
ORDER BY requested_at DESC
LIMIT 1`, target.Site, target.OperationID, target.ToolName, fp).Scan(&approvalID)
	if err != nil {
		return ApprovalRecord{}, err
	}
	return GrantApproval(ctx, db, approvalID, grantedBy)
}

func MarkRunPendingApproval(ctx context.Context, db *sql.DB, runID, stepID, reason string) error {
	rec, err := LoadRun(ctx, db, runID)
	if err != nil {
		return err
	}
	if reason == "" {
		reason = "pending_approval"
	}
	rec.Status = "pending_approval"
	rec.CurrentStepID = stepID
	rec.ErrorMessage = reason
	rec.UpdatedAt = time.Now().UTC()
	if _, err := UpdateRunUnlessCancelled(ctx, db, rec); err != nil {
		return err
	}
	return UpsertStep(ctx, db, StepRecord{ID: stepID, Site: rec.Site, RunID: rec.ID, ConversationID: rec.ConversationID, StepKey: stepID, Status: "pending_approval", Summary: reason, ErrorMessage: reason})
}

func MarkRunPlanning(ctx context.Context, db *sql.DB, runID string) (RunRecord, error) {
	rec, err := LoadRun(ctx, db, runID)
	if err != nil {
		return RunRecord{}, err
	}
	rec.Status = "planning"
	rec.ErrorMessage = ""
	rec.UpdatedAt = time.Now().UTC()
	if err := UpsertRun(ctx, db, rec); err != nil {
		return RunRecord{}, err
	}
	return LoadRun(ctx, db, runID)
}

// CancelRun marks a run and its conversation as cancelled. Cancelling a cancelled run is a no-op. A completed or failed
// run is refused with ErrRunNotCancellable. The update itself refuses terminal rows, so a run that finishes at the same
// moment keeps its result.
func CancelRun(ctx context.Context, db *sql.DB, runID, reason string) error {
	rec, err := LoadRun(ctx, db, runID)
	if err != nil {
		return err
	}
	if RunStatus(rec.Status) == RunStatusCancelled {
		return nil
	}
	if RunStatus(rec.Status).terminal() {
		return ErrRunNotCancellable
	}
	now := time.Now().UTC()
	if reason == "" {
		reason = "cancelled"
	}
	result, err := (aiSQL{db}).ExecContext(ctx, `
UPDATE _kora_ai_run
SET status = ?, cancel_reason = ?, cancelled_at = ?, updated_at = ?
WHERE id = ? AND status NOT IN (?, ?)`,
		string(RunStatusCancelled), reason, now, now, runID, string(RunStatusCompleted), string(RunStatusFailed),
	)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed == 0 {
		// The run moved on between the read and the update: cancelled already, or finished.
		current, loadErr := LoadRun(ctx, db, runID)
		if loadErr != nil {
			return loadErr
		}
		if RunStatus(current.Status) == RunStatusCancelled {
			return nil
		}
		return ErrRunNotCancellable
	}
	conv, _ := LoadConversationByID(ctx, db, rec.ConversationID)
	conv.Summary = rec.Summary
	conv.Status = "cancelled"
	conv.LastRunID = rec.ID
	conv.LastMessageAt = now
	return UpsertConversation(ctx, db, conv)
}

// ResumeRun returns a terminal-safe run snapshot and assigns a new resume token.
func ResumeRun(ctx context.Context, db *sql.DB, runID, resumeToken string) (RunRecord, error) {
	rec, err := LoadRun(ctx, db, runID)
	if err != nil {
		return RunRecord{}, err
	}
	if strings.TrimSpace(rec.ResumeToken) != "" {
		if strings.TrimSpace(resumeToken) == "" || resumeToken != rec.ResumeToken {
			return RunRecord{}, fmt.Errorf("invalid resume token")
		}
	}
	if strings.EqualFold(rec.Status, "cancelled") || strings.EqualFold(rec.Status, "completed") || strings.EqualFold(rec.Status, "failed") {
		return rec, nil
	}
	rec.ResumeToken = ulid.Make().String()
	rec.Status = "planning"
	rec.UpdatedAt = time.Now().UTC()
	if _, err := UpdateRunUnlessCancelled(ctx, db, rec); err != nil {
		return RunRecord{}, err
	}
	return LoadRun(ctx, db, runID)
}

// RefreshRunSummary rolls the latest step and message content into the run and conversation summary.
func RefreshRunSummary(ctx context.Context, db *sql.DB, runID string) error {
	rec, err := LoadRun(ctx, db, runID)
	if err != nil {
		return err
	}
	var stepSummary string
	_ = (aiSQL{db}).QueryRowContext(ctx, `
SELECT COALESCE(summary, '')
FROM _kora_ai_step
WHERE run_id = ?
ORDER BY created_at DESC
LIMIT 1`, runID).Scan(&stepSummary)
	if stepSummary == "" {
		stepSummary = rec.OutputMessage
	}
	if stepSummary == "" {
		stepSummary = rec.Summary
	}
	if stepSummary == "" {
		stepSummary = rec.InputMessage
	}
	if err := UpsertRun(ctx, db, RunRecord{
		ID:                 rec.ID,
		Site:               rec.Site,
		ConversationID:     rec.ConversationID,
		Channel:            rec.Channel,
		Status:             rec.Status,
		Model:              rec.Model,
		Provider:           rec.Provider,
		CurrentStepID:      rec.CurrentStepID,
		Summary:            stepSummary,
		InputMessage:       rec.InputMessage,
		OutputMessage:      rec.OutputMessage,
		ErrorMessage:       rec.ErrorMessage,
		CancelReason:       rec.CancelReason,
		ResumeToken:        rec.ResumeToken,
		CreatedAt:          rec.CreatedAt,
		CompletedAt:        rec.CompletedAt,
		CancelledAt:        rec.CancelledAt,
		RetentionExpiresAt: rec.RetentionExpiresAt,
	}); err != nil {
		return err
	}
	return UpsertConversation(ctx, db, ConversationRecord{
		ID:                 rec.ConversationID,
		Site:               rec.Site,
		Channel:            rec.Channel,
		Summary:            stepSummary,
		Status:             rec.Status,
		LastRunID:          rec.ID,
		LastMessageAt:      time.Now().UTC(),
		RetentionExpiresAt: rec.RetentionExpiresAt,
	})
}

// expiredAuditSQL deletes the audit rows of the runs and conversations that retention removes.
const expiredAuditSQL = `
DELETE FROM _kora_ai_audit
WHERE run_id IN (
	SELECT id FROM _kora_ai_run
	WHERE retention_expires_at IS NOT NULL AND retention_expires_at <= ?
	OR conversation_id IN (
		SELECT id FROM _kora_ai_conversation
		WHERE retention_expires_at IS NOT NULL AND retention_expires_at <= ?
	)
)
OR conversation_id IN (
	SELECT id FROM _kora_ai_conversation
	WHERE retention_expires_at IS NOT NULL AND retention_expires_at <= ?
)`

// CleanupExpired removes expired conversations, runs, messages, steps, and the audit rows of those runs in one transaction.
func CleanupExpired(ctx context.Context, db *sql.DB, now time.Time) (removed int64, err error) {
	if db == nil {
		return 0, nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	now = now.UTC()
	execDelete := func(query string, args ...any) error {
		res, execErr := tx.ExecContext(ctx, bindAIQuery(ctx, query), args...)
		if execErr != nil {
			return execErr
		}
		n, rowsErr := res.RowsAffected()
		if rowsErr != nil {
			return rowsErr
		}
		removed += n
		return nil
	}

	if err = execDelete(expiredAuditSQL, now, now, now); err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	if err = execDelete(`
DELETE FROM _kora_ai_message
WHERE conversation_id IN (
	SELECT id FROM _kora_ai_conversation
	WHERE retention_expires_at IS NOT NULL AND retention_expires_at <= ?
)
OR run_id IN (
	SELECT id FROM _kora_ai_run
	WHERE retention_expires_at IS NOT NULL AND retention_expires_at <= ?
)`, now, now); err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	if err = execDelete(`
DELETE FROM _kora_ai_step
WHERE run_id IN (
	SELECT id FROM _kora_ai_run
	WHERE retention_expires_at IS NOT NULL AND retention_expires_at <= ?
	OR conversation_id IN (
		SELECT id FROM _kora_ai_conversation
		WHERE retention_expires_at IS NOT NULL AND retention_expires_at <= ?
	)
)`, now, now); err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	if err = execDelete(`
DELETE FROM _kora_ai_run
WHERE retention_expires_at IS NOT NULL AND retention_expires_at <= ?
OR conversation_id IN (
	SELECT id FROM _kora_ai_conversation
	WHERE retention_expires_at IS NOT NULL AND retention_expires_at <= ?
)`, now, now); err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	if err = execDelete(`
DELETE FROM _kora_ai_conversation
WHERE retention_expires_at IS NOT NULL AND retention_expires_at <= ?`, now); err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	if err = tx.Commit(); err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	return removed, nil
}
