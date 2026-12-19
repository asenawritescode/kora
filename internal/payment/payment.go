// Package payment models payment intents, providers and the request/confirm
// service. Persistence and transport live elsewhere; Service works over Store.
package payment

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/shopspring/decimal"

	"github.com/asenawritescode/kora/contract"
)

// State is the lifecycle state of an Intent. Provider submission can remain
// uncertain until a callback or reconciliation confirms its outcome.
type State string

const (
	StateCreated    State = "created"
	StateSubmitting State = "submitting"
	StatePending    State = "pending"
	StateUnknown    State = "unknown"
	StateConfirmed  State = "confirmed"
	StateFailed     State = "failed"
	StateCancelled  State = "cancelled"
	StateExpired    State = "expired"
)

// Intent is a request to collect a payment.
type Intent struct {
	ID                   string
	Provider             string
	State                State
	Amount               decimal.Decimal
	Currency             string
	Contact              string
	SourceDoctype        string
	SourceID             string
	SourceRevision       string
	PaymentMethodID      string
	BusinessName         string
	Purpose              string
	PaymentLinkID        string
	PaymentLinkURL       string
	PaymentLinkExpiresAt time.Time
	DestinationType      string
	DestinationNumber    string
	AccountReference     string
	IdempotencyKey       string
	PayloadHash          string
	ProviderRequestID    string
	ProviderReference    string
	FailureReason        string
	Actor                string
	ConsumedBy           string
	CreatedAt            time.Time
	UpdatedAt            time.Time

	// Account and Reference are request-time inputs for providers that record
	// a payment received elsewhere (the manual provider). They are not stored
	// as columns; such a provider encodes what must outlive the request into
	// ProviderRequestID and ProviderReference.
	Account   string
	Reference string
}

// RequestInput is the caller payload for Service.Request.
type RequestInput struct {
	Provider          string
	Amount            decimal.Decimal
	Currency          string
	Contact           string
	SourceDoctype     string
	SourceID          string
	SourceRevision    string
	PaymentMethodID   string
	BusinessName      string
	Purpose           string
	PaymentLinkID     string
	DestinationType   string
	DestinationNumber string
	AccountReference  string
	IdempotencyKey    string
	// Account names the receiving account and Reference the payer's
	// confirmation code, for providers that record rather than collect.
	Account   string
	Reference string
}

// Confirmation is an asynchronous provider result.
type Confirmation struct {
	Provider          string
	IntentID          string
	ProviderRequestID string
	Success           bool
	State             State
	ProviderReference string
	FailureReason     string
}

// ConfirmResult reports how a Confirmation was handled.
type ConfirmResult string

const (
	ConfirmApplied   ConfirmResult = "applied"
	ConfirmDuplicate ConfirmResult = "duplicate"
	ConfirmConflict  ConfirmResult = "conflict"
)

// Outcome is a provider's immediate answer to a request.
type Outcome struct {
	State             State
	ProviderRequestID string
	ProviderReference string
	FailureReason     string
}

// LinkOutcome is the durable public URL returned for a deferred collection.
type LinkOutcome struct {
	URL       string
	ExpiresAt time.Time
}

// Provider initiates payments with an external or local system.
type Provider interface {
	Name() string
	Request(ctx context.Context, in Intent) (Outcome, error)
}

// ImmediateProvider is implemented by a provider whose Request settles the intent at once.
type ImmediateProvider interface{ ConfirmsOnRequest() bool }

// IdempotentRequester can safely replay Request using the same persisted
// Intent ID. It is used only by providers that enforce downstream idempotency.
type IdempotentRequester interface {
	IdempotentRequest() bool
}

// Reconciler reads an already-created provider request without starting a new
// collection attempt.
type Reconciler interface {
	Reconcile(ctx context.Context, in Intent) (Outcome, error)
}

// LinkCreator creates a public payment link without starting an STK prompt.
// LinkID is the same stable Kora intent ID used for callback/status mapping.
type LinkCreator interface {
	CreateLink(ctx context.Context, in Intent) (LinkOutcome, error)
}

// ErrInvalidCallbackToken reports a callback with a wrong or missing token.
var ErrInvalidCallbackToken = errors.New("payment: invalid callback token")

// CallbackProvider is implemented by providers that deliver asynchronous
// results to the payments webhook route.
type CallbackProvider interface {
	ParseCallback(ctx context.Context, site, token string, body []byte) (Confirmation, error)
}

// Registry holds providers by name.
type Registry struct {
	mu sync.RWMutex
	m  map[string]Provider
}

// NewRegistry returns a registry with the cash provider registered.
func NewRegistry() *Registry {
	r := &Registry{m: map[string]Provider{}}
	_ = r.Register(Cash{})
	return r
}

