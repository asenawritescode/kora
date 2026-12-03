package db

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/asenawritescode/kora/internal/dbaccess"
	"github.com/asenawritescode/kora/internal/doctype"
)

// LibSQLDialect implements Dialect for LibSQL (Turso's SQLite fork).
// LibSQL can be deployed as a managed database — Kigae connects to it remotely
// via HTTP. This adapter handles SQL dialect differences:
// PRAGMA instead of INFORMATION_SCHEMA, SQLite types, and constraint errors.
type LibSQLDialect struct{}

func (d *LibSQLDialect) DriverName() string { return "libsql" }

// IsAbortedTransaction is always false: SQLite-family drivers report no 25P02.
func (d *LibSQLDialect) IsAbortedTransaction(err error) bool { return false }

// IsUniqueViolation matches the SQLite constraint message: libsql-client-go
// exposes no error code at this boundary.
func (d *LibSQLDialect) IsUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// IsDuplicateIndex reports SQLite's "index ... already exists" message.
func (d *LibSQLDialect) IsDuplicateIndex(err error) bool {
	return err != nil && strings.Contains(err.Error(), "already exists")
}

func (d *LibSQLDialect) IsWriteConflict(err error) bool {
	if err == nil {
		return false
	}
	// libsql-client-go currently converts the remote SQLite result into a
	// plain errors.New value, so error codes are unavailable at this boundary.
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "sqlite_busy") || strings.Contains(message, "sqlite_locked") || strings.Contains(message, "database is locked")
}

func (d *LibSQLDialect) Open(cfg DBConfig) (*sql.DB, error) {
	// LibSQL connection via the go-libsql driver.
	// For remote LibSQL providers, use the URL form.
	// For local, use "file:/path/to/db?mode=rwc".
	dsn := cfg.URL
	if dsn == "" {
		dsn = fmt.Sprintf("file:%s?mode=rwc", cfg.Name)
	}
	db, err := dbaccess.Open("libsql", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening libsql: %w", err)
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("pinging libsql: %w", err)
	}
	return db, nil
}

// ---------------------------------------------------------------------------
// Schema Introspection (PRAGMA-based — no INFORMATION_SCHEMA)
// ---------------------------------------------------------------------------

func (d *LibSQLDialect) LoadSchema(db *sql.DB, _ string) (*LiveSchema, error) {
	schema := &LiveSchema{Tables: make(map[string]*LiveTable)}

	// Get all tables matching the Kigae prefix.
	tableRows, err := db.Query("SELECT name FROM pragma_table_list WHERE name LIKE 'tab%'")
	if err != nil {
		return nil, fmt.Errorf("listing tables: %w", err)
	}
	var tableNames []string
	for tableRows.Next() {
		var name string
		if err := tableRows.Scan(&name); err != nil {
			return nil, err
		}
		tableNames = append(tableNames, name)
	}
	if err := tableRows.Err(); err != nil {
		tableRows.Close()
		return nil, err
	}
	if err := tableRows.Close(); err != nil {
		return nil, fmt.Errorf("closing table list: %w", err)
	}

	for _, tableName := range tableNames {
		table := &LiveTable{Name: tableName}

		// Read columns via PRAGMA table_info.
		colRows, err := db.Query(fmt.Sprintf("PRAGMA table_info('%s')", tableName))
		if err != nil {
			return nil, fmt.Errorf("reading columns for %s: %w", tableName, err)
		}
		for colRows.Next() {
			var cid int
			var colName, colType string
			var notNull, pk int
			var dfltValue sql.NullString
			if err := colRows.Scan(&cid, &colName, &colType, &notNull, &dfltValue, &pk); err != nil {
				colRows.Close()
				return nil, err
			}
			table.Columns = append(table.Columns, LiveColumn{
				Name:         colName,
				Type:         colType,
				IsNullable:   notNull == 0,
				DefaultValue: dfltValue.String,
			})
		}
		colRows.Close()
		if err := colRows.Err(); err != nil {
			return nil, err
		}

		// Read indexes via PRAGMA index_list.
		idxRows, err := db.Query(fmt.Sprintf("PRAGMA index_list('%s')", tableName))
		if err != nil {
			return nil, fmt.Errorf("reading indexes for %s: %w", tableName, err)
		}
		type indexInfo struct {
			name   string
			unique int
		}
		var indexes []indexInfo
		for idxRows.Next() {
			var seq, unique int
			var idxName, origin string
			var partial int
			if err := idxRows.Scan(&seq, &idxName, &unique, &origin, &partial); err != nil {
				idxRows.Close()
				return nil, err
			}
			indexes = append(indexes, indexInfo{name: idxName, unique: unique})
		}
		if err := idxRows.Err(); err != nil {
			idxRows.Close()
			return nil, err
		}
		if err := idxRows.Close(); err != nil {
			return nil, fmt.Errorf("closing index list for %s: %w", tableName, err)
		}
		for _, idx := range indexes {
			// Do not hold the index-list cursor while opening index_info. With a
			// single-connection LibSQL pool, nested queries would deadlock waiting
			// for the connection held by idxRows.
			infoRows, err := db.Query(fmt.Sprintf("PRAGMA index_info('%s')", idx.name))
			if err != nil {
				return nil, fmt.Errorf("reading index columns for %s: %w", idx.name, err)
			}
			var columns []string
			for infoRows.Next() {
				var seqno, cid int
				var colName string
				if err := infoRows.Scan(&seqno, &cid, &colName); err != nil {
					infoRows.Close()
					return nil, err
				}
				columns = append(columns, colName)
			}
			if err := infoRows.Err(); err != nil {
				infoRows.Close()
				return nil, err
			}
			if err := infoRows.Close(); err != nil {
				return nil, fmt.Errorf("closing index columns for %s: %w", idx.name, err)
			}

			table.Indexes = append(table.Indexes, LiveIndex{
				Name:     idx.name,
				Columns:  columns,
				IsUnique: idx.unique == 1,
			})
		}

		schema.Tables[tableName] = table
	}

	return schema, nil
}

