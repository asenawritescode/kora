package contract

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

func TestMetricsQueryV1RequestResponseFixture(t *testing.T) {
	data, err := os.ReadFile("../contract-fixtures/metrics-query-v1.json")
	if err != nil {
		t.Fatal("read v1 metrics query fixture:", err)
	}
	var fixture struct {
		Route    string          `json:"route"`
		Request  json.RawMessage `json:"request"`
		Response struct {
			Data MetricQueryResult `json:"data"`
			Meta MetricsMeta       `json:"meta"`
		} `json:"response"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal("decode v1 metrics query fixture:", err)
	}
	var request MetricQueryRequest
	if err := json.Unmarshal(fixture.Request, &request); err != nil {
		t.Fatal("decode v1 metrics query request:", err)
	}
	if fixture.Route != "POST /api/v1/metrics/query" || len(request.Metrics) != 1 || request.Metrics[0] != "sales_total" || request.Grain != "month" || request.Compare != "previous_period" || request.Period == nil || request.Period.Preset != "custom" {
		t.Fatalf("unexpected v1 metrics query request: route=%q request=%+v", fixture.Route, request)
	}
	if len(fixture.Response.Data.Rows) != 1 || string(fixture.Response.Data.Rows[0].Values[0]) != `"1250.00"` || len(fixture.Response.Data.Previous) != 1 || fixture.Response.Meta.SourceSequence != 42 || fixture.Response.Meta.TimeZone != "Africa/Nairobi" {
		t.Fatalf("unexpected v1 metrics query response: %+v", fixture.Response)
	}
	if _, err := time.Parse(time.RFC3339, fixture.Response.Meta.AsOf); err != nil {
		t.Fatalf("invalid v1 response as_of: %v", err)
	}
}

func TestPublishedQueryV2RequestResponseFixture(t *testing.T) {
	data, err := os.ReadFile("../contract-fixtures/published-query-v2.json")
	if err != nil {
		t.Fatal("read v2 published query fixture:", err)
	}
	var fixture struct {
		Route    string                `json:"route"`
		Request  PublishedQueryRequest `json:"request"`
		Response struct {
			Data QueryResult `json:"data"`
		} `json:"response"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal("decode v2 published query fixture:", err)
	}
	if err := fixture.Request.Validate(); err != nil {
		t.Fatalf("v2 published query request rejected: %v", err)
	}
	var input struct {
		CustomerID     string `json:"customer_id"`
		IncludeOverdue bool   `json:"include_overdue"`
	}
	if err := json.Unmarshal(fixture.Request.Input, &input); err != nil {
		t.Fatal("decode v2 published query input:", err)
	}
	if fixture.Route != "POST /api/v1/modules/billing.core/queries/open_invoices" || fixture.Request.Cursor != "page-token-2" || fixture.Request.Limit != 50 || input.CustomerID != "customer_123" || !input.IncludeOverdue {
		t.Fatalf("unexpected v2 published query request: route=%q request=%+v", fixture.Route, fixture.Request)
	}
	if fixture.Response.Data.Freshness != QueryFresh || fixture.Response.Data.NextCursor != "page-token-3" || fixture.Response.Data.SnapshotToken == "" || fixture.Response.Data.SourceRevision != "revision-881" || fixture.Response.Data.AsOf.IsZero() {
		t.Fatalf("unexpected v2 published query response: %+v", fixture.Response.Data)
	}
	var rows []struct {
		InvoiceID string `json:"invoice_id"`
		AmountDue string `json:"amount_due"`
		Currency  string `json:"currency"`
	}
	if err := json.Unmarshal(fixture.Response.Data.Data, &rows); err != nil || len(rows) != 1 || rows[0].InvoiceID != "INV-2048" || rows[0].Currency != "KES" {
		t.Fatalf("decode v2 published query result data rows=%+v err=%v", rows, err)
	}
}
