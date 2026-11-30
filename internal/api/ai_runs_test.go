package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestRunPageParams(t *testing.T) {
	for _, tc := range []struct {
		name       string
		query      string
		wantLimit  int
		wantOffset int
		wantOK     bool
	}{
		{name: "defaults", query: "", wantLimit: 20, wantOffset: 0, wantOK: true},
		{name: "explicit page", query: "limit=5&offset=10", wantLimit: 5, wantOffset: 10, wantOK: true},
		{name: "largest limit", query: "limit=100", wantLimit: 100, wantOK: true},
		{name: "limit above the maximum", query: "limit=101"},
		{name: "limit zero", query: "limit=0"},
		{name: "limit not a number", query: "limit=ten"},
		{name: "empty limit", query: "limit="},
		{name: "negative offset", query: "offset=-1"},
		{name: "offset not a number", query: "offset=x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/ai/runs?"+tc.query, nil)
			limit, offset, ok := runPageParams(c)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if ok && (limit != tc.wantLimit || offset != tc.wantOffset) {
				t.Fatalf("limit, offset = %d, %d; want %d, %d", limit, offset, tc.wantLimit, tc.wantOffset)
			}
		})
	}
}