// ---------------------------------------------------------------------------
// DDL Generation (SQLite-compatible)
// ---------------------------------------------------------------------------

func (d *LibSQLDialect) CreateTable(dt *doctype.DocType) []string {
	var cols []string

	// System columns — no ENGINE, no CHARSET, no COLLATE.
	cols = append(cols,
		`"name" TEXT NOT NULL`,
		`"owner" TEXT NOT NULL DEFAULT ''`,
		`"creation" TEXT NOT NULL DEFAULT (STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW'))`,
		`"modified" TEXT NOT NULL DEFAULT (STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW'))`,
		`"modified_by" TEXT NOT NULL DEFAULT ''`,
		`"doc_status" INTEGER NOT NULL DEFAULT 0`,
		`"idx" INTEGER NOT NULL DEFAULT 0`,
		`"revision" INTEGER NOT NULL DEFAULT 1`,
	)

	// Data columns.
	for _, f := range dt.DataFields() {
		if f.Fieldtype == "Table" {
			continue
		}
		col := fmt.Sprintf("%s %s", d.QuoteIdent(f.Fieldname), d.ColumnType(&f))
		if f.Reqd {
			col += " NOT NULL"
		}
		col += sqlDefaultClause("libsql", f.Fieldtype, f.Default)
		cols = append(cols, col)
	}

	// Primary key.
	cols = append(cols, `PRIMARY KEY ("name")`)

	tableName := d.QuoteIdent(dt.RawTableName())
	ddl := fmt.Sprintf("CREATE TABLE %s (\n  %s\n)", tableName, strings.Join(cols, ",\n  "))

	// Search indexes — each as a separate statement (LibSQL no multi-statement Exec).
	var statements []string
	statements = append(statements, ddl)
	for _, f := range dt.DataFields() {
		if f.SearchIndex {
			statements = append(statements, d.CreateSearchIndex(dt.RawTableName(), f.Fieldname))
		}
	}

	// UNIQUE indexes — each as a separate statement.
	for _, f := range dt.DataFields() {
		if f.Unique {
			statements = append(statements, d.CreateIndex(dt.RawTableName(), f.Fieldname, true))
		}
	}

	// ON UPDATE trigger for the modified column (SQLite has no ON UPDATE attribute).
	triggerName := d.QuoteIdent(dt.RawTableName() + "_modified_on_update")
	triggerDDL := fmt.Sprintf("CREATE TRIGGER IF NOT EXISTS %s AFTER UPDATE ON %s FOR EACH ROW BEGIN UPDATE %s SET \"modified\" = STRFTIME('%%Y-%%m-%%d %%H:%%M:%%f', 'NOW') WHERE \"name\" = NEW.\"name\"; END",
		triggerName, tableName, tableName)
	statements = append(statements, triggerDDL)

	return statements
}

func (d *LibSQLDialect) AddColumn(tableName string, f *doctype.Field) string {
	col := fmt.Sprintf("%s %s", d.QuoteIdent(f.Fieldname), d.ColumnType(f))
	if f.Reqd {
		col += " NOT NULL"
	}
	col += sqlDefaultClause("libsql", f.Fieldtype, f.Default)
	return fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s", d.QuoteIdent(tableName), col)
}

func (d *LibSQLDialect) AlterColumn(tableName string, f *doctype.Field) string {
	// SQLite does not support ALTER COLUMN. The migration system
	// should use the rebuild strategy for type changes.
	return fmt.Sprintf("-- LibSQL: ALTER COLUMN not supported for %s.%s (requires table rebuild)",
		tableName, f.Fieldname)
}

func (d *LibSQLDialect) RenameColumn(tableName, oldName, newName string) string {
	return fmt.Sprintf("ALTER TABLE %s RENAME COLUMN %s TO %s",
		d.QuoteIdent(tableName), d.QuoteIdent(oldName), d.QuoteIdent(newName))
}

