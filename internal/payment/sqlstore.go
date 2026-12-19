package payment

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/asenawritescode/kora/internal/db"
)

const intentCols = `id, provider, state, amount, currency, contact, source_doctype,
	source_id, source_revision, payment_method_id, business_name, purpose, payment_link_id,
	payment_link_url, payment_link_expires_at,
	destination_type, destination_number, account_reference,
	idempotency_key, payload_hash, provider_request_id, provider_reference,
	failure_reason, actor_user, consumed_by, created_at, updated_at`

// SQLStore persists intents in _kora_payment_intent.
type SQLStore struct {
	DB      *sql.DB
	Dialect db.QueryDialect
}

type paymentSchemaState struct {
	once sync.Once
	err  error
}

var paymentSchemaStates sync.Map // map[*sql.DB]*paymentSchemaState

var _ Store = (*SQLStore)(nil)

func (s *SQLStore) q(query string) string { return db.Rebind(s.Dialect, query) }

func nullable(v string) any {
	if v == "" {
		return nil
	}
	return v
}

// ensureContextColumns upgrades payment intents created by earlier Engine
// versions. It runs once per database handle and is safe across replicas that
// race to add the same column.
func (s *SQLStore) ensureContextColumns(ctx context.Context) error {
	value, _ := paymentSchemaStates.LoadOrStore(s.DB, &paymentSchemaState{})
	state := value.(*paymentSchemaState)
	state.once.Do(func() { state.err = s.migrateContextColumns(ctx) })
	return state.err
}

func (s *SQLStore) migrateContextColumns(ctx context.Context) error {
	columns := map[string]string{
		"source_id": "TEXT NOT NULL DEFAULT ''", "source_revision": "TEXT NOT NULL DEFAULT ''",
		"payment_method_id": "TEXT NOT NULL DEFAULT ''", "business_name": "TEXT NOT NULL DEFAULT ''",
		"purpose": "TEXT NOT NULL DEFAULT ''", "payment_link_id": "TEXT NOT NULL DEFAULT ''",
		"payment_link_url": "TEXT", "payment_link_expires_at": "TEXT NOT NULL DEFAULT ''",
		"destination_type": "TEXT NOT NULL DEFAULT ''", "destination_number": "TEXT NOT NULL DEFAULT ''",
		"account_reference": "TEXT NOT NULL DEFAULT ''",
	}
	driver := "libsql"
	if d, ok := s.Dialect.(interface{ DriverName() string }); ok {
		driver = d.DriverName()
	}
	var rows *sql.Rows
	var err error
	switch driver {
	case "mysql":
		rows, err = s.DB.QueryContext(ctx, "SHOW COLUMNS FROM _kora_payment_intent")
	case "postgres":
		rows, err = s.DB.QueryContext(ctx, "SELECT column_name FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = '_kora_payment_intent'")
	default:
		rows, err = s.DB.QueryContext(ctx, "PRAGMA table_info(_kora_payment_intent)")
	}
	if err != nil {
		return fmt.Errorf("payment: inspect intent schema: %w", err)
	}
	existing := map[string]bool{}
	for rows.Next() {
		switch driver {
		case "mysql":
			var name, colType, nullable, key string
			var def, extra sql.NullString
			if err := rows.Scan(&name, &colType, &nullable, &key, &def, &extra); err != nil {
				_ = rows.Close()
				return fmt.Errorf("payment: read intent schema: %w", err)
			}
			existing[name] = true
		case "postgres":
			var name string
			if err := rows.Scan(&name); err != nil {
				_ = rows.Close()
				return fmt.Errorf("payment: read intent schema: %w", err)
			}
			existing[name] = true
		default:
			var cid, notNull, primary int
			var name, colType string
			var defaultValue sql.NullString
			if err := rows.Scan(&cid, &name, &colType, &notNull, &defaultValue, &primary); err != nil {
				_ = rows.Close()
				return fmt.Errorf("payment: read intent schema: %w", err)
			}
			existing[name] = true
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("payment: read intent schema: %w", err)
	}
	_ = rows.Close()
	for name, typ := range columns {
		if existing[name] {
			continue
		}
		if driver == "mysql" || driver == "postgres" {
			typ = map[string]string{
				"source_id": "VARCHAR(190) NOT NULL DEFAULT ''", "source_revision": "VARCHAR(64) NOT NULL DEFAULT ''",
				"payment_method_id": "VARCHAR(140) NOT NULL DEFAULT ''", "business_name": "VARCHAR(255) NOT NULL DEFAULT ''",
				"purpose": "VARCHAR(500) NOT NULL DEFAULT ''", "payment_link_id": "VARCHAR(26) NOT NULL DEFAULT ''",
				"payment_link_url": "TEXT", "payment_link_expires_at": "VARCHAR(40) NOT NULL DEFAULT ''",
				"destination_type": "VARCHAR(20) NOT NULL DEFAULT ''", "destination_number": "VARCHAR(32) NOT NULL DEFAULT ''",
				"account_reference": "VARCHAR(190) NOT NULL DEFAULT ''",
			}[name]
		}
		stmt := fmt.Sprintf("ALTER TABLE _kora_payment_intent ADD COLUMN %s %s", name, typ)
		if driver == "postgres" {
			stmt = fmt.Sprintf(`ALTER TABLE "_kora_payment_intent" ADD COLUMN %q %s`, name, typ)
		}
		if _, err := s.DB.ExecContext(ctx, stmt); err != nil && !strings.Contains(strings.ToLower(err.Error()), "already exists") && !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
			return fmt.Errorf("payment: add intent context column %s: %w", name, err)
		}
	}
	return nil
}

