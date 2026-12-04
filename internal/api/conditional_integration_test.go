//go:build integration

package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/asenawritescode/kora/internal/configstore"
	kdb "github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/disposabledb"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/gin-gonic/gin"
)

// Settings and the page manifest by route answer 200 with an ETag, then 304 on
// a match, and a changed setting changes the tag, on real MySQL and PostgreSQL.
func TestConditionalGetSettingsAndManifestOnRealDatabases(t *testing.T) {
	for _, tc := range []struct{ name, env string }{
		{"mysql", "KORA_SITE_SETTINGS_DISPOSABLE_MYSQL_DSN"},
		{"postgres", "KORA_SITE_SETTINGS_DISPOSABLE_POSTGRES_DSN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dsn := os.Getenv(tc.env)
			if dsn == "" {
				t.Skipf("set %s", tc.env)
			}
			database := disposabledb.Open(t, tc.name, dsn)
			for _, ddl := range createTableStatements(kdb.Resolve(tc.name).SystemTableSQL()) {
				if _, err := database.DB.Exec(ddl); err != nil {
					t.Fatalf("create system tables: %v", err)
				}
			}
			manifest := &doctype.PageManifest{APIVersion: "ui.kora.dev/v1", Kind: "Page",
				Metadata: doctype.PageManifestMetadata{Name: "Till", Version: "1", Package: "pack", Status: "active"},
				Spec:     doctype.PageManifestSpec{Route: "/till", Runtime: "page", Layout: doctype.PageManifestLayout{Type: "stack"}}}
			if err := configstore.NewStore(database.DB, kdb.Resolve(tc.name)).SavePageManifest(manifest, "it-site"); err != nil {
				t.Fatal(err)
			}
			h := NewHandler(doctype.NewRegistry(), nil)
			get := func(handler gin.HandlerFunc, target, inm string) *httptest.ResponseRecorder {
				c, w := settingsContext(database.DB, tc.name, "")
				c.Request = httptest.NewRequest(http.MethodGet, target, nil)
				if inm != "" {
					c.Request.Header.Set("If-None-Match", inm)
				}
				handler(c)
				return w
			}
			for _, endpoint := range []struct {
				name, target string
				handler      gin.HandlerFunc
			}{
				{"settings", "/api/v1/system/settings", h.HandleSiteSettings},
				{"manifest", "/api/v1/page-manifests?route=/till", h.HandlePageManifestByRoute},
			} {
				first := get(endpoint.handler, endpoint.target, "")
				etag := first.Header().Get("ETag")
				if first.Code != http.StatusOK || etag == "" {
					t.Fatalf("%s: code=%d etag=%q body=%s", endpoint.name, first.Code, etag, first.Body.String())
				}
				if again := get(endpoint.handler, endpoint.target, etag); again.Code != http.StatusNotModified || again.Body.Len() != 0 {
					t.Fatalf("%s revalidate: code=%d body=%d", endpoint.name, again.Code, again.Body.Len())
				}
			}
			before := get(h.HandleSiteSettings, "/s", "").Header().Get("ETag")
			c, w := settingsContext(database.DB, tc.name, `{"currency":"UGX"}`)
			h.HandleSiteSettingsUpdate(c)
			if w.Code != http.StatusOK {
				t.Fatalf("PUT = %d: %s", w.Code, w.Body.String())
			}
			if after := get(h.HandleSiteSettings, "/s", before); after.Code != http.StatusOK || after.Header().Get("ETag") == before {
				t.Fatalf("changed settings kept ETag: code=%d", after.Code)
			}
		})
	}
}
