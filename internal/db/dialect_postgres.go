package db

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/asenawritescode/kora/internal/dbaccess"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/lib/pq"
)

// PostgresDialect implements Dialect for PostgreSQL.
// It is a proof-of-concept that adding a new dialect to Kigae requires
// only a single file implementing the Dialect interface.
type PostgresDialect struct{}

func (d *PostgresDialect) DriverName() string { return "postgres" }

// IsAbortedTransaction reports 25P02 (in_failed_sql_transaction).
func (d *PostgresDialect) IsAbortedTransaction(err error) bool {
	var postgresErr *pq.Error
	return errors.As(err, &postgresErr) && postgresErr.Code == "25P02"
}

// IsUniqueViolation reports SQLSTATE 23505 (unique_violation).
func (d *PostgresDialect) IsUniqueViolation(err error) bool {
	var postgresErr *pq.Error
	return errors.As(err, &postgresErr) && postgresErr.Code == "23505"
}

// IsDuplicateIndex reports SQLSTATE 42P07. CreateIndex uses IF NOT EXISTS, so this is a fallback.
func (d *PostgresDialect) IsDuplicateIndex(err error) bool {
	var postgresErr *pq.Error
	return errors.As(err, &postgresErr) && postgresErr.Code == "42P07"
}

func (d *PostgresDialect) IsWriteConflict(err error) bool {
	var postgresErr *pq.Error
	if !errors.As(err, &postgresErr) {
		return false
	}
	return postgresErr.Code == "40001" || postgresErr.Code == "40P01"
}

func (d *PostgresDialect) Open(cfg DBConfig) (*sql.DB, error) {
	// Build DSN: postgres://user:pass@host:port/db?sslmode=disable
	dsn := fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable",
		cfg.User, cfg.Password, cfg.Host, cfg.Port, cfg.Name)
	for k, v := range cfg.Params {
		dsn += fmt.Sprintf("&%s=%s", k, v)
	}
	db, err := dbaccess.Open("postgres", dsn)
	if err != nil {
		return nil, err
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("pinging postgres: %w", err)
	}
	return db, nil
}

// ---------------------------------------------------------------------------
// Schema Introspection
// ---------------------------------------------------------------------------

func (d *PostgresDialect) LoadSchema(db *sql.DB, _ string) (*LiveSchema, error) {
	schema := &LiveSchema{Tables: make(map[string]*LiveTable)}

	// Read columns from INFORMATION_SCHEMA.
	colRows, err := db.Query(`
		SELECT TABLE_NAME, COLUMN_NAME, DATA_TYPE, IS_NULLABLE, COLUMN_DEFAULT,
			CHARACTER_MAXIMUM_LENGTH, NUMERIC_PRECISION, NUMERIC_SCALE
		FROM INFORMATION_SCHEMA.COLUMNS
		WHERE TABLE_SCHEMA = current_schema() AND TABLE_NAME LIKE 'tab%'
		ORDER BY TABLE_NAME, ORDINAL_POSITION`)
	if err != nil {
		return nil, fmt.Errorf("reading columns: %w", err)
	}
	defer colRows.Close()

	for colRows.Next() {
		var tableName, colName, colType, isNullable string
		var colDefault sql.NullString
		var charLength, numericPrecision, numericScale sql.NullInt64
		if err := colRows.Scan(&tableName, &colName, &colType, &isNullable, &colDefault, &charLength, &numericPrecision, &numericScale); err != nil {
			return nil, fmt.Errorf("scanning column: %w", err)
		}
		if charLength.Valid && strings.Contains(colType, "character varying") {
			colType = fmt.Sprintf("character varying(%d)", charLength.Int64)
		} else if numericPrecision.Valid && (colType == "numeric" || colType == "decimal") {
			if numericScale.Valid {
				colType = fmt.Sprintf("numeric(%d,%d)", numericPrecision.Int64, numericScale.Int64)
			} else {
				colType = fmt.Sprintf("numeric(%d)", numericPrecision.Int64)
			}
		}
		table := schema.ensureTable(tableName)
		table.Columns = append(table.Columns, LiveColumn{
			Name:         colName,
			Type:         colType,
			IsNullable:   isNullable == "YES",
			DefaultValue: colDefault.String,
		})
	}
	if err := colRows.Err(); err != nil {
		return nil, err
	}

	// Read indexes from pg_indexes view.
	idxRows, err := db.Query(`
		SELECT tablename, indexname, indexdef
		FROM pg_indexes
		WHERE schemaname = current_schema() AND tablename LIKE 'tab%'
		ORDER BY tablename, indexname`)
	if err != nil {
		return nil, fmt.Errorf("reading indexes: %w", err)
	}
	defer idxRows.Close()

	type idxKey struct{ table, name string }
	type pendingIndex struct {
		idx     *LiveIndex
		columns []string
	}
	seen := make(map[idxKey]*pendingIndex)
	var order []idxKey

	for idxRows.Next() {
		var tableName, indexName, indexDef string
		if err := idxRows.Scan(&tableName, &indexName, &indexDef); err != nil {
			return nil, fmt.Errorf("scanning index: %w", err)
		}
		key := idxKey{tableName, indexName}
		if _, ok := seen[key]; ok {
			continue
		}
		isUnique := strings.Contains(indexDef, "UNIQUE")
		cols := parsePostgresIndexColumns(indexDef)
		seen[key] = &pendingIndex{
			idx:     &LiveIndex{Name: indexName, IsUnique: isUnique},
			columns: cols,
		}
		order = append(order, key)
	}
	if err := idxRows.Err(); err != nil {
		return nil, err
	}
	for _, key := range order {
		p := seen[key]
		p.idx.Columns = p.columns
		table := schema.ensureTable(key.table)
		table.Indexes = append(table.Indexes, *p.idx)
	}

	return schema, nil
}