func (d *LibSQLDialect) CreateIndex(tableName, fieldName string, unique bool) string {
	uq := ""
	if unique {
		uq = "UNIQUE "
	}
	// Include table name for global uniqueness — SQLite requires index names
	// to be unique across the entire database, not just per-table.
	kind := PlainIndex
	if unique {
		kind = UniqueIndex
	}
	indexName := GeneratedIndex{Kind: kind, Table: tableName, Field: fieldName}.Name(IdentifierLimit{})
	return fmt.Sprintf("CREATE %sINDEX IF NOT EXISTS %s ON %s (%s)",
		uq, d.QuoteIdent(indexName), d.QuoteIdent(tableName), d.QuoteIdent(fieldName))
}

func (d *LibSQLDialect) CreateSearchIndex(tableName, fieldName string) string {
	indexName := d.SearchIndexName(tableName, fieldName)
	return fmt.Sprintf("CREATE INDEX IF NOT EXISTS %s ON %s (%s COLLATE NOCASE)",
		d.QuoteIdent(indexName), d.QuoteIdent(tableName), d.QuoteIdent(fieldName))
}

func (d *LibSQLDialect) SearchIndexName(tableName, fieldName string) string {
	return GeneratedIndex{Kind: SearchIndex, Table: tableName, Field: fieldName}.Name(IdentifierLimit{})
}

func (d *LibSQLDialect) DropIndex(tableName, indexName string) string {
	return fmt.Sprintf("DROP INDEX IF EXISTS %s", d.QuoteIdent(indexName))
}

func (d *LibSQLDialect) DropColumn(tableName, columnName string) string {
	// SQLite 3.35+ supports DROP COLUMN.
	return fmt.Sprintf("ALTER TABLE %s DROP COLUMN %s", d.QuoteIdent(tableName), d.QuoteIdent(columnName))
}

func (d *LibSQLDialect) QuoteIdent(name string) string {
	return `"` + name + `"`
}

func (d *LibSQLDialect) SystemColumnDDL() []string {
	return []string{
		`"name" TEXT NOT NULL`,
		`"owner" TEXT NOT NULL DEFAULT ''`,
		`"creation" TEXT NOT NULL DEFAULT (STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW'))`,
		`"modified" TEXT NOT NULL DEFAULT (STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW'))`,
		`"modified_by" TEXT NOT NULL DEFAULT ''`,
		`"doc_status" INTEGER NOT NULL DEFAULT 0`,
		`"idx" INTEGER NOT NULL DEFAULT 0`,
	}
}

func (d *LibSQLDialect) ChildColumnDDL() []string {
	return []string{
		`"parent" TEXT NOT NULL DEFAULT ''`,
		`"parentfield" TEXT NOT NULL DEFAULT ''`,
		`"parenttype" TEXT NOT NULL DEFAULT ''`,
	}
}

// DatabaseSizeQuery returns the database file size: pages times page size.
func (d *LibSQLDialect) DatabaseSizeQuery() string {
	return "SELECT page_count * page_size FROM pragma_page_count(), pragma_page_size()"
}

func (d *LibSQLDialect) TableSuffix() string {
	return ""
}

func (d *LibSQLDialect) ColumnType(f *doctype.Field) string {
	switch f.Fieldtype {
	case "Data", "Select", "Link", "Dynamic Link", "Password":
		return "TEXT"
	case "Text", "Text Editor":
		return "TEXT"
	case "Int":
		return "INTEGER"
	case "Float", "Currency", "Percent":
		return "REAL" // No DECIMAL precision enforcement — use INTEGER cents for money
	case "Check":
		return "INTEGER"
	case "Date", "Time", "Datetime":
		return "TEXT" // Stored as ISO 8601 strings
	case "Attach", "Attach Image", "Attach Audio":
		return "TEXT"
	case "JSON":
		return "TEXT" // SQLite stores JSON as TEXT
	default:
		return "TEXT"
	}
}

func (d *LibSQLDialect) NowTimestamp() string {
	return `STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW')`
}

// NowMinusSeconds is the database clock minus the bound seconds in the session zone.
func (d *LibSQLDialect) NowMinusSeconds() string {
	return `datetime('now', '-' || ? || ' seconds')`
}

func (d *LibSQLDialect) ParseError(err error, dt *doctype.DocType) *doctype.ValidationError {
	if err == nil {
		return nil
	}
	msg := err.Error()

	// SQLite constraint violation messages:
	// "UNIQUE constraint failed: table.column"
	// "NOT NULL constraint failed: table.column"
	if strings.Contains(msg, "UNIQUE constraint failed") {
		fieldName := parseLibSQLConstraintField(msg, "UNIQUE constraint failed")
		if fieldName != "" {
			label := fieldName
			if f := dt.GetField(fieldName); f != nil {
				label = f.Label
			}
			return &doctype.ValidationError{
				Type:    "UniqueConstraint",
				Message: fmt.Sprintf("This %s is already used. Enter a different one.", strings.ToLower(label)),
				Field:   fieldName,
				DocType: dt.Name,
			}
		}
	}
	if strings.Contains(msg, "NOT NULL constraint failed") {
		fieldName := parseLibSQLConstraintField(msg, "NOT NULL constraint failed")
		if fieldName != "" {
			label := fieldName
			if f := dt.GetField(fieldName); f != nil {
				label = f.Label
			}
			return &doctype.ValidationError{
				Type:    "NotNullConstraint",
				Message: fmt.Sprintf("%s is required.", label),
				Field:   fieldName,
				DocType: dt.Name,
			}
		}
	}
	return nil
}

