package schema

import (
	"database/sql"
	"slices"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
)

func newMySQLDialect() db.Dialect {
	return &db.MySQLDialect{}
}

func TestColumnTypeFamilyNormalizesSupportedDialectAliases(t *testing.T) {
	tests := []struct {
		actual string
		want   string
	}{
		{actual: "VARCHAR(140)", want: "varchar"},
		{actual: "character varying", want: "varchar"},
		{actual: "BIGINT", want: "integer"},
		{actual: "tinyint(1)", want: "boolean"},
		{actual: "BOOLEAN", want: "boolean"},
		{actual: "DECIMAL(21,9)", want: "decimal"},
		{actual: "numeric", want: "decimal"},
		{actual: "TIMESTAMP WITHOUT TIME ZONE", want: "timestamp"},
		{actual: "datetime(6)", want: "timestamp"},
		{actual: "JSONB", want: "json"},
		{actual: "LONGTEXT", want: "text"},
	}
	for _, tt := range tests {
		if got := columnTypeFamily(tt.actual); got != tt.want {
			t.Errorf("columnTypeFamily(%q) = %q, want %q", tt.actual, got, tt.want)
		}
	}
}

func TestSameColumnTypeChecksLengthAndNumericPrecisionWhenAvailable(t *testing.T) {
	tests := []struct {
		expected string
		actual   string
		want     bool
	}{
		{expected: "VARCHAR(140)", actual: "character varying(140)", want: true},
		{expected: "VARCHAR(140)", actual: "varchar(255)", want: false},
		{expected: "VARCHAR(140)", actual: "character varying", want: true},
		{expected: "DECIMAL(21,9)", actual: "numeric(21,9)", want: true},
		{expected: "DECIMAL(21,9)", actual: "numeric(18,2)", want: false},
		{expected: "DECIMAL(21,9)", actual: "numeric", want: true},
		{expected: "VARCHAR(140)", actual: "TEXT", want: false},
	}
	for _, tt := range tests {
		if got := sameColumnType(tt.expected, tt.actual); got != tt.want {
			t.Errorf("sameColumnType(%q, %q) = %t, want %t", tt.expected, tt.actual, got, tt.want)
		}
	}
}

func TestInspectColumnMismatchesIncludesChildTableColumns(t *testing.T) {
	parent := &doctype.DocType{Name: "Service Request", Fields: []doctype.Field{
		{Fieldname: "items", Fieldtype: "Table", Options: "Request Item"},
	}}
	child := &doctype.DocType{Name: "Request Item", IsChildTable: true, Fields: []doctype.Field{
		{Fieldname: "item_code", Fieldtype: "Data", Reqd: true},
	}}
	live := map[string]*TableInfo{
		parent.RawChildTableName("items"): {Name: parent.RawChildTableName("items"), Columns: map[string]*ColumnInfo{
			"item_code": {Name: "item_code", Type: "TEXT", Nullable: true},
		}},
	}

	mismatches := inspectColumnMismatches([]*doctype.DocType{parent, child}, live, &db.MySQLDialect{})
	if len(mismatches) != 2 {
		t.Fatalf("mismatches = %#v, want type and nullability mismatch from child table", mismatches)
	}
	for _, mismatch := range mismatches {
		if mismatch.Table != parent.RawChildTableName("items") || mismatch.Column != "item_code" {
			t.Fatalf("unexpected child table mismatch: %#v", mismatch)
		}
	}
}

func TestComputeDiff_NewTable(t *testing.T) {
	dialect := newMySQLDialect()
	reg := doctype.NewRegistry()
	dt := &doctype.DocType{
		Name: "Task",
		Fields: []doctype.Field{
			{Fieldname: "title", Fieldtype: "Data", Label: "Title"},
			{Fieldname: "status", Fieldtype: "Select", Label: "Status"},
		},
	}
	reg.Register(dt)

	// Empty live schema — everything is new.
	liveSchema := make(map[string]*TableInfo)

	diff := ComputeDiffFromRegistry(reg, liveSchema, dialect)
	if diff.IsEmpty() {
		t.Error("diff should not be empty for new doctype")
	}
	if len(diff.NewTables) != 1 {
		t.Errorf("NewTables = %v, want [tabTask]", diff.NewTables)
	}
	if diff.NewTables[0] != "tabTask" {
		t.Errorf("NewTables[0] = %q, want %q", diff.NewTables[0], "tabTask")
	}
}

