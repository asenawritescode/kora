// Package remote adapts Kora payment intents to the shared provider service.
package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/payment"
)

// Provider calls the Cloud-authenticated integration service. Name is the
// provider label Kora exposes (for example "daraja" or "cashfin").
type Provider struct {
	ProviderName   string
	BaseURL        string
	Token          string
	CloudTokenURL  string
	CloudToken     string
	TenantID       string
	UserIDResolver func(context.Context, string) (string, error)
	Client         *http.Client
}

func (p *Provider) Name() string { return p.ProviderName }

type request struct {
	IntentID      string `json:"intent_id"`
	Provider      string `json:"provider"`
	BusinessName  string `json:"business_name"`
	Source        source `json:"source"`
	PaymentMethod method `json:"payment_method"`
	Amount        string `json:"amount"`
	Currency      string `json:"currency"`
	Contact       string `json:"contact"`
	Purpose       string `json:"purpose"`
	PaymentLinkID string `json:"payment_link_id,omitempty"`
}

type linkRequest struct {
	LinkID          string `json:"link_id"`
	BusinessName    string `json:"business_name"`
	Source          source `json:"source"`
	PaymentMethodID string `json:"payment_method_id"`
	PaymentMethod   method `json:"payment_method"`
	Amount          string `json:"amount"`
	Currency        string `json:"currency"`
	Purpose         string `json:"purpose"`
	ShowAmount      bool   `json:"show_amount"`
	ExpiresAt       string `json:"expires_at"`
}

type source struct {
	Doctype  string `json:"doctype"`
	ID       string `json:"id"`
	Revision string `json:"revision,omitempty"`
}

type method struct {
	ID                     string `json:"id"`
	Label                  string `json:"label,omitempty"`
	Provider               string `json:"provider,omitempty"`
	DestinationType        string `json:"destination_type"`
	DestinationNumber      string `json:"destination_number"`
	AccountReference       string `json:"account_reference,omitempty"`
	AccountReferencePolicy string `json:"account_reference_policy,omitempty"`
	Currency               string `json:"currency"`
}

type response struct {
	IntentID          string `json:"intent_id"`
	Provider          string `json:"provider"`
	State             string `json:"state"`
	ProviderRequestID string `json:"provider_request_id"`
	ProviderReference string `json:"provider_reference"`
	FailureReason     string `json:"failure_reason"`
	ErrorMessage      string `json:"error_message"`
}

// IdempotentRequest identifies providers whose request API safely accepts a
// replay using the same intent ID as Idempotency-Key.
func (p *Provider) IdempotentRequest() bool { return true }