// parsePostgresIndexColumns extracts column names from a PostgreSQL index definition.
// Input: "CREATE UNIQUE INDEX uq_tabUser_email ON public.tabUser USING btree (email)"
// Output: ["email"]
func parsePostgresIndexColumns(indexDef string) []string {
	parenIdx := strings.LastIndex(indexDef, "(")
	if parenIdx < 0 || !strings.HasSuffix(indexDef, ")") {
		return nil
	}
	inner := indexDef[parenIdx+1 : len(indexDef)-1]
	if inner == "" {
		return nil
	}
	var cols []string
	for _, part := range strings.Split(inner, ",") {
		c := strings.TrimSpace(part)
		// Remove optional DESC/ASC/NULLS FIRST/LAST suffixes.
		c = strings.SplitN(c, " ", 2)[0]
		c = strings.Trim(c, `"`)
		if c != "" {
			cols = append(cols, c)
		}
	}
	return cols
}

// ---------------------------------------------------------------------------
// DDL Generation
// ---------------------------------------------------------------------------

func (d *PostgresDialect) CreateTable(dt *doctype.DocType) []string {
	var cols []string

	// System columns.
	cols = append(cols,
		`"name" VARCHAR(140) NOT NULL`,
		`"owner" VARCHAR(140) NOT NULL DEFAULT ''`,
		`"creation" TIMESTAMP NOT NULL DEFAULT NOW()`,
		`"modified" TIMESTAMP NOT NULL DEFAULT NOW()`,
		`"modified_by" VARCHAR(140) NOT NULL DEFAULT ''`,
		`"doc_status" SMALLINT NOT NULL DEFAULT 0`,
		`"idx" INTEGER NOT NULL DEFAULT 0`,
		`"revision" BIGINT NOT NULL DEFAULT 1`,
	)

	// Data columns.
	for _, f := range dt.DataFields() {
		if f.Fieldtype == "Table" {
			continue
		}
		col := fmt.Sprintf("%s %s", d.QuoteIdent(f.Fieldname), d.ColumnType(&f))
		defaultClause := sqlDefaultClause("postgres", f.Fieldtype, f.Default)
		if f.Reqd {
			col += " NOT NULL"
		} else if defaultClause == "" {
			col += " DEFAULT NULL"
		}
		col += defaultClause
		cols = append(cols, col)
	}

	// Primary key.
	cols = append(cols, `PRIMARY KEY ("name")`)

	tableName := d.QuoteIdent(dt.RawTableName())
	ddl := fmt.Sprintf("CREATE TABLE %s (\n  %s\n)", tableName, strings.Join(cols, ",\n  "))

	// Build statement list.
	var statements []string
	statements = append(statements, ddl)

	for _, f := range dt.DataFields() {
		if f.SearchIndex {
			statements = append(statements, d.CreateSearchIndex(dt.RawTableName(), f.Fieldname))
		}
	}
	for _, f := range dt.DataFields() {
		if f.Unique {
			statements = append(statements, d.CreateIndex(dt.RawTableName(), f.Fieldname, true))
		}
	}

	return statements
}

func (d *PostgresDialect) AddColumn(tableName string, f *doctype.Field) string {
	col := fmt.Sprintf("%s %s", d.QuoteIdent(f.Fieldname), d.ColumnType(f))
	defaultClause := sqlDefaultClause("postgres", f.Fieldtype, f.Default)
	if f.Reqd {
		col += " NOT NULL"
	} else if defaultClause == "" {
		col += " DEFAULT NULL"
	}
	col += defaultClause
	return fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s", d.QuoteIdent(tableName), col)
}

func (d *PostgresDialect) AlterColumn(tableName string, f *doctype.Field) string {
	return fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s TYPE %s",
		d.QuoteIdent(tableName), d.QuoteIdent(f.Fieldname), d.ColumnType(f))
}

// DropNotNull removes the NOT NULL constraint; type and default are kept.
func (d *PostgresDialect) DropNotNull(tableName string, f *doctype.Field, _ string) string {
	return fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s DROP NOT NULL", d.QuoteIdent(tableName), d.QuoteIdent(f.Fieldname))
}

func (d *PostgresDialect) RenameColumn(tableName, oldName, newName string) string {
	return fmt.Sprintf("ALTER TABLE %s RENAME COLUMN %s TO %s",
		d.QuoteIdent(tableName), d.QuoteIdent(oldName), d.QuoteIdent(newName))
}

func (d *PostgresDialect) CreateIndex(tableName, fieldName string, unique bool) string {
	uq := ""
	if unique {
		uq = "UNIQUE "
	}
	kind := PlainIndex
	if unique {
		kind = UniqueIndex
	}
	indexName := GeneratedIndex{Kind: kind, Table: tableName, Field: fieldName}.Name(d.IdentifierLimit())
	return fmt.Sprintf("CREATE %sINDEX IF NOT EXISTS %s ON %s (%s)",
		uq, d.QuoteIdent(indexName), d.QuoteIdent(tableName), d.QuoteIdent(fieldName))
}