func TestComputeDiff_AddNullableField(t *testing.T) {
	dialect := newMySQLDialect()

	// Registry has an additional field.
	reg := doctype.NewRegistry()
	dt := &doctype.DocType{
		Name: "Task",
		Fields: []doctype.Field{
			{Fieldname: "title", Fieldtype: "Data", Label: "Title"},
			{Fieldname: "description", Fieldtype: "Text", Label: "Description"},
		},
	}
	reg.Register(dt)

	// Live schema has the old version without 'description'.
	liveSchema := map[string]*TableInfo{
		"tabTask": {
			Name: "tabTask",
			Columns: map[string]*ColumnInfo{
				"name":  {Name: "name", Type: "VARCHAR(140)"},
				"owner": {Name: "owner", Type: "VARCHAR(140)"},
				"title": {Name: "title", Type: "VARCHAR(140)"},
			},
		},
	}

	diff := ComputeDiffFromRegistry(reg, liveSchema, dialect)
	if diff.IsEmpty() {
		t.Error("diff should not be empty")
	}
	if len(diff.NewTables) != 0 {
		t.Error("should not have new tables")
	}
	if len(diff.NewColumns["tabTask"]) != 1 {
		t.Fatalf("NewColumns[tabTask] = %v, want 1 column", diff.NewColumns["tabTask"])
	}
	if diff.NewColumns["tabTask"][0].Name != "description" {
		t.Errorf("column name = %q, want %q", diff.NewColumns["tabTask"][0].Name, "description")
	}
	if diff.NewColumns["tabTask"][0].Nullable != true {
		t.Error("new column should be nullable")
	}
}

func TestComputeDiff_DropField(t *testing.T) {
	dialect := newMySQLDialect()

	// Registry without a field that exists in the live schema.
	reg := doctype.NewRegistry()
	dt := &doctype.DocType{
		Name: "Task",
		Fields: []doctype.Field{
			{Fieldname: "title", Fieldtype: "Data", Label: "Title"},
		},
	}
	reg.Register(dt)

	liveSchema := map[string]*TableInfo{
		"tabTask": {
			Name: "tabTask",
			Columns: map[string]*ColumnInfo{
				"name":     {Name: "name", Type: "VARCHAR(140)"},
				"title":    {Name: "title", Type: "VARCHAR(140)"},
				"obsolete": {Name: "obsolete", Type: "VARCHAR(140)"},
			},
		},
	}

	diff := ComputeDiffFromRegistry(reg, liveSchema, dialect)
	if len(diff.Orphaned) != 1 {
		t.Fatalf("Orphaned = %v, want 1 orphaned column", diff.Orphaned)
	}
	if diff.Orphaned[0].Column != "obsolete" {
		t.Errorf("orphaned column = %q, want %q", diff.Orphaned[0].Column, "obsolete")
	}
	if diff.Orphaned[0].Table != "tabTask" {
		t.Errorf("orphaned table = %q, want %q", diff.Orphaned[0].Table, "tabTask")
	}
}

