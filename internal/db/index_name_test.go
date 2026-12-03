package db

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/asenawritescode/kora/internal/doctype"
)

func TestGeneratedIndexName(t *testing.T) {
	mysql, postgres := (&MySQLDialect{}).IdentifierLimit(), (&PostgresDialect{}).IdentifierLimit()
	long := GeneratedIndex{Kind: UniqueIndex, Table: "tabQuarterly Supplier Reconciliation Entry__lines", Field: "line_reference_code"}
	fits64 := GeneratedIndex{Kind: UniqueIndex, Table: "tab" + strings.Repeat("a", 48), Field: "reference"} // 64 characters
	wide := GeneratedIndex{Kind: PlainIndex, Table: "tab" + strings.Repeat("é", 40), Field: "code"}          // 48 characters, 88 bytes
	tests := []struct {
		name  string
		index GeneratedIndex
		limit IdentifierLimit
		want  string // "" when the name must be shortened
	}{
		{"short name unchanged on MySQL", GeneratedIndex{UniqueIndex, "tabSale", "reference"}, mysql, "uq_tabSale_reference"},
		{"short name unchanged on Postgres", GeneratedIndex{SearchIndex, "tabSale", "reference"}, postgres, "sidx_tabSale_reference"},
		{"long name kept without a limit", long, IdentifierLimit{}, "uq_tabQuarterly Supplier Reconciliation Entry__lines_line_reference_code"},
		{"64 characters fit MySQL", fits64, mysql, "uq_" + fits64.Table + "_reference"},
		{"64 characters exceed Postgres", fits64, postgres, ""},
		{"MySQL counts characters", wide, mysql, "idx_" + wide.Table + "_code"},
		{"Postgres counts bytes", wide, postgres, ""},
		{"long name on MySQL", long, mysql, ""},
		{"long name on Postgres", long, postgres, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.index.Name(tt.limit)
			if tt.want != "" {
				if got != tt.want {
					t.Fatalf("Name = %q, want %q", got, tt.want)
				}
				return
			}
			if n := tt.limit.length(got); n > tt.limit.Max || n < tt.limit.Max-1 || !utf8.ValidString(got) || !strings.HasPrefix(got, string(tt.index.Kind)+"_tab") {
				t.Fatalf("Name = %q (%d units), want a valid name of at most %d", got, tt.limit.length(got), tt.limit.Max)
			}
			if again := tt.index.Name(tt.limit); again != got {
				t.Fatalf("Name is not stable: %q then %q", got, again)
			}
			other := tt.index
			other.Field += "x"
			if other.Name(tt.limit) == got {
				t.Fatalf("two fields share the name %q", got)
			}
			if !tt.index.Matches(got, tt.limit) {
				t.Fatalf("Matches(%q) = false", got)
			}
		})
	}
}

// Before names were bounded, PostgreSQL kept the first 63 bytes of an
// over-long name; that index must still be found so it is neither duplicated
// nor left behind when the field stops being unique.
func TestGeneratedIndexFindsTruncatedPostgresName(t *testing.T) {
	limit := (&PostgresDialect{}).IdentifierLimit()
	index := GeneratedIndex{Kind: UniqueIndex, Table: "tabQuarterly Supplier Reconciliation Entry", Field: "external_reference_number"}
	truncated := index.full()[:63]
	if name, ok := index.Find([]string{"name", truncated}, limit); !ok || name != truncated {
		t.Fatalf("Find = %q %v, want the truncated name", name, ok)
	}
	if _, ok := index.Find([]string{index.full()[:62]}, limit); ok {
		t.Fatal("a shorter prefix matched")
	}
}

func TestUniqueViolationNamesFieldOfBoundedIndex(t *testing.T) {
	line := &doctype.DocType{Name: "Entry Line", IsChildTable: true, Fields: []doctype.Field{
		{Fieldname: "line_reference_code", Fieldtype: "Data"}, {Fieldname: "code", Fieldtype: "Data"},
	}}
	table := "tabQuarterly Supplier Reconciliation Entry__lines"
	mysql := &MySQLDialect{}
	key := GeneratedIndex{Kind: UniqueIndex, Table: table, Field: "line_reference_code"}.Name(mysql.IdentifierLimit())
	if got := parseMySQLKeyField("Duplicate entry 'R-1' for key '"+table+"."+key+"'", line, mysql.IdentifierLimit()); got != "line_reference_code" {
		t.Fatalf("MySQL field = %q, want line_reference_code", got)
	}
	postgres := (&PostgresDialect{}).IdentifierLimit()
	constraint := uniqueIndexName(GeneratedIndex{Kind: UniqueIndex, Table: table, Field: "code"}.Name(postgres))
	if got := constraint.fieldOf(line, table, postgres); got != "code" {
		t.Fatalf("Postgres field = %q, want code", got)
	}
}
