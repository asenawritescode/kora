package remote

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/asenawritescode/kora/internal/payment"
)

func TestRequestSendsStableIntentKeyAndContext(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/payment-intents" {
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Idempotency-Key") != "01KINTENT000000000000000000" {
			t.Fatalf("idempotency key = %q", r.Header.Get("Idempotency-Key"))
		}
		if r.Header.Get("Authorization") != "Bearer shared-token" {
			t.Fatal("service credential missing")
		}
		if r.Header.Get("X-Kora-Tenant-ID") != "tenant-a" {
			t.Fatalf("tenant scope header = %q", r.Header.Get("X-Kora-Tenant-ID"))
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["intent_id"] != "01KINTENT000000000000000000" || body["purpose"] != "Sale SALE-7" || body["business_name"] != "Demo Shop" {
			t.Fatalf("request context = %#v", body)
		}
		source := body["source"].(map[string]any)
		method := body["payment_method"].(map[string]any)
		if source["id"] != "SALE-7" || method["destination_number"] != "1234567" {
			t.Fatalf("source/method = %#v / %#v", source, method)
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"intent_id":"01KINTENT000000000000000000","provider":"daraja","state":"pending","provider_request_id":"co-1"}`))
	}))
	defer server.Close()
	p := &Provider{ProviderName: "daraja", BaseURL: server.URL, Token: "shared-token", TenantID: "tenant-a", Client: server.Client()}
	out, err := p.Request(context.Background(), payment.Intent{ID: "01KINTENT000000000000000000", Provider: "daraja", Actor: "tenant-user", Amount: decimal.NewFromInt(10), Currency: "KES", Contact: "254700000000", SourceDoctype: "Sale", SourceID: "SALE-7", SourceRevision: "2", PaymentMethodID: "Main Till", DestinationType: "till", DestinationNumber: "1234567", BusinessName: "Demo Shop", Purpose: "Sale SALE-7"})
	if err != nil || out.State != payment.StatePending || out.ProviderRequestID != "co-1" {
		t.Fatalf("outcome = %+v, %v", out, err)
	}
}

func TestUnknownTransportFailureDoesNotBecomeFailed(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + listener.Addr().String()
	_ = listener.Close()
	p := &Provider{ProviderName: "daraja", BaseURL: url, Token: "shared-token", TenantID: "tenant-a", Client: &http.Client{}}
	out, err := p.Request(context.Background(), payment.Intent{ID: "01KINTENT000000000000000000"})
	if err != nil || out.State != payment.StateUnknown {
		t.Fatalf("ambiguous transport outcome = %+v, %v", out, err)
	}
}

func TestRequestExchangesAuthenticatedUserForCloudPaymentToken(t *testing.T) {
	var issuedFor string
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/identity/payment-token/issue" || r.Method != http.MethodPost {
			t.Fatalf("Cloud token request = %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer engine-cloud-secret" {
			t.Fatal("Engine-to-Cloud credential missing")
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		issuedFor = body["tenant_id"] + "/" + body["user_id"]
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"cloud-signed-payment-token","token_type":"Bearer","expires_in":120}`))
	}))
	defer cloud.Close()
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer cloud-signed-payment-token" {
			t.Fatalf("service bearer = %q", r.Header.Get("Authorization"))
		}
		_, _ = w.Write([]byte(`{"intent_id":"intent-1","provider":"daraja","state":"pending"}`))
	}))
	defer service.Close()
	p := &Provider{ProviderName: "daraja", BaseURL: service.URL, TenantID: "tenant-a", CloudTokenURL: cloud.URL + "/internal/identity/payment-token/issue", CloudToken: "engine-cloud-secret", Client: cloud.Client(),
		UserIDResolver: func(_ context.Context, _ string) (string, error) { return "cloud-subject-7", nil }}
	out, err := p.Request(context.Background(), payment.Intent{ID: "intent-1", Actor: "cloud-user-1", Amount: decimal.NewFromInt(10), Currency: "KES"})
	if err != nil || out.State != payment.StatePending || issuedFor != "tenant-a/cloud-subject-7" {
		t.Fatalf("outcome=%+v issuedFor=%q err=%v", out, issuedFor, err)
	}
}

func TestReconcileMapsSucceededState(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/payment-intents/intent-1" {
			t.Fatalf("reconcile request = %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("X-Kora-Tenant-ID") != "tenant-a" {
			t.Fatalf("tenant scope header = %q", r.Header.Get("X-Kora-Tenant-ID"))
		}
		_, _ = w.Write([]byte(`{"intent_id":"intent-1","provider":"daraja","state":"succeeded","provider_reference":"RCPT1"}`))
	}))
	defer server.Close()
	p := &Provider{ProviderName: "daraja", BaseURL: server.URL, Token: "shared-token", TenantID: "tenant-a", Client: server.Client()}
	out, err := p.Reconcile(context.Background(), payment.Intent{ID: "intent-1"})
	if err != nil || out.State != payment.StateConfirmed || out.ProviderReference != "RCPT1" {
		t.Fatalf("reconcile outcome = %+v, %v", out, err)
	}
}

func TestCreateLinkUsesKoraIntentIDForStableLink(t *testing.T) {
	const id = "01KINTENT000000000000000000"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/payment-links" {
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Idempotency-Key") != id {
			t.Fatalf("idempotency key = %q", r.Header.Get("Idempotency-Key"))
		}
		if r.Header.Get("X-Kora-Tenant-ID") != "tenant-a" {
			t.Fatalf("tenant scope header = %q", r.Header.Get("X-Kora-Tenant-ID"))
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["link_id"] != id || body["purpose"] != "Invoice INV-1" || body["show_amount"] != true {
			t.Fatalf("link request context = %#v", body)
		}
		_, _ = w.Write([]byte(`{"payment_url":"https://pay.example/l/opaque","expires_at":"2026-12-15T10:00:00Z"}`))
	}))
	defer server.Close()
	p := &Provider{ProviderName: "daraja", BaseURL: server.URL, Token: "shared-token", TenantID: "tenant-a", Client: server.Client()}
	expires := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	out, err := p.CreateLink(context.Background(), payment.Intent{ID: id, PaymentLinkID: id, PaymentLinkExpiresAt: expires,
		Provider: "daraja", Amount: decimal.NewFromInt(50), Currency: "KES", SourceDoctype: "Sales Invoice", SourceID: "INV-1",
		PaymentMethodID: "Till", BusinessName: "Demo Shop", Purpose: "Invoice INV-1", DestinationType: "till", DestinationNumber: "1234567"})
	if err != nil || out.URL != "https://pay.example/l/opaque" || !out.ExpiresAt.Equal(expires) {
		t.Fatalf("link outcome = %+v, %v", out, err)
	}
}