// CreateSearchIndex creates a B-tree operator-class index suitable for the
// left-anchored LIKE predicates used by quick search. This keeps PostgreSQL
// from falling back to a table scan for configured picker fields.
func (d *PostgresDialect) CreateSearchIndex(tableName, fieldName string) string {
	indexName := d.SearchIndexName(tableName, fieldName)
	return fmt.Sprintf("CREATE INDEX IF NOT EXISTS %s ON %s (%s text_pattern_ops)",
		d.QuoteIdent(indexName), d.QuoteIdent(tableName), d.QuoteIdent(fieldName))
}

func (d *PostgresDialect) SearchIndexName(tableName, fieldName string) string {
	return GeneratedIndex{Kind: SearchIndex, Table: tableName, Field: fieldName}.Name(d.IdentifierLimit())
}

// IdentifierLimit is PostgreSQL's 63-byte limit on identifiers (NAMEDATALEN-1).
func (d *PostgresDialect) IdentifierLimit() IdentifierLimit {
	return IdentifierLimit{Max: 63}
}

func (d *PostgresDialect) DropIndex(tableName, indexName string) string {
	// PostgreSQL uses DROP INDEX without ON clause (indexes are schema-scoped).
	return fmt.Sprintf("DROP INDEX IF EXISTS %s", d.QuoteIdent(indexName))
}

func (d *PostgresDialect) DropColumn(tableName, columnName string) string {
	return fmt.Sprintf("ALTER TABLE %s DROP COLUMN %s", d.QuoteIdent(tableName), d.QuoteIdent(columnName))
}

// DatabaseSizeQuery returns the current database's total size in bytes.
func (d *PostgresDialect) DatabaseSizeQuery() string {
	return "SELECT pg_database_size(current_database())"
}

func (d *PostgresDialect) QuoteIdent(name string) string {
	return `"` + name + `"`
}

func (d *PostgresDialect) SystemColumnDDL() []string {
	return []string{
		`"name" VARCHAR(140) NOT NULL`,
		`"owner" VARCHAR(140) NOT NULL DEFAULT ''`,
		`"creation" TIMESTAMP NOT NULL DEFAULT NOW()`,
		`"modified" TIMESTAMP NOT NULL DEFAULT NOW()`,
		`"modified_by" VARCHAR(140) NOT NULL DEFAULT ''`,
		`"doc_status" SMALLINT NOT NULL DEFAULT 0`,
		`"idx" INTEGER NOT NULL DEFAULT 0`,
	}
}

func (d *PostgresDialect) ChildColumnDDL() []string {
	return []string{
		`"parent" VARCHAR(140) NOT NULL DEFAULT ''`,
		`"parentfield" VARCHAR(140) NOT NULL DEFAULT ''`,
		`"parenttype" VARCHAR(140) NOT NULL DEFAULT ''`,
	}
}

func (d *PostgresDialect) TableSuffix() string {
	return ""
}

func (d *PostgresDialect) ColumnType(f *doctype.Field) string {
	switch f.Fieldtype {
	case "Data", "Select", "Link", "Dynamic Link", "User":
		return "VARCHAR(140)"
	case "Text", "Text Editor":
		return "TEXT"
	case "Int":
		return "BIGINT"
	case "Float", "Currency", "Percent":
		return "DECIMAL(21,9)"
	case "Check":
		return "BOOLEAN"
	case "Date":
		return "DATE"
	case "Time":
		return "TIME"
	case "Datetime":
		return "TIMESTAMP"
	case "Attach", "Attach Image", "Attach Audio":
		return "TEXT"
	case "JSON":
		return "JSONB"
	case "Password":
		return "VARCHAR(255)"
	default:
		return "TEXT"
	}
}

func (d *PostgresDialect) NowTimestamp() string {
	return "NOW()"
}

// NowMinusSeconds is the database clock minus the bound seconds in the session zone.
func (d *PostgresDialect) NowMinusSeconds() string {
	return "(NOW() - (? * INTERVAL '1 second'))"
}