func (d *LibSQLDialect) Placeholder(n int) string { return "?" }

func (d *LibSQLDialect) UpsertClause(conflictCols []string, updateCols []string) string {
	var quotedCols []string
	for _, col := range conflictCols {
		quotedCols = append(quotedCols, d.QuoteIdent(col))
	}
	var parts []string
	for _, col := range updateCols {
		parts = append(parts, fmt.Sprintf("%s = excluded.%s", d.QuoteIdent(col), d.QuoteIdent(col)))
	}
	return fmt.Sprintf("ON CONFLICT(%s) DO UPDATE SET %s", strings.Join(quotedCols, ", "), strings.Join(parts, ", "))
}

func (d *LibSQLDialect) UpsertIncrement(conflictCols []string, incrementCols []string) string {
	return d.UpsertIncrementForTable("", conflictCols, incrementCols)
}

func (d *LibSQLDialect) UpsertIncrementForTable(_ string, conflictCols []string, incrementCols []string) string {
	var quotedCols []string
	for _, col := range conflictCols {
		quotedCols = append(quotedCols, d.QuoteIdent(col))
	}
	var parts []string
	for _, col := range incrementCols {
		q := d.QuoteIdent(col)
		parts = append(parts, fmt.Sprintf("%s = %s + excluded.%s", q, q, q))
	}
	return fmt.Sprintf("ON CONFLICT(%s) DO UPDATE SET %s", strings.Join(quotedCols, ", "), strings.Join(parts, ", "))
}

// InsertIgnoreSQL turns the leading INSERT into INSERT OR IGNORE.
func (d *LibSQLDialect) InsertIgnoreSQL(insert string) string {
	return strings.Replace(insert, "INSERT", "INSERT OR IGNORE", 1)
}

// SharedRowLock is empty: SQLite has no row locks and no FOR SHARE.
func (d *LibSQLDialect) SharedRowLock() string { return "" }

// ExclusiveRowLock is empty: SQLite has no row locks and no FOR UPDATE.
func (d *LibSQLDialect) ExclusiveRowLock() string { return "" }

// ReserveSeriesRange is not supported on LibSQL, which is being removed.
func (d *LibSQLDialect) ReserveSeriesRange(_ *sql.Tx, _, _ string, _ int64, _ func() (int64, error)) (int64, int64, error) {
	return 0, 0, errors.New("number blocks need MySQL or Postgres")
}

// OpenNumberBlocks is not supported on LibSQL, which is being removed.
func (d *LibSQLDialect) OpenNumberBlocks(_ *sql.Tx, _, _ string) ([]NumberBlockRow, error) {
	return nil, errors.New("number blocks need MySQL or Postgres")
}

// RecordNumberBlock is not supported on LibSQL, which is being removed.
func (d *LibSQLDialect) RecordNumberBlock(_ *sql.Tx, _ NumberBlockRow) error {
	return errors.New("number blocks need MySQL or Postgres")
}

// AllocateSeriesNumber returns the next number for a series key. The counter row is
// seeded from seed when it is missing; the table scan runs only in that case.
func (d *LibSQLDialect) AllocateSeriesNumber(tx *sql.Tx, doctypeName, key string, seed func() (int64, error)) (int64, error) {
	highest, err := seed()
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(
		`INSERT INTO "_kora_naming_series" ("doctype", "prefix", "current", "modified")
VALUES (?, ?, ?, STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW'))
ON CONFLICT("doctype", "prefix") DO NOTHING`,
		doctypeName, key, highest,
	); err != nil {
		return 0, fmt.Errorf("initializing series counter: %w", err)
	}
	var allocated int64
	if err := tx.QueryRow(
		`UPDATE "_kora_naming_series"
SET "current" = "current" + 1,
    "modified" = STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW')
WHERE "doctype" = ? AND "prefix" = ?
RETURNING "current"`,
		doctypeName, key,
	).Scan(&allocated); err != nil {
		return 0, fmt.Errorf("allocating series number: %w", err)
	}
	return allocated, nil
}

func (d *LibSQLDialect) AllocateNameNumber(tx *sql.Tx, doctypeName, prefix, tableName string) (int64, error) {
	var maxNum sql.NullInt64
	if err := tx.QueryRow(d.NameGenQuery(tableName), prefix+"-%").Scan(&maxNum); err != nil {
		return 0, fmt.Errorf("reading max name number: %w", err)
	}
	if _, err := tx.Exec(
		`INSERT INTO "_kora_naming_series" ("doctype", "prefix", "current", "modified")
VALUES (?, ?, ?, STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW'))
ON CONFLICT("doctype", "prefix") DO NOTHING`,
		doctypeName, prefix, maxNum.Int64,
	); err != nil {
		return 0, fmt.Errorf("initializing name counter: %w", err)
	}
	var allocated int64
	if err := tx.QueryRow(
		`UPDATE "_kora_naming_series"
SET "current" = "current" + 1,
    "modified" = STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW')
WHERE "doctype" = ? AND "prefix" = ?
RETURNING "current"`,
		doctypeName, prefix,
	).Scan(&allocated); err != nil {
		return 0, fmt.Errorf("allocating name number: %w", err)
	}
	return allocated, nil
}

