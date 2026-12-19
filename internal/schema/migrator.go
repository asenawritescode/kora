// Package schema manages database schema migration.
// It compares the DocType registry against the live database schema
// and generates/applies DDL to make them match.
//
// Activation plans the DDL for a config snapshot by diffing it against the
// live schema; a stored change_list from doctype/dialect_macros.go only adds
// the explicit field and table removals the live diff cannot infer.
package schema

import (
	"database/sql"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
)

// ColumnInfo represents a column in the live database schema.
type ColumnInfo struct {
	Name             string
	Type             string
	Nullable         bool
	Default          sql.NullString
	Indexed          bool
	IndexNames       []string // names of indexes covering this column (for old→new name migration)
	UniqueIndexNames []string
}

// TableInfo represents a table in the live database schema.
type TableInfo struct {
	Name    string
	Columns map[string]*ColumnInfo
}

// IndexDrop describes an index to be dropped.
type IndexDrop struct {
	Table string
	Name  string
}

// Diff represents the difference between the registry and the live schema.
type Diff struct {
	NewTables     []string                  // Tables to CREATE
	NewColumns    map[string][]ColumnAdd    // Table → columns to ADD
	NewIndexes    map[string][]IndexAdd     // Table → indexes to CREATE
	DropIndexes   []IndexDrop               // Indexes to DROP (old-style names)
	RenameColumns map[string][]ColumnRename // Table → columns to RENAME
	RelaxColumns  map[string][]ColumnRelax  // Table → NOT NULL columns whose field is now optional
	Orphaned      []OrphanedColumn          // Columns in DB but not in registry
}

// ColumnRelax is an existing NOT NULL column whose field is no longer
// required, so it must accept NULL like a new workspace's column does.
type ColumnRelax struct {
	Field    doctype.Field
	LiveType string
}

// SchemaInspection contains the non-mutating schema plan for a tenant.
// DDL lists changes the migrator can apply; Orphaned columns are reported
// separately because the migrator deliberately does not drop them.
type SchemaInspection struct {
	Diff       *Diff
	DDL        []string
	Mismatches []ColumnMismatch
}

// ColumnMismatch is an observed difference between a configured field and its
// live column. Inspection reports these differences but does not infer an
// ALTER statement because type and nullability changes can be data-breaking.
type ColumnMismatch struct {
	Table    string
	Column   string
	Property string
	Expected string
	Actual   string
}

// InspectSiteSchema compares the target DocTypes with the live tenant schema
// without applying any DDL. It is suitable for CI or deployment preflight
// checks when called with read-only database credentials.
func InspectSiteSchema(database *sql.DB, dbName string, registry *doctype.Registry, dialect db.Dialect) (*SchemaInspection, error) {
	if database == nil || registry == nil || dialect == nil {
		return nil, fmt.Errorf("schema inspection requires a database, registry, and dialect")
	}
	liveSchema, err := LoadLiveSchema(database, dbName, dialect)
	if err != nil {
		return nil, fmt.Errorf("loading live schema: %w", err)
	}
	doctypeList := registry.All()
	diff := ComputeDiff(doctypeList, registry.Get, liveSchema, dialect)
	return &SchemaInspection{
		Diff:       diff,
		DDL:        diff.GenerateDDL(doctypeList, registry.Get, dialect),
		Mismatches: inspectColumnMismatches(doctypeList, liveSchema, dialect),
	}, nil
}

func inspectColumnMismatches(doctypes []*doctype.DocType, liveSchema map[string]*TableInfo, dialect db.Dialect) []ColumnMismatch {
	var mismatches []ColumnMismatch
	doctypeByName := make(map[string]*doctype.DocType, len(doctypes))
	for _, dt := range doctypes {
		if dt != nil {
			doctypeByName[dt.Name] = dt
		}
	}
	inspect := func(tableName string, dt *doctype.DocType) {
		if dt == nil {
			return
		}
		liveTable := liveSchema[tableName]
		if liveTable == nil {
			return
		}
		for _, field := range dt.DataFields() {
			if field.Fieldtype == "Table" {
				continue
			}
			liveColumn := liveTable.Columns[field.Fieldname]
			if liveColumn == nil {
				continue // Missing columns are represented in Diff and its DDL.
			}
			expectedType := dialect.ColumnType(&field)
			if !sameColumnType(expectedType, liveColumn.Type) {
				mismatches = append(mismatches, ColumnMismatch{
					Table: tableName, Column: field.Fieldname, Property: "type",
					Expected: expectedType, Actual: liveColumn.Type,
				})
			}
			expectedNullable := !field.Reqd
			if liveColumn.Nullable != expectedNullable {
				mismatches = append(mismatches, ColumnMismatch{
					Table: tableName, Column: field.Fieldname, Property: "nullability",
					Expected: fmt.Sprintf("nullable=%t", expectedNullable),
					Actual:   fmt.Sprintf("nullable=%t", liveColumn.Nullable),
				})
			}
		}
	}
	for _, dt := range doctypes {
		if dt == nil || dt.IsChildTable {
			continue
		}
		inspect(dt.RawTableName(), dt)
		for _, field := range dt.TableFields() {
			inspect(dt.RawChildTableName(field.Fieldname), doctypeByName[field.Options])
		}
	}
	return mismatches
}