func (d *PostgresDialect) ParseError(err error, dt *doctype.DocType) *doctype.ValidationError {
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) {
		return nil
	}
	switch pqErr.Code {
	case "23505": // unique_violation
		fieldName := uniqueIndexName(pqErr.Constraint).fieldOf(dt, pqErr.Table, d.IdentifierLimit())
		if fieldName == "" {
			fieldName = pqErr.Column
		}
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
	case "23502": // not_null_violation
		fieldName := pqErr.Column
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

// uniqueIndexName is the name of a unique index as CreateIndex writes
// it: uq_<table>_<field>. pq.Error.Column is empty for unique violations, so
// the field comes from this name.
type uniqueIndexName string

// field returns the field part of the name for table, or "" when the name was
// not built for that table.
func (c uniqueIndexName) field(table string) string {
	prefix := "uq_" + table + "_"
	if !strings.HasPrefix(string(c), prefix) {
		return ""
	}
	return strings.TrimPrefix(string(c), prefix)
}

// fieldOf returns the field of dt the index was built for. table is the
// table the database reports, empty when it reports none; a name shortened to
// the limit is only recognised by rebuilding it from the table. The index of
// a child type's field is on a child table, tab<Parent>__<tablefield>, so
// when the name is not for dt's own table it is matched by the longest field
// name it ends with.
func (c uniqueIndexName) fieldOf(dt *doctype.DocType, table string, limit IdentifierLimit) string {
	for _, t := range []string{table, dt.RawTableName()} {
		for _, f := range dt.DataFields() {
			if t != "" && (GeneratedIndex{Kind: UniqueIndex, Table: t, Field: f.Fieldname}).Matches(string(c), limit) {
				return f.Fieldname
			}
		}
	}
	own := c.field(dt.RawTableName())
	if (own != "" && dt.GetField(own) != nil) || !strings.HasPrefix(string(c), "uq_") {
		return own
	}
	match := ""
	for _, f := range dt.DataFields() {
		if strings.HasSuffix(string(c), "_"+f.Fieldname) && len(f.Fieldname) > len(match) {
			match = f.Fieldname
		}
	}
	if match == "" {
		return own
	}
	return match
}

func (d *PostgresDialect) Placeholder(n int) string {
	return fmt.Sprintf("$%d", n)
}

func (d *PostgresDialect) UpsertClause(conflictCols []string, updateCols []string) string {
	var quotedCols []string
	for _, col := range conflictCols {
		quotedCols = append(quotedCols, d.QuoteIdent(col))
	}
	var parts []string
	for _, col := range updateCols {
		parts = append(parts, fmt.Sprintf("%s = EXCLUDED.%s", d.QuoteIdent(col), d.QuoteIdent(col)))
	}
	return fmt.Sprintf("ON CONFLICT(%s) DO UPDATE SET %s", strings.Join(quotedCols, ", "), strings.Join(parts, ", "))
}

func (d *PostgresDialect) UpsertIncrement(conflictCols []string, incrementCols []string) string {
	return d.UpsertIncrementForTable("", conflictCols, incrementCols)
}

func (d *PostgresDialect) UpsertIncrementForTable(tableName string, conflictCols []string, incrementCols []string) string {
	var quotedCols []string
	for _, col := range conflictCols {
		quotedCols = append(quotedCols, d.QuoteIdent(col))
	}
	var parts []string
	for _, col := range incrementCols {
		q := d.QuoteIdent(col)
		current := q
		if tableName != "" {
			current = d.QuoteIdent(tableName) + "." + q
		}
		parts = append(parts, fmt.Sprintf("%s = %s + EXCLUDED.%s", q, current, q))
	}
	return fmt.Sprintf("ON CONFLICT(%s) DO UPDATE SET %s", strings.Join(quotedCols, ", "), strings.Join(parts, ", "))
}

// InsertIgnoreSQL appends ON CONFLICT DO NOTHING: PostgreSQL has no INSERT IGNORE prefix.
func (d *PostgresDialect) InsertIgnoreSQL(insert string) string {
	return insert + " ON CONFLICT DO NOTHING"
}

// SharedRowLock is PostgreSQL's locking read: FOR SHARE.
func (d *PostgresDialect) SharedRowLock() string { return " FOR SHARE" }

// ExclusiveRowLock is PostgreSQL's locking read: FOR UPDATE.
func (d *PostgresDialect) ExclusiveRowLock() string { return " FOR UPDATE" }

// AllocateNameNumber issues the next PREFIX-NNNN number. The prefix is its own
// counter key, so it shares the series path.
func (d *PostgresDialect) AllocateNameNumber(tx *sql.Tx, doctypeName, prefix, tableName string) (int64, error) {
	return d.AllocateSeriesNumber(tx, doctypeName, prefix, func() (int64, error) {
		var maxNum sql.NullInt64
		if err := tx.QueryRow(d.NameGenQuery(tableName), prefix+"-%").Scan(&maxNum); err != nil {
			return 0, fmt.Errorf("reading max name number: %w", err)
		}
		return maxNum.Int64, nil
	})
}

// AllocateSeriesNumber increments the counter row by one and returns the number.
func (d *PostgresDialect) AllocateSeriesNumber(tx *sql.Tx, doctypeName, key string, seed func() (int64, error)) (int64, error) {
	_, last, err := d.ReserveSeriesRange(tx, doctypeName, key, 1, seed)
	return last, err
}

// ReserveSeriesRange moves the counter row forward by size in one statement.
// The table scan behind seed runs only when the row is missing; the upsert
// covers a concurrent insert of the same key.
func (d *PostgresDialect) ReserveSeriesRange(tx *sql.Tx, doctypeName, key string, size int64, seed func() (int64, error)) (int64, int64, error) {
	var last int64
	err := tx.QueryRow(
		`UPDATE "_kora_naming_series" SET "current" = "current" + $3, "modified" = NOW()
WHERE "doctype" = $1 AND "prefix" = $2
RETURNING "current"`,
		doctypeName, key, size,
	).Scan(&last)
	if err == nil {
		return last - size + 1, last, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, 0, fmt.Errorf("allocating series number: %w", err)
	}
	highest, err := seed()
	if err != nil {
		return 0, 0, err
	}
	if err = tx.QueryRow(
		`INSERT INTO "_kora_naming_series" ("doctype", "prefix", "current", "modified")
VALUES ($1, $2, $3, NOW())
ON CONFLICT ("doctype", "prefix")
DO UPDATE SET "current" = "_kora_naming_series"."current" + $4,
              "modified" = NOW()
RETURNING "current"`,
		doctypeName, key, highest+size, size,
	).Scan(&last); err != nil {
		return 0, 0, fmt.Errorf("allocating series number: %w", err)
	}
	return last - size + 1, last, nil
}

// OpenNumberBlocks returns the open ranges of doctypeName reserved for owner.
func (d *PostgresDialect) OpenNumberBlocks(tx *sql.Tx, doctypeName, owner string) ([]NumberBlockRow, error) {
	return scanNumberBlocks(tx.Query(
		`SELECT "doctype", "prefix", "owner", "state", "first_number", "last_number" FROM "_kora_number_block" WHERE "doctype" = $1 AND "owner" = $2 AND "state" = 'open'`,
		doctypeName, owner,
	))
}

// RecordNumberBlock inserts one reserved range into _kora_number_block.
func (d *PostgresDialect) RecordNumberBlock(tx *sql.Tx, row NumberBlockRow) error {
	if _, err := tx.Exec(
		`INSERT INTO "_kora_number_block" ("doctype", "prefix", "first_number", "last_number", "owner", "state") VALUES ($1, $2, $3, $4, $5, $6)`,
		row.Doctype, row.Prefix, row.First, row.Last, row.Owner, row.State,
	); err != nil {
		return fmt.Errorf("recording number block: %w", err)
	}
	return nil
}

// NameGenQuery returns the query for the highest existing number under a name prefix.
func (d *PostgresDialect) NameGenQuery(tableName string) string {
	// PostgreSQL: SPLIT_PART(name, '-', 2) extracts the text after the first dash.
	return fmt.Sprintf(
		"SELECT COALESCE(MAX(CAST(SPLIT_PART(name, '-', 2) AS INTEGER)), 0) FROM %s WHERE name LIKE $1",
		d.QuoteIdent(tableName),
	)
}

// ExecuteBatch runs multiple DDL statements atomically inside a transaction.
func (d *PostgresDialect) ExecuteBatch(db *sql.DB, statements []string) error {
	if len(statements) == 0 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin transaction for DDL batch: %w", err)
	}
	defer tx.Rollback()
	for _, stmt := range statements {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("executing DDL: %w\nSQL: %s", err, stmt)
		}
	}
	return tx.Commit()
}

