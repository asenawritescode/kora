package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/auth"
	kdb "github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/orm"
	"github.com/asenawritescode/kora/internal/payment"
	"github.com/asenawritescode/kora/internal/payment/manual"
	"github.com/asenawritescode/kora/internal/payment/mpesa"
	"github.com/asenawritescode/kora/internal/payment/remote"
	"github.com/asenawritescode/kora/internal/policy"
	"github.com/asenawritescode/kora/internal/secret"
)

// PaymentServiceFactory builds the payment service for one site database. The
// engine installs the production wiring; the default registers cash only.
var PaymentServiceFactory = func(database *sql.DB, dialect kdb.Dialect) *payment.Service {
	return &payment.Service{Store: &payment.SQLStore{DB: database, Dialect: dialect}, Providers: payment.NewRegistry()}
}

type paymentRequestBody struct {
	Provider        string `json:"provider"`
	Amount          string `json:"amount"`
	Currency        string `json:"currency"`
	Contact         string `json:"contact"`
	SourceDoctype   string `json:"source_doctype"`
	SourceID        string `json:"source_id"`
	SourceRevision  string `json:"source_revision"`
	PaymentMethodID string `json:"payment_method_id"`
	Purpose         string `json:"purpose"`
	PaymentLinkID   string `json:"payment_link_id"`
	// OperationRef names the published payment-guarded operation the intent is
	// for. A caller holding that operation's write grant may then create the
	// intent without create permission on the source DocType.
	OperationRef string `json:"operation_ref"`
	// PaymentAccount and Reference are for the manual provider: the account the
	// customer paid and the confirmation code they showed.
	PaymentAccount string `json:"payment_account"`
	Reference      string `json:"reference"`
}

type paymentLinkRequestBody struct {
	Provider        string `json:"provider"`
	Amount          string `json:"amount"`
	Currency        string `json:"currency"`
	SourceDoctype   string `json:"source_doctype"`
	SourceID        string `json:"source_id"`
	SourceRevision  string `json:"source_revision"`
	PaymentMethodID string `json:"payment_method_id"`
	Purpose         string `json:"purpose"`
	OperationRef    string `json:"operation_ref"`
}

func paymentView(it payment.Intent) map[string]any {
	account := ""
	if it.Provider == manual.Name {
		account, _, _ = manual.Split(it.ProviderRequestID)
	}
	return map[string]any{
		"payment_account": account, "verification": manual.Verification(it.Provider),
		"id": it.ID, "provider": it.Provider, "state": it.State, "amount": it.Amount.String(),
		"currency": it.Currency, "contact": it.Contact, "source_doctype": it.SourceDoctype,
		"source_id": it.SourceID, "source_revision": it.SourceRevision,
		"payment_method_id": it.PaymentMethodID, "business_name": it.BusinessName,
		"purpose": it.Purpose, "payment_link_id": it.PaymentLinkID,
		"payment_url": it.PaymentLinkURL, "payment_link_expires_at": it.PaymentLinkExpiresAt,
		"provider_request_id": it.ProviderRequestID, "provider_reference": it.ProviderReference,
		"failure_reason": it.FailureReason, "created_at": it.CreatedAt, "updated_at": it.UpdatedAt,
	}
}