func TestComputeDiff_RenamedFrom(t *testing.T) {
	dialect := newMySQLDialect()

	// Registry field has renamed_from set.
	reg := doctype.NewRegistry()
	dt := &doctype.DocType{
		Name: "Task",
		Fields: []doctype.Field{
			{Fieldname: "full_name", Fieldtype: "Data", RenamedFrom: "old_name"},
		},
	}
	reg.Register(dt)

	// Live schema has the old column name.
	liveSchema := map[string]*TableInfo{
		"tabTask": {
			Name: "tabTask",
			Columns: map[string]*ColumnInfo{
				"name":     {Name: "name", Type: "VARCHAR(140)"},
				"old_name": {Name: "old_name", Type: "VARCHAR(140)"},
			},
		},
	}

	diff := ComputeDiffFromRegistry(reg, liveSchema, dialect)
	if len(diff.RenameColumns["tabTask"]) != 1 {
		t.Fatalf("RenameColumns = %v, want 1 rename", diff.RenameColumns["tabTask"])
	}
	if diff.RenameColumns["tabTask"][0].OldName != "old_name" {
		t.Errorf("OldName = %q, want %q", diff.RenameColumns["tabTask"][0].OldName, "old_name")
	}
	if diff.RenameColumns["tabTask"][0].NewName != "full_name" {
		t.Errorf("NewName = %q, want %q", diff.RenameColumns["tabTask"][0].NewName, "full_name")
	}
	if len(diff.NewColumns) != 0 {
		t.Error("should not have new columns when using renamed_from")
	}
}

func TestComputeDiff_NewIndex(t *testing.T) {
	dialect := newMySQLDialect()

	reg := doctype.NewRegistry()
	dt := &doctype.DocType{
		Name: "Task",
		Fields: []doctype.Field{
			{Fieldname: "email", Fieldtype: "Data", SearchIndex: true},
		},
	}
	reg.Register(dt)

	// Live schema has email column but no index on it.
	liveSchema := map[string]*TableInfo{
		"tabTask": {
			Name: "tabTask",
			Columns: map[string]*ColumnInfo{
				"name":  {Name: "name", Type: "VARCHAR(140)"},
				"email": {Name: "email", Type: "VARCHAR(140)", Indexed: false},
			},
		},
	}

	diff := ComputeDiffFromRegistry(reg, liveSchema, dialect)
	if len(diff.NewIndexes["tabTask"]) != 1 {
		t.Fatalf("NewIndexes = %v, want 1 index", diff.NewIndexes["tabTask"])
	}
	if diff.NewIndexes["tabTask"][0].Columns[0] != "email" {
		t.Errorf("index column = %q, want %q", diff.NewIndexes["tabTask"][0].Columns[0], "email")
	}
}

func TestComputeDiff_RelaxUniquePreservesSearchIndex(t *testing.T) {
	dialect := &db.LibSQLDialect{}
	dt := &doctype.DocType{
		Name: "Company",
		Fields: []doctype.Field{{
			Fieldname: "company_name", Fieldtype: "Data", SearchIndex: true, Unique: false,
		}},
	}
	live := map[string]*TableInfo{
		"tabCompany": {Name: "tabCompany", Columns: map[string]*ColumnInfo{
			"company_name": {Name: "company_name", Indexed: true, IndexNames: []string{"uq_tabCompany_company_name"}, UniqueIndexNames: []string{"uq_tabCompany_company_name"}},
		}},
	}

	diff := ComputeDiff([]*doctype.DocType{dt}, func(string) *doctype.DocType { return nil }, live, dialect)
	if got := diff.NewIndexes["tabCompany"]; len(got) != 1 || got[0].Unique || got[0].Columns[0] != "company_name" {
		t.Fatalf("NewIndexes = %#v, want one non-unique company_name index", got)
	}
	if len(diff.DropIndexes) != 1 || diff.DropIndexes[0].Name != "uq_tabCompany_company_name" {
		t.Fatalf("DropIndexes = %#v, want old unique index", diff.DropIndexes)
	}

	statements := diff.GenerateDDL([]*doctype.DocType{dt}, func(string) *doctype.DocType { return nil }, dialect)
	if len(statements) != 2 || !contains(statements[0], "CREATE INDEX IF NOT EXISTS") || !contains(statements[1], "DROP INDEX") {
		t.Fatalf("DDL = %#v, want replacement index created before old unique index is dropped", statements)
	}
}