// numberBlockSQL creates _kora_number_block: a range of series numbers
// reserved for one owner.
func (d *PostgresDialect) numberBlockSQL() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS "_kora_number_block" (
				"doctype" VARCHAR(140) NOT NULL,
				"prefix" VARCHAR(32) NOT NULL,
				"first_number" BIGINT NOT NULL,
				"last_number" BIGINT NOT NULL,
				"owner" VARCHAR(140) NOT NULL,
				"state" VARCHAR(16) NOT NULL,
				"creation" TIMESTAMP NOT NULL DEFAULT NOW(),
				PRIMARY KEY ("doctype", "prefix", "first_number")
			)`,
	}
}

func (d *PostgresDialect) SystemTableSQL() []string {
	return append(append(append(append(d.numberBlockSQL(), postgresRoleSQL()...), d.aiPendingWriteSQL()...), []string{
		// _kora_naming_series
		`CREATE TABLE IF NOT EXISTS "_kora_naming_series" (
			"doctype" VARCHAR(140) NOT NULL,
			"prefix" VARCHAR(32) NOT NULL,
			"current" BIGINT NOT NULL DEFAULT 0,
			"modified" TIMESTAMP NOT NULL DEFAULT NOW(),
			PRIMARY KEY ("doctype", "prefix")
		)`,

		// _kora_doctype
		`CREATE TABLE IF NOT EXISTS "_kora_doctype" (
			"name" VARCHAR(140) PRIMARY KEY,
			"site" VARCHAR(140) NOT NULL DEFAULT '',
			"module" VARCHAR(140) NOT NULL DEFAULT '',
			"is_submittable" SMALLINT NOT NULL DEFAULT 0,
			"is_child_table" SMALLINT NOT NULL DEFAULT 0,
			"is_single" SMALLINT NOT NULL DEFAULT 0,
			"track_changes" SMALLINT NOT NULL DEFAULT 0,
			"title_field" VARCHAR(140) NOT NULL DEFAULT 'name',
			"search_fields" VARCHAR(255) NOT NULL DEFAULT '',
			"sort_field" VARCHAR(140) NOT NULL DEFAULT 'modified',
			"sort_order" VARCHAR(4) NOT NULL DEFAULT 'DESC',
			"description" TEXT,
			"config_json" JSONB,
			"version" INTEGER NOT NULL DEFAULT 1,
			"creation" TIMESTAMP NOT NULL DEFAULT NOW(),
			"modified" TIMESTAMP NOT NULL DEFAULT NOW()
		)`,
		`ALTER TABLE "_kora_doctype" ADD COLUMN "site" VARCHAR(140) NOT NULL DEFAULT ''`,
		`ALTER TABLE "_kora_doctype" ADD COLUMN "version" INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE "_kora_doctype" ADD COLUMN "config_json" JSONB`,
		`CREATE INDEX IF NOT EXISTS "idx_doctype_site" ON "_kora_doctype" ("site")`,

		// _kora_permission
		`CREATE TABLE IF NOT EXISTS "_kora_permission" (
			"name" VARCHAR(140) PRIMARY KEY,
			"site" VARCHAR(140) NOT NULL DEFAULT '',
			"doctype" VARCHAR(140) NOT NULL,
			"role" VARCHAR(140) NOT NULL,
			"can_read" SMALLINT NOT NULL DEFAULT 0,
			"can_write" SMALLINT NOT NULL DEFAULT 0,
			"can_create" SMALLINT NOT NULL DEFAULT 0,
			"can_delete" SMALLINT NOT NULL DEFAULT 0,
			"can_submit" SMALLINT NOT NULL DEFAULT 0,
			"can_cancel" SMALLINT NOT NULL DEFAULT 0,
			"can_amend" SMALLINT NOT NULL DEFAULT 0,
			"can_export" SMALLINT NOT NULL DEFAULT 0,
			"can_import" SMALLINT NOT NULL DEFAULT 0,
			"can_report" SMALLINT NOT NULL DEFAULT 0,
			"if_owner" SMALLINT NOT NULL DEFAULT 0,
			"if_assigned" TEXT NOT NULL DEFAULT '[]',
			"scope_json" TEXT NOT NULL DEFAULT '{}'
		)`,
		`ALTER TABLE "_kora_permission" ADD COLUMN "site" VARCHAR(140) NOT NULL DEFAULT ''`,
		`ALTER TABLE "_kora_permission" ADD COLUMN IF NOT EXISTS "if_assigned" TEXT NOT NULL DEFAULT '[]'`,
		`ALTER TABLE "_kora_permission" ADD COLUMN IF NOT EXISTS "scope_json" TEXT NOT NULL DEFAULT '{}'`,
		`CREATE UNIQUE INDEX IF NOT EXISTS "idx_doctype_role" ON "_kora_permission" ("doctype", "role")`,

		// _kora_config_version
		`CREATE TABLE IF NOT EXISTS "_kora_config_version" (
			"id" VARCHAR(36) PRIMARY KEY,
			"site" VARCHAR(140) NOT NULL,
			"version" INTEGER NOT NULL,
			"created_at" TIMESTAMP NOT NULL DEFAULT NOW(),
			"created_by" VARCHAR(140) NOT NULL DEFAULT 'system',
			"label" VARCHAR(255) NOT NULL DEFAULT '',
			"changelog" JSONB,
			"status" VARCHAR(20) NOT NULL DEFAULT 'Draft',
			"config" TEXT,
			"change_list" JSONB,
			"config_hash" VARCHAR(64) NOT NULL DEFAULT '',
			"base_version_id" VARCHAR(36) NOT NULL DEFAULT '',
			"min_kora_version" VARCHAR(20) NOT NULL DEFAULT ''
		)`,
		`ALTER TABLE "_kora_config_version" ADD COLUMN "status" VARCHAR(20) NOT NULL DEFAULT 'Superseded'`,
		`ALTER TABLE "_kora_config_version" ADD COLUMN "is_active" SMALLINT NOT NULL DEFAULT 0`,
		`DO $$ BEGIN IF EXISTS (
			SELECT 1 FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = '_kora_config_version'
			AND column_name = 'config' AND data_type = 'jsonb'
		) THEN
			ALTER TABLE "_kora_config_version" ALTER COLUMN "config" TYPE TEXT
			USING CASE WHEN "config" IS NULL THEN NULL WHEN jsonb_typeof("config") = 'string' THEN "config" #>> '{}' ELSE "config"::text END;
		END IF; END $$`,
		`ALTER TABLE "_kora_config_version" ADD COLUMN "change_list" JSONB`,
		`ALTER TABLE "_kora_config_version" ADD COLUMN "config_hash" VARCHAR(64) NOT NULL DEFAULT ''`,
		`ALTER TABLE "_kora_config_version" ADD COLUMN "base_version_id" VARCHAR(36) NOT NULL DEFAULT ''`,
		`ALTER TABLE "_kora_config_version" ADD COLUMN "min_kora_version" VARCHAR(20) NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS "idx_site_status" ON "_kora_config_version" ("site", "status")`,
		`CREATE UNIQUE INDEX IF NOT EXISTS "idx_site_version_unique" ON "_kora_config_version" ("site", "version")`,
		`CREATE TABLE IF NOT EXISTS "_kora_site_setting" (
			"site" VARCHAR(140) NOT NULL,
			"setting_key" VARCHAR(140) NOT NULL,
			"setting_value" VARCHAR(255) NOT NULL DEFAULT '',
			"modified" TIMESTAMP NOT NULL DEFAULT NOW(),
			PRIMARY KEY ("site", "setting_key")
		)`,

		// _kora_site_registry
		`CREATE TABLE IF NOT EXISTS "_kora_site_registry" (
			"site" VARCHAR(140) PRIMARY KEY,
			"db_type" VARCHAR(20) NOT NULL DEFAULT 'mysql',
			"db_host" VARCHAR(255) NOT NULL DEFAULT '',
			"db_port" INTEGER NOT NULL DEFAULT 0,
			"db_name" VARCHAR(255) NOT NULL DEFAULT '',
			"db_user" VARCHAR(255) NOT NULL DEFAULT '',
			"db_password" TEXT,
			"db_password_encrypted" SMALLINT NOT NULL DEFAULT 0,
			"file_storage" VARCHAR(20) NOT NULL DEFAULT 'local',
			"storage_bucket" VARCHAR(63) NOT NULL DEFAULT '',
			"domains_json" JSONB,
			"status" VARCHAR(20) NOT NULL DEFAULT 'active',
			"created_at" TIMESTAMP NOT NULL DEFAULT NOW(),
			"updated_at" TIMESTAMP NOT NULL DEFAULT NOW()
		)`,
		`ALTER TABLE "_kora_site_registry" ADD COLUMN "db_password" TEXT`,
		`ALTER TABLE "_kora_site_registry" ADD COLUMN "db_password_encrypted" SMALLINT NOT NULL DEFAULT 0`,
		`ALTER TABLE "_kora_site_registry" ADD COLUMN "domains_json" JSONB`,
		`ALTER TABLE "_kora_site_registry" ADD COLUMN "status" VARCHAR(20) NOT NULL DEFAULT 'active'`,
		`ALTER TABLE "_kora_site_registry" ADD COLUMN "created_at" TIMESTAMP NOT NULL DEFAULT NOW()`,
		`ALTER TABLE "_kora_site_registry" ADD COLUMN "updated_at" TIMESTAMP NOT NULL DEFAULT NOW()`,
		`ALTER TABLE "_kora_site_registry" ADD COLUMN "file_storage" VARCHAR(20) NOT NULL DEFAULT 'local'`,
		`ALTER TABLE "_kora_site_registry" ADD COLUMN "storage_bucket" VARCHAR(63) NOT NULL DEFAULT ''`,
		`ALTER TABLE "_kora_site_registry" ADD COLUMN "runtime_cell_id" VARCHAR(80) NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS "idx_site_registry_status" ON "_kora_site_registry" ("status")`,

		// _kora_user
		`CREATE TABLE IF NOT EXISTS "_kora_user" (
			"name" VARCHAR(140) PRIMARY KEY,
			"site" VARCHAR(140) NOT NULL DEFAULT '',
			"email" VARCHAR(255) NOT NULL DEFAULT '',
			"password_hash" VARCHAR(255) NOT NULL,
			"full_name" VARCHAR(255) NOT NULL DEFAULT '',
			"enabled" SMALLINT NOT NULL DEFAULT 1,
			"email_verified_at" TIMESTAMP,
			"roles" TEXT,
			"creation" TIMESTAMP NOT NULL DEFAULT NOW(),
			"modified" TIMESTAMP NOT NULL DEFAULT NOW()
		)`,
		`ALTER TABLE "_kora_user" ADD COLUMN "site" VARCHAR(140) NOT NULL DEFAULT ''`,
		`ALTER TABLE "_kora_user" ADD COLUMN "email_verified_at" TIMESTAMP`,
		`CREATE UNIQUE INDEX IF NOT EXISTS "idx_site_email" ON "_kora_user" ("site", "email")`,
		`CREATE INDEX IF NOT EXISTS "idx_user_picker_name" ON "_kora_user" ("site", "enabled", lower("full_name") text_pattern_ops, "name")`,
		`CREATE INDEX IF NOT EXISTS "idx_user_picker_email" ON "_kora_user" ("site", "enabled", lower("email") text_pattern_ops, "full_name", "name")`,

		// _kora_session
		`CREATE TABLE IF NOT EXISTS "_kora_session" (
			"sid" VARCHAR(255) PRIMARY KEY,
			"site" VARCHAR(140) NOT NULL DEFAULT '',
			"user" VARCHAR(140) NOT NULL,
			"data" JSONB,
			"expires_at" TIMESTAMP NOT NULL,
			"created_at" TIMESTAMP NOT NULL DEFAULT NOW()
		)`,
		`ALTER TABLE "_kora_session" ADD COLUMN "site" VARCHAR(140) NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS "idx_user" ON "_kora_session" ("user")`,
		`CREATE INDEX IF NOT EXISTS "idx_expires" ON "_kora_session" ("expires_at")`,

		// _kora_magic_link
		`CREATE TABLE IF NOT EXISTS "_kora_magic_link" (
			"id" VARCHAR(255) PRIMARY KEY,
			"site" VARCHAR(140) NOT NULL DEFAULT '',
			"email" VARCHAR(255) NOT NULL DEFAULT '',
			"token_hash" VARCHAR(64) NOT NULL,
			"expires_at" TIMESTAMP NOT NULL,
			"used_at" TIMESTAMP,
			"revoked_at" TIMESTAMP,
			"created_at" TIMESTAMP NOT NULL DEFAULT NOW()
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS "idx_magic_token_hash" ON "_kora_magic_link" ("token_hash")`,
		`CREATE INDEX IF NOT EXISTS "idx_magic_site_email" ON "_kora_magic_link" ("site", "email")`,
		`CREATE INDEX IF NOT EXISTS "idx_magic_expires" ON "_kora_magic_link" ("expires_at")`,
		`CREATE TABLE IF NOT EXISTS "_kora_magic_link_delivery" (
			"operation_id" VARCHAR(255) PRIMARY KEY,
			"tenant_id" VARCHAR(140) NOT NULL,
			"email" VARCHAR(255) NOT NULL,
			"magic_link_id" VARCHAR(255) NOT NULL,
			"status" VARCHAR(20) NOT NULL,
			"worker_fence" BIGINT NOT NULL,
			"created_at" TIMESTAMP NOT NULL DEFAULT NOW(),
			"updated_at" TIMESTAMP NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_magic_delivery_tenant_status" ON "_kora_magic_link_delivery" ("tenant_id", "status")`,

		// _kora_secret
		`CREATE TABLE IF NOT EXISTS "_kora_secret" (
			"site" VARCHAR(140) NOT NULL,
			"key_name" VARCHAR(140) NOT NULL,
			"encrypted_value" BYTEA NOT NULL,
			"created_at" TIMESTAMP NOT NULL DEFAULT NOW(),
			"updated_at" TIMESTAMP NOT NULL DEFAULT NOW(),
			PRIMARY KEY ("site", "key_name")
		)`,

		// _kora_view
		`CREATE TABLE IF NOT EXISTS "_kora_view" (
			"name" VARCHAR(140) NOT NULL PRIMARY KEY,
			"site" VARCHAR(140) NOT NULL DEFAULT '',
			"route" VARCHAR(255) NOT NULL,
			"type" VARCHAR(50) NOT NULL DEFAULT 'custom',
			"layout" VARCHAR(50) NOT NULL DEFAULT 'single',
			"label" VARCHAR(255) NOT NULL DEFAULT '',
			"module" VARCHAR(140) NOT NULL DEFAULT '',
			"source_doctype" VARCHAR(140) NOT NULL DEFAULT '',
			"public_enabled" SMALLINT NOT NULL DEFAULT 0,
			"public_components" TEXT,
			"public_allow_mutations" SMALLINT NOT NULL DEFAULT 0,
			"config_json" JSONB,
			"idx" INTEGER NOT NULL DEFAULT 0,
			"creation" TIMESTAMP NOT NULL DEFAULT NOW(),
			"modified" TIMESTAMP NOT NULL DEFAULT NOW()
		)`,
		`CREATE INDEX IF NOT EXISTS "idx_view_site" ON "_kora_view" ("site")`,
		`CREATE UNIQUE INDEX IF NOT EXISTS "idx_view_route_unique" ON "_kora_view" ("site", "route")`,

		// Backward compat: existing _kora_view tables may lack idx column.
		`ALTER TABLE "_kora_view" ADD COLUMN IF NOT EXISTS "idx" INTEGER NOT NULL DEFAULT 0`,
	}...), append(append(postgresFieldTableSQL(), PaymentTablesPostgres()...), append(DashboardOverrideTablesPostgres(), SavedReportTablesPostgres()...)...)...)
}