// NameGenQuery returns the query for the highest existing number under a name prefix.
func (d *LibSQLDialect) NameGenQuery(tableName string) string {
	// SQLite: SUBSTR(name, INSTR(name, '-')+1) extracts text after the first dash.
	// CAST AS INTEGER converts to number.
	return fmt.Sprintf(
		"SELECT COALESCE(MAX(CAST(SUBSTR(name, INSTR(name, '-')+1) AS INTEGER)), 0) FROM %s WHERE name LIKE ?",
		d.QuoteIdent(tableName),
	)
}

// ExecuteBatch runs multiple DDL statements in a single batch for LibSQL.
// Statements are joined with semicolons and sent as one HTTP request,
// which executes atomically in an implicit transaction on the Turso server.
// This avoids the O(n) HTTP round-trip overhead of individual Exec calls.
// If the batch fails with an idempotent error (e.g. "already exists"),
// it falls back to sequential execution with idempotent error skipping.
func (d *LibSQLDialect) ExecuteBatch(db *sql.DB, statements []string) error {
	if len(statements) == 0 {
		return nil
	}
	batch := strings.Join(statements, ";\n") + ";"
	_, err := db.Exec(batch)
	if err != nil {
		// The batch may have failed because a statement is idempotent
		// (e.g. CREATE TABLE IF NOT EXISTS on a table that already exists
		// in a slightly different form). Fall back to sequential execution
		// which can skip individual idempotent errors.
		if isIdempotentSQLError(err) {
			return executeDDLSequential(db, statements)
		}
		return fmt.Errorf("batch DDL: %w", err)
	}
	return nil
}