func (h *Handler) paymentService(c *gin.Context) *payment.Service {
	database, _ := c.Get("site_db")
	sqlDB, _ := database.(*sql.DB)
	if sqlDB == nil {
		return nil
	}
	svc := PaymentServiceFactory(sqlDB, h.siteDialect(c))
	if _, ok := svc.Providers.Get("mpesa"); !ok {
		mp := mpesa.New(mpesa.Config{Site: c.GetString("site_name"), Secrets: secret.NewStore(sqlDB, h.siteDialect(c)),
			CallbackBase: requestBaseURL(c.Request)})
		if mp.Enabled() {
			_ = svc.Providers.Register(mp)
		}
	}
	if _, ok := svc.Providers.Get(manual.Name); !ok {
		// Recording against configured accounts exists only where the tenant
		// defines the Payment Account DocType.
		if reg := h.siteRegistry(c); reg != nil {
			if dt := reg.Get("Payment Account"); dt != nil {
				_ = svc.Providers.Register(manual.Provider{Accounts: paymentAccounts{tx: h.siteTx(c), dt: dt}})
			}
		}
	}
	// The service URL is deployment-level configuration shared by every tenant.
	// Cloud-backed calls exchange the authenticated actor for a short-lived
	// bearer token; the tenant ID is also sent as a consistency check.
	registerSharedPaymentProviders(svc, sharedPaymentServiceURL(), sharedPaymentServiceToken(), c.GetString("site_id"), cloudPaymentTokenURL(), os.Getenv("KORA_ENGINE_CLOUD_PAYMENT_TOKEN"),
		cloudPaymentSubjectResolver(sqlDB, h.siteDialect(c), c.GetString("site_name"), os.Getenv("KORA_CLOUD_OIDC_ISSUER")))
	return svc
}

func sharedPaymentServiceURL() string {
	return strings.TrimSpace(os.Getenv("KORA_PAYMENT_SERVICE_URL"))
}

func sharedPaymentServiceToken() string {
	return strings.TrimSpace(os.Getenv("KORA_PAYMENT_SERVICE_TOKEN"))
}

func cloudPaymentTokenURL() string {
	return strings.TrimSpace(os.Getenv("KORA_ENGINE_CLOUD_PAYMENT_TOKEN_URL"))
}

func registerSharedPaymentProviders(svc *payment.Service, serviceURL, serviceToken, tenantID, cloudTokenURL, cloudToken string,
	userIDResolver func(context.Context, string) (string, error)) {
	serviceURL = strings.TrimSpace(serviceURL)
	serviceToken = strings.TrimSpace(serviceToken)
	tenantID = strings.TrimSpace(tenantID)
	cloudTokenURL, cloudToken = strings.TrimSpace(cloudTokenURL), strings.TrimSpace(cloudToken)
	if svc == nil || serviceURL == "" || tenantID == "" ||
		(cloudTokenURL != "" && cloudToken == "") ||
		(cloudTokenURL == "" && serviceToken == "") {
		return
	}
	for _, name := range []string{"daraja", "cashfin"} {
		if _, exists := svc.Providers.Get(name); !exists {
			_ = svc.Providers.Register(&remote.Provider{ProviderName: name, BaseURL: serviceURL, Token: serviceToken,
				CloudTokenURL: cloudTokenURL, CloudToken: cloudToken, TenantID: tenantID, UserIDResolver: userIDResolver})
		}
	}
}

func cloudPaymentSubjectResolver(database *sql.DB, dialect kdb.QueryDialect, site, issuer string) func(context.Context, string) (string, error) {
	return func(ctx context.Context, actor string) (string, error) {
		if database == nil || strings.TrimSpace(issuer) == "" {
			return actor, nil
		}
		subject, err := (auth.SQLIdentityLinks{DB: database, Dialect: dialect}).SubjectFor(ctx, site, actor, strings.TrimRight(strings.TrimSpace(issuer), "/"))
		if errors.Is(err, auth.ErrLinkNotFound) {
			// Cloud-provisioned Engine users use their immutable Cloud subject as
			// the Engine username, so no separate identity-link row is required.
			return actor, nil
		}
		return subject, err
	}
}

// paymentAccounts reads Payment Account documents for the manual provider.
type paymentAccounts struct {
	tx *orm.TxManager
	dt *doctype.DocType
}

type receivingMethod struct {
	ID, Label, DestinationType, DestinationNumber, AccountReference, Currency string
}