func TestComputeDiff_UniqueFieldOnExistingTable(t *testing.T) {
	const table = "tabSale"
	unique := func(searchIndex bool) doctype.Field {
		return doctype.Field{Fieldname: "reference", Fieldtype: "Data", Unique: true, SearchIndex: searchIndex}
	}
	tests := []struct {
		name       string
		field      doctype.Field
		live       map[string]*ColumnInfo
		wantUnique int
		wantColumn bool
	}{
		{"existing column, unique, no search index, no index yet", unique(false), map[string]*ColumnInfo{"reference": {Name: "reference"}}, 1, false},
		{"existing column that already has a unique index", unique(false), map[string]*ColumnInfo{"reference": {Name: "reference", Indexed: true, UniqueIndexNames: []string{"uq_tabSale_reference"}}}, 0, false},
		{"new column that is unique", unique(false), map[string]*ColumnInfo{}, 1, true},
		{"new column that is unique and search-indexed", unique(true), map[string]*ColumnInfo{}, 1, true},
		{"existing search-indexed unique column is left to the search-index rule", unique(true), map[string]*ColumnInfo{"reference": {Name: "reference"}}, 1, false},
		{"new column that is not unique", doctype.Field{Fieldname: "note", Fieldtype: "Data"}, map[string]*ColumnInfo{}, 0, true},
		{"existing column that is not unique", doctype.Field{Fieldname: "note", Fieldtype: "Data"}, map[string]*ColumnInfo{"note": {Name: "note"}}, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dt := &doctype.DocType{Name: "Sale", Fields: []doctype.Field{tt.field}}
			live := map[string]*TableInfo{table: {Name: table, Columns: tt.live}}
			diff := ComputeDiff([]*doctype.DocType{dt}, func(string) *doctype.DocType { return dt }, live, newMySQLDialect())
			uniques := 0
			for _, idx := range diff.NewIndexes[table] {
				if idx.Unique {
					uniques++
					if len(idx.Columns) != 1 || idx.Columns[0] != tt.field.Fieldname {
						t.Fatalf("unique index on %v, want %s", idx.Columns, tt.field.Fieldname)
					}
				}
			}
			if uniques != tt.wantUnique {
				t.Fatalf("unique indexes = %d, want %d: %#v", uniques, tt.wantUnique, diff.NewIndexes[table])
			}
			if got := len(diff.NewColumns[table]) == 1; got != tt.wantColumn {
				t.Fatalf("adds a column = %v, want %v", got, tt.wantColumn)
			}
		})
	}
}

// A unique child field is enforced on the parent's child table, where the rows live.
func TestComputeDiff_UniqueChildField(t *testing.T) {
	const table = "tabSale__lines"
	line := func(unique bool) *doctype.DocType {
		return &doctype.DocType{Name: "Sale Line", IsChildTable: true, Fields: []doctype.Field{{Fieldname: "reference", Fieldtype: "Data", Unique: unique}}}
	}
	sale := &doctype.DocType{Name: "Sale", Fields: []doctype.Field{{Fieldname: "lines", Fieldtype: "Table", Options: "Sale Line"}}}
	indexed := map[string]*ColumnInfo{"reference": {Name: "reference", Indexed: true, UniqueIndexNames: []string{"uq_tabSale__lines_reference"}}}
	tests := []struct {
		name       string
		unique     bool
		live       *TableInfo
		wantCreate bool
		wantDrop   bool
	}{
		{"new child table", true, nil, true, false},
		{"existing child table without the index", true, &TableInfo{Name: table, Columns: map[string]*ColumnInfo{"reference": {Name: "reference"}}}, true, false},
		{"existing child table missing the column", true, &TableInfo{Name: table, Columns: map[string]*ColumnInfo{}}, true, false},
		{"index already there", true, &TableInfo{Name: table, Columns: indexed}, false, false},
		{"field no longer unique", false, &TableInfo{Name: table, Columns: indexed}, false, true},
		{"never unique", false, &TableInfo{Name: table, Columns: map[string]*ColumnInfo{"reference": {Name: "reference"}}}, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			child := line(tt.unique)
			live := map[string]*TableInfo{"tabSale": {Name: "tabSale", Columns: map[string]*ColumnInfo{"lines": {}}}}
			if tt.live != nil {
				live[table] = tt.live
			}
			dialect := newMySQLDialect()
			resolve := func(string) *doctype.DocType { return child }
			diff := ComputeDiff([]*doctype.DocType{sale}, resolve, live, dialect)
			created := slices.ContainsFunc(diff.NewIndexes[table], func(idx IndexAdd) bool { return idx.Unique })
			if created != tt.wantCreate {
				t.Fatalf("creates the unique index = %v, want %v: %#v", created, tt.wantCreate, diff.NewIndexes)
			}
			if dropped := len(diff.DropIndexes) == 1 && diff.DropIndexes[0].Name == "uq_tabSale__lines_reference"; dropped != tt.wantDrop {
				t.Fatalf("drops the unique index = %v, want %v: %#v", dropped, tt.wantDrop, diff.DropIndexes)
			}
			statements := diff.GenerateDDL([]*doctype.DocType{sale}, resolve, dialect)
			if tt.wantCreate && !contains(statements[len(statements)-1], "CREATE UNIQUE INDEX `uq_tabSale__lines_reference` ON `tabSale__lines`") {
				t.Fatalf("DDL = %#v, want the child table's unique index last", statements)
			}
		})
	}
}