// columnTypeFamily normalizes the type names returned by supported SQL
// dialects. Width and numeric precision are compared separately where the
// dialect exposes them.
func columnTypeFamily(raw string) string {
	typ := strings.ToLower(strings.TrimSpace(raw))
	typ = strings.ReplaceAll(typ, " without time zone", "")
	switch {
	case strings.Contains(typ, "character varying"), strings.HasPrefix(typ, "varchar"):
		return "varchar"
	case strings.Contains(typ, "timestamp"), strings.HasPrefix(typ, "datetime"):
		return "timestamp"
	case strings.HasPrefix(typ, "time"):
		return "time"
	case strings.HasPrefix(typ, "tinyint(1)"), typ == "boolean", typ == "bool":
		return "boolean"
	case strings.HasPrefix(typ, "bigint"), strings.HasPrefix(typ, "integer"), strings.HasPrefix(typ, "int"), strings.HasPrefix(typ, "smallint"):
		return "integer"
	case strings.HasPrefix(typ, "decimal"), strings.HasPrefix(typ, "numeric"):
		return "decimal"
	case strings.HasPrefix(typ, "real"), strings.HasPrefix(typ, "double"), strings.HasPrefix(typ, "float"):
		return "real"
	case strings.HasPrefix(typ, "json"):
		return "json"
	case strings.HasPrefix(typ, "text"), strings.HasPrefix(typ, "longtext"):
		return "text"
	case strings.HasPrefix(typ, "date"):
		return "date"
	default:
		return typ
	}
}

func sameColumnType(expected, actual string) bool {
	expectedFamily, actualFamily := columnTypeFamily(expected), columnTypeFamily(actual)
	if expectedFamily != actualFamily {
		return false
	}
	switch expectedFamily {
	case "varchar", "decimal":
		expectedParameters, actualParameters := columnTypeParameters(expected), columnTypeParameters(actual)
		return expectedParameters == "" || actualParameters == "" || expectedParameters == actualParameters
	default:
		return true
	}
}

func columnTypeParameters(raw string) string {
	open := strings.IndexByte(raw, '(')
	close := strings.LastIndexByte(raw, ')')
	if open < 0 || close <= open {
		return ""
	}
	return strings.TrimSpace(raw[open+1 : close])
}

// ColumnAdd describes a column to be added to an existing table.
type ColumnAdd struct {
	Name     string
	Type     string
	Nullable bool
	Default  string
}

// ColumnRename describes a column to be renamed (from renamed_from).
type ColumnRename struct {
	OldName string
	NewName string
}

// IndexAdd describes an index to be created.
type IndexAdd struct {
	Table   string
	Columns []string
	Unique  bool
	Search  bool
}

// OrphanedColumn is a column that exists in the database but not in the registry.
type OrphanedColumn struct {
	Table  string
	Column string
}

// LoadLiveSchema reads the current database schema using the dialect.
// Delegates to db.Dialect.LoadSchema and converts to the local TableInfo format.
func LoadLiveSchema(database *sql.DB, dbName string, dialect db.Dialect) (map[string]*TableInfo, error) {
	liveSchema, err := dialect.LoadSchema(database, dbName)
	if err != nil {
		return nil, fmt.Errorf("loading schema: %w", err)
	}

	tables := make(map[string]*TableInfo)
	for _, lt := range liveSchema.Tables {
		cols := make(map[string]*ColumnInfo)
		for _, lc := range lt.Columns {
			cols[lc.Name] = &ColumnInfo{
				Name:     lc.Name,
				Type:     lc.Type,
				Nullable: lc.IsNullable,
				Default:  sql.NullString{String: lc.DefaultValue, Valid: lc.DefaultValue != ""},
			}
		}
		// Mark indexed columns and record index names for migration detection.
		for _, idx := range lt.Indexes {
			for _, idxCol := range idx.Columns {
				if col, ok := cols[idxCol]; ok {
					col.Indexed = true
					col.IndexNames = append(col.IndexNames, idx.Name)
					if idx.IsUnique {
						col.UniqueIndexNames = append(col.UniqueIndexNames, idx.Name)
					}
				}
			}
		}
		tables[lt.Name] = &TableInfo{Name: lt.Name, Columns: cols}
	}

	return tables, nil
}

