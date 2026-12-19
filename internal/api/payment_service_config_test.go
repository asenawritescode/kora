package api

import (
	"testing"

	"github.com/asenawritescode/kora/internal/payment"
	"github.com/asenawritescode/kora/internal/payment/remote"
)

func TestSharedPaymentServiceURLComesFromEngineEnvironment(t *testing.T) {
	t.Setenv("KORA_PAYMENT_SERVICE_URL", "  https://payments.internal.example/  ")
	if got := sharedPaymentServiceURL(); got != "https://payments.internal.example/" {
		t.Fatalf("sharedPaymentServiceURL() = %q", got)
	}
}

func TestSharedPaymentServiceTokenComesFromEngineEnvironment(t *testing.T) {
	t.Setenv("KORA_PAYMENT_SERVICE_TOKEN", " shared-token ")
	if got := sharedPaymentServiceToken(); got != "shared-token" {
		t.Fatalf("sharedPaymentServiceToken() = %q", got)
	}
}

func TestRegisterSharedPaymentProvidersRequiresSharedConfigAndTenantID(t *testing.T) {
	t.Run("registers shared providers", func(t *testing.T) {
		svc := &payment.Service{Providers: payment.NewRegistry()}
		registerSharedPaymentProviders(svc, " https://payments.internal.example/ ", " shared-token ", " tenant-123 ", "", "", nil)
		for _, name := range []string{"daraja", "cashfin"} {
			provider, ok := svc.Providers.Get(name)
			if !ok {
				t.Fatalf("provider %q was not registered", name)
			}
			remoteProvider, ok := provider.(*remote.Provider)
			if !ok || remoteProvider.BaseURL != "https://payments.internal.example/" || remoteProvider.Token != "shared-token" || remoteProvider.TenantID != "tenant-123" {
				t.Fatalf("provider %q = %#v", name, provider)
			}
		}
	})

	for _, tc := range []struct {
		name, serviceURL, token, tenantID string
	}{
		{name: "missing URL", token: "shared-token", tenantID: "tenant-123"},
		{name: "missing shared token", serviceURL: "https://payments.internal.example", tenantID: "tenant-123"},
		{name: "missing tenant ID", serviceURL: "https://payments.internal.example", token: "shared-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &payment.Service{Providers: payment.NewRegistry()}
			registerSharedPaymentProviders(svc, tc.serviceURL, tc.token, tc.tenantID, "", "", nil)
			if _, ok := svc.Providers.Get("daraja"); ok {
				t.Fatal("registered Daraja without shared URL, token, and tenant ID")
			}
		})
	}
}

func TestRegisterSharedPaymentProvidersSupportsCloudTokenExchange(t *testing.T) {
	svc := &payment.Service{Providers: payment.NewRegistry()}
	registerSharedPaymentProviders(svc, "https://payments.internal.example", "", "tenant-123",
		"https://cloud.example.com/internal/identity/payment-token/issue", "cloud-engine-credential", nil)
	provider, ok := svc.Providers.Get("daraja")
	remoteProvider, castOK := provider.(*remote.Provider)
	if !ok || !castOK || remoteProvider.Token != "" || remoteProvider.TenantID != "tenant-123" ||
		remoteProvider.CloudTokenURL != "https://cloud.example.com/internal/identity/payment-token/issue" || remoteProvider.CloudToken != "cloud-engine-credential" {
		t.Fatalf("Cloud-backed provider = %#v", provider)
	}
}

func TestRegisterSharedPaymentProvidersRejectsPartialCloudAuth(t *testing.T) {
	svc := &payment.Service{Providers: payment.NewRegistry()}
	registerSharedPaymentProviders(svc, "https://payments.internal.example", "legacy-token", "tenant-123",
		"https://cloud.example.com/internal/identity/payment-token/issue", "", nil)
	if _, ok := svc.Providers.Get("daraja"); ok {
		t.Fatal("registered provider with an incomplete Cloud token exchange config")
	}
}
