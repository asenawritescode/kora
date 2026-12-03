package api

import (
	"reflect"
	"testing"

	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/metrics"
)

// TestLinkHopsReadEveryLineTable checks the record types a question path reads through, for paths on the
// primary line table, on a second line table, and through a renamed dimension.
func TestLinkHopsReadEveryLineTable(t *testing.T) {
	reg := doctype.NewRegistry()
	reg.Register(&doctype.DocType{Name: "Sale", Fields: []doctype.Field{
		{Fieldname: "posting_date", Fieldtype: "Date"},
		{Fieldname: "customer", Fieldtype: "Link", Options: "Customer"},
		{Fieldname: "items", Fieldtype: "Table", Options: "Sale Item"},
		{Fieldname: "payments", Fieldtype: "Table", Options: "Sale Payment"},
	}, Facts: &doctype.FactModel{Time: "posting_date", Lines: "items", Dimensions: []doctype.FactDimension{
		{Field: "customer", Name: "buyer"}, {Field: "items.product"}, {Field: "payments.account", Name: "paid_into"},
	}}})
	reg.Register(&doctype.DocType{Name: "Sale Item", IsChildTable: true, Fields: []doctype.Field{{Fieldname: "product", Fieldtype: "Link", Options: "Product"}}})
	reg.Register(&doctype.DocType{Name: "Sale Payment", IsChildTable: true, Fields: []doctype.Field{{Fieldname: "account", Fieldtype: "Link", Options: "Account"}}})
	for _, name := range []string{"Customer", "Product", "Account"} {
		reg.Register(&doctype.DocType{Name: name, Fields: []doctype.Field{{Fieldname: "group", Fieldtype: "Data"}}})
	}
	cat := metrics.NewCatalog(nil, reg.All())
	tests := []struct {
		path string
		want []string
	}{
		{"items.product.group", []string{"Product"}},
		{"payments.paid_into.group", []string{"Account"}},
		{"buyer.group", []string{"Customer"}},
		{"payments.paid_into", nil},
	}
	for _, tc := range tests {
		t.Run(tc.path, func(t *testing.T) {
			if got := linkHops(cat, "Sale", tc.path); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("linkHops = %v, want %v", got, tc.want)
			}
		})
	}
}