// ComputeDiff compares a set of DocTypes against the live database schema
// and produces a Diff of changes needed.
// doctypes is the target config (from the snapshot being activated).
// getDocType looks up a DocType by name (for child table resolution).
func ComputeDiff(doctypes []*doctype.DocType, getDocType func(string) *doctype.DocType, liveSchema map[string]*TableInfo, dialect db.SchemaDialect) *Diff {
	diff := &Diff{
		NewColumns:    make(map[string][]ColumnAdd),
		NewIndexes:    make(map[string][]IndexAdd),
		RenameColumns: make(map[string][]ColumnRename),
		RelaxColumns:  make(map[string][]ColumnRelax),
	}
	limit := db.LimitOf(dialect)

	for _, dt := range doctypes {
		tableName := dt.RawTableName()
		liveTable, exists := liveSchema[tableName]

		if !exists {
			// Table doesn't exist — needs to be created.
			diff.NewTables = append(diff.NewTables, tableName)
			continue
		}

		// Check for new columns. Handle renames (renamed_from).
		for _, field := range dt.DataFields() {
			if field.Fieldtype == "Table" {
				// Table fields are handled as separate child tables.
				continue
			}
			if _, exists := liveTable.Columns[field.Fieldname]; !exists {
				// If the field has renamed_from and the old column exists, use RENAME instead of ADD.
				if field.RenamedFrom != "" {
					if _, oldExists := liveTable.Columns[field.RenamedFrom]; oldExists {
						diff.RenameColumns[tableName] = append(diff.RenameColumns[tableName], ColumnRename{
							OldName: field.RenamedFrom,
							NewName: field.Fieldname,
						})
						continue
					}
				}
				colAdd := ColumnAdd{
					Name:     field.Fieldname,
					Type:     dialect.ColumnType(&field),
					Nullable: !field.Reqd,
				}
				colAdd.Default = storedDefault(field.Fieldtype, field.Default)
				diff.NewColumns[tableName] = append(diff.NewColumns[tableName], colAdd)
			}
		}

		// Check for new indexes and detect old-style index names that need migration.
		for _, field := range dt.DataFields() {
			if field.SearchIndex && field.IsDataField() {
				col, exists := liveTable.Columns[field.Fieldname]
				if !exists {
					continue
				}

				expectedIdx := db.GeneratedIndex{Kind: db.PlainIndex, Table: tableName, Field: field.Fieldname}
				searchIdx := db.GeneratedIndex{Kind: db.SearchIndex, Table: tableName, Field: field.Fieldname}
				_, searchable := dialect.(db.SearchIndexDialect)
				expectedUq := db.GeneratedIndex{Kind: db.UniqueIndex, Table: tableName, Field: field.Fieldname}
				oldIdxName := fmt.Sprintf("idx_%s", field.Fieldname)
				oldUqName := fmt.Sprintf("uq_%s", field.Fieldname)
				hasNewStyle := false
				hasSearchStyle := false
				var oldStyleName string
				for _, idxName := range col.IndexNames {
					if expectedIdx.Matches(idxName, limit) || expectedUq.Matches(idxName, limit) || (searchable && searchIdx.Matches(idxName, limit)) {
						hasNewStyle = true
					}
					if searchable && searchIdx.Matches(idxName, limit) {
						hasSearchStyle = true
					}
					if idxName == oldIdxName || idxName == oldUqName {
						oldStyleName = idxName
					}
				}
				if searchable {
					if !hasSearchStyle {
						diff.NewIndexes[tableName] = append(diff.NewIndexes[tableName], IndexAdd{Table: tableName, Columns: []string{field.Fieldname}, Search: true})
					}
					if field.Unique {
						if _, hasUniqueStyle := expectedUq.Find(col.UniqueIndexNames, limit); !hasUniqueStyle {
							diff.NewIndexes[tableName] = append(diff.NewIndexes[tableName], IndexAdd{Table: tableName, Columns: []string{field.Fieldname}, Unique: true})
						}
					}
				} else if !col.Indexed || (!hasNewStyle && oldStyleName != "") {
					diff.NewIndexes[tableName] = append(diff.NewIndexes[tableName], IndexAdd{Table: tableName, Columns: []string{field.Fieldname}, Unique: field.Unique})
				}
				if oldStyleName != "" {
					diff.DropIndexes = append(diff.DropIndexes, IndexDrop{Table: tableName, Name: oldStyleName})
				}
			}

			// Unique constraints are independent of search indexing. When a
			// uniqueness rule is relaxed, retain a search index but remove the
			// generated unique index after the replacement is created.
			if field.IsDataField() && !field.Unique {
				col, exists := liveTable.Columns[field.Fieldname]
				if !exists {
					continue
				}
				_, searchable := dialect.(db.SearchIndexDialect)
				_, hasExpectedIndex := db.GeneratedIndex{Kind: db.PlainIndex, Table: tableName, Field: field.Fieldname}.Find(col.IndexNames, limit)
				if !hasExpectedIndex && searchable {
					_, hasExpectedIndex = db.GeneratedIndex{Kind: db.SearchIndex, Table: tableName, Field: field.Fieldname}.Find(col.IndexNames, limit)
				}
				uqName, hasExpectedUnique := db.GeneratedIndex{Kind: db.UniqueIndex, Table: tableName, Field: field.Fieldname}.Find(col.UniqueIndexNames, limit)
				if hasExpectedUnique && field.SearchIndex && !hasExpectedIndex && !searchable {
					diff.NewIndexes[tableName] = append(diff.NewIndexes[tableName], IndexAdd{Table: tableName, Columns: []string{field.Fieldname}})
				}
				if hasExpectedUnique {
					diff.DropIndexes = append(diff.DropIndexes, IndexDrop{Table: tableName, Name: uqName})
				}
			}
		}

		diff.addMissingUniqueIndexes(tableName, dt, liveTable)
		diff.addRelaxedColumns(tableName, dt.DataFields(), liveTable, dialect)

		diff.addOrphanedColumns(tableName, dt, liveTable)
	}

	// Check for child tables (separate from main loop — applies even when parent is new).
	for _, dt := range doctypes {
		for _, field := range dt.TableFields() {
			childTableName := dt.RawChildTableName(field.Fieldname)
			childDT := getDocType(field.Options)
			if _, exists := liveSchema[childTableName]; !exists {
				// Child table doesn't exist yet. Only create it if the child
				// doctype is available (otherwise defer until child is activated).
				if childDT == nil {
					slog.Warn("schema: deferring child table creation — child doctype not yet activated",
						"child_table", childTableName, "parent", dt.Name, "field", field.Fieldname)
					continue
				}
				// Avoid duplicate entries.
				if !slices.Contains(diff.NewTables, childTableName) {
					diff.addChildTable(childTableName, childDT)
				}
			} else if childDT != nil {
				// Child table already exists AND child doctype is now available.
				diff.addChildColumns(childTableName, childDT, liveSchema[childTableName], dialect)
			}
		}
	}

	return diff
}