// Request starts or replays collection. Transport loss and server errors are
// ambiguous because the service may have submitted the provider request.
func (p *Provider) Request(ctx context.Context, in payment.Intent) (payment.Outcome, error) {
	if err := p.validate(); err != nil {
		return payment.Outcome{}, err
	}
	accountReference := in.AccountReference
	if accountReference == "" {
		accountReference = in.SourceID
	}
	if accountReference == "" {
		accountReference = in.ID
	}
	body, err := json.Marshal(request{
		IntentID: in.ID, Provider: p.ProviderName, BusinessName: in.BusinessName,
		Source: source{Doctype: in.SourceDoctype, ID: in.SourceID, Revision: in.SourceRevision},
		PaymentMethod: method{ID: in.PaymentMethodID, Label: in.PaymentMethodID, Provider: p.ProviderName,
			DestinationType: in.DestinationType, DestinationNumber: in.DestinationNumber, AccountReference: accountReference,
			AccountReferencePolicy: "intent_reference", Currency: in.Currency},
		Amount: in.Amount.String(), Currency: in.Currency, Contact: in.Contact,
		Purpose: in.Purpose, PaymentLinkID: in.PaymentLinkID,
	})
	if err != nil {
		return payment.Outcome{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url("/v1/payment-intents"), bytes.NewReader(body))
	if err != nil {
		return payment.Outcome{}, err
	}
	token, err := p.authorizationToken(ctx, in.Actor)
	if err != nil {
		return payment.Outcome{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Kora-Tenant-ID", p.TenantID)
	req.Header.Set("Idempotency-Key", in.ID)
	req.Header.Set("Content-Type", "application/json")
	res, err := p.client().Do(req)
	if err != nil {
		return payment.Outcome{State: payment.StateUnknown, FailureReason: "payment service submission outcome is unknown"}, nil
	}
	defer res.Body.Close()
	return p.decode(res)
}

// Reconcile reads the service's durable result without submitting another
// provider request. It is used for an intent left submitting across a crash
// and for an unknown provider outcome.
func (p *Provider) Reconcile(ctx context.Context, in payment.Intent) (payment.Outcome, error) {
	if err := p.validate(); err != nil {
		return payment.Outcome{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.url("/v1/payment-intents/"+in.ID), nil)
	if err != nil {
		return payment.Outcome{}, err
	}
	token, err := p.authorizationToken(ctx, in.Actor)
	if err != nil {
		return payment.Outcome{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Kora-Tenant-ID", p.TenantID)
	res, err := p.client().Do(req)
	if err != nil {
		return payment.Outcome{State: payment.StateUnknown, FailureReason: "payment service status is temporarily unavailable"}, nil
	}
	defer res.Body.Close()
	return p.decode(res)
}

// CreateLink creates or replays the deferred one-use link under the same Kora
// intent ID. Replaying after a lost response is safe because the service
// requires link_id == Idempotency-Key and returns the original link.
func (p *Provider) CreateLink(ctx context.Context, in payment.Intent) (payment.LinkOutcome, error) {
	if err := p.validate(); err != nil {
		return payment.LinkOutcome{}, err
	}
	linkID := in.PaymentLinkID
	if linkID == "" {
		linkID = in.ID
	}
	accountReference := in.AccountReference
	if accountReference == "" {
		accountReference = in.SourceID
	}
	if accountReference == "" {
		accountReference = in.ID
	}
	body, err := json.Marshal(linkRequest{
		LinkID: linkID, BusinessName: in.BusinessName,
		Source:          source{Doctype: in.SourceDoctype, ID: in.SourceID, Revision: in.SourceRevision},
		PaymentMethodID: in.PaymentMethodID,
		PaymentMethod: method{ID: in.PaymentMethodID, Label: in.PaymentMethodID, Provider: p.ProviderName,
			DestinationType: in.DestinationType, DestinationNumber: in.DestinationNumber,
			AccountReference: accountReference, AccountReferencePolicy: "intent_reference", Currency: in.Currency},
		Amount: in.Amount.String(), Currency: in.Currency, Purpose: in.Purpose, ShowAmount: true,
		ExpiresAt: in.PaymentLinkExpiresAt.UTC().Format(time.RFC3339),
	})
	if err != nil {
		return payment.LinkOutcome{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url("/v1/payment-links"), bytes.NewReader(body))
	if err != nil {
		return payment.LinkOutcome{}, err
	}
	token, err := p.authorizationToken(ctx, in.Actor)
	if err != nil {
		return payment.LinkOutcome{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Kora-Tenant-ID", p.TenantID)
	req.Header.Set("Idempotency-Key", linkID)
	req.Header.Set("Content-Type", "application/json")
	res, err := p.client().Do(req)
	if err != nil {
		return payment.LinkOutcome{}, fmt.Errorf("payment service link request: %w", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return payment.LinkOutcome{}, fmt.Errorf("payment service link response: %w", err)
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		if res.StatusCode >= 500 {
			return payment.LinkOutcome{}, contract.NewError(contract.CodeDependencyUnavailable, "payment service could not create the link")
		}
		return payment.LinkOutcome{}, contract.NewError(contract.CodeValidationFailed, fmt.Sprintf("payment service rejected link request (HTTP %d)", res.StatusCode))
	}
	var result struct {
		LinkID     string `json:"link_id"`
		PaymentURL string `json:"payment_url"`
		ExpiresAt  string `json:"expires_at"`
		Data       struct {
			LinkID     string `json:"link_id"`
			PaymentURL string `json:"payment_url"`
			ExpiresAt  string `json:"expires_at"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return payment.LinkOutcome{}, fmt.Errorf("payment service returned an invalid link response: %w", err)
	}
	if result.Data.PaymentURL != "" {
		result.LinkID, result.PaymentURL, result.ExpiresAt = result.Data.LinkID, result.Data.PaymentURL, result.Data.ExpiresAt
	}
	if result.LinkID != "" && result.LinkID != linkID {
		return payment.LinkOutcome{}, errors.New("payment service returned a different link ID")
	}
	if strings.TrimSpace(result.PaymentURL) == "" {
		return payment.LinkOutcome{}, errors.New("payment service returned an empty link URL")
	}
	expiresAt := in.PaymentLinkExpiresAt
	if result.ExpiresAt != "" {
		if parsed, err := time.Parse(time.RFC3339, result.ExpiresAt); err == nil {
			expiresAt = parsed
		}
	}
	return payment.LinkOutcome{URL: result.PaymentURL, ExpiresAt: expiresAt}, nil
}

func (p *Provider) decode(res *http.Response) (payment.Outcome, error) {
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return payment.Outcome{State: payment.StateUnknown, FailureReason: "payment service response could not be read"}, nil
	}
	if res.StatusCode >= 500 {
		return payment.Outcome{State: payment.StateUnknown, FailureReason: "payment service outcome is unknown"}, nil
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return payment.Outcome{}, contract.NewError(contract.CodeValidationFailed, fmt.Sprintf("payment service rejected request (HTTP %d)", res.StatusCode))
	}
	var envelope struct {
		Data response `json:"data"`
		response
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return payment.Outcome{State: payment.StateUnknown, FailureReason: "payment service response was invalid"}, nil
	}
	r := envelope.Data
	if r.State == "" {
		r = envelope.response
	}
	if r.FailureReason == "" {
		r.FailureReason = r.ErrorMessage
	}
	state := payment.State(r.State)
	switch state {
	case "succeeded":
		state = payment.StateConfirmed
	case "failed":
		state = payment.StateFailed
	case "outcome_unknown":
		state = payment.StateUnknown
	}
	switch state {
	case payment.StateSubmitting, payment.StatePending, payment.StateUnknown, payment.StateConfirmed, payment.StateFailed, payment.StateCancelled, payment.StateExpired:
	default:
		return payment.Outcome{State: payment.StateUnknown, FailureReason: "payment service returned an unrecognized state"}, nil
	}
	return payment.Outcome{State: state, ProviderRequestID: r.ProviderRequestID, ProviderReference: r.ProviderReference, FailureReason: r.FailureReason}, nil
}

func (p *Provider) validate() error {
	if strings.TrimSpace(p.ProviderName) == "" || strings.TrimSpace(p.BaseURL) == "" || strings.TrimSpace(p.TenantID) == "" {
		return errors.New("payment service is not configured")
	}
	if strings.TrimSpace(p.CloudTokenURL) != "" {
		if strings.TrimSpace(p.CloudToken) == "" {
			return errors.New("Cloud payment token exchange is not configured")
		}
	} else if strings.TrimSpace(p.Token) == "" {
		return errors.New("payment service is not configured")
	}
	return nil
}

func (p *Provider) authorizationToken(ctx context.Context, userID string) (string, error) {
	if strings.TrimSpace(p.CloudTokenURL) == "" {
		return p.Token, nil
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return "", errors.New("payment request has no authenticated user")
	}
	if p.UserIDResolver != nil {
		resolved, err := p.UserIDResolver(ctx, userID)
		if err != nil {
			return "", fmt.Errorf("resolve Cloud payment subject: %w", err)
		}
		userID = strings.TrimSpace(resolved)
		if userID == "" {
			return "", errors.New("payment user has no Cloud identity")
		}
	}
	body, err := json.Marshal(map[string]string{"tenant_id": p.TenantID, "user_id": userID})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.CloudTokenURL, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+p.CloudToken)
	req.Header.Set("Content-Type", "application/json")
	res, err := p.client().Do(req)
	if err != nil {
		return "", fmt.Errorf("request Cloud payment token: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return "", fmt.Errorf("Cloud refused payment token request (HTTP %d)", res.StatusCode)
	}
	var result struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 16<<10)).Decode(&result); err != nil || result.AccessToken == "" || !strings.EqualFold(result.TokenType, "Bearer") {
		return "", errors.New("Cloud returned an invalid payment token")
	}
	return result.AccessToken, nil
}

func (p *Provider) url(path string) string { return strings.TrimRight(p.BaseURL, "/") + path }

func (p *Provider) client() *http.Client {
	if p.Client != nil {
		return p.Client
	}
	return &http.Client{Timeout: 20 * time.Second}
}

var _ payment.Provider = (*Provider)(nil)