// Register adds p; a duplicate name is an error.
func (r *Registry) Register(p Provider) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.m[p.Name()]; ok {
		return fmt.Errorf("payment: provider %q already registered", p.Name())
	}
	r.m[p.Name()] = p
	return nil
}

// Get returns the named provider.
func (r *Registry) Get(name string) (Provider, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.m[name]
	return p, ok
}

// Cash confirms immediately; it is the default provider.
type Cash struct{}

// ConfirmsOnRequest reports that cash is confirmed when it is recorded at the till.
func (Cash) ConfirmsOnRequest() bool { return true }

func (Cash) Name() string { return "cash" }

func (Cash) Request(_ context.Context, in Intent) (Outcome, error) {
	return Outcome{State: StateConfirmed, ProviderReference: in.ID}, nil
}

// ErrNotFound is returned by Store when no intent matches.
var ErrNotFound = errors.New("payment: intent not found")

// Store persists intents. Transition must never overwrite a terminal intent
// and reports whether it changed a nonterminal state.
type Store interface {
	Create(ctx context.Context, site string, in Intent) error
	Get(ctx context.Context, site, id string) (Intent, error)
	GetByKey(ctx context.Context, site, key string) (Intent, error)
	GetByProviderRequest(ctx context.Context, site, provider, reqID string) (Intent, error)
	Transition(ctx context.Context, site, id string, o Outcome) (bool, error)
	SavePaymentLink(ctx context.Context, site, id, url string, expiresAt time.Time) error
}

