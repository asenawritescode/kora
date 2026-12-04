package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/auth"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/plugin"
	"github.com/asenawritescode/kora/internal/policy"
	"github.com/gin-gonic/gin"
)

func TestIfNoneMatch(t *testing.T) {
	const tag = `"abc"`
	tests := []struct {
		header string
		want   bool
	}{
		{"", false},
		{tag, true},
		{`W/"abc"`, true},
		{`"zzz", "abc"`, true},
		{"*", true},
		{`"abd"`, false},
	}
	for _, tc := range tests {
		if got := ifNoneMatch(tc.header, tag); got != tc.want {
			t.Errorf("ifNoneMatch(%q) = %v, want %v", tc.header, got, tc.want)
		}
	}
}

// conditionalGet runs h once with an optional If-None-Match and returns the recorder.
func conditionalGet(h gin.HandlerFunc, ifNoneMatch string) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/x", nil)
	if ifNoneMatch != "" {
		c.Request.Header.Set("If-None-Match", ifNoneMatch)
	}
	h(c)
	return rec
}

// wantConditional proves the 200 -> 304 contract for one handler: the first
// answer carries an ETag, the same tag gets 304 with no body, another tag gets
// the full 200 again, and the body equals what c.JSON would send.
func wantConditional(t *testing.T, h gin.HandlerFunc) string {
	t.Helper()
	first := conditionalGet(h, "")
	etag := first.Header().Get("ETag")
	if first.Code != http.StatusOK || etag == "" || first.Header().Get("Cache-Control") != "private, no-cache" || first.Body.Len() == 0 {
		t.Fatalf("first: code=%d etag=%q cache=%q body=%d", first.Code, etag, first.Header().Get("Cache-Control"), first.Body.Len())
	}
	if ct := first.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Fatalf("content type = %q", ct)
	}
	again := conditionalGet(h, etag)
	if again.Code != http.StatusNotModified || again.Body.Len() != 0 || again.Header().Get("ETag") != etag {
		t.Fatalf("revalidate: code=%d etag=%q body=%d", again.Code, again.Header().Get("ETag"), again.Body.Len())
	}
	if other := conditionalGet(h, `"stale"`); other.Code != http.StatusOK || other.Body.Len() == 0 {
		t.Fatalf("stale tag: code=%d", other.Code)
	}
	return etag
}

func TestNavigationConditionalGetHashesPerUser(t *testing.T) {
	handler := NewHandler(doctype.NewRegistry(), nil)
	as := func(user string) gin.HandlerFunc {
		return func(c *gin.Context) {
			c.Set("user_obj", &auth.User{Name: user, FullName: user, Email: user + "@example.test"})
			handler.HandleSystemNavigation(c)
		}
	}
	alice, bob := wantConditional(t, as("alice")), wantConditional(t, as("bob"))
	if alice == bob {
		t.Fatalf("two users share ETag %s", alice)
	}
	if rec := conditionalGet(as("bob"), alice); rec.Code != http.StatusOK {
		t.Fatalf("alice's tag revalidated bob's navigation: %d", rec.Code)
	}
}

func TestApplicationCatalogConditionalGet(t *testing.T) {
	execution := catalogTestExecution(t, "etag-tenant")
	services := NewSiteRuntimeServices()
	revision := uint64(3)
	services.Replace("etag-tenant", SiteRuntimeService{
		LoadModuleSnapshot: func() (contract.ModuleSnapshot, error) {
			return contract.ModuleSnapshot{TenantID: "etag-tenant", Revision: revision}, nil
		},
		ResolveModuleBindings: func(contract.BusinessScope) (plugin.BindingPlan, error) { return plugin.BindingPlan{}, nil },
	})
	handler := NewHandler(doctype.NewRegistry(), nil)
	handler.RuntimeServices = services
	get := func(c *gin.Context) {
		c.Set("site_name", "etag-tenant")
		c.Set("policy_execution", execution)
		handler.HandleApplicationCatalog(c)
	}
	etag := wantConditional(t, get)
	revision = 4 // a new catalog revision changes the body, so the old tag no longer matches
	if rec := conditionalGet(get, etag); rec.Code != http.StatusOK || rec.Header().Get("ETag") == etag {
		t.Fatalf("changed catalog: code=%d etag=%q", rec.Code, rec.Header().Get("ETag"))
	}
}

func catalogTestExecution(t *testing.T, tenant string) policy.Execution {
	t.Helper()
	execution, err := policy.NewVerifiedExecution(contract.TenantID(tenant), contract.ActorContext{
		PrincipalID: "extension:etag", PrincipalType: contract.PrincipalService, Site: tenant, AuthenticatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return execution
}