// Create inserts a new intent. A duplicate (site, key) or (site, provider,
// provider_request_id) violates a unique index and is returned as an error.
func (s *SQLStore) Create(ctx context.Context, site string, in Intent) error {
	if err := s.ensureContextColumns(ctx); err != nil {
		return err
	}
	_, err := s.DB.ExecContext(ctx, s.q(`INSERT INTO _kora_payment_intent
		(id, site, provider, state, amount, currency, contact, source_doctype,
		 source_id, source_revision, payment_method_id, business_name, purpose, payment_link_id,
		 payment_link_url, payment_link_expires_at,
		 destination_type, destination_number, account_reference,
		 idempotency_key, payload_hash, provider_request_id, provider_reference,
		 failure_reason, actor_user, consumed_by, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`),
		in.ID, site, in.Provider, string(in.State), in.Amount.String(), in.Currency,
		in.Contact, in.SourceDoctype, in.SourceID, in.SourceRevision, in.PaymentMethodID, in.BusinessName, in.Purpose, in.PaymentLinkID,
		nullable(in.PaymentLinkURL), paymentLinkExpiry(in.PaymentLinkExpiresAt),
		in.DestinationType, in.DestinationNumber, in.AccountReference, in.IdempotencyKey, in.PayloadHash,
		nullable(in.ProviderRequestID), nullable(in.ProviderReference),
		in.FailureReason, in.Actor, nullable(in.ConsumedBy),
		in.CreatedAt.UTC(), in.UpdatedAt.UTC())
	if err != nil {
		return fmt.Errorf("payment: insert intent: %w", err)
	}
	return nil
}