// receivingMethod loads the destination from Engine-owned Payment Account
// configuration; the browser sends only the account ID, never a number.
func (h *Handler) receivingMethod(c *gin.Context, id string) (receivingMethod, error) {
	reg := h.siteRegistry(c)
	if reg == nil || reg.Get("Payment Account") == nil {
		return receivingMethod{}, errors.New("payment accounts are not configured")
	}
	doc, err := h.siteTx(c).GetDoc(reg.Get("Payment Account"), id, "")
	if err != nil {
		return receivingMethod{}, err
	}
	if !flagSet(doc.Get("enabled")) {
		return receivingMethod{}, errors.New("payment method is disabled")
	}
	kind := strings.ToLower(strings.TrimSpace(doc.GetString("account_type")))
	switch kind {
	case "till":
		kind = "till"
	case "paybill", "pay bill":
		kind = "paybill"
	default:
		return receivingMethod{}, errors.New("payment method must be a Till or PayBill")
	}
	number := strings.TrimSpace(doc.GetString("number"))
	if number == "" {
		return receivingMethod{}, errors.New("payment method destination is empty")
	}
	currency := strings.TrimSpace(doc.GetString("currency"))
	if currency == "" {
		currency = "KES"
	}
	return receivingMethod{ID: id, Label: id, DestinationType: kind, DestinationNumber: number,
		AccountReference: strings.TrimSpace(doc.GetString("account_reference")), Currency: currency}, nil
}

func (p paymentAccounts) Account(_ context.Context, name string) (manual.Account, bool, error) {
	doc, err := p.tx.GetDoc(p.dt, name, "")
	if errors.Is(err, orm.ErrNotFound) {
		return manual.Account{}, false, nil
	}
	if err != nil {
		return manual.Account{}, false, err
	}
	return manual.Account{Enabled: flagSet(doc.Get("enabled")), Currency: doc.GetString("currency")}, true, nil
}

// flagSet reads a Check column as the drivers return it: a bool, a number or
// the text "1"/"true".
func flagSet(v any) bool {
	switch n := v.(type) {
	case bool:
		return n
	case int:
		return n != 0
	case int64:
		return n != 0
	case float64:
		return n != 0
	case []byte:
		return flagSet(string(n))
	case string:
		switch strings.ToLower(strings.TrimSpace(n)) {
		case "1", "true", "t", "yes":
			return true
		}
	}
	return false
}

func paymentError(c *gin.Context, err error) {
	var ce *contract.Error
	if !errors.As(err, &ce) {
		internalError(c, "payment failed", err)
		return
	}
	switch ce.Type {
	case contract.CodeValidationFailed:
		badRequestError(c, "payment.invalid", ce.Message, nil)
	case contract.CodeConflict:
		conflictError(c, "payment.idempotency_conflict", ce.Message, nil)
	case contract.CodeNotFound:
		notFoundError(c, "payment.not_found", ce.Message, nil)
	default:
		internalError(c, "payment failed", err)
	}
}

// holdsPaymentOperationGrant reports whether the caller holds the write grant
// of any published operation whose payment binding is for sourceDoctype.
func (h *Handler) holdsPaymentOperationGrant(c *gin.Context, execution policy.Execution, sourceDoctype string) bool {
	services := h.runtimeService(c, c.GetString("site_name"))
	if services.LoadModuleSnapshot == nil {
		return false
	}
	snapshot, err := services.LoadModuleSnapshot()
	if err != nil {
		return false
	}
	scope := businessScopeFromRequest(c, execution)
	for _, module := range snapshot.Modules {
		for _, published := range module.PublishedOperations {
			if published.Payment == nil || published.Payment.SourceDoctype != sourceDoctype {
				continue
			}
			if _, err := authorizePublishedOperation(execution, h.siteRegistry(c), module.ID, published, scope); err == nil {
				return true
			}
		}
	}
	return false
}