func (d *LibSQLDialect) SystemTableSQL() []string {
	return append([]string{
		// _kora_naming_series
		`CREATE TABLE IF NOT EXISTS "_kora_naming_series" (
			"doctype" TEXT NOT NULL,
			"prefix" TEXT NOT NULL,
			"current" INTEGER NOT NULL DEFAULT 0,
			"modified" TEXT NOT NULL DEFAULT (STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW')),
			PRIMARY KEY ("doctype", "prefix")
		)`,

		// _kora_doctype
		`CREATE TABLE IF NOT EXISTS "_kora_doctype" (
			"name" TEXT NOT NULL PRIMARY KEY,
			"site" TEXT NOT NULL DEFAULT '',
			"module" TEXT NOT NULL DEFAULT '',
			"is_submittable" INTEGER NOT NULL DEFAULT 0,
			"is_child_table" INTEGER NOT NULL DEFAULT 0,
			"is_single" INTEGER NOT NULL DEFAULT 0,
			"track_changes" INTEGER NOT NULL DEFAULT 0,
			"title_field" TEXT NOT NULL DEFAULT 'name',
			"search_fields" TEXT NOT NULL DEFAULT '',
			"sort_field" TEXT NOT NULL DEFAULT 'modified',
			"sort_order" TEXT NOT NULL DEFAULT 'DESC',
			"description" TEXT,
			"config_json" TEXT,
			"version" INTEGER NOT NULL DEFAULT 1,
			"creation" TEXT NOT NULL DEFAULT (STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW')),
			"modified" TEXT NOT NULL DEFAULT (STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW'))
		)`,
		// Backwards compat: add columns to existing tables BEFORE creating indexes.
		`ALTER TABLE "_kora_doctype" ADD COLUMN "site" TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE "_kora_doctype" ADD COLUMN "version" INTEGER NOT NULL DEFAULT 1`,
		`CREATE INDEX IF NOT EXISTS "idx_doctype_site" ON "_kora_doctype" ("site")`,

		// _kora_role
		`CREATE TABLE IF NOT EXISTS "_kora_role" (
			"name" TEXT NOT NULL PRIMARY KEY,
			"site" TEXT NOT NULL DEFAULT '',
			"workspace_access" INTEGER NOT NULL DEFAULT 1,
			"insights_access" INTEGER NOT NULL DEFAULT 1,
			"description" TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_role_site" ON "_kora_role" ("site")`,

		// _kora_permission
		`CREATE TABLE IF NOT EXISTS "_kora_permission" (
			"name" TEXT NOT NULL PRIMARY KEY,
			"site" TEXT NOT NULL DEFAULT '',
			"doctype" TEXT NOT NULL,
			"role" TEXT NOT NULL,
			"can_read" INTEGER NOT NULL DEFAULT 0,
			"can_write" INTEGER NOT NULL DEFAULT 0,
			"can_create" INTEGER NOT NULL DEFAULT 0,
			"can_delete" INTEGER NOT NULL DEFAULT 0,
			"can_submit" INTEGER NOT NULL DEFAULT 0,
			"can_cancel" INTEGER NOT NULL DEFAULT 0,
			"can_amend" INTEGER NOT NULL DEFAULT 0,
			"can_export" INTEGER NOT NULL DEFAULT 0,
			"can_import" INTEGER NOT NULL DEFAULT 0,
			"can_report" INTEGER NOT NULL DEFAULT 0,
			"if_owner" INTEGER NOT NULL DEFAULT 0,
			"if_assigned" TEXT NOT NULL DEFAULT '[]',
			"scope_json" TEXT NOT NULL DEFAULT '{}'
		)`,
		`ALTER TABLE "_kora_permission" ADD COLUMN "if_assigned" TEXT NOT NULL DEFAULT '[]'`,
		`ALTER TABLE "_kora_permission" ADD COLUMN "scope_json" TEXT NOT NULL DEFAULT '{}'`,
		`CREATE UNIQUE INDEX IF NOT EXISTS "idx_doctype_role" ON "_kora_permission" ("doctype", "role")`,
		`CREATE INDEX IF NOT EXISTS "idx_permission_site" ON "_kora_permission" ("site")`,

		// _kora_config_version
		`CREATE TABLE IF NOT EXISTS "_kora_config_version" (
			"id" TEXT NOT NULL PRIMARY KEY,
			"site" TEXT NOT NULL,
			"version" INTEGER NOT NULL,
			"created_at" TEXT NOT NULL DEFAULT (STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW')),
			"created_by" TEXT NOT NULL DEFAULT 'system',
			"label" TEXT NOT NULL DEFAULT '',
			"changelog" TEXT,
			"status" TEXT NOT NULL DEFAULT 'Draft',
			"config" TEXT,
			"change_list" TEXT,
			"config_hash" TEXT NOT NULL DEFAULT '',
			"base_version_id" TEXT NOT NULL DEFAULT '',
			"min_kora_version" TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_site_status" ON "_kora_config_version" ("site", "status")`,
		`CREATE UNIQUE INDEX IF NOT EXISTS "idx_site_version_unique" ON "_kora_config_version" ("site", "version")`,
		`CREATE TABLE IF NOT EXISTS "_kora_site_setting" (
			"site" TEXT NOT NULL,
			"setting_key" TEXT NOT NULL,
			"setting_value" TEXT NOT NULL DEFAULT '',
			"modified" TEXT NOT NULL DEFAULT (STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW')),
			PRIMARY KEY ("site", "setting_key")
		)`,

		// Backwards compat columns.
		`ALTER TABLE "_kora_config_version" ADD COLUMN "status" TEXT NOT NULL DEFAULT 'Superseded'`,
		`ALTER TABLE "_kora_config_version" ADD COLUMN "is_active" INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE "_kora_config_version" ADD COLUMN "change_list" TEXT`,
		`ALTER TABLE "_kora_config_version" ADD COLUMN "config_hash" TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE "_kora_config_version" ADD COLUMN "base_version_id" TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE "_kora_config_version" ADD COLUMN "min_kora_version" TEXT NOT NULL DEFAULT ''`,
		`UPDATE "_kora_config_version" SET "status" = 'Active' WHERE "is_active" = 1 AND "status" = 'Superseded'`,

		// _kora_site_registry
		`CREATE TABLE IF NOT EXISTS "_kora_site_registry" (
			"site" TEXT NOT NULL PRIMARY KEY,
			"db_type" TEXT NOT NULL DEFAULT 'mysql',
			"db_host" TEXT NOT NULL DEFAULT '',
			"db_port" INTEGER NOT NULL DEFAULT 0,
			"db_name" TEXT NOT NULL DEFAULT '',
			"db_user" TEXT NOT NULL DEFAULT '',
			"db_password" TEXT,
			"db_password_encrypted" INTEGER NOT NULL DEFAULT 0,
			"file_storage" TEXT NOT NULL DEFAULT 'local',
			"storage_bucket" TEXT NOT NULL DEFAULT '',
			"domains_json" TEXT,
			"status" TEXT NOT NULL DEFAULT 'active',
			"created_at" TEXT NOT NULL DEFAULT (STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW')),
			"updated_at" TEXT NOT NULL DEFAULT (STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW'))
		)`,
		`ALTER TABLE "_kora_site_registry" ADD COLUMN "db_password" TEXT`,
		`ALTER TABLE "_kora_site_registry" ADD COLUMN "db_password_encrypted" INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE "_kora_site_registry" ADD COLUMN "domains_json" TEXT`,
		`ALTER TABLE "_kora_site_registry" ADD COLUMN "status" TEXT NOT NULL DEFAULT 'active'`,
		`ALTER TABLE "_kora_site_registry" ADD COLUMN "created_at" TEXT NOT NULL DEFAULT (STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW'))`,
		`ALTER TABLE "_kora_site_registry" ADD COLUMN "updated_at" TEXT NOT NULL DEFAULT (STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW'))`,
		`ALTER TABLE "_kora_site_registry" ADD COLUMN "file_storage" TEXT NOT NULL DEFAULT 'local'`,
		`ALTER TABLE "_kora_site_registry" ADD COLUMN "storage_bucket" TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE "_kora_site_registry" ADD COLUMN "runtime_cell_id" TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS "idx_site_registry_status" ON "_kora_site_registry" ("status")`,

		// _kora_user
		`CREATE TABLE IF NOT EXISTS "_kora_user" (
			"name" TEXT NOT NULL PRIMARY KEY,
			"site" TEXT NOT NULL DEFAULT '',
			"email" TEXT NOT NULL DEFAULT '',
			"password_hash" TEXT NOT NULL,
			"full_name" TEXT NOT NULL DEFAULT '',
			"enabled" INTEGER NOT NULL DEFAULT 1,
			"email_verified_at" TEXT,
			"roles" TEXT,
			"creation" TEXT NOT NULL DEFAULT (STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW')),
			"modified" TEXT NOT NULL DEFAULT (STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW'))
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS "idx_site_email" ON "_kora_user" ("site", "email")`,
		`ALTER TABLE "_kora_user" ADD COLUMN "site" TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE "_kora_user" ADD COLUMN "email_verified_at" TEXT`,
		`DROP INDEX IF EXISTS "idx_email"`,
		`CREATE UNIQUE INDEX IF NOT EXISTS "idx_site_email" ON "_kora_user" ("site", "email")`,
		`CREATE INDEX IF NOT EXISTS "idx_user_picker_name" ON "_kora_user" ("site", "enabled", "full_name" COLLATE NOCASE, "name")`,
		`CREATE INDEX IF NOT EXISTS "idx_user_picker_email" ON "_kora_user" ("site", "enabled", "email" COLLATE NOCASE, "full_name", "name")`,
		// _kora_session
		`CREATE TABLE IF NOT EXISTS "_kora_session" (
			"sid" TEXT NOT NULL PRIMARY KEY,
			"site" TEXT NOT NULL DEFAULT '',
			"user" TEXT NOT NULL,
			"data" TEXT,
			"expires_at" TEXT NOT NULL,
			"created_at" TEXT NOT NULL DEFAULT (STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW'))
		)`,
		`ALTER TABLE "_kora_session" ADD COLUMN "site" TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS "idx_user" ON "_kora_session" ("user")`,
		`CREATE INDEX IF NOT EXISTS "idx_expires" ON "_kora_session" ("expires_at")`,

		// _kora_magic_link
		`CREATE TABLE IF NOT EXISTS "_kora_magic_link" (
			"id" TEXT NOT NULL PRIMARY KEY,
			"site" TEXT NOT NULL DEFAULT '',
			"email" TEXT NOT NULL DEFAULT '',
			"token_hash" TEXT NOT NULL,
			"expires_at" TEXT NOT NULL,
			"used_at" TEXT,
			"revoked_at" TEXT,
			"created_at" TEXT NOT NULL DEFAULT (STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW'))
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS "idx_magic_token_hash" ON "_kora_magic_link" ("token_hash")`,
		`CREATE INDEX IF NOT EXISTS "idx_magic_site_email" ON "_kora_magic_link" ("site", "email")`,
		`CREATE INDEX IF NOT EXISTS "idx_magic_expires" ON "_kora_magic_link" ("expires_at")`,
		`CREATE TABLE IF NOT EXISTS "_kora_magic_link_delivery" (
			"operation_id" TEXT NOT NULL PRIMARY KEY,
			"tenant_id" TEXT NOT NULL,
			"email" TEXT NOT NULL,
			"magic_link_id" TEXT NOT NULL,
			"status" TEXT NOT NULL,
			"worker_fence" INTEGER NOT NULL,
			"created_at" TEXT NOT NULL DEFAULT (STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW')),
			"updated_at" TEXT NOT NULL DEFAULT (STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW'))
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_magic_delivery_tenant_status" ON "_kora_magic_link_delivery" ("tenant_id", "status")`,

		// _kora_secret
		`CREATE TABLE IF NOT EXISTS "_kora_secret" (
			"site" TEXT NOT NULL,
			"key_name" TEXT NOT NULL,
			"encrypted_value" BLOB NOT NULL,
			"created_at" TEXT NOT NULL DEFAULT (STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW')),
			"updated_at" TEXT NOT NULL DEFAULT (STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW')),
			PRIMARY KEY ("site", "key_name")
		)`,

		// Backwards compat: add columns to existing tables.
		`ALTER TABLE "_kora_doctype" ADD COLUMN "config_json" TEXT`,

		// Add site columns for multi-tenant isolation (LibSQL backwards compat).
		`ALTER TABLE "_kora_doctype" ADD COLUMN "site" TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE "_kora_role" ADD COLUMN "site" TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE "_kora_role" ADD COLUMN "insights_access" INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE "_kora_permission" ADD COLUMN "site" TEXT NOT NULL DEFAULT ''`,

		// _kora_view
		`CREATE TABLE IF NOT EXISTS "_kora_view" (
			"name" TEXT NOT NULL PRIMARY KEY,
			"site" TEXT NOT NULL DEFAULT '',
			"route" TEXT NOT NULL,
			"type" TEXT NOT NULL DEFAULT 'custom',
			"layout" TEXT NOT NULL DEFAULT 'single',
			"label" TEXT NOT NULL DEFAULT '',
			"module" TEXT NOT NULL DEFAULT '',
			"source_doctype" TEXT NOT NULL DEFAULT '',
			"public_enabled" INTEGER NOT NULL DEFAULT 0,
			"public_components" TEXT,
			"public_allow_mutations" INTEGER NOT NULL DEFAULT 0,
			"config_json" TEXT,
			"idx" INTEGER NOT NULL DEFAULT 0,
			"creation" TEXT NOT NULL DEFAULT (STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW')),
			"modified" TEXT NOT NULL DEFAULT (STRFTIME('%Y-%m-%d %H:%M:%f', 'NOW'))
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_view_site" ON "_kora_view" ("site")`,
		`CREATE UNIQUE INDEX IF NOT EXISTS "idx_view_route_unique" ON "_kora_view" ("site", "route")`,
	}, append(libsqlFieldTableSQL(), PaymentTablesLibSQL()...)...)
}