// Service coordinates providers and the store.
type Service struct {
	Store     Store
	Providers *Registry
	Now       func() time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func payloadHash(in RequestInput) string {
	payload := fmt.Sprintf("%s|%s|%s|%s|%s",
		in.Provider, in.Amount.String(), in.Currency, in.Contact, in.SourceDoctype)
	if in.Account != "" || in.Reference != "" {
		// Appended only when set, so keys stored before these fields existed
		// keep hashing, and replaying, as before.
		payload += "|" + in.Account + "|" + in.Reference
	}
	// Keep the historical hash stable for existing requests. Once caller
	// context is supplied, include the complete immutable payment snapshot.
	// Hash caller-selected identity/context, but not tenant settings resolved by
	// the Engine (business name and receiving destination). Those settings are
	// snapshotted on the first intent; a retry with the same key must return that
	// original snapshot even if an administrator edits the account meanwhile.
	if in.SourceID != "" || in.SourceRevision != "" || in.PaymentMethodID != "" || in.Purpose != "" || in.PaymentLinkID != "" {
		payload += fmt.Sprintf("|ctx|%s|%s|%s|%s|%s", in.SourceID, in.SourceRevision, in.PaymentMethodID, in.Purpose, in.PaymentLinkID)
	}
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

// Request creates an intent, idempotent on (site, key).
func (s *Service) Request(ctx context.Context, site, actor string, in RequestInput) (Intent, error) {
	if in.IdempotencyKey == "" {
		return Intent{}, contract.NewError(contract.CodeValidationFailed, "idempotency key required")
	}
	if !in.Amount.IsPositive() {
		return Intent{}, contract.NewError(contract.CodeValidationFailed, "amount must be positive")
	}
	p, ok := s.Providers.Get(in.Provider)
	if !ok {
		return Intent{}, contract.NewError(contract.CodeValidationFailed, "unknown payment provider")
	}
	hash := payloadHash(in)
	if prev, err := s.Store.GetByKey(ctx, site, in.IdempotencyKey); err == nil {
		if prev.PayloadHash != hash {
			return Intent{}, contract.NewError(contract.CodeConflict, "idempotency key reused with a different payload")
		}
		// Recover a request interrupted between persisting its intent and
		// persisting the provider response. Remote providers replay the same
		// intent ID; unknown outcomes are queried, never blindly resubmitted.
		if prev.State == StateSubmitting || prev.State == StateUnknown {
			var out Outcome
			var recoverErr error
			if prev.State == StateUnknown {
				if reconciler, ok := p.(Reconciler); ok {
					out, recoverErr = reconciler.Reconcile(ctx, prev)
				} else {
					return prev, nil
				}
			} else if idem, ok := p.(IdempotentRequester); ok && idem.IdempotentRequest() {
				out, recoverErr = p.Request(ctx, prev)
			} else {
				return prev, nil
			}
			if recoverErr != nil {
				return prev, nil
			}
			if out.State == "" {
				out.State = StatePending
			}
			_, transErr := s.Store.Transition(ctx, site, prev.ID, out)
			if transErr != nil {
				return Intent{}, transErr
			}
			return s.Store.Get(ctx, site, prev.ID)
		}
		return prev, nil
	} else if !errors.Is(err, ErrNotFound) {
		return Intent{}, err
	}
	now := s.now()
	it := Intent{
		ID: ulid.Make().String(), Provider: in.Provider, State: StateSubmitting,
		Amount: in.Amount, Currency: in.Currency, Contact: in.Contact,
		SourceDoctype: in.SourceDoctype, SourceID: in.SourceID, SourceRevision: in.SourceRevision,
		PaymentMethodID: in.PaymentMethodID, BusinessName: in.BusinessName, Purpose: in.Purpose, PaymentLinkID: in.PaymentLinkID,
		DestinationType: in.DestinationType, DestinationNumber: in.DestinationNumber, AccountReference: in.AccountReference,
		IdempotencyKey: in.IdempotencyKey,
		PayloadHash:    hash, Actor: actor, CreatedAt: now, UpdatedAt: now,
		Account: in.Account, Reference: in.Reference,
	}
	// Persist the intent and its immutable ID before any provider side effect.
	// Replaying a request after a process crash must not create a second charge.
	if err := s.Store.Create(ctx, site, it); err != nil {
		if prev, getErr := s.Store.GetByKey(ctx, site, in.IdempotencyKey); getErr == nil {
			if prev.PayloadHash != hash {
				return Intent{}, contract.NewError(contract.CodeConflict, "idempotency key reused with a different payload")
			}
			return prev, nil
		}
		return Intent{}, err
	}
	out, err := p.Request(ctx, it)
	var refused *contract.Error
	if errors.As(err, &refused) && refused.Type == contract.CodeValidationFailed {
		// A definite pre-submission refusal is recorded to preserve the key's
		// payload binding and prevent a retry with different details.
		_, _ = s.Store.Transition(ctx, site, it.ID, Outcome{State: StateFailed, FailureReason: refused.Message})
		return Intent{}, err
	}
	if err != nil {
		out = Outcome{State: StateFailed, FailureReason: err.Error()}
	}
	if out.State == "" {
		out.State = StatePending
	}
	it.State, it.ProviderRequestID = out.State, out.ProviderRequestID
	it.ProviderReference, it.FailureReason = out.ProviderReference, out.FailureReason
	if it.ProviderRequestID != "" && s.requestSeen(ctx, site, it) {
		_, _ = s.Store.Transition(ctx, site, it.ID, Outcome{State: StateFailed, FailureReason: "provider request ID is already linked to another intent"})
		return Intent{}, errDuplicateReference
	}
	if _, err := s.Store.Transition(ctx, site, it.ID, out); err != nil {
		return Intent{}, err
	}
	return s.Store.Get(ctx, site, it.ID)
}

// CreateLink persists a deferred payment intent before calling the remote
// service. The intent ID is also the service link ID, making same-key retries
// return the same one-use link and allowing its first prompt to settle this
// exact intent.
func (s *Service) CreateLink(ctx context.Context, site, actor string, in RequestInput) (Intent, error) {
	if in.IdempotencyKey == "" {
		return Intent{}, contract.NewError(contract.CodeValidationFailed, "idempotency key required")
	}
	if !in.Amount.IsPositive() {
		return Intent{}, contract.NewError(contract.CodeValidationFailed, "amount must be positive")
	}
	p, ok := s.Providers.Get(in.Provider)
	if !ok {
		return Intent{}, contract.NewError(contract.CodeValidationFailed, "unknown payment provider")
	}
	creator, ok := p.(LinkCreator)
	if !ok {
		return Intent{}, contract.NewError(contract.CodeValidationFailed, "payment links are unavailable for this provider")
	}
	hashInput := in
	hashInput.PaymentLinkID = "deferred-link"
	hash := payloadHash(hashInput)
	it, err := s.Store.GetByKey(ctx, site, in.IdempotencyKey)
	if err == nil {
		if it.PayloadHash != hash {
			return Intent{}, contract.NewError(contract.CodeConflict, "idempotency key reused with a different payment link")
		}
		if it.PaymentLinkURL != "" || it.State != StateCreated {
			return it, nil
		}
	} else if !errors.Is(err, ErrNotFound) {
		return Intent{}, err
	} else {
		now := s.now()
		it = Intent{
			ID: ulid.Make().String(), Provider: in.Provider, State: StateCreated,
			PaymentLinkExpiresAt: now.Add(24 * time.Hour),
			Amount:               in.Amount, Currency: in.Currency, Contact: in.Contact,
			SourceDoctype: in.SourceDoctype, SourceID: in.SourceID, SourceRevision: in.SourceRevision,
			PaymentMethodID: in.PaymentMethodID, BusinessName: in.BusinessName, Purpose: in.Purpose,
			PaymentLinkID: "", DestinationType: in.DestinationType, DestinationNumber: in.DestinationNumber,
			AccountReference: in.AccountReference, IdempotencyKey: in.IdempotencyKey, PayloadHash: hash,
			Actor: actor, CreatedAt: now, UpdatedAt: now,
			Account: in.Account, Reference: in.Reference,
		}
		it.PaymentLinkID = it.ID
		if err := s.Store.Create(ctx, site, it); err != nil {
			if existing, getErr := s.Store.GetByKey(ctx, site, in.IdempotencyKey); getErr == nil {
				if existing.PayloadHash != hash {
					return Intent{}, contract.NewError(contract.CodeConflict, "idempotency key reused with a different payment link")
				}
				it = existing
			} else {
				return Intent{}, err
			}
		}
	}
	link, err := creator.CreateLink(ctx, it)
	if err != nil {
		return it, err
	}
	if strings.TrimSpace(link.URL) == "" {
		return it, contract.NewError(contract.CodeDependencyUnavailable, "payment service did not return a payment link")
	}
	if err := s.Store.SavePaymentLink(ctx, site, it.ID, link.URL, link.ExpiresAt); err != nil {
		return Intent{}, err
	}
	return s.Store.Get(ctx, site, it.ID)
}

var errDuplicateReference = contract.NewError(contract.CodeValidationFailed, "this payment reference was already recorded")

// requestSeen reports whether another intent already holds the provider
// request id of it.
func (s *Service) requestSeen(ctx context.Context, site string, it Intent) bool {
	prev, err := s.Store.GetByProviderRequest(ctx, site, it.Provider, it.ProviderRequestID)
	return err == nil && prev.ID != it.ID
}

// Confirm applies an asynchronous provider result exactly once.
func (s *Service) Confirm(ctx context.Context, site string, c Confirmation) (Intent, ConfirmResult, error) {
	var it Intent
	var err error
	if c.IntentID != "" {
		it, err = s.Store.Get(ctx, site, c.IntentID)
		if err == nil && it.Provider != c.Provider {
			return Intent{}, "", ErrNotFound
		}
	} else {
		it, err = s.Store.GetByProviderRequest(ctx, site, c.Provider, c.ProviderRequestID)
	}
	if err != nil {
		return Intent{}, "", err
	}
	want := c.State
	if want == "" {
		want = StateFailed
		if c.Success {
			want = StateConfirmed
		}
	}
	if it.State != StateCreated && it.State != StatePending && it.State != StateUnknown && it.State != StateSubmitting {
		if it.State == want {
			return it, ConfirmDuplicate, nil
		}
		return it, ConfirmConflict, nil
	}
	providerRequestID := c.ProviderRequestID
	if providerRequestID == "" {
		providerRequestID = it.ProviderRequestID
	}
	o := Outcome{State: want, ProviderRequestID: providerRequestID,
		ProviderReference: c.ProviderReference, FailureReason: c.FailureReason}
	ok, err := s.Store.Transition(ctx, site, it.ID, o)
	if err != nil {
		return Intent{}, "", err
	}
	cur, err := s.Store.Get(ctx, site, it.ID)
	if err != nil {
		return Intent{}, "", err
	}
	switch {
	case ok:
		return cur, ConfirmApplied, nil
	case cur.State == want:
		return cur, ConfirmDuplicate, nil
	}
	return cur, ConfirmConflict, nil
}

// Get returns one intent.
func (s *Service) Get(ctx context.Context, site, id string) (Intent, error) {
	it, err := s.Store.Get(ctx, site, id)
	if errors.Is(err, ErrNotFound) {
		return Intent{}, contract.NewError(contract.CodeNotFound, "payment not found")
	}
	return it, err
}

// Reconcile refreshes a nonterminal intent only when its provider offers a
// read-only reconciliation API. It never submits a new collection attempt.
func (s *Service) Reconcile(ctx context.Context, site string, it Intent) (Intent, error) {
	p, ok := s.Providers.Get(it.Provider)
	if !ok {
		return it, nil
	}
	reconciler, ok := p.(Reconciler)
	if !ok || (it.State != StateSubmitting && it.State != StatePending && it.State != StateUnknown) {
		return it, nil
	}
	out, err := reconciler.Reconcile(ctx, it)
	if err != nil {
		return it, err
	}
	if out.State == "" {
		return it, nil
	}
	if out.State == it.State && (out.ProviderRequestID == "" || out.ProviderRequestID == it.ProviderRequestID) && (out.ProviderReference == "" || out.ProviderReference == it.ProviderReference) && out.FailureReason == it.FailureReason {
		return it, nil
	}
	if _, err := s.Store.Transition(ctx, site, it.ID, out); err != nil {
		return Intent{}, err
	}
	return s.Store.Get(ctx, site, it.ID)
}