// Every child table is indexed on parent: a new one when it is created, an existing one
// that has no index on parent at the next activation, and never twice.
func TestComputeDiff_ChildTableParentIndex(t *testing.T) {
	const table = "tabSale__lines"
	line := &doctype.DocType{Name: "Sale Line", IsChildTable: true, Fields: []doctype.Field{{Fieldname: "item", Fieldtype: "Data"}}}
	sale := &doctype.DocType{Name: "Sale", Fields: []doctype.Field{{Fieldname: "lines", Fieldtype: "Table", Options: "Sale Line"}}}
	existing := func(parentIndexed bool) *TableInfo {
		return &TableInfo{Name: table, Columns: map[string]*ColumnInfo{"parent": {Name: "parent", Indexed: parentIndexed}, "item": {Name: "item"}}}
	}
	for _, tt := range []struct {
		name string
		live *TableInfo
		want bool
	}{
		{"new child table", nil, true},
		{"existing child table without the index", existing(false), true},
		{"existing child table with an index on parent", existing(true), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			live := map[string]*TableInfo{"tabSale": {Name: "tabSale", Columns: map[string]*ColumnInfo{}}}
			if tt.live != nil {
				live[table] = tt.live
			}
			dialect := newMySQLDialect()
			resolve := func(string) *doctype.DocType { return line }
			statements := ComputeDiff([]*doctype.DocType{sale}, resolve, live, dialect).GenerateDDL([]*doctype.DocType{sale}, resolve, dialect)
			got := slices.Contains(statements, "CREATE INDEX `idx_tabSale__lines_parent` ON `tabSale__lines` (`parent`)")
			if got != tt.want {
				t.Fatalf("creates the parent index = %v, want %v: %#v", got, tt.want, statements)
			}
		})
	}
}

func TestComputeDiff_UniqueIndexIsCreatedAfterItsColumn(t *testing.T) {
	dt := &doctype.DocType{Name: "Sale", Fields: []doctype.Field{{Fieldname: "reference", Fieldtype: "Data", Unique: true}}}
	live := map[string]*TableInfo{"tabSale": {Name: "tabSale", Columns: map[string]*ColumnInfo{}}}
	dialect := newMySQLDialect()
	statements := ComputeDiff([]*doctype.DocType{dt}, func(string) *doctype.DocType { return dt }, live, dialect).
		GenerateDDL([]*doctype.DocType{dt}, func(string) *doctype.DocType { return dt }, dialect)
	if len(statements) != 2 || !contains(statements[0], "ADD COLUMN") || !contains(statements[1], "UNIQUE") {
		t.Fatalf("DDL = %#v, want the column added, then its unique index", statements)
	}
}