func (s *SQLStore) one(ctx context.Context, where string, args ...any) (Intent, error) {
	if err := s.ensureContextColumns(ctx); err != nil {
		return Intent{}, err
	}
	var (
		it                                                                Intent
		state                                                             string
		reqID, ref, reason                                                sql.NullString
		consumed                                                          sql.NullString
		sourceID, sourceRevision, methodID, businessName, purpose, linkID sql.NullString
		destinationType, destinationNumber, accountReference              sql.NullString
		linkURL, linkExpiry                                               sql.NullString
		created, updated                                                  db.Timestamp
	)
	err := s.DB.QueryRowContext(ctx, s.q("SELECT "+intentCols+" FROM _kora_payment_intent WHERE "+where), args...).
		Scan(&it.ID, &it.Provider, &state, &it.Amount, &it.Currency, &it.Contact,
			&it.SourceDoctype, &sourceID, &sourceRevision, &methodID, &businessName, &purpose, &linkID, &linkURL, &linkExpiry,
			&destinationType, &destinationNumber, &accountReference, &it.IdempotencyKey, &it.PayloadHash, &reqID, &ref,
			&reason, &it.Actor, &consumed, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return Intent{}, ErrNotFound
	}
	if err != nil {
		return Intent{}, fmt.Errorf("payment: load intent: %w", err)
	}
	it.State, it.ProviderRequestID, it.ProviderReference = State(state), reqID.String, ref.String
	it.SourceID, it.SourceRevision, it.PaymentMethodID, it.BusinessName, it.Purpose, it.PaymentLinkID = sourceID.String, sourceRevision.String, methodID.String, businessName.String, purpose.String, linkID.String
	it.PaymentLinkURL = linkURL.String
	if linkExpiry.Valid && linkExpiry.String != "" {
		it.PaymentLinkExpiresAt, _ = time.Parse(time.RFC3339Nano, linkExpiry.String)
	}
	it.DestinationType, it.DestinationNumber, it.AccountReference = destinationType.String, destinationNumber.String, accountReference.String
	it.FailureReason, it.ConsumedBy = reason.String, consumed.String
	it.CreatedAt, it.UpdatedAt = created.Time.UTC(), updated.Time.UTC()
	return it, nil
}

func (s *SQLStore) Get(ctx context.Context, site, id string) (Intent, error) {
	return s.one(ctx, "site = ? AND id = ?", site, id)
}

func (s *SQLStore) GetByKey(ctx context.Context, site, key string) (Intent, error) {
	return s.one(ctx, "site = ? AND idempotency_key = ?", site, key)
}

func (s *SQLStore) GetByProviderRequest(ctx context.Context, site, provider, reqID string) (Intent, error) {
	return s.one(ctx, "site = ? AND provider = ? AND provider_request_id = ?", site, provider, reqID)
}

// Transition moves a still-pending intent to o.State; it reports false when the
// row was already terminal (or missing), so concurrent confirms apply once.
func (s *SQLStore) Transition(ctx context.Context, site, id string, o Outcome) (bool, error) {
	if err := s.ensureContextColumns(ctx); err != nil {
		return false, err
	}
	res, err := s.DB.ExecContext(ctx, s.q(`UPDATE _kora_payment_intent
		SET state = ?, provider_request_id = ?, provider_reference = ?, failure_reason = ?, updated_at = ?
		WHERE site = ? AND id = ? AND state IN (?, ?, ?, ?)`),
		string(o.State), nullable(o.ProviderRequestID), nullable(o.ProviderReference), o.FailureReason,
		time.Now().UTC(), site, id, string(StateCreated), string(StateSubmitting), string(StatePending), string(StateUnknown))
	if err != nil {
		return false, fmt.Errorf("payment: transition intent: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("payment: transition rows: %w", err)
	}
	return n == 1, nil
}

func paymentLinkExpiry(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// SavePaymentLink stores the opaque URL against its deferred intent after the
// service call succeeds. It never changes the intent state.
func (s *SQLStore) SavePaymentLink(ctx context.Context, site, id, url string, expiresAt time.Time) error {
	if err := s.ensureContextColumns(ctx); err != nil {
		return err
	}
	res, err := s.DB.ExecContext(ctx, s.q(`UPDATE _kora_payment_intent
		SET payment_link_url = ?, payment_link_expires_at = ?, updated_at = ?
		WHERE site = ? AND id = ?`), url, paymentLinkExpiry(expiresAt), time.Now().UTC(), site, id)
	if err != nil {
		return fmt.Errorf("payment: save payment link: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("payment: save payment link rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}
