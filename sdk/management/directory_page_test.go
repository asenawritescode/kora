package management

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/asenawritescode/kora/contract"
)

func TestDirectorySitePageUsesBearerAndRevisionCursor(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/management/v2/directory/sites" || r.URL.Query().Get("limit") != "20" || r.URL.Query().Get("after") != "tenant-0" || r.URL.Query().Get("revision") != "8" {
			t.Errorf("unexpected inventory request: %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		if r.Header.Get("Authorization") != "Bearer management-token" {
			t.Errorf("wrong bearer credential: %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"directory_revision":8,"sites":[{"version":1,"site_id":"tenant-1","aliases":["one.example.test"],"status":"active","config_revision":4}],"next_after":"tenant-1"}}`))
	}))
	defer server.Close()
	client, err := NewClient(Config{BaseURL: server.URL, HTTPClient: server.Client(), Tokens: TokenSourceFunc(func(context.Context) (string, error) { return "management-token", nil })})
	if err != nil {
		t.Fatal(err)
	}
	pager, ok := client.(interface {
		DirectorySitePage(context.Context, string, uint16, uint64) (contract.SiteDirectoryPage, error)
	})
	if !ok {
		t.Fatal("management client does not expose directory paging")
	}
	page, err := pager.DirectorySitePage(context.Background(), "tenant-0", 20, 8)
	if err != nil {
		t.Fatal(err)
	}
	if page.DirectoryRevision != 8 || page.NextAfter != "tenant-1" || len(page.Sites) != 1 || page.Sites[0].SiteID != "tenant-1" {
		t.Fatalf("unexpected inventory page: %+v", page)
	}
}