// IsEmpty returns true if there are no changes to apply.
func (d *Diff) IsEmpty() bool {
	return len(d.NewTables) == 0 && len(d.NewColumns) == 0 && len(d.NewIndexes) == 0 && len(d.RenameColumns) == 0 && len(d.RelaxColumns) == 0
}

// GenerateDDL produces the SQL statements to apply the diff.
// doctypes is the target config, getDocType looks up child doctypes by name.
func (d *Diff) GenerateDDL(doctypes []*doctype.DocType, getDocType func(string) *doctype.DocType, dialect db.Dialect) []string {
	var statements []string

	// CREATE TABLE statements.
	for _, tableName := range d.NewTables {
		// Find the DocType for this table and use dialect DDL.
		var foundDT *doctype.DocType
		for _, dt := range doctypes {
			if dt.RawTableName() == tableName {
				foundDT = dt
				break
			}
		}
		if foundDT != nil {
			statements = append(statements, dialect.CreateTable(foundDT)...)
		} else {
			ddl := generateCreateTableForDoctypes(tableName, doctypes, getDocType, dialect)
			if ddl != "" {
				statements = append(statements, ddl)
			}
		}
	}

	// ALTER TABLE ADD COLUMN statements.
	for tableName, cols := range d.NewColumns {
		for _, col := range cols {
			var stmt string
			var foundF *doctype.Field
			for _, dt := range doctypes {
				if dt.RawTableName() == tableName {
					if f := dt.GetField(col.Name); f != nil {
						foundF = f
					}
					break
				}
			}
			if foundF != nil {
				stmt = dialect.AddColumn(tableName, foundF)
			} else {
				stmt = generateAddColumn(tableName, col, dialect)
			}
			statements = append(statements, stmt)
		}
	}

	// ALTER TABLE RENAME COLUMN statements (from renamed_from).
	for tableName, renames := range d.RenameColumns {
		for _, r := range renames {
			stmt := dialect.RenameColumn(tableName, r.OldName, r.NewName)
			statements = append(statements, stmt)
		}
	}

	statements = append(statements, d.relaxDDL(dialect)...)

	// CREATE INDEX statements.
	for tableName, idxs := range d.NewIndexes {
		for _, idx := range idxs {
			var stmt string
			if idx.Search {
				if searchDialect, ok := dialect.(db.SearchIndexDialect); ok {
					stmt = searchDialect.CreateSearchIndex(tableName, idx.Columns[0])
				} else {
					stmt = dialect.CreateIndex(tableName, idx.Columns[0], false)
				}
			} else {
				stmt = dialect.CreateIndex(tableName, idx.Columns[0], idx.Unique)
			}
			statements = append(statements, stmt)
		}
	}

	// Drop deprecated indexes after replacements are present. This handles
	// both old-style names and unique-to-non-unique changes without a period
	// where the field has no supporting index.
	for _, idx := range d.DropIndexes {
		stmt := dialect.DropIndex(idx.Table, idx.Name)
		statements = append(statements, stmt)
	}

	return statements
}

// generateCreateTable is a backward-compat wrapper. Prefer generateCreateTableForDoctypes.
func generateCreateTable(tableName string, registry *doctype.Registry, dialect db.Dialect) string {
	return generateCreateTableForDoctypes(tableName, registry.All(), registry.Get, dialect)
}

