package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	_ "github.com/mattn/go-sqlite3"
	"github.com/shopspring/decimal"

	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/payment"
	"github.com/asenawritescode/kora/internal/secret"
)

type unknownServiceProvider struct{}

func (unknownServiceProvider) Name() string { return "daraja" }
func (unknownServiceProvider) Request(context.Context, payment.Intent) (payment.Outcome, error) {
	return payment.Outcome{State: payment.StateUnknown, FailureReason: "submission response lost"}, nil
}
func (unknownServiceProvider) CreateLink(context.Context, payment.Intent) (payment.LinkOutcome, error) {
	return payment.LinkOutcome{URL: "https://pay.example/link/opaque"}, nil
}

func TestPaymentServiceCallbackUsesSignedIntentID(t *testing.T) {
	conn, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	conn.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = conn.Close() })
	for _, stmt := range db.PaymentTablesLibSQL() {
		if _, err := conn.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	secrets := secret.NewStore(conn, &db.LibSQLDialect{})
	if err := secrets.Set("s1", "payment_service_callback_secret", "local-callback-secret"); err != nil {
		t.Fatal(err)
	}
	service := &payment.Service{Store: &payment.SQLStore{DB: conn, Dialect: &db.LibSQLDialect{}}, Providers: payment.NewRegistry()}
	if err := service.Providers.Register(unknownServiceProvider{}); err != nil {
		t.Fatal(err)
	}
	intent, err := service.CreateLink(context.Background(), "s1", "u1", payment.RequestInput{
		Provider: "daraja", Amount: decimal.NewFromInt(20), Currency: "KES",
		SourceDoctype: "Sale", SourceID: "SALE-7", PaymentMethodID: "Main Till", Purpose: "Sale SALE-7", IdempotencyKey: "k1",
	})
	if err != nil || intent.State != payment.StateCreated || intent.PaymentLinkID != intent.ID || intent.PaymentLinkURL != "https://pay.example/link/opaque" {
		t.Fatalf("request = %+v, %v", intent, err)
	}

	oldFactory := PaymentServiceFactory
	PaymentServiceFactory = func(*sql.DB, db.Dialect) *payment.Service { return service }
	t.Cleanup(func() { PaymentServiceFactory = oldFactory })
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("site_name", "s1")
		c.Set("site_db", conn)
		c.Set("site_db_type", "libsql")
	})
	router.POST("/webhooks/payment-service", (&Handler{}).HandlePaymentServiceCallback)
	body := `{"event_id":"evt-1","intent_id":"` + intent.ID + `","provider":"daraja","state":"succeeded","provider_reference":"RCPT-1"}`
	mac := hmac.New(sha256.New, []byte("local-callback-secret"))
	_, _ = mac.Write([]byte(body))
	req := httptest.NewRequest(http.MethodPost, "/webhooks/payment-service", strings.NewReader(body))
	req.Header.Set("X-Kora-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	res := httptest.NewRecorder()
	router.ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("signed callback status=%d body=%s", res.Code, res.Body.String())
	}
	got, err := service.Get(context.Background(), "s1", intent.ID)
	if err != nil || got.State != payment.StateConfirmed || got.ProviderReference != "RCPT-1" {
		t.Fatalf("callback intent = %+v, %v", got, err)
	}

	bad := httptest.NewRequest(http.MethodPost, "/webhooks/payment-service", strings.NewReader(body))
	bad.Header.Set("X-Kora-Signature", "sha256="+strings.Repeat("0", 64))
	badRes := httptest.NewRecorder()
	router.ServeHTTP(badRes, bad)
	if badRes.Code != http.StatusUnauthorized {
		t.Fatalf("invalid signature status=%d, want 401", badRes.Code)
	}
}