// parseLibSQLConstraintField extracts the column name from SQLite constraint error messages.
// Format: "UNIQUE constraint failed: table_name.column_name"
func parseLibSQLConstraintField(msg, prefix string) string {
	idx := strings.Index(msg, prefix+": ")
	if idx < 0 {
		return ""
	}
	rest := msg[idx+len(prefix)+2:]
	// The format is "table.column" — extract the column part.
	dot := strings.IndexByte(rest, '.')
	if dot < 0 {
		return rest
	}
	return rest[dot+1:]
}

// isIdempotentSQLError returns true if the error is expected during
// idempotent DDL execution (CREATE IF NOT EXISTS, ALTER TABLE ADD COLUMN,
// CREATE INDEX IF NOT EXISTS). These errors are safe to ignore — the
// schema is already in the desired state.
func isIdempotentSQLError(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "already exists") ||
		strings.Contains(s, "Duplicate") ||
		strings.Contains(s, "duplicate column") ||
		strings.Contains(s, "no such column") ||
		strings.Contains(s, "Unknown column") ||
		strings.Contains(s, "doesn't exist") ||
		strings.Contains(s, "Can't DROP") ||
		strings.Contains(s, "check that column")
}

// executeDDLSequential runs DDL statements one at a time, skipping
// idempotent errors. Used as a fallback when batch execution fails
// because some statements were already applied.
func executeDDLSequential(db *sql.DB, statements []string) error {
	for _, stmt := range statements {
		if _, err := db.Exec(stmt); err != nil {
			if isIdempotentSQLError(err) {
				continue
			}
			return fmt.Errorf("executing DDL: %w\nSQL: %s", err, stmt)
		}
	}
	return nil
}