// denyPaymentIntent authorizes creating an intent for sourceDoctype and writes
// any refusal. Callers with create permission on the source DocType keep that
// path. Otherwise the intent must name a published operation whose payment
// binding is for the same source DocType, and the caller must hold that
// operation's write grant.
func (h *Handler) denyPaymentIntent(c *gin.Context, sourceDoctype, operationRef string) bool {
	_, denial := permScope(c, h.siteRegistry(c), sourceDoctype, "create")
	execution, valid := requestExecution(c)
	if operationRef == "" || !valid {
		return writePermDenial(c, denial)
	}
	_, op, found := publishedOperationByRef(h.runtimeService(c, c.GetString("site_name")), operationRef)
	switch {
	case !found:
		notFoundError(c, "payment.operation_not_found", "Published operation not found", nil)
		return true
	case op.published.Payment == nil:
		badRequestError(c, "payment.operation_not_payment_guarded", "The operation has no payment binding", nil)
		return true
	case op.published.Payment.SourceDoctype != sourceDoctype:
		badRequestError(c, "payment.operation_source_mismatch", "The operation's payment binding is for a different source_doctype", nil)
		return true
	case denial == nil:
		return false
	}
	scope := businessScopeFromRequest(c, execution)
	if contract.ValidateResourceBusinessScope(scope, op.published.ScopePolicy) != nil {
		writeError(c, http.StatusForbidden, "permission.denied", "Published operation scope is not permitted", nil)
		return true
	}
	if _, err := authorizePublishedOperation(execution, h.siteRegistry(c), op.owner, op.published, scope); err != nil {
		writeError(c, http.StatusForbidden, "permission.denied", "Published operation access is not granted", nil)
		return true
	}
	return false
}

// denyPaymentRead authorizes reading an intent: create permission on its source
// DocType, or the write grant of any published operation bound to it.
func (h *Handler) denyPaymentRead(c *gin.Context, sourceDoctype string) bool {
	_, denial := permScope(c, h.siteRegistry(c), sourceDoctype, "create")
	if denial == nil {
		return false
	}
	if execution, valid := requestExecution(c); valid && h.holdsPaymentOperationGrant(c, execution, sourceDoctype) {
		return false
	}
	return writePermDenial(c, denial)
}

func writePermDenial(c *gin.Context, denial *permDenial) bool {
	if denial == nil {
		return false
	}
	c.JSON(denial.status, ErrorResponse{Error: map[string]string{"message": denial.message}})
	return true
}

