package doctype

import (
	"fmt"
	"testing"
)

func TestChildTableUses(t *testing.T) {
	registry := NewRegistry()
	registry.Register(&DocType{Name: "Line", IsChildTable: true})
	registry.Register(&DocType{Name: "Nested", IsChildTable: true, Fields: []Field{{Fieldname: "lines", Fieldtype: "Table", Options: "Line"}}})
	registry.Register(&DocType{Name: "Order", Fields: []Field{
		{Fieldname: "returns", Fieldtype: "Table", Options: "Line"},
		{Fieldname: "lines", Fieldtype: "Table", Options: "Line"},
		{Fieldname: "notes", Fieldtype: "Table", Options: "Note"},
	}})
	registry.Register(&DocType{Name: "Bill", Fields: []Field{{Fieldname: "items", Fieldtype: "Table", Options: "Line"}, {Fieldname: "ref", Fieldtype: "Link", Options: "Line"}}})
	for _, tc := range []struct{ child, want string }{
		{"Line", "[Bill.items Order.lines Order.returns]"},
		{"Note", "[Order.notes]"},
		{"Missing", "[]"},
	} {
		uses := registry.ChildTableUses(tc.child)
		got := make([]string, len(uses))
		for i, use := range uses {
			got[i] = use.Parent.Name + "." + use.Field
		}
		if fmt.Sprint(got) != tc.want {
			t.Errorf("ChildTableUses(%q) = %v, want %s", tc.child, got, tc.want)
		}
	}
}