func generateCreateTableForDoctypes(tableName string, doctypes []*doctype.DocType, getDocType func(string) *doctype.DocType, dialect db.Dialect) string {
	// Determine if this is a regular table or a child table.
	var dt *doctype.DocType
	var isChild bool
	var parentDT *doctype.DocType
	var parentField string

	for _, d := range doctypes {
		if d.RawTableName() == tableName {
			dt = d
			break
		}
		// Check child tables.
		for _, f := range d.TableFields() {
			if d.RawChildTableName(f.Fieldname) == tableName {
				isChild = true
				parentDT = d
				parentField = f.Fieldname
				dt = getDocType(f.Options)
				break
			}
		}
		if dt != nil {
			break
		}
	}

	// If this is a child table but the child doctype doesn't exist yet,
	// log a warning and skip — the table will be created when the child
	// doctype is activated, with full column information available.
	if isChild && dt == nil {
		slog.Warn("schema: skipping child table creation — child doctype not yet activated",
			"child_table", tableName,
			"parent", parentDT.Name,
			"field", parentField)
		return ""
	}

	// Use quoted table name for SQL.
	sqlTableName := dialect.QuoteIdent(tableName)

	var cols []string

	// System columns from dialect.
	cols = append(cols, dialect.SystemColumnDDL()...)

	// Child table system columns.
	if isChild {
		_ = parentDT
		_ = parentField
		cols = append(cols, dialect.ChildColumnDDL()...)
	}

	// Data columns from the DocType.
	if dt != nil {
		for _, f := range dt.DataFields() {
			if f.Fieldtype == "Table" {
				continue
			}
			dbType := dialect.ColumnType(&f)
			if dbType == "" {
				continue
			}
			nullable := ""
			if !f.Reqd {
				nullable = " DEFAULT NULL"
			} else {
				nullable = " NOT NULL"
			}
			if def := storedDefault(f.Fieldtype, f.Default); def != "" && f.Reqd {
				nullable = fmt.Sprintf(" NOT NULL DEFAULT '%s'", escapeSQL(def))
			} else if def != "" {
				nullable = fmt.Sprintf(" DEFAULT '%s'", escapeSQL(def))
			}
			cols = append(cols, fmt.Sprintf("%s %s%s", dialect.QuoteIdent(f.Fieldname), dbType, nullable))
		}
	}

	// Primary key.
	cols = append(cols, "PRIMARY KEY (name)")

	suffix := dialect.TableSuffix()
	if suffix != "" {
		suffix = " " + suffix
	}
	return fmt.Sprintf("CREATE TABLE %s (\n  %s\n)%s",
		sqlTableName, strings.Join(cols, ",\n  "), suffix)
}

func generateAddColumn(tableName string, col ColumnAdd, dialect db.Dialect) string {
	nullable := ""
	if !col.Nullable {
		nullable = " NOT NULL"
	}
	if col.Default != "" {
		if col.Nullable {
			nullable = fmt.Sprintf(" DEFAULT '%s'", escapeSQL(col.Default))
		} else {
			nullable = fmt.Sprintf(" NOT NULL DEFAULT '%s'", escapeSQL(col.Default))
		}
	}
	return fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s%s", dialect.QuoteIdent(tableName), dialect.QuoteIdent(col.Name), col.Type, nullable)
}

// storedDefault is the default the database enforces for a field. An
// ORM-filled default (Date "today", Datetime "now") is applied on insert, so
// the column gets none: an existing row keeps no value, and a required field
// with one is a Warning, like a required field with no default.
func storedDefault(fieldtype string, def string) string {
	if db.ORMFilledDefault(fieldtype, def) {
		return ""
	}
	return def
}

