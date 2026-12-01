package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/orm"
	"github.com/asenawritescode/kora/internal/policy"
	"github.com/asenawritescode/kora/internal/workflow"
	"github.com/gin-gonic/gin"
)

func capabilityTestReader(t *testing.T) capabilityReader {
	t.Helper()
	catalog := workflow.NewCatalog()
	if err := catalog.Freeze(); err != nil {
		t.Fatal(err)
	}
	definitions, err := workflow.NewService(&apiWorkflowDefinitionRepository{}, apiWorkflowAuthorizer{}, catalog, apiWorkflowSchemas{}, apiWorkflowWaits{}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	execution, err := policy.NewVerifiedExecution("tenant-a", contract.ActorContext{PrincipalID: "clerk", PrincipalType: contract.PrincipalHuman, Site: "tenant.example.test", Roles: []string{"Clerk"}})
	if err != nil {
		t.Fatal(err)
	}
	ticket := &doctype.DocType{Name: "Ticket", Module: "Desk", StatusField: "state", TotalField: "amount", Fields: []doctype.Field{
		{Fieldname: "state", Fieldtype: "Select", Options: "Open\nClosed", OptionMeanings: map[string]doctype.StatusMeaning{"Closed": doctype.MeaningDone}},
		{Fieldname: "amount", Fieldtype: "Currency"},
	}}
	note := &doctype.DocType{Name: "Note", Module: "Desk", Fields: []doctype.Field{{Fieldname: "body", Fieldtype: "Data"}}}
	secret := &doctype.DocType{Name: "Secret", Module: "Desk"}
	registry := doctype.NewRegistry()
	registry.LoadFull([]*doctype.DocType{ticket, note, secret}, []*doctype.Role{{Name: "Clerk"}},
		[]*doctype.Permission{{Doctype: "Ticket", Role: "Clerk", Read: true}, {Doctype: "Note", Role: "Clerk", Read: true}})
	observe := func(_ context.Context, dt *doctype.DocType) (orm.Observed, error) {
		return orm.Observed{Records: len(dt.Name), Fields: map[string]orm.ObservedField{}}, nil
	}
	return capabilityReader{execution: execution, definitions: definitions, registry: registry, observe: observe}
}

func TestCapabilityReportsDeclaredMeaningsAndObservedData(t *testing.T) {
	reader := capabilityTestReader(t)
	tests := []struct{ table, want string }{
		{"Ticket", `"status":{"field":"state","meanings":{"Closed":"done"}},"total_field":"amount","observed":{"records":6,"fields":{}}`},
		{"Note", `"status":null,"total_field":null,"observed":{"records":4,"fields":{}}`},
	}
	for _, tt := range tests {
		t.Run(tt.table, func(t *testing.T) {
			capability, err := reader.table(context.Background(), tt.table)
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(capability)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(encoded), tt.want) {
				t.Fatalf("capability = %s, want it to contain %s", encoded, tt.want)
			}
		})
	}
}

func TestCapabilityBatchOmitsUnreadableAndUnknownTables(t *testing.T) {
	capabilities, err := capabilityTestReader(t).tables(context.Background(), []string{"Secret", "Ticket", "Missing", "Note"})
	if err != nil {
		t.Fatal(err)
	}
	if len(capabilities) != 2 || capabilities[0].Table != "Ticket" || capabilities[1].Table != "Note" {
		t.Fatalf("batch = %+v, want Ticket and Note only", capabilities)
	}
}

func TestCapabilityBatchBoundsTheTableList(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	RegisterWorkflowRoutes(router.Group("/api/v2"), nil)
	many := make([]string, maxCapabilityTables+1)
	for i := range many {
		many[i] = fmt.Sprintf("T%d", i)
	}
	for _, tables := range []string{"", " , ", strings.Join(many, ",")} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v2/workflow-capabilities?tables="+url.QueryEscape(tables), nil))
		if response.Code != http.StatusBadRequest {
			t.Fatalf("tables=%q status=%d, want 400", tables, response.Code)
		}
	}
}