// HandlePaymentRequest serves POST /payments.
func (h *Handler) HandlePaymentRequest(c *gin.Context) {
	svc := h.paymentService(c)
	if svc == nil {
		notFoundError(c, "payment.not_configured", "Payments are not configured", nil)
		return
	}
	key := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	if key == "" {
		badRequestError(c, "payment.idempotency_key_required", "Idempotency-Key header is required", nil)
		return
	}
	if len(key) > 255 {
		badRequestError(c, "payment.idempotency_key_invalid", "Idempotency-Key must be 255 characters or fewer", nil)
		return
	}
	var body paymentRequestBody
	if err := c.ShouldBindJSON(&body); err != nil {
		badRequestError(c, "payment.invalid", "Invalid payment request body", nil)
		return
	}
	amount, err := decimal.NewFromString(body.Amount)
	if err != nil || body.SourceDoctype == "" {
		badRequestError(c, "payment.invalid", "amount and source_doctype are required", nil)
		return
	}
	body.SourceDoctype = strings.TrimSpace(body.SourceDoctype)
	body.SourceID = strings.TrimSpace(body.SourceID)
	body.SourceRevision = strings.TrimSpace(body.SourceRevision)
	body.PaymentMethodID = strings.TrimSpace(body.PaymentMethodID)
	body.Purpose = strings.TrimSpace(body.Purpose)
	body.PaymentLinkID = strings.TrimSpace(body.PaymentLinkID)
	if len(body.SourceDoctype) > 140 || len(body.SourceID) > 190 || len(body.SourceRevision) > 64 || len(body.PaymentMethodID) > 140 || len(body.Purpose) > 500 || len(body.PaymentLinkID) > 26 {
		badRequestError(c, "payment.invalid", "payment source or context fields exceed their allowed length", nil)
		return
	}
	if h.denyPaymentIntent(c, body.SourceDoctype, body.OperationRef) {
		return
	}
	actor := ""
	if execution, ok := requestExecution(c); ok {
		a := execution.Actor()
		if actor = a.SubjectUserID; actor == "" {
			actor = a.PrincipalID
		}
	}
	purpose := body.Purpose
	if purpose == "" {
		purpose = body.SourceDoctype
		if body.SourceID != "" {
			purpose += " " + body.SourceID
		}
	}
	if purposeRunes := []rune(purpose); len(purposeRunes) > 500 {
		purpose = string(purposeRunes[:500])
	}
	businessName := strings.TrimSpace(h.resolveTenantExperience(c).Branding.AppName)
	input := payment.RequestInput{
		Provider: body.Provider, Amount: amount, Currency: body.Currency, Contact: body.Contact,
		SourceDoctype: body.SourceDoctype, SourceID: body.SourceID, SourceRevision: body.SourceRevision,
		PaymentMethodID: body.PaymentMethodID, BusinessName: businessName, Purpose: purpose, PaymentLinkID: body.PaymentLinkID,
		IdempotencyKey: key, Account: body.PaymentAccount, Reference: body.Reference,
	}
	if body.Provider == "daraja" || body.Provider == "cashfin" {
		if body.SourceID == "" {
			badRequestError(c, "payment.source_required", "source_id is required for shared provider payments", nil)
			return
		}
		if body.PaymentMethodID == "" {
			badRequestError(c, "payment.method_required", "payment_method_id is required for this provider", nil)
			return
		}
		method, err := h.receivingMethod(c, body.PaymentMethodID)
		if err != nil {
			badRequestError(c, "payment.method_invalid", err.Error(), nil)
			return
		}
		if body.Currency != "" && !strings.EqualFold(body.Currency, method.Currency) {
			badRequestError(c, "payment.currency_mismatch", "payment currency does not match the selected receiving method", nil)
			return
		}
		input.DestinationType, input.DestinationNumber = method.DestinationType, method.DestinationNumber
		input.AccountReference = method.AccountReference
		input.Currency = method.Currency
	}
	it, err := svc.Request(c.Request.Context(), c.GetString("site_name"), actor, input)
	if err != nil {
		paymentError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": paymentView(it)})
}

// HandlePaymentLinkCreate creates a Kora-owned deferred intent and one-use
// public link through the server-side provider adapter. The provider service
// maps its first public prompt back to this same intent ID for status and
// signed terminal outcome handling.
func (h *Handler) HandlePaymentLinkCreate(c *gin.Context) {
	svc := h.paymentService(c)
	if svc == nil {
		notFoundError(c, "payment.not_configured", "Payments are not configured", nil)
		return
	}
	key := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	if key == "" || len(key) > 255 {
		badRequestError(c, "payment.idempotency_key_required", "A valid Idempotency-Key header is required", nil)
		return
	}
	var body paymentLinkRequestBody
	if err := c.ShouldBindJSON(&body); err != nil {
		badRequestError(c, "payment.invalid", "Invalid payment link request body", nil)
		return
	}
	body.Provider = strings.TrimSpace(body.Provider)
	body.Currency = strings.ToUpper(strings.TrimSpace(body.Currency))
	body.SourceDoctype = strings.TrimSpace(body.SourceDoctype)
	body.SourceID = strings.TrimSpace(body.SourceID)
	body.SourceRevision = strings.TrimSpace(body.SourceRevision)
	body.PaymentMethodID = strings.TrimSpace(body.PaymentMethodID)
	body.Purpose = strings.TrimSpace(body.Purpose)
	amount, err := decimal.NewFromString(body.Amount)
	if err != nil || !amount.IsPositive() || !amount.Equal(amount.Truncate(0)) || body.Currency != "KES" || body.Provider != "daraja" || body.SourceDoctype == "" || body.SourceID == "" || body.PaymentMethodID == "" {
		badRequestError(c, "payment.invalid", "Daraja payment links require a positive whole-KES amount, source, and payment method", nil)
		return
	}
	if len(body.SourceDoctype) > 140 || len(body.SourceID) > 190 || len(body.SourceRevision) > 64 || len(body.PaymentMethodID) > 140 || len(body.Purpose) > 500 {
		badRequestError(c, "payment.invalid", "payment link context fields exceed their allowed length", nil)
		return
	}
	if h.denyPaymentIntent(c, body.SourceDoctype, body.OperationRef) {
		return
	}
	method, err := h.receivingMethod(c, body.PaymentMethodID)
	if err != nil {
		badRequestError(c, "payment.method_invalid", err.Error(), nil)
		return
	}
	if !strings.EqualFold(method.Currency, body.Currency) {
		badRequestError(c, "payment.currency_mismatch", "payment currency does not match the selected receiving method", nil)
		return
	}
	purpose := body.Purpose
	if purpose == "" {
		purpose = body.SourceDoctype + " " + body.SourceID
	}
	if purposeRunes := []rune(purpose); len(purposeRunes) > 500 {
		purpose = string(purposeRunes[:500])
	}
	actor := ""
	if execution, ok := requestExecution(c); ok {
		a := execution.Actor()
		if actor = a.SubjectUserID; actor == "" {
			actor = a.PrincipalID
		}
	}
	businessName := strings.TrimSpace(h.resolveTenantExperience(c).Branding.AppName)
	it, err := svc.CreateLink(c.Request.Context(), c.GetString("site_name"), actor, payment.RequestInput{
		Provider: body.Provider, Amount: amount, Currency: body.Currency, SourceDoctype: body.SourceDoctype,
		SourceID: body.SourceID, SourceRevision: body.SourceRevision, PaymentMethodID: method.ID,
		BusinessName: businessName, Purpose: purpose, IdempotencyKey: key,
		DestinationType: method.DestinationType, DestinationNumber: method.DestinationNumber,
		AccountReference: method.AccountReference,
	})
	if err != nil {
		paymentError(c, err)
		return
	}
	status := http.StatusCreated
	if it.PaymentLinkURL == "" {
		status = http.StatusAccepted
	}
	c.JSON(status, gin.H{"data": paymentView(it), "payment_url": it.PaymentLinkURL,
		"expires_at": it.PaymentLinkExpiresAt})
}

// HandlePaymentGet serves GET /payments/:id.
func (h *Handler) HandlePaymentGet(c *gin.Context) {
	svc := h.paymentService(c)
	if svc == nil {
		notFoundError(c, "payment.not_configured", "Payments are not configured", nil)
		return
	}
	it, err := svc.Get(c.Request.Context(), c.GetString("site_name"), c.Param("id"))
	if err != nil {
		paymentError(c, err)
		return
	}
	if it.State == payment.StateSubmitting || it.State == payment.StatePending || it.State == payment.StateUnknown {
		if refreshed, refreshErr := svc.Reconcile(c.Request.Context(), c.GetString("site_name"), it); refreshErr == nil {
			it = refreshed
		} else {
			slog.Warn("payment status refresh failed", "site", c.GetString("site_name"), "provider", it.Provider, "payment_id", it.ID)
		}
	}
	if h.denyPaymentRead(c, it.SourceDoctype) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": paymentView(it)})
}

// HandlePaymentCallback serves POST /webhooks/payments/:provider/:token. The
// token is validated by the provider; bodies and tokens are never logged.
func (h *Handler) HandlePaymentCallback(c *gin.Context) {
	svc := h.paymentService(c)
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "site database unavailable"})
		return
	}
	site := c.GetString("site_name")
	p, ok := svc.Providers.Get(c.Param("provider"))
	cb, isCB := p.(payment.CallbackProvider)
	if !ok || !isCB {
		c.JSON(http.StatusNotFound, gin.H{"error": "unknown payment provider"})
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid callback body"})
		return
	}
	conf, err := cb.ParseCallback(c.Request.Context(), site, c.Param("token"), body)
	switch {
	case errors.Is(err, payment.ErrInvalidCallbackToken):
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid callback credential"})
		return
	case err != nil:
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid callback"})
		return
	}
	_, res, err := svc.Confirm(c.Request.Context(), site, conf)
	if errors.Is(err, payment.ErrNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "payment not found"})
		return
	}
	if err != nil {
		internalError(c, "payment callback failed", err)
		return
	}
	if res == payment.ConfirmConflict {
		slog.Warn("payment callback conflicts with settled intent", "site", site, "provider", conf.Provider)
	}
	c.JSON(http.StatusOK, gin.H{"ResultCode": 0, "ResultDesc": "Accepted"})
}