// libsqlFieldTableSQL creates _kora_field, the stored fields of each record
// type, and adds the columns later releases introduced.
func libsqlFieldTableSQL() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS "_kora_field" (
			"name" TEXT NOT NULL PRIMARY KEY,
			"site" TEXT NOT NULL DEFAULT '',
			"parent" TEXT NOT NULL,
			"fieldname" TEXT NOT NULL,
			"fieldtype" TEXT NOT NULL,
			"label" TEXT NOT NULL DEFAULT '',
			"options" TEXT,
			"reqd" INTEGER NOT NULL DEFAULT 0,
			"unique_constraint" INTEGER NOT NULL DEFAULT 0,
			"default_value" TEXT,
			"hidden" INTEGER NOT NULL DEFAULT 0,
			"read_only" INTEGER NOT NULL DEFAULT 0,
			"bold" INTEGER NOT NULL DEFAULT 0,
			"in_list_view" INTEGER NOT NULL DEFAULT 0,
			"in_standard_filter" INTEGER NOT NULL DEFAULT 0,
			"search_index" INTEGER NOT NULL DEFAULT 0,
			"description" TEXT,
			"depends_on" TEXT,
			"mandatory_depends_on" TEXT,
			"constraints_json" TEXT,
			"renamed_from" TEXT,
			"linked_field" TEXT NOT NULL DEFAULT '',
			"computed" TEXT,
			"idx" INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_parent" ON "_kora_field" ("parent")`,
		`CREATE INDEX IF NOT EXISTS "idx_parent_fieldname" ON "_kora_field" ("parent", "fieldname")`,
		`CREATE INDEX IF NOT EXISTS "idx_field_site" ON "_kora_field" ("site")`,

		// Add columns for backwards compat.
		`ALTER TABLE "_kora_field" ADD COLUMN "linked_field" TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE "_kora_field" ADD COLUMN "computed" TEXT`,
		`ALTER TABLE "_kora_field" ADD COLUMN "accept" TEXT`,
		`ALTER TABLE "_kora_field" ADD COLUMN "default_to_name" INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE "_kora_field" ADD COLUMN "field_precision" INTEGER`,
		`ALTER TABLE "_kora_field" ADD COLUMN "site" TEXT NOT NULL DEFAULT ''`,
	}
}
