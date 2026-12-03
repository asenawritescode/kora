package script

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/db"
)

const maxAsyncHookRetryDelay = time.Minute

func AsyncHookInvocationSchemaStatements(dialect db.Dialect) ([]string, error) {
	if dialect == nil {
		return nil, errors.New("async hook schema requires a database dialect")
	}
	switch dialect.DriverName() {
	case "mysql":
		return []string{
			`CREATE TABLE IF NOT EXISTS _kora_script_invocation (id CHAR(64) NOT NULL PRIMARY KEY, tenant_id VARCHAR(160) NOT NULL, source_operation_id VARCHAR(64) NOT NULL, sequence_no INT NOT NULL, status VARCHAR(16) NOT NULL, payload_json JSON NOT NULL, attempts INT NOT NULL DEFAULT 0, lease_owner VARCHAR(160) NULL, lease_fence BIGINT NOT NULL DEFAULT 0, lease_until DATETIME(6) NULL, external_effect_started BOOLEAN NOT NULL DEFAULT FALSE, next_attempt_at DATETIME(6) NOT NULL, last_error TEXT NOT NULL, created_at DATETIME(6) NOT NULL, updated_at DATETIME(6) NOT NULL, UNIQUE KEY uq_kora_script_invocation_source (tenant_id, source_operation_id, sequence_no), INDEX idx_kora_script_invocation_due (tenant_id, status, next_attempt_at, lease_until, id)) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
		}, nil
	case "postgres":
		return []string{
			`CREATE TABLE IF NOT EXISTS _kora_script_invocation (id CHAR(64) PRIMARY KEY, tenant_id TEXT NOT NULL, source_operation_id TEXT NOT NULL, sequence_no INTEGER NOT NULL, status TEXT NOT NULL, payload_json JSONB NOT NULL, attempts INTEGER NOT NULL DEFAULT 0, lease_owner TEXT, lease_fence BIGINT NOT NULL DEFAULT 0, lease_until TIMESTAMPTZ, external_effect_started BOOLEAN NOT NULL DEFAULT FALSE, next_attempt_at TIMESTAMPTZ NOT NULL, last_error TEXT NOT NULL DEFAULT '', created_at TIMESTAMPTZ NOT NULL, updated_at TIMESTAMPTZ NOT NULL, UNIQUE (tenant_id, source_operation_id, sequence_no))`,
			`CREATE INDEX IF NOT EXISTS idx_kora_script_invocation_due ON _kora_script_invocation (tenant_id, status, next_attempt_at, lease_until, id)`,
		}, nil
	case "libsql":
		return []string{
			`CREATE TABLE IF NOT EXISTS _kora_script_invocation (id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, source_operation_id TEXT NOT NULL, sequence_no INTEGER NOT NULL, status TEXT NOT NULL, payload_json TEXT NOT NULL, attempts INTEGER NOT NULL DEFAULT 0, lease_owner TEXT, lease_fence INTEGER NOT NULL DEFAULT 0, lease_until TEXT, external_effect_started INTEGER NOT NULL DEFAULT 0, next_attempt_at TEXT NOT NULL, last_error TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL, UNIQUE (tenant_id, source_operation_id, sequence_no))`,
			`CREATE INDEX IF NOT EXISTS idx_kora_script_invocation_due ON _kora_script_invocation (tenant_id, status, next_attempt_at, lease_until, id)`,
		}, nil
	default:
		return nil, fmt.Errorf("unsupported async hook invocation dialect %q", dialect.DriverName())
	}
}

func (s *Store) EnsureAsyncHookInvocationSchema(ctx context.Context) error {
	if s == nil || s.DB == nil || s.Dialect == nil || ctx == nil {
		return errors.New("async hook schema ensure requires store, database, dialect and context")
	}
	statements, err := AsyncHookInvocationSchemaStatements(s.Dialect)
	if err != nil {
		return err
	}
	for _, statement := range statements {
		if _, err := s.DB.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("ensure async hook invocation schema: %w", err)
		}
	}
	return s.ensureAsyncHookRecordKey(ctx)
}

// asyncHookOrderIndexes serve the per-record claim: the tenant's unfinished
// hooks in append order, and the older unfinished hooks of one record.
var asyncHookOrderIndexes = []string{
	`idx_kora_script_invocation_order ON _kora_script_invocation (tenant_id, status, created_at, source_operation_id, sequence_no)`,
	`idx_kora_script_invocation_record ON _kora_script_invocation (tenant_id, record_key, status, created_at)`,
}

// ensureAsyncHookRecordKey adds the record_key column and the ordering
// indexes to a table created before them. Rows queued before have an empty
// key; they keep the old tenant-wide order (see unfinishedAsyncHooks).
func (s *Store) ensureAsyncHookRecordKey(ctx context.Context) error {
	present, err := s.hasAsyncHookRecordKey(ctx)
	if err != nil {
		return err
	}
	if !present {
		if _, err := s.DB.ExecContext(ctx, `ALTER TABLE _kora_script_invocation ADD COLUMN record_key CHAR(64) NOT NULL DEFAULT ''`); err != nil {
			// Another process may have added it first.
			if present, checkErr := s.hasAsyncHookRecordKey(ctx); checkErr != nil || !present {
				return fmt.Errorf("add async hook record key: %w", err)
			}
		}
	}
	for _, index := range asyncHookOrderIndexes {
		statement := "CREATE INDEX IF NOT EXISTS " + index
		if s.Dialect.DriverName() == "mysql" {
			statement = "CREATE INDEX " + index // MySQL has no IF NOT EXISTS for indexes
		}
		if _, err := s.DB.ExecContext(ctx, statement); err != nil && !s.Dialect.IsDuplicateIndex(err) {
			return fmt.Errorf("ensure async hook ordering index: %w", err)
		}
	}
	return nil
}

func (s *Store) hasAsyncHookRecordKey(ctx context.Context) (bool, error) {
	query := `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = '_kora_script_invocation' AND column_name = 'record_key'`
	switch s.Dialect.DriverName() {
	case "mysql":
		query = `SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = '_kora_script_invocation' AND column_name = 'record_key'`
	case "libsql":
		query = `SELECT COUNT(*) FROM pragma_table_info('_kora_script_invocation') WHERE name = 'record_key'`
	}
	var count int
	if err := s.DB.QueryRowContext(ctx, query).Scan(&count); err != nil {
		return false, fmt.Errorf("inspect async hook record key: %w", err)
	}
	return count > 0, nil
}

// asyncHookRecordKey identifies the record a hook belongs to.
func asyncHookRecordKey(invocation AsyncHookInvocation) string {
	var document struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(invocation.Document, &document) // validated before; a nameless document keys by type alone
	digest := sha256.Sum256([]byte(invocation.Doctype + "\x00" + document.Name))
	return hex.EncodeToString(digest[:])
}

func (s *Store) AppendAsyncHookTx(ctx context.Context, tx *sql.Tx, invocation AsyncHookInvocation) error {
	if s == nil || s.Dialect == nil || tx == nil || ctx == nil {
		return errors.New("async hook append requires store, transaction, dialect and context")
	}
	if _, err := contract.ParseTenantID(string(invocation.TenantID)); err != nil {
		return fmt.Errorf("async hook tenant: %w", err)
	}
	if _, err := contract.ParseOperationID(string(invocation.SourceOperation)); err != nil {
		return fmt.Errorf("async hook source operation: %w", err)
	}
	if invocation.Site == "" || invocation.Actor.Site != invocation.Site || !invocation.Actor.Authenticated() || invocation.ConfigRevision == 0 || invocation.Sequence == 0 || invocation.Doctype == "" || !IsAfterEvent(invocation.Event) {
		return errors.New("async hook invocation identity and source are incomplete")
	}
	if invocation.Record.ScriptType != TypeDocEvent || invocation.Record.Name == "" || invocation.Record.Site != invocation.Site || invocation.Record.DocType != invocation.Doctype || invocation.Record.Event != invocation.Event || !invocation.Record.IsActive || invocation.Record.Script == "" || invocation.Record.TimeoutMs <= 0 || invocation.Record.TimeoutMs > int(MaxAsyncHookTimeout/time.Millisecond) {
		return errors.New("async lifecycle hook script snapshot is invalid")
	}
	if len(invocation.Document) == 0 || len(invocation.Document) > MaxAsyncHookPayloadBytes || !json.Valid(invocation.Document) {
		return errors.New("async hook document snapshot is invalid or exceeds its size limit")
	}
	if len(invocation.OldDocument) > MaxAsyncHookPayloadBytes || (len(invocation.OldDocument) > 0 && !json.Valid(invocation.OldDocument)) {
		return errors.New("async hook old-document snapshot is invalid or exceeds its size limit")
	}
	if len(invocation.Grants) > 256 {
		return errors.New("async hook verified grant list exceeds its limit")
	}
	for _, grant := range invocation.Grants {
		if !grant.Valid() {
			return errors.New("async hook contains an invalid verified grant")
		}
	}
	payload, err := json.Marshal(invocation)
	if err != nil {
		return fmt.Errorf("encode async hook invocation: %w", err)
	}
	if len(payload) > MaxAsyncHookPayloadBytes {
		return fmt.Errorf("async hook invocation exceeds %d bytes", MaxAsyncHookPayloadBytes)
	}
	// created_at orders the tenant's hooks (see ClaimAsyncHooks); it is the
	// time of this statement, which for one record follows its commit order.
	digest := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%d", invocation.TenantID, invocation.SourceOperation, invocation.Sequence)))
	id := hex.EncodeToString(digest[:])
	stamp := s.currentTimestamp()
	query := `INSERT INTO _kora_script_invocation (id, tenant_id, source_operation_id, sequence_no, record_key, status, payload_json, attempts, lease_owner, lease_fence, lease_until, external_effect_started, next_attempt_at, last_error, created_at, updated_at) VALUES (?, ?, ?, ?, ?, 'pending', ?, 0, NULL, 0, NULL, FALSE, ` + stamp + `, '', ` + s.statementTimestamp() + `, ` + stamp + `)`
	if _, err := tx.ExecContext(ctx, db.Rebind(s.Dialect, query), id, string(invocation.TenantID), string(invocation.SourceOperation), invocation.Sequence, asyncHookRecordKey(invocation), string(payload)); err != nil {
		return fmt.Errorf("persist async hook invocation: %w", err)
	}
	return nil
}

// ClaimAsyncHooks claims the oldest due hook that is the first unfinished
// hook of its record, so each record's hooks run one at a time in the order
// they were appended (its commit order). A record whose hook is running or
// waiting for a retry holds back only that record's later hooks. limit bounds
// how many records' first hooks one claim inspects; at most one is claimed.
func (s *Store) ClaimAsyncHooks(ctx context.Context, tenant contract.TenantID, owner string, limit uint16, lease time.Duration) ([]AsyncHookClaim, error) {
	if s == nil || s.DB == nil || s.Dialect == nil || ctx == nil || owner == "" || len(owner) > 160 || limit == 0 || limit > MaxAsyncHookBatch || lease <= 0 {
		return nil, errors.New("async hook claim requires a bounded tenant, owner, limit and lease")
	}
	if _, err := contract.ParseTenantID(string(tenant)); err != nil {
		return nil, fmt.Errorf("async hook tenant: %w", err)
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin async hook claim: %w", err)
	}
	defer tx.Rollback()
	stamp := s.currentTimestamp()
	uncertain := `UPDATE _kora_script_invocation SET status = 'uncertain', lease_owner = NULL, lease_until = NULL, last_error = 'external effect may have been dispatched before worker lease expired', updated_at = ` + stamp + ` WHERE tenant_id = ? AND status = 'running' AND external_effect_started = TRUE AND lease_until <= ` + stamp
	if _, err := tx.ExecContext(ctx, db.Rebind(s.Dialect, uncertain), string(tenant)); err != nil {
		return nil, fmt.Errorf("mark expired external async hooks uncertain: %w", err)
	}
	items, err := s.unfinishedAsyncHooks(ctx, tx, tenant, limit)
	if err != nil {
		return nil, err
	}
	claimer := headClaimer{store: s, tx: tx, tenant: tenant, owner: owner, lease: lease}
	var claims []AsyncHookClaim
	for _, item := range items {
		if !item.due {
			continue // this record's first hook is running or waiting for its retry
		}
		claim, next, err := claimer.claim(ctx, item)
		if err != nil {
			return nil, err
		}
		if claim != nil {
			claims = append(claims, *claim)
		}
		if !next {
			break
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit async hook claims: %w", err)
	}
	return claims, nil
}

// unfinishedHook is one pending or running hook row, oldest first.
type unfinishedHook struct {
	id              string
	payload         []byte
	attempts, fence uint64
	due             bool
}

// unfinishedAsyncHooks reads, in append order, the tenant's pending or running
// hooks that have no older unfinished hook of the same record. A hook queued
// before record keys existed (empty key) holds back every later hook, as the
// tenant-wide order did. A plain read: the fenced claim UPDATE decides a race.
func (s *Store) unfinishedAsyncHooks(ctx context.Context, tx *sql.Tx, tenant contract.TenantID, limit uint16) ([]unfinishedHook, error) {
	stamp := s.currentTimestamp()
	query := `SELECT id, payload_json, attempts, lease_fence, CASE WHEN (status = 'pending' AND next_attempt_at <= ` + stamp + `) OR (status = 'running' AND external_effect_started = FALSE AND lease_until <= ` + stamp + `) THEN 1 ELSE 0 END FROM _kora_script_invocation i WHERE tenant_id = ? AND status IN ('pending', 'running') AND NOT EXISTS (SELECT 1 FROM _kora_script_invocation o WHERE o.tenant_id = i.tenant_id AND (o.record_key = i.record_key OR o.record_key = '') AND o.status IN ('pending', 'running') AND (o.created_at < i.created_at OR o.created_at = i.created_at AND (o.source_operation_id < i.source_operation_id OR o.source_operation_id = i.source_operation_id AND o.sequence_no < i.sequence_no))) ORDER BY created_at, source_operation_id, sequence_no LIMIT ?`
	rows, err := tx.QueryContext(ctx, db.Rebind(s.Dialect, query), string(tenant), limit)
	if err != nil {
		return nil, fmt.Errorf("select unfinished async hooks: %w", err)
	}
	defer rows.Close()
	var items []unfinishedHook
	for rows.Next() {
		var item unfinishedHook
		var due int
		if err := rows.Scan(&item.id, &item.payload, &item.attempts, &item.fence, &due); err != nil {
			return nil, fmt.Errorf("scan unfinished async hook: %w", err)
		}
		item.due = due == 1
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate unfinished async hooks: %w", err)
	}
	return items, nil
}

// headClaimer claims the head of one tenant's hook queue for one worker.
type headClaimer struct {
	store  *Store
	tx     *sql.Tx
	tenant contract.TenantID
	owner  string
	lease  time.Duration
}

// claim claims the due head hook, or marks it failed when it is exhausted or
// malformed. The bool reports whether the following hook is now the head.
func (c headClaimer) claim(ctx context.Context, item unfinishedHook) (*AsyncHookClaim, bool, error) {
	s, tx, tenant, owner, lease := c.store, c.tx, c.tenant, c.owner, c.lease
	stamp := s.currentTimestamp()
	if item.attempts >= uint64(MaxAsyncHookAttempts) {
		terminal := `UPDATE _kora_script_invocation SET status = 'failed', lease_owner = NULL, lease_until = NULL, last_error = 'worker lease expired after maximum attempts', updated_at = ` + stamp + ` WHERE id = ? AND tenant_id = ? AND lease_fence = ? AND attempts = ? AND external_effect_started = FALSE AND ((status = 'pending' AND next_attempt_at <= ` + stamp + `) OR (status = 'running' AND lease_until <= ` + stamp + `))`
		result, err := tx.ExecContext(ctx, db.Rebind(s.Dialect, terminal), item.id, string(tenant), item.fence, item.attempts)
		if err != nil {
			return nil, false, fmt.Errorf("terminalize exhausted async hook: %w", err)
		}
		changed, err := result.RowsAffected()
		return nil, err == nil && changed == 1, err
	}
	var invocation AsyncHookInvocation
	reason := ""
	if err := json.Unmarshal(item.payload, &invocation); err != nil {
		reason = "persisted lifecycle invocation JSON is invalid"
	} else if invocation.TenantID != tenant {
		reason = "persisted lifecycle invocation tenant does not match its tenant row"
	}
	if reason != "" {
		return nil, true, s.failMalformedAsyncHook(ctx, tx, tenant, item.id, item.fence, reason, stamp)
	}
	leaseUpdate := `UPDATE _kora_script_invocation SET status = 'running', attempts = attempts + 1, lease_owner = ?, lease_fence = lease_fence + 1, lease_until = ` + s.leaseUpdateExpression() + `, external_effect_started = FALSE, updated_at = ` + stamp + ` WHERE id = ? AND tenant_id = ? AND lease_fence = ? AND ((status = 'pending' AND next_attempt_at <= ` + stamp + `) OR (status = 'running' AND external_effect_started = FALSE AND lease_until <= ` + stamp + `))`
	result, err := tx.ExecContext(ctx, db.Rebind(s.Dialect, leaseUpdate), owner, s.leaseArgument(lease), item.id, string(tenant), item.fence)
	if err != nil {
		return nil, false, fmt.Errorf("fence async hook claim: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return nil, false, fmt.Errorf("verify async hook claim: %w", err)
	}
	if changed != 1 {
		return nil, false, nil // another worker claimed the head
	}
	return &AsyncHookClaim{Invocation: invocation, Owner: owner, Fence: item.fence + 1, Attempt: uint8(item.attempts + 1), LeaseUntil: time.Now().UTC().Add(lease)}, false, nil
}

func (s *Store) failMalformedAsyncHook(ctx context.Context, tx *sql.Tx, tenant contract.TenantID, id string, fence uint64, reason, stamp string) error {
	query := `UPDATE _kora_script_invocation SET status = 'failed', lease_owner = NULL, lease_until = NULL, last_error = ?, updated_at = ` + stamp + ` WHERE id = ? AND tenant_id = ? AND lease_fence = ? AND ((status = 'pending' AND next_attempt_at <= ` + stamp + `) OR (status = 'running' AND external_effect_started = FALSE AND lease_until <= ` + stamp + `))`
	result, err := tx.ExecContext(ctx, db.Rebind(s.Dialect, query), reason, id, string(tenant), fence)
	if err != nil {
		return fmt.Errorf("terminalize malformed async lifecycle invocation: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("verify malformed async lifecycle invocation terminal state: %w", err)
	}
	if changed != 1 {
		return errors.New("malformed async lifecycle invocation changed during claim")
	}
	return nil
}

func (s *Store) BeginAsyncHook(ctx context.Context, claim AsyncHookClaim) (*sql.Tx, error) {
	if s == nil || s.DB == nil || s.Dialect == nil || ctx == nil || claim.Owner == "" || claim.Fence == 0 || claim.Attempt == 0 {
		return nil, errors.New("async hook execution requires a valid fenced claim")
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin async hook execution: %w", err)
	}
	stamp := s.currentTimestamp()
	query := `SELECT id FROM _kora_script_invocation WHERE tenant_id = ? AND source_operation_id = ? AND sequence_no = ? AND status = 'running' AND lease_owner = ? AND lease_fence = ? AND lease_until > ` + stamp
	var id string
	if err := tx.QueryRowContext(ctx, db.Rebind(s.Dialect, query), string(claim.Invocation.TenantID), string(claim.Invocation.SourceOperation), claim.Invocation.Sequence, claim.Owner, claim.Fence).Scan(&id); err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("validate async hook claim: %w", err)
	}
	return tx, nil
}

func (s *Store) MarkAsyncHookExternalEffect(ctx context.Context, claim AsyncHookClaim) error {
	if s == nil || s.DB == nil || s.Dialect == nil || ctx == nil || claim.Owner == "" || claim.Fence == 0 {
		return errors.New("mark external async hook effect requires a valid claim")
	}
	stamp := s.currentTimestamp()
	query := `UPDATE _kora_script_invocation SET external_effect_started = TRUE, updated_at = ` + stamp + ` WHERE tenant_id = ? AND source_operation_id = ? AND sequence_no = ? AND status = 'running' AND lease_owner = ? AND lease_fence = ? AND lease_until > ` + stamp
	result, err := s.DB.ExecContext(ctx, db.Rebind(s.Dialect, query), string(claim.Invocation.TenantID), string(claim.Invocation.SourceOperation), claim.Invocation.Sequence, claim.Owner, claim.Fence)
	if err != nil {
		return fmt.Errorf("mark async hook external effect: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("verify async hook external effect marker: %w", err)
	}
	if changed != 1 {
		return errors.New("async hook claim was lost before external effect")
	}
	return nil
}

func (s *Store) SucceedAsyncHookTx(ctx context.Context, tx *sql.Tx, claim AsyncHookClaim) error {
	if s == nil || s.Dialect == nil || ctx == nil || tx == nil || claim.Owner == "" || claim.Fence == 0 {
		return errors.New("async hook success requires transaction and fenced claim")
	}
	stamp := s.currentTimestamp()
	query := `UPDATE _kora_script_invocation SET status = 'succeeded', lease_owner = NULL, lease_until = NULL, last_error = '', updated_at = ` + stamp + ` WHERE tenant_id = ? AND source_operation_id = ? AND sequence_no = ? AND status = 'running' AND lease_owner = ? AND lease_fence = ? AND lease_until > ` + stamp
	result, err := tx.ExecContext(ctx, db.Rebind(s.Dialect, query), string(claim.Invocation.TenantID), string(claim.Invocation.SourceOperation), claim.Invocation.Sequence, claim.Owner, claim.Fence)
	if err != nil {
		return fmt.Errorf("complete async hook in source-effects transaction: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("verify async hook success: %w", err)
	}
	if changed != 1 {
		return errors.New("async hook claim was lost before transaction commit")
	}
	return nil
}

func (s *Store) FinishAsyncHook(ctx context.Context, claim AsyncHookClaim, outcome AsyncHookOutcome) error {
	if s == nil || s.DB == nil || s.Dialect == nil || ctx == nil || claim.Owner == "" || claim.Fence == 0 {
		return errors.New("async hook finish requires a valid fenced claim")
	}
	if err := outcome.validate(); err != nil {
		return err
	}
	outcome.Error = strings.ToValidUTF8(outcome.Error, "�")
	if len(outcome.Error) > 2048 {
		outcome.Error = outcome.Error[:2048]
		for !utf8.ValidString(outcome.Error) {
			outcome.Error = outcome.Error[:len(outcome.Error)-1]
		}
	}
	status := outcome.status(claim.Attempt)
	stamp := s.currentTimestamp()
	nextAttempt := stamp
	unused := 0 // a hook that never started gives its attempt back
	if outcome.NotStarted {
		unused = 1
	}
	args := []any{status, unused}
	if status == "pending" {
		if outcome.RetryAfter == 0 {
			outcome.RetryAfter = time.Second
		}
		nextAttempt = s.leaseUpdateExpression()
		args = append(args, s.leaseArgument(outcome.RetryAfter))
	}
	args = append(args, outcome.Error, string(claim.Invocation.TenantID), string(claim.Invocation.SourceOperation), claim.Invocation.Sequence, claim.Owner, claim.Fence)
	query := `UPDATE _kora_script_invocation SET status = ?, attempts = attempts - ?, next_attempt_at = ` + nextAttempt + `, lease_owner = NULL, lease_until = NULL, last_error = ?, updated_at = ` + stamp + ` WHERE tenant_id = ? AND source_operation_id = ? AND sequence_no = ? AND status = 'running' AND lease_owner = ? AND lease_fence = ?`
	if status == "pending" || status == "failed" {
		query += ` AND lease_until > ` + stamp
	}
	result, err := s.DB.ExecContext(ctx, db.Rebind(s.Dialect, query), args...)
	if err != nil {
		return fmt.Errorf("finish async hook: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("verify async hook finish: %w", err)
	}
	if changed != 1 {
		return errors.New("async hook claim was lost or already completed")
	}
	return nil
}

// statementTimestamp is the time of the statement itself; PostgreSQL's
// CURRENT_TIMESTAMP is the start of the transaction.
func (s *Store) statementTimestamp() string {
	if s.Dialect.DriverName() == "postgres" {
		return "clock_timestamp()"
	}
	return s.currentTimestamp()
}

// validate rejects an outcome whose flags contradict each other.
func (o AsyncHookOutcome) validate() error {
	switch {
	case o.Success && (o.Retry || o.Uncertain || o.NotStarted || o.Error != ""):
		return errors.New("successful async hook cannot include failure metadata")
	case o.NotStarted && o.Uncertain:
		return errors.New("an async hook that never started cannot be uncertain")
	case o.RetryAfter < 0 || o.RetryAfter > maxAsyncHookRetryDelay:
		return errors.New("async hook retry delay exceeds its bound")
	}
	return nil
}

// status is the row status the outcome of the given attempt leaves.
func (o AsyncHookOutcome) status(attempt uint8) string {
	switch {
	case o.Uncertain:
		return "uncertain"
	case o.NotStarted || o.Retry && attempt < MaxAsyncHookAttempts:
		return "pending"
	case o.Success:
		return "succeeded"
	default:
		return "failed"
	}
}

func (s *Store) currentTimestamp() string {
	if s.Dialect.DriverName() == "mysql" {
		return "CURRENT_TIMESTAMP(6)"
	}
	return "CURRENT_TIMESTAMP"
}

func (s *Store) leaseUpdateExpression() string {
	switch s.Dialect.DriverName() {
	case "mysql":
		return "DATE_ADD(CURRENT_TIMESTAMP(6), INTERVAL ? MICROSECOND)"
	case "postgres":
		return "CURRENT_TIMESTAMP + (? * INTERVAL '1 microsecond')"
	default:
		return "datetime('now', '+' || ? || ' seconds')"
	}
}

func (s *Store) leaseArgument(value time.Duration) any {
	if s.Dialect.DriverName() == "libsql" {
		return fmt.Sprintf("%.6f", value.Seconds())
	}
	return value.Microseconds()
}