// postgresFieldTableSQL creates _kora_field, the stored fields of each record
// type, and adds the columns later releases introduced.
func postgresFieldTableSQL() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS "_kora_field" (
			"name" VARCHAR(140) PRIMARY KEY,
			"site" VARCHAR(140) NOT NULL DEFAULT '',
			"parent" VARCHAR(140) NOT NULL,
			"fieldname" VARCHAR(140) NOT NULL,
			"fieldtype" VARCHAR(50) NOT NULL,
			"label" VARCHAR(255) NOT NULL DEFAULT '',
			"options" TEXT,
			"reqd" SMALLINT NOT NULL DEFAULT 0,
			"unique_constraint" SMALLINT NOT NULL DEFAULT 0,
			"default_value" VARCHAR(255),
			"hidden" SMALLINT NOT NULL DEFAULT 0,
			"read_only" SMALLINT NOT NULL DEFAULT 0,
			"bold" SMALLINT NOT NULL DEFAULT 0,
			"in_list_view" SMALLINT NOT NULL DEFAULT 0,
			"in_standard_filter" SMALLINT NOT NULL DEFAULT 0,
			"search_index" SMALLINT NOT NULL DEFAULT 0,
			"description" TEXT,
			"depends_on" TEXT,
			"mandatory_depends_on" TEXT,
			"constraints_json" JSONB,
			"renamed_from" VARCHAR(140),
			"linked_field" VARCHAR(255) NOT NULL DEFAULT '',
			"computed" TEXT,
			"idx" INTEGER NOT NULL DEFAULT 0
		)`,
		`ALTER TABLE "_kora_field" ADD COLUMN "linked_field" VARCHAR(255) NOT NULL DEFAULT ''`,
		`ALTER TABLE "_kora_field" ADD COLUMN "computed" TEXT`,
		`ALTER TABLE "_kora_field" ADD COLUMN "accept" TEXT`,
		`ALTER TABLE "_kora_field" ADD COLUMN "default_to_name" SMALLINT NOT NULL DEFAULT 0`,
		`ALTER TABLE "_kora_field" ADD COLUMN "field_precision" INTEGER`,
		`ALTER TABLE "_kora_field" ADD COLUMN "site" VARCHAR(140) NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS "idx_parent" ON "_kora_field" ("parent")`,
		`CREATE INDEX IF NOT EXISTS "idx_parent_fieldname" ON "_kora_field" ("parent", "fieldname")`,
	}
}

// postgresRoleSQL is the _kora_role table and its column additions. It runs before the other system tables, which do not reference it.
func postgresRoleSQL() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS "_kora_role" (
			"name" VARCHAR(140) PRIMARY KEY,
			"site" VARCHAR(140) NOT NULL DEFAULT '',
			"workspace_access" SMALLINT NOT NULL DEFAULT 1,
			"description" TEXT
		)`,
		`ALTER TABLE "_kora_role" ADD COLUMN "site" VARCHAR(140) NOT NULL DEFAULT ''`,
		`ALTER TABLE "_kora_role" ADD COLUMN "insights_access" SMALLINT NOT NULL DEFAULT 1`,
	}
}