// HandlePaymentServiceCallback accepts a normalized outcome from the shared
// payment service. The service signs the exact JSON body with a per-tenant
// callback secret; tenant identity comes from the Engine request/site route.
func (h *Handler) HandlePaymentServiceCallback(c *gin.Context) {
	database, _ := c.Get("site_db")
	sqlDB, _ := database.(*sql.DB)
	if sqlDB == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "site database unavailable"})
		return
	}
	site := c.GetString("site_name")
	callbackSecret, err := secret.NewStore(sqlDB, h.siteDialect(c)).Get(site, "payment_service_callback_secret")
	if err != nil || strings.TrimSpace(callbackSecret) == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid callback credential"})
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid callback body"})
		return
	}
	sig := strings.TrimPrefix(strings.TrimSpace(c.GetHeader("X-Kora-Signature")), "sha256=")
	provided, err := hex.DecodeString(sig)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid callback signature"})
		return
	}
	mac := hmac.New(sha256.New, []byte(callbackSecret))
	_, _ = mac.Write(body)
	if !hmac.Equal(provided, mac.Sum(nil)) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid callback signature"})
		return
	}
	var event struct {
		EventID           string `json:"event_id"`
		IntentID          string `json:"intent_id"`
		Provider          string `json:"provider"`
		State             string `json:"state"`
		ProviderRequestID string `json:"provider_request_id"`
		ProviderReference string `json:"provider_reference"`
		FailureReason     string `json:"failure_reason"`
	}
	if err := json.Unmarshal(body, &event); err != nil || event.EventID == "" || event.IntentID == "" || event.Provider == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid callback"})
		return
	}
	state := payment.State(event.State)
	switch state {
	case "succeeded":
		state = payment.StateConfirmed
	case "failed", "cancelled", "expired", "unknown", "outcome_unknown":
		if state == "outcome_unknown" {
			state = payment.StateUnknown
		}
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payment outcome"})
		return
	}
	svc := h.paymentService(c)
	if svc == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "site database unavailable"})
		return
	}
	_, result, err := svc.Confirm(c.Request.Context(), site, payment.Confirmation{
		IntentID: event.IntentID, Provider: event.Provider, ProviderRequestID: event.ProviderRequestID,
		State: state, Success: state == payment.StateConfirmed,
		ProviderReference: event.ProviderReference, FailureReason: event.FailureReason,
	})
	if errors.Is(err, payment.ErrNotFound) {
		c.JSON(http.StatusNotFound, gin.H{"error": "payment not found"})
		return
	}
	if err != nil {
		internalError(c, "payment callback failed", err)
		return
	}
	if result == payment.ConfirmConflict {
		slog.Warn("payment service callback conflicts with settled intent", "site", site, "provider", event.Provider, "event_id", event.EventID)
	}
	c.JSON(http.StatusOK, gin.H{"result": result})
}

func requestBaseURL(r *http.Request) string {
	scheme := "https"
	if r.TLS == nil && r.Header.Get("X-Forwarded-Proto") != "https" {
		scheme = "http"
	}
	return scheme + "://" + r.Host
}