func escapeSQL(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

// ApplyDDL executes the DDL statements against the database.
// Uses the dialect's ExecuteBatch for atomic execution (single HTTP
// round-trip for LibSQL, single transaction for MySQL/SQLite).
func ApplyDDL(db *sql.DB, statements []string, dialect db.Dialect) error {
	if len(statements) == 0 {
		return nil
	}
	return dialect.ExecuteBatch(db, statements)
}

// MigrateSite computes the schema diff for a site and applies it.
// newDoctypes is the target config (from the snapshot being activated).
// existingDoctypes is used for child-table lookups (finding child DocTypes
// by name). The registry itself is NOT mutated — callers update it after
// successful migration.
func MigrateSite(database *sql.DB, dbName string, newDoctypes []*doctype.DocType, existingDoctypes *doctype.Registry, dialect db.Dialect) error {
	liveSchema, err := LoadLiveSchema(database, dbName, dialect)
	if err != nil {
		return fmt.Errorf("loading live schema: %w", err)
	}

	diff := ComputeDiff(newDoctypes, existingDoctypes.Get, liveSchema, dialect)
	if diff.IsEmpty() {
		slog.Info("schema is up to date, no migrations needed")
		return nil
	}

	slog.Info("schema diff computed",
		"new_tables", len(diff.NewTables),
		"new_columns", len(diff.NewColumns),
		"new_indexes", len(diff.NewIndexes),
		"renamed_columns", len(diff.RenameColumns),
		"orphaned_columns", len(diff.Orphaned),
	)

	ddl := diff.GenerateDDL(newDoctypes, existingDoctypes.Get, dialect)
	for _, stmt := range ddl {
		slog.Info("DDL", "sql", stmt)
	}

	return ApplyDDL(database, ddl, dialect)
}

// TieredChange describes a single schema change with its safety classification.
type TieredChange struct {
	Tier    string `json:"tier"` // "safe", "warning", "blocked"
	DocType string `json:"doctype"`
	Field   string `json:"field,omitempty"`
	Change  string `json:"change"`
	Rows    int    `json:"rows"`
	DDL     string `json:"ddl,omitempty"`
	Message string `json:"message"`
}

// ActivationPreview contains the full impact analysis for activating a config change.
type ActivationPreview struct {
	DDL      []string       `json:"ddl"`
	Changes  []TieredChange `json:"changes"`
	Blocked  []TieredChange `json:"blocked"`
	Warnings []TieredChange `json:"warnings"`
}

// AnalyzeImpact compares a proposed doctype against the existing one (if any)
// and classifies each change into safety tiers. It also counts affected rows.
func AnalyzeImpact(database *sql.DB, oldDT, newDT *doctype.DocType, reg *doctype.Registry, dialect db.Dialect) *ActivationPreview {
	preview := &ActivationPreview{}

	if oldDT == nil {
		// New doctype — always safe.
		tableName := newDT.RawTableName()
		preview.Changes = append(preview.Changes, TieredChange{
			Tier:    "safe",
			DocType: newDT.Name,
			Change:  "Create new doctype",
			Message: "New table will be created",
		})
		ddl := generateCreateTable(tableName, reg, dialect)
		preview.DDL = append(preview.DDL, ddl)

		// Also check child tables.
		for _, f := range newDT.TableFields() {
			childDT := reg.Get(f.Options)
			if childDT != nil {
				childTableName := newDT.RawChildTableName(f.Fieldname)
				childDDL := generateCreateTable(childTableName, reg, dialect)
				preview.DDL = append(preview.DDL, childDDL)
			}
		}
		return preview
	}

	// Count existing rows.
	var rowCount int
	tableName := oldDT.RawTableName()
	query := "SELECT COUNT(*) FROM " + dialect.QuoteIdent(tableName)
	_ = database.QueryRow(query).Scan(&rowCount)

	// Build field maps.
	oldFields := make(map[string]*doctype.Field)
	newFields := make(map[string]*doctype.Field)
	for i := range oldDT.Fields {
		oldFields[oldDT.Fields[i].Fieldname] = &oldDT.Fields[i]
	}
	for i := range newDT.Fields {
		newFields[newDT.Fields[i].Fieldname] = &newDT.Fields[i]
	}

	// Detect added fields.
	for name, f := range newFields {
		if _, exists := oldFields[name]; !exists {
			change, ddl := addedFieldChange(oldDT, name, f, rowCount, dialect)
			preview.DDL = append(preview.DDL, ddl)
			preview.Changes = append(preview.Changes, change)
		}
	}

	// Detect removed/orphaned fields.
	for name, f := range oldFields {
		if _, exists := newFields[name]; !exists {
			change := TieredChange{
				Tier:    "warning",
				DocType: oldDT.Name,
				Field:   name,
				Change:  fmt.Sprintf("Remove field %s (%s)", name, f.Fieldtype),
				Rows:    rowCount,
				Message: fmt.Sprintf("Column '%s' will be orphaned — %d rows of data preserved but hidden", name, rowCount),
			}
			preview.Changes = append(preview.Changes, change)
		}
	}

	// Detect type changes.
	for name, newF := range newFields {
		oldF, exists := oldFields[name]
		if !exists {
			continue
		}
		if change, ok := typeChange(oldDT, oldF, newF, rowCount, dialect); ok {
			preview.Changes = append(preview.Changes, change)
		}
		if change, ok := requirednessChange(oldDT, oldF, newF, rowCount, dialect); ok {
			preview.Changes = append(preview.Changes, change)
			if change.DDL != "" {
				preview.DDL = append(preview.DDL, change.DDL)
			}
		}
	}

	// Classify into blocked/warnings.
	for _, c := range preview.Changes {
		switch c.Tier {
		case "blocked":
			preview.Blocked = append(preview.Blocked, c)
		case "warning":
			preview.Warnings = append(preview.Warnings, c)
		}
	}

	return preview
}

// typeChange classifies a field whose fieldtype changed. The change is blocked because it needs a data
// conversion, unless it only relabels login text (see relabelsLoginText).
func typeChange(oldDT *doctype.DocType, oldF, newF *doctype.Field, rowCount int, dialect db.Dialect) (TieredChange, bool) {
	if oldF.Fieldtype == newF.Fieldtype || relabelsLoginText(oldF, newF, dialect) {
		return TieredChange{}, false
	}
	return TieredChange{
		Tier:    "blocked",
		DocType: oldDT.Name,
		Field:   newF.Fieldname,
		Change:  fmt.Sprintf("Change field type %s → %s", oldF.Fieldtype, newF.Fieldtype),
		Rows:    rowCount,
		Message: fmt.Sprintf("Type change from %s to %s requires data conversion for %d rows", oldF.Fieldtype, newF.Fieldtype, rowCount),
	}, true
}

// relabelsLoginText reports whether a Data field and a User field are relabelled into one another without
// converting data. A User field stores a login, which is the text a Data field already holds, and both
// share one column type, so no row changes and the change is not a blocked type conversion.
func relabelsLoginText(oldF, newF *doctype.Field, dialect db.Dialect) bool {
	loginText := func(fieldtype string) bool { return fieldtype == "Data" || fieldtype == "User" }
	if !loginText(oldF.Fieldtype) || !loginText(newF.Fieldtype) {
		return false
	}
	return dialect.ColumnType(oldF) == dialect.ColumnType(newF)
}

// requirednessChange classifies a field whose required flag changed. Making a
// field optional is safe: its column only starts accepting NULL. Making it
// required is safe only when a stored default backfills existing rows.
func requirednessChange(oldDT *doctype.DocType, oldF, newF *doctype.Field, rowCount int, dialect db.Dialect) (TieredChange, bool) {
	change := TieredChange{DocType: oldDT.Name, Field: newF.Fieldname, Rows: rowCount}
	switch {
	case oldF.Reqd && !newF.Reqd:
		change.Tier = "safe"
		change.Change = "Field is now optional"
		change.Message = "Column will accept empty values"
		if nullable, ok := dialect.(db.NullableColumnDialect); ok {
			change.DDL = nullable.DropNotNull(oldDT.RawTableName(), newF, "")
		}
	case !oldF.Reqd && newF.Reqd:
		change.Change = "Field is now required"
		if storedDefault(newF.Fieldtype, newF.Default) != "" {
			change.Tier = "safe"
			change.Message = fmt.Sprintf("%d rows backfilled with default", rowCount)
		} else {
			change.Tier = "warning"
			change.Message = fmt.Sprintf("%d rows may have empty values", rowCount)
		}
	default:
		return change, false
	}
	return change, true
}

// addedFieldChange classifies a field added to an existing doctype and builds
// its ADD COLUMN statement. A required field with no stored default is a
// Warning, because existing rows get no value; any other added field is safe.
func addedFieldChange(oldDT *doctype.DocType, name string, f *doctype.Field, rowCount int, dialect db.Dialect) (TieredChange, string) {
	change := TieredChange{
		DocType: oldDT.Name,
		Field:   name,
		Change:  fmt.Sprintf("Add field %s (%s)", name, f.Fieldtype),
		Rows:    rowCount,
	}
	def := storedDefault(f.Fieldtype, f.Default)
	if f.Reqd && def == "" {
		change.Tier = "warning"
		change.Message = fmt.Sprintf("Required field with no default — %d existing rows will get empty values", rowCount)
	} else {
		change.Tier = "safe"
		if def != "" {
			change.Message = fmt.Sprintf("%d existing rows backfilled with default '%s'", rowCount, def)
		} else {
			change.Message = fmt.Sprintf("%d existing rows get NULL", rowCount)
		}
	}
	ddl := generateAddColumn(oldDT.RawTableName(), ColumnAdd{
		Name:     f.Fieldname,
		Type:     dialect.ColumnType(f),
		Nullable: !f.Reqd,
		Default:  def,
	}, dialect)
	change.DDL = ddl
	return change, ddl
}

// ---------------------------------------------------------------------------
// Backward-compat wrappers — these accept *doctype.Registry and delegate
// to the new doctypes-slice functions. Existing test and integration code
// can keep using these without changes.
// ---------------------------------------------------------------------------

// addOrphanedColumns records the live columns the registry no longer declares, and adds the
// system revision column to a real document table that lacks it.
func (d *Diff) addOrphanedColumns(tableName string, dt *doctype.DocType, liveTable *TableInfo) {
	// Detect orphaned columns (columns in DB but not in registry).
	registryFields := make(map[string]bool)
	for _, f := range dt.DataFields() {
		registryFields[f.Fieldname] = true
	}
	// Add system columns.
	for _, sc := range doctype.SystemColumns() {
		registryFields[sc.Name] = true
		if _, exists := liveTable.Columns[sc.Name]; !exists && sc.Name == "revision" {
			// Legacy test fixtures and partially-created tables may not yet
			// contain the normal system timestamp. Only upgrade a real Kigae
			// document table here; table creation gets revision from DDL.
			if _, hasModified := liveTable.Columns["modified"]; !hasModified {
				continue
			}
			d.NewColumns[tableName] = append(d.NewColumns[tableName], ColumnAdd{Name: sc.Name, Type: "BIGINT", Nullable: false, Default: "1"})
		}
	}

	for colName := range liveTable.Columns {
		if !registryFields[colName] {
			d.Orphaned = append(d.Orphaned, OrphanedColumn{
				Table:  tableName,
				Column: colName,
			})
		}
	}
}

// addMissingUniqueIndexes gives an existing table the unique index CREATE TABLE would have given a
// new one, whether or not the field is search-indexed and whether its column exists or is being
// added in this pass. Without it a unique field added to a table that already exists was never
// enforced. A search-indexed field whose column exists is handled with its search index above.
func (d *Diff) addMissingUniqueIndexes(tableName string, dt *doctype.DocType, liveTable *TableInfo) {
	adding := make(map[string]bool, len(d.NewColumns[tableName]))
	for _, column := range d.NewColumns[tableName] {
		adding[column.Name] = true
	}
	for _, field := range dt.DataFields() {
		if !field.Unique || !field.IsDataField() || field.Fieldtype == "Table" {
			continue
		}
		live, exists := liveTable.Columns[field.Fieldname]
		if exists && (field.SearchIndex || len(live.UniqueIndexNames) > 0) {
			continue
		}
		if !exists && !adding[field.Fieldname] {
			continue
		}
		d.NewIndexes[tableName] = append(d.NewIndexes[tableName], IndexAdd{Table: tableName, Columns: []string{field.Fieldname}, Unique: true})
	}
}

// addChildColumns brings an existing child table up to its child doctype. It
// adds missing data columns, which recovers from a parent activated before
// its child doctype (a skeleton child table without data columns), and
// relaxes columns whose field is no longer required.
func (d *Diff) addChildColumns(childTableName string, childDT *doctype.DocType, existingTable *TableInfo, dialect db.SchemaDialect) {
	d.addRelaxedColumns(childTableName, childDT.DataFields(), existingTable, dialect)
	d.syncChildUniqueIndexes(childTableName, childDT, existingTable, db.LimitOf(dialect))
	if parent := existingTable.Columns["parent"]; parent != nil && !parent.Indexed {
		d.addChildParentIndex(childTableName)
	}
	for _, cf := range childDT.DataFields() {
		if cf.Fieldtype == "Table" {
			continue
		}
		if _, exists := existingTable.Columns[cf.Fieldname]; !exists {
			d.NewColumns[childTableName] = append(
				d.NewColumns[childTableName],
				ColumnAdd{
					Name:     cf.Fieldname,
					Type:     dialect.ColumnType(&cf),
					Nullable: !cf.Reqd,
					Default:  cf.Default,
				},
			)
			slog.Info("schema: backfilling missing column in existing child table",
				"child_table", childTableName,
				"column", cf.Fieldname,
				"child_doctype", childDT.Name)
		}
	}
}

// addChildTable creates a child table with its parent index and the unique
// indexes of its child type.
func (d *Diff) addChildTable(table string, childDT *doctype.DocType) {
	d.NewTables = append(d.NewTables, table)
	d.addChildParentIndex(table)
	d.syncChildUniqueIndexes(table, childDT, nil, db.IdentifierLimit{}) // a new table has no index to find
}

// addChildParentIndex indexes a child table on parent, so reading the rows of
// one parent record, and a child list filtered or scoped by parent, does not
// scan the table.
func (d *Diff) addChildParentIndex(table string) {
	d.NewIndexes[table] = append(d.NewIndexes[table], IndexAdd{Table: table, Columns: []string{"parent"}})
}

// syncChildUniqueIndexes enforces the child type's unique fields on one child
// table, the rows of one parent type's table field. A unique child field is
// unique across every record of that parent type, not only within one record;
// another table field using the same child type has its own table and index.
// The index of a field that is no longer unique is dropped. live is nil for a
// table created in this pass; limit is the dialect's, to find a live index.
func (d *Diff) syncChildUniqueIndexes(table string, childDT *doctype.DocType, live *TableInfo, limit db.IdentifierLimit) {
	for _, f := range childDT.DataFields() {
		if f.Fieldtype == "Table" || !f.IsDataField() {
			continue
		}
		var uniqueNames []string
		if live != nil && live.Columns[f.Fieldname] != nil {
			uniqueNames = live.Columns[f.Fieldname].UniqueIndexNames
		}
		expected, found := db.GeneratedIndex{Kind: db.UniqueIndex, Table: table, Field: f.Fieldname}.Find(uniqueNames, limit)
		switch {
		case f.Unique && len(uniqueNames) == 0:
			d.NewIndexes[table] = append(d.NewIndexes[table], IndexAdd{Table: table, Columns: []string{f.Fieldname}, Unique: true})
		case !f.Unique && found:
			d.DropIndexes = append(d.DropIndexes, IndexDrop{Table: table, Name: expected})
		}
	}
}

// addRelaxedColumns records each existing NOT NULL data column whose field is
// no longer required. It only relaxes: tightening a column needs a backfill
// and is classified by AnalyzeImpact instead. Dialects that cannot drop NOT
// NULL in place are skipped.
func (d *Diff) addRelaxedColumns(tableName string, fields []doctype.Field, liveTable *TableInfo, dialect db.SchemaDialect) {
	if _, ok := dialect.(db.NullableColumnDialect); !ok {
		return
	}
	for _, field := range fields {
		live, exists := liveTable.Columns[field.Fieldname]
		if field.Reqd || field.Fieldtype == "Table" || !exists || live.Nullable {
			continue
		}
		d.RelaxColumns[tableName] = append(d.RelaxColumns[tableName], ColumnRelax{Field: field, LiveType: live.Type})
	}
}

// relaxDDL makes each recorded column accept NULL.
func (d *Diff) relaxDDL(dialect db.Dialect) []string {
	nullable, ok := dialect.(db.NullableColumnDialect)
	if !ok {
		return nil
	}
	var statements []string
	for tableName, cols := range d.RelaxColumns {
		for _, col := range cols {
			statements = append(statements, nullable.DropNotNull(tableName, &col.Field, col.LiveType))
		}
	}
	return statements
}

// ComputeDiffFromRegistry is a backward-compat wrapper. Prefer calling
// ComputeDiff directly with doctype slices.
func ComputeDiffFromRegistry(registry *doctype.Registry, liveSchema map[string]*TableInfo, dialect db.SchemaDialect) *Diff {
	return ComputeDiff(registry.All(), registry.Get, liveSchema, dialect)
}

// GenerateDDLFromRegistry is a backward-compat wrapper. Prefer calling
// GenerateDDL directly with doctype slices.
func (d *Diff) GenerateDDLFromRegistry(registry *doctype.Registry, dialect db.Dialect) []string {
	return d.GenerateDDL(registry.All(), registry.Get, dialect)
}

// MigrateSiteFromRegistry is a backward-compat wrapper. Prefer calling
// MigrateSite directly with doctype slices.
func MigrateSiteFromRegistry(database *sql.DB, dbName string, registry *doctype.Registry, dialect db.Dialect) error {
	return MigrateSite(database, dbName, registry.All(), registry, dialect)
}