func TestAnalyzeImpact_SafeChanges(t *testing.T) {
	dialect := newMySQLDialect()
	reg := doctype.NewRegistry()
	database, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer database.Close()

	oldDT := &doctype.DocType{
		Name: "Task",
		Fields: []doctype.Field{
			{Fieldname: "title", Fieldtype: "Data"},
		},
	}
	reg.Register(oldDT)

	// Adding a nullable field with no default is safe.
	newDT := &doctype.DocType{
		Name: "Task",
		Fields: []doctype.Field{
			{Fieldname: "title", Fieldtype: "Data"},
			{Fieldname: "description", Fieldtype: "Text"},
		},
	}

	mock.ExpectQuery("SELECT COUNT\\(\\*\\) FROM `tabTask`").
		WillReturnRows(sqlmock.NewRows([]string{"count(*)"}).AddRow(5))

	preview := AnalyzeImpact(database, oldDT, newDT, reg, dialect)
	if len(preview.Blocked) != 0 {
		t.Errorf("Blocked = %v, want 0 blocked changes", preview.Blocked)
	}

	// Find the 'description' change.
	var found bool
	for _, c := range preview.Changes {
		if c.Field == "description" && c.Change == "Add field description (Text)" {
			found = true
			if c.Tier != "safe" {
				t.Errorf("description tier = %q, want %q", c.Tier, "safe")
			}
		}
	}
	if !found {
		t.Error("did not find 'description' field in changes")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}

func TestAnalyzeImpact_WarningChanges(t *testing.T) {
	dialect := newMySQLDialect()
	reg := doctype.NewRegistry()
	database, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer database.Close()

	oldDT := &doctype.DocType{
		Name: "Task",
		Fields: []doctype.Field{
			{Fieldname: "title", Fieldtype: "Data"},
		},
	}
	reg.Register(oldDT)

	// Adding a required field WITHOUT a default is a warning.
	newDT := &doctype.DocType{
		Name: "Task",
		Fields: []doctype.Field{
			{Fieldname: "title", Fieldtype: "Data"},
			{Fieldname: "mandatory_field", Fieldtype: "Data", Reqd: true},
		},
	}

	mock.ExpectQuery("SELECT COUNT\\(\\*\\) FROM `tabTask`").
		WillReturnRows(sqlmock.NewRows([]string{"count(*)"}).AddRow(10))

	preview := AnalyzeImpact(database, oldDT, newDT, reg, dialect)
	var found bool
	for _, c := range preview.Changes {
		if c.Field == "mandatory_field" {
			found = true
			if c.Tier != "warning" {
				t.Errorf("mandatory_field tier = %q, want %q", c.Tier, "warning")
			}
		}
	}
	if !found {
		t.Error("did not find 'mandatory_field' in changes")
	}
	if len(preview.Warnings) == 0 {
		t.Error("should have at least 1 warning")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}

func TestAnalyzeImpact_BlockedChanges(t *testing.T) {
	dialect := newMySQLDialect()
	reg := doctype.NewRegistry()
	database, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer database.Close()

	oldDT := &doctype.DocType{
		Name: "Task",
		Fields: []doctype.Field{
			{Fieldname: "qty", Fieldtype: "Int"},
		},
	}
	reg.Register(oldDT)

	// Changing a field type is blocked.
	newDT := &doctype.DocType{
		Name: "Task",
		Fields: []doctype.Field{
			{Fieldname: "qty", Fieldtype: "Float"},
		},
	}

	mock.ExpectQuery("SELECT COUNT\\(\\*\\) FROM `tabTask`").
		WillReturnRows(sqlmock.NewRows([]string{"count(*)"}).AddRow(3))

	preview := AnalyzeImpact(database, oldDT, newDT, reg, dialect)
	if len(preview.Blocked) == 0 {
		t.Error("should have at least 1 blocked change for type change")
	}
	for _, c := range preview.Blocked {
		if c.Field == "qty" && c.Change == "Change field type Int → Float" {
			if c.Tier != "blocked" {
				t.Errorf("tier = %q, want %q", c.Tier, "blocked")
			}
			return
		}
	}
	t.Error("did not find blocked 'qty' Int -> Float change")
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet expectations: %v", err)
	}
}

func TestAnalyzeImpact_NewDoctype(t *testing.T) {
	dialect := newMySQLDialect()
	reg := doctype.NewRegistry()

	newDT := &doctype.DocType{
		Name: "NewEntity",
		Fields: []doctype.Field{
			{Fieldname: "name", Fieldtype: "Data"},
		},
	}
	reg.Register(newDT)

	// oldDT is nil — new doctype, always safe.
	preview := AnalyzeImpact(nil, nil, newDT, reg, dialect)
	if len(preview.Blocked) != 0 {
		t.Errorf("Blocked = %v, want 0 for new doctype", preview.Blocked)
	}
	if len(preview.Warnings) != 0 {
		t.Errorf("Warnings = %v, want 0 for new doctype", preview.Warnings)
	}
	if len(preview.DDL) == 0 {
		t.Error("DDL should not be empty for new doctype")
	}
}

func TestGenerateDDL_CreateTable(t *testing.T) {
	dialect := newMySQLDialect()
	reg := doctype.NewRegistry()
	dt := &doctype.DocType{
		Name: "NewDoc",
		Fields: []doctype.Field{
			{Fieldname: "title", Fieldtype: "Data"},
		},
	}
	reg.Register(dt)

	diff := &Diff{
		NewTables: []string{"tabNewDoc"},
	}

	ddl := diff.GenerateDDLFromRegistry(reg, dialect)
	if len(ddl) == 0 {
		t.Fatal("GenerateDDL returned empty statements")
	}
	if !contains(ddl[0], "CREATE TABLE") {
		t.Errorf("first DDL = %q..., want CREATE TABLE", ddl[0][:20])
	}
	if !contains(ddl[0], "`tabNewDoc`") {
		t.Errorf("first DDL should contain tabNewDoc, got: %s", ddl[0])
	}
}

func TestGenerateDDL_AddColumn(t *testing.T) {
	dialect := newMySQLDialect()
	reg := doctype.NewRegistry()
	dt := &doctype.DocType{
		Name: "ExistingDoc",
		Fields: []doctype.Field{
			{Fieldname: "title", Fieldtype: "Data"},
		},
	}
	reg.Register(dt)

	diff := &Diff{
		NewColumns: map[string][]ColumnAdd{
			"tabExistingDoc": {
				{Name: "new_col", Type: "VARCHAR(140)", Nullable: true},
			},
		},
	}

	ddl := diff.GenerateDDLFromRegistry(reg, dialect)
	if len(ddl) == 0 {
		t.Fatal("GenerateDDL returned empty statements")
	}
	if !contains(ddl[0], "ALTER TABLE") {
		t.Errorf("first DDL = %q..., want ALTER TABLE", ddl[0][:15])
	}
	if !contains(ddl[0], "ADD COLUMN") {
		t.Errorf("should contain ADD COLUMN, got: %s", ddl[0])
	}
	if !contains(ddl[0], "new_col") {
		t.Errorf("should contain new_col, got: %s", ddl[0])
	}
}

func TestDiffIsEmpty(t *testing.T) {
	tests := []struct {
		name  string
		diff  *Diff
		empty bool
	}{
		{
			name:  "empty diff",
			diff:  &Diff{},
			empty: true,
		},
		{
			name:  "new tables",
			diff:  &Diff{NewTables: []string{"tabX"}},
			empty: false,
		},
		{
			name:  "new columns",
			diff:  &Diff{NewColumns: map[string][]ColumnAdd{"tabX": {{Name: "c"}}}},
			empty: false,
		},
		{
			name:  "new indexes",
			diff:  &Diff{NewIndexes: map[string][]IndexAdd{"tabX": {{Columns: []string{"c"}}}}},
			empty: false,
		},
		{
			name:  "renamed columns",
			diff:  &Diff{RenameColumns: map[string][]ColumnRename{"tabX": {{OldName: "a", NewName: "b"}}}},
			empty: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.diff.IsEmpty()
			if got != tt.empty {
				t.Errorf("IsEmpty() = %v, want %v", got, tt.empty)
			}
		})
	}
}

// contains reports whether substr is in s.
func contains(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// Ensure the package compiles without unused import errors.
var _ = sql.Open
