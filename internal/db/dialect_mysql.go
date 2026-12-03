package db

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/asenawritescode/kora/internal/dbaccess"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/go-sql-driver/mysql"
)

// MySQLDialect implements Dialect for MySQL 8.0.
type MySQLDialect struct{}

func (d *MySQLDialect) DriverName() string { return "mysql" }

// IsAbortedTransaction is always false: MySQL reports no SQLSTATE 25P02.
func (d *MySQLDialect) IsAbortedTransaction(err error) bool { return false }

// IsUniqueViolation reports MySQL error 1062 (duplicate entry).
func (d *MySQLDialect) IsUniqueViolation(err error) bool {
	var mysqlErr *mysql.MySQLError
	return errors.As(err, &mysqlErr) && mysqlErr.Number == 1062
}

// IsDuplicateIndex reports MySQL error 1061 (duplicate key name): MySQL has no CREATE INDEX IF NOT EXISTS.
func (d *MySQLDialect) IsDuplicateIndex(err error) bool {
	var mysqlErr *mysql.MySQLError
	return errors.As(err, &mysqlErr) && mysqlErr.Number == 1061
}

func (d *MySQLDialect) IsWriteConflict(err error) bool {
	var mysqlErr *mysql.MySQLError
	if !errors.As(err, &mysqlErr) {
		return false
	}
	return mysqlErr.Number == 1205 || mysqlErr.Number == 1213
}

func (d *MySQLDialect) Open(cfg DBConfig) (*sql.DB, error) {
	dsn := fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?parseTime=true&charset=utf8mb4&collation=utf8mb4_unicode_ci",
		cfg.User, cfg.Password, cfg.Host, cfg.Port, cfg.Name)
	db, err := dbaccess.Open("mysql", dsn)
	if err != nil {
		return nil, err
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("pinging mysql: %w", err)
	}
	return db, nil
}

// ---------------------------------------------------------------------------
// Schema Introspection
// ---------------------------------------------------------------------------

func (d *MySQLDialect) LoadSchema(db *sql.DB, dbName string) (*LiveSchema, error) {
	schema := &LiveSchema{Tables: make(map[string]*LiveTable)}
	schemaName := strings.TrimSpace(dbName)
	var selectedSchema sql.NullString
	if err := db.QueryRow("SELECT DATABASE()").Scan(&selectedSchema); err == nil && selectedSchema.Valid && selectedSchema.String != "" {
		schemaName = selectedSchema.String
	}

	// Read columns from INFORMATION_SCHEMA.
	colRows, err := db.Query(`
		SELECT TABLE_NAME, COLUMN_NAME, COLUMN_TYPE, IS_NULLABLE, COLUMN_DEFAULT
		FROM INFORMATION_SCHEMA.COLUMNS
		WHERE TABLE_SCHEMA = ? AND TABLE_NAME LIKE 'tab%'
		ORDER BY TABLE_NAME, ORDINAL_POSITION`, schemaName)
	if err != nil {
		return nil, fmt.Errorf("reading columns: %w", err)
	}
	defer colRows.Close()

	for colRows.Next() {
		var tableName, colName, colType, isNullable string
		var colDefault sql.NullString
		if err := colRows.Scan(&tableName, &colName, &colType, &isNullable, &colDefault); err != nil {
			return nil, fmt.Errorf("scanning column: %w", err)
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

	// Read indexes from INFORMATION_SCHEMA.
	idxRows, err := db.Query(`
		SELECT TABLE_NAME, INDEX_NAME, COLUMN_NAME, NON_UNIQUE
		FROM INFORMATION_SCHEMA.STATISTICS
		WHERE TABLE_SCHEMA = ? AND TABLE_NAME LIKE 'tab%'
		ORDER BY TABLE_NAME, INDEX_NAME, SEQ_IN_INDEX`, schemaName)
	if err != nil {
		return nil, fmt.Errorf("reading indexes: %w", err)
	}
	defer idxRows.Close()

	type idxKey struct{ table, name string }
	seen := make(map[idxKey]*LiveIndex)
	var order []idxKey
	for idxRows.Next() {
		var tableName, indexName, columnName string
		var nonUnique int
		if err := idxRows.Scan(&tableName, &indexName, &columnName, &nonUnique); err != nil {
			return nil, fmt.Errorf("scanning index: %w", err)
		}
		key := idxKey{tableName, indexName}
		idx, ok := seen[key]
		if !ok {
			idx = &LiveIndex{Name: indexName, IsUnique: nonUnique == 0}
			seen[key] = idx
			order = append(order, key)
		}
		idx.Columns = append(idx.Columns, columnName)
	}
	if err := idxRows.Err(); err != nil {
		return nil, err
	}
	for _, key := range order {
		table := schema.ensureTable(key.table)
		table.Indexes = append(table.Indexes, *seen[key])
	}

	return schema, nil
}

func (s *LiveSchema) ensureTable(name string) *LiveTable {
	t, ok := s.Tables[name]
	if !ok {
		t = &LiveTable{Name: name}
		s.Tables[name] = t
	}
	return t
}

// ---------------------------------------------------------------------------
// DDL Generation
// ---------------------------------------------------------------------------

func (d *MySQLDialect) CreateTable(dt *doctype.DocType) []string {
	var cols []string

	// System columns.
	cols = append(cols,
		"name VARCHAR(140) NOT NULL",
		"owner VARCHAR(140) NOT NULL DEFAULT ''",
		"creation DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6)",
		"modified DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6)",
		"modified_by VARCHAR(140) NOT NULL DEFAULT ''",
		"doc_status TINYINT(1) NOT NULL DEFAULT 0",
		"idx INT NOT NULL DEFAULT 0",
		"revision BIGINT NOT NULL DEFAULT 1",
	)

	// Data columns.
	for _, f := range dt.DataFields() {
		if f.Fieldtype == "Table" {
			continue
		}
		col := fmt.Sprintf("%s %s", d.QuoteIdent(f.Fieldname), d.ColumnType(&f))
		defaultClause := ""
		if mysqlSupportsDefault(f.Fieldtype) {
			defaultClause = sqlDefaultClause("mysql", f.Fieldtype, f.Default)
		}
		if f.Reqd {
			col += " NOT NULL"
		} else if defaultClause == "" {
			col += " DEFAULT NULL"
		}
		col += defaultClause
		cols = append(cols, col)
	}

	// Primary key.
	cols = append(cols, "PRIMARY KEY (name)")

	tableName := d.QuoteIdent(dt.RawTableName())
	ddl := fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s (\n  %s\n) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci",
		tableName, strings.Join(cols, ",\n  "))

	// Build statement list — separate CREATE INDEX statements for MySQL compatibility.
	// MySQL does not support multi-statement Exec calls without multiStatements=true.
	statements := []string{ddl}

	for _, f := range dt.DataFields() {
		if f.SearchIndex {
			statements = append(statements, d.CreateIndex(dt.RawTableName(), f.Fieldname, false))
		}
	}
	for _, f := range dt.DataFields() {
		if f.Unique {
			statements = append(statements, d.CreateIndex(dt.RawTableName(), f.Fieldname, true))
		}
	}

	return statements
}

func (d *MySQLDialect) AddColumn(tableName string, f *doctype.Field) string {
	col := fmt.Sprintf("%s %s", d.QuoteIdent(f.Fieldname), d.ColumnType(f))
	defaultClause := ""
	if mysqlSupportsDefault(f.Fieldtype) {
		defaultClause = sqlDefaultClause("mysql", f.Fieldtype, f.Default)
	}
	if f.Reqd {
		col += " NOT NULL"
	} else if defaultClause == "" {
		col += " DEFAULT NULL"
	}
	col += defaultClause
	return fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s", d.QuoteIdent(tableName), col)
}

func (d *MySQLDialect) AlterColumn(tableName string, f *doctype.Field) string {
	col := fmt.Sprintf("%s %s", d.QuoteIdent(f.Fieldname), d.ColumnType(f))
	if f.Reqd {
		col += " NOT NULL"
	} else {
		col += " DEFAULT NULL"
	}
	return fmt.Sprintf("ALTER TABLE %s MODIFY COLUMN %s", d.QuoteIdent(tableName), col)
}

// DropNotNull re-declares the column with its live type and NULL. MODIFY
// replaces the whole definition, so the field's default is restated as
// CREATE TABLE would declare it for an optional field.
func (d *MySQLDialect) DropNotNull(tableName string, f *doctype.Field, liveType string) string {
	if liveType == "" {
		liveType = d.ColumnType(f)
	}
	col := fmt.Sprintf("%s %s NULL", d.QuoteIdent(f.Fieldname), liveType)
	if mysqlSupportsDefault(f.Fieldtype) {
		col += sqlDefaultClause("mysql", f.Fieldtype, f.Default)
	}
	return fmt.Sprintf("ALTER TABLE %s MODIFY COLUMN %s", d.QuoteIdent(tableName), col)
}

func (d *MySQLDialect) RenameColumn(tableName, oldName, newName string) string {
	return fmt.Sprintf("ALTER TABLE %s RENAME COLUMN %s TO %s",
		d.QuoteIdent(tableName), d.QuoteIdent(oldName), d.QuoteIdent(newName))
}

func (d *MySQLDialect) CreateIndex(tableName, fieldName string, unique bool) string {
	uq := ""
	if unique {
		uq = "UNIQUE "
	}
	// Include table name for consistency with LibSQL and to avoid
	// confusion when multiple tables have identically-named fields.
	kind := PlainIndex
	if unique {
		kind = UniqueIndex
	}
	indexName := GeneratedIndex{Kind: kind, Table: tableName, Field: fieldName}.Name(d.IdentifierLimit())
	return fmt.Sprintf("CREATE %sINDEX %s ON %s (%s)",
		uq, d.QuoteIdent(indexName), d.QuoteIdent(tableName), d.QuoteIdent(fieldName))
}

// IdentifierLimit is MySQL's 64-character limit on index names.
func (d *MySQLDialect) IdentifierLimit() IdentifierLimit {
	return IdentifierLimit{Max: 64, Characters: true}
}

func (d *MySQLDialect) DropIndex(tableName, indexName string) string {
	return fmt.Sprintf("DROP INDEX %s ON %s", d.QuoteIdent(indexName), d.QuoteIdent(tableName))
}

func (d *MySQLDialect) DropColumn(tableName, columnName string) string {
	return fmt.Sprintf("ALTER TABLE %s DROP COLUMN %s", d.QuoteIdent(tableName), d.QuoteIdent(columnName))
}

func (d *MySQLDialect) QuoteIdent(name string) string {
	return "`" + name + "`"
}

func (d *MySQLDialect) SystemColumnDDL() []string {
	return []string{
		"name VARCHAR(140) NOT NULL",
		"owner VARCHAR(140) NOT NULL DEFAULT ''",
		"creation DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6)",
		"modified DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6)",
		"modified_by VARCHAR(140) NOT NULL DEFAULT ''",
		"doc_status TINYINT(1) NOT NULL DEFAULT 0",
		"idx INT NOT NULL DEFAULT 0",
	}
}

func (d *MySQLDialect) ChildColumnDDL() []string {
	return []string{
		"parent VARCHAR(140) NOT NULL DEFAULT ''",
		"parentfield VARCHAR(140) NOT NULL DEFAULT ''",
		"parenttype VARCHAR(140) NOT NULL DEFAULT ''",
	}
}

// DatabaseSizeQuery sums data and index bytes of the current schema's tables.
func (d *MySQLDialect) DatabaseSizeQuery() string {
	return "SELECT CAST(COALESCE(SUM(data_length + index_length), 0) AS SIGNED) FROM information_schema.tables WHERE table_schema = DATABASE()"
}

func (d *MySQLDialect) TableSuffix() string {
	return "ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci"
}

func (d *MySQLDialect) ColumnType(f *doctype.Field) string {
	switch f.Fieldtype {
	case "Data", "Select", "Link", "Dynamic Link", "User":
		return "VARCHAR(140)"
	case "Text":
		return "TEXT"
	case "Text Editor":
		return "LONGTEXT"
	case "Int":
		return "BIGINT"
	case "Float", "Currency", "Percent":
		return "DECIMAL(21,9)"
	case "Check":
		return "TINYINT(1)"
	case "Date":
		return "DATE"
	case "Time":
		return "TIME(6)"
	case "Datetime":
		return "DATETIME(6)"
	case "Attach", "Attach Image", "Attach Audio":
		return "TEXT"
	case "JSON":
		return "JSON"
	case "Password":
		return "VARCHAR(255)"
	default:
		return "TEXT"
	}
}

func (d *MySQLDialect) NowTimestamp() string {
	return "CURRENT_TIMESTAMP(6)"
}

// NowMinusSeconds is the database clock minus the bound seconds in the session zone.
func (d *MySQLDialect) NowMinusSeconds() string {
	return "DATE_SUB(CURRENT_TIMESTAMP(6), INTERVAL ? SECOND)"
}

func (d *MySQLDialect) ParseError(err error, dt *doctype.DocType) *doctype.ValidationError {
	var mysqlErr *mysql.MySQLError
	if !errors.As(err, &mysqlErr) {
		return nil
	}
	switch mysqlErr.Number {
	case 1062: // Duplicate entry
		fieldName := parseMySQLKeyField(mysqlErr.Message, dt, d.IdentifierLimit())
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
	case 1364, 1048: // Field doesn't have a default value / Column cannot be null
		fieldName := parseMySQLNotNullField(mysqlErr.Message)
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

func (d *MySQLDialect) Placeholder(n int) string { return "?" }

func (d *MySQLDialect) UpsertClause(conflictCols []string, updateCols []string) string {
	var parts []string
	for _, col := range updateCols {
		parts = append(parts, fmt.Sprintf("%s = VALUES(%s)", d.QuoteIdent(col), d.QuoteIdent(col)))
	}
	return "ON DUPLICATE KEY UPDATE " + strings.Join(parts, ", ")
}

func (d *MySQLDialect) UpsertIncrement(conflictCols []string, incrementCols []string) string {
	return d.UpsertIncrementForTable("", conflictCols, incrementCols)
}

func (d *MySQLDialect) UpsertIncrementForTable(_ string, conflictCols []string, incrementCols []string) string {
	var parts []string
	for _, col := range incrementCols {
		q := d.QuoteIdent(col)
		parts = append(parts, fmt.Sprintf("%s = %s + VALUES(%s)", q, q, q))
	}
	return "ON DUPLICATE KEY UPDATE " + strings.Join(parts, ", ")
}

// InsertIgnoreSQL turns the leading INSERT into INSERT IGNORE.
func (d *MySQLDialect) InsertIgnoreSQL(insert string) string {
	return strings.Replace(insert, "INSERT", "INSERT IGNORE", 1)
}

// SharedRowLock is MySQL's locking read: FOR SHARE.
func (d *MySQLDialect) SharedRowLock() string { return " FOR SHARE" }

// ExclusiveRowLock is MySQL's locking read: FOR UPDATE.
func (d *MySQLDialect) ExclusiveRowLock() string { return " FOR UPDATE" }

// AllocateNameNumber issues the next PREFIX-NNNN number. The prefix is its own
// counter key, so it shares the series path.
func (d *MySQLDialect) AllocateNameNumber(tx *sql.Tx, doctypeName, prefix, tableName string) (int64, error) {
	return d.AllocateSeriesNumber(tx, doctypeName, prefix, func() (int64, error) {
		var maxNum sql.NullInt64
		if err := tx.QueryRow(d.NameGenQuery(tableName), prefix+"-%").Scan(&maxNum); err != nil {
			return 0, fmt.Errorf("reading max name number: %w", err)
		}
		return maxNum.Int64, nil
	})
}

// AllocateSeriesNumber increments the counter row by one and returns the number.
func (d *MySQLDialect) AllocateSeriesNumber(tx *sql.Tx, doctypeName, key string, seed func() (int64, error)) (int64, error) {
	_, last, err := d.ReserveSeriesRange(tx, doctypeName, key, 1, seed)
	return last, err
}

// ReserveSeriesRange moves the counter row forward by size. The probe is a
// non-locking read: an UPDATE that misses would take a gap lock, and concurrent
// first allocations for a new key would deadlock on each other's gap locks. The
// table scan behind seed runs only when the row is missing.
func (d *MySQLDialect) ReserveSeriesRange(tx *sql.Tx, doctypeName, key string, size int64, seed func() (int64, error)) (int64, int64, error) {
	var current int64
	err := tx.QueryRow(
		`SELECT current FROM _kora_naming_series WHERE doctype = ? AND prefix = ?`,
		doctypeName, key,
	).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		highest, seedErr := seed()
		if seedErr != nil {
			return 0, 0, seedErr
		}
		if _, execErr := tx.Exec(
			`INSERT INTO _kora_naming_series (doctype, prefix, current, modified)
VALUES (?, ?, LAST_INSERT_ID(?), NOW(6))
ON DUPLICATE KEY UPDATE current = LAST_INSERT_ID(current + ?), modified = NOW(6)`,
			doctypeName, key, highest+size, size,
		); execErr != nil {
			return 0, 0, fmt.Errorf("allocating series number: %w", execErr)
		}
	} else if err != nil {
		return 0, 0, fmt.Errorf("reading series counter: %w", err)
	} else if _, execErr := tx.Exec(
		`UPDATE _kora_naming_series SET current = LAST_INSERT_ID(current + ?), modified = NOW(6)
WHERE doctype = ? AND prefix = ?`,
		size, doctypeName, key,
	); execErr != nil {
		return 0, 0, fmt.Errorf("incrementing series number: %w", execErr)
	}
	var last int64
	if err := tx.QueryRow("SELECT LAST_INSERT_ID()").Scan(&last); err != nil {
		return 0, 0, fmt.Errorf("reading allocated series number: %w", err)
	}
	return last - size + 1, last, nil
}

// RecordNumberBlock inserts one reserved range into _kora_number_block.
func (d *MySQLDialect) RecordNumberBlock(tx *sql.Tx, row NumberBlockRow) error {
	if _, err := tx.Exec(
		`INSERT INTO _kora_number_block (doctype, prefix, first_number, last_number, owner, state) VALUES (?, ?, ?, ?, ?, ?)`,
		row.Doctype, row.Prefix, row.First, row.Last, row.Owner, row.State,
	); err != nil {
		return fmt.Errorf("recording number block: %w", err)
	}
	return nil
}

// OpenNumberBlocks returns the open ranges of doctypeName reserved for owner.
func (d *MySQLDialect) OpenNumberBlocks(tx *sql.Tx, doctypeName, owner string) ([]NumberBlockRow, error) {
	return scanNumberBlocks(tx.Query(
		`SELECT doctype, prefix, owner, state, first_number, last_number FROM _kora_number_block WHERE doctype = ? AND owner = ? AND state = 'open'`,
		doctypeName, owner,
	))
}

// NameGenQuery returns the query for the highest existing number under a name prefix.
func (d *MySQLDialect) NameGenQuery(tableName string) string {
	return fmt.Sprintf(
		"SELECT COALESCE(MAX(CAST(SUBSTRING_INDEX(name, '-', -1) AS UNSIGNED)), 0) FROM %s WHERE name LIKE ?",
		d.QuoteIdent(tableName),
	)
}

// ExecuteBatch runs multiple DDL statements atomically inside a transaction.
func (d *MySQLDialect) ExecuteBatch(db *sql.DB, statements []string) error {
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
			if isIgnorableMySQLCreateError(err, stmt) {
				continue
			}
			return fmt.Errorf("executing DDL: %w\nSQL: %s", err, stmt)
		}
	}
	return tx.Commit()
}

func isIgnorableMySQLCreateError(err error, stmt string) bool {
	var mysqlErr *mysql.MySQLError
	if !errors.As(err, &mysqlErr) {
		return false
	}
	normalized := strings.ToUpper(strings.TrimSpace(stmt))
	switch mysqlErr.Number {
	case 1050: // ER_TABLE_EXISTS_ERROR
		return strings.HasPrefix(normalized, "CREATE TABLE")
	case 1061: // ER_DUP_KEYNAME
		return strings.HasPrefix(normalized, "CREATE INDEX") || strings.HasPrefix(normalized, "CREATE UNIQUE INDEX")
	default:
		return false
	}
}

// numberBlockSQL creates _kora_number_block: a range of series numbers
// reserved for one owner.
func (d *MySQLDialect) numberBlockSQL() []string {
	return []string{
		"CREATE TABLE IF NOT EXISTS _kora_number_block (\n\t\t\tdoctype VARCHAR(140) NOT NULL,\n\t\t\tprefix VARCHAR(32) NOT NULL,\n\t\t\tfirst_number BIGINT NOT NULL,\n\t\t\tlast_number BIGINT NOT NULL,\n\t\t\towner VARCHAR(140) NOT NULL,\n\t\t\tstate VARCHAR(16) NOT NULL,\n\t\t\tcreation DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),\n\t\t\tPRIMARY KEY (doctype, prefix, first_number)\n\t\t) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci",
	}
}

func (d *MySQLDialect) SystemTableSQL() []string {
	return append(append(append(append(d.numberBlockSQL(), mysqlRoleSQL()...), d.aiPendingWriteSQL()...), []string{
		// _kora_naming_series
		"CREATE TABLE IF NOT EXISTS _kora_naming_series (\n\t\t\tdoctype VARCHAR(140) NOT NULL,\n\t\t\tprefix VARCHAR(32) NOT NULL,\n\t\t\tcurrent BIGINT NOT NULL DEFAULT 0,\n\t\t\tmodified DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),\n\t\t\tPRIMARY KEY (doctype, prefix)\n\t\t) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci",

		// _kora_doctype
		"CREATE TABLE IF NOT EXISTS _kora_doctype (\n\t\t\tname VARCHAR(140) PRIMARY KEY,\n\t\t\tsite VARCHAR(140) NOT NULL DEFAULT '',\n\t\t\tmodule VARCHAR(140) NOT NULL DEFAULT '',\n\t\t\tis_submittable TINYINT(1) NOT NULL DEFAULT 0,\n\t\t\tis_child_table TINYINT(1) NOT NULL DEFAULT 0,\n\t\t\tis_single TINYINT(1) NOT NULL DEFAULT 0,\n\t\t\ttrack_changes TINYINT(1) NOT NULL DEFAULT 0,\n\t\t\ttitle_field VARCHAR(140) NOT NULL DEFAULT 'name',\n\t\t\tsearch_fields VARCHAR(255) NOT NULL DEFAULT '',\n\t\t\tsort_field VARCHAR(140) NOT NULL DEFAULT 'modified',\n\t\t\tsort_order VARCHAR(4) NOT NULL DEFAULT 'DESC',\n\t\t\tdescription TEXT,\n\t\t\tconfig_json JSON,\n\t\t\tversion INT NOT NULL DEFAULT 1,\n\t\t\tcreation DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),\n\t\t\tmodified DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6)\n\t\t) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci",

		// Add version + config_json columns to existing tables (backwards compat).
		"ALTER TABLE _kora_doctype ADD COLUMN version INT NOT NULL DEFAULT 1",
		"ALTER TABLE _kora_doctype ADD COLUMN config_json JSON",
		"ALTER TABLE _kora_doctype ADD COLUMN site VARCHAR(140) NOT NULL DEFAULT ''",

		// _kora_permission
		"CREATE TABLE IF NOT EXISTS _kora_permission (\n\t\t\tname VARCHAR(140) PRIMARY KEY,\n\t\t\tsite VARCHAR(140) NOT NULL DEFAULT '',\n\t\t\tdoctype VARCHAR(140) NOT NULL,\n\t\t\trole VARCHAR(140) NOT NULL,\n\t\t\tcan_read TINYINT(1) NOT NULL DEFAULT 0,\n\t\t\tcan_write TINYINT(1) NOT NULL DEFAULT 0,\n\t\t\tcan_create TINYINT(1) NOT NULL DEFAULT 0,\n\t\t\tcan_delete TINYINT(1) NOT NULL DEFAULT 0,\n\t\t\tcan_submit TINYINT(1) NOT NULL DEFAULT 0,\n\t\t\tcan_cancel TINYINT(1) NOT NULL DEFAULT 0,\n\t\t\tcan_amend TINYINT(1) NOT NULL DEFAULT 0,\n\t\t\tcan_export TINYINT(1) NOT NULL DEFAULT 0,\n\t\t\tcan_import TINYINT(1) NOT NULL DEFAULT 0,\n\t\t\tcan_report TINYINT(1) NOT NULL DEFAULT 0,\n\t\t\tif_owner TINYINT(1) NOT NULL DEFAULT 0,\n\t\t\tif_assigned TEXT NULL,\n\t\t\tscope_json TEXT NULL,\n\t\t\tUNIQUE KEY idx_doctype_role (doctype, role)\n\t\t) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci",
		"ALTER TABLE _kora_permission ADD COLUMN site VARCHAR(140) NOT NULL DEFAULT ''",
		"ALTER TABLE _kora_permission ADD COLUMN if_assigned TEXT NULL",
		"ALTER TABLE _kora_permission ADD COLUMN scope_json TEXT NULL",

		// _kora_config_version
		"CREATE TABLE IF NOT EXISTS _kora_config_version (\n\t\t\tid VARCHAR(36) PRIMARY KEY,\n\t\t\tsite VARCHAR(140) NOT NULL,\n\t\t\tversion INT NOT NULL,\n\t\t\tcreated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),\n\t\t\tcreated_by VARCHAR(140) NOT NULL DEFAULT 'system',\n\t\t\tlabel VARCHAR(255) NOT NULL DEFAULT '',\n\t\t\tchangelog JSON,\n\t\t\tstatus VARCHAR(20) NOT NULL DEFAULT 'Draft',\n\t\t\tconfig LONGTEXT,\n\t\t\tchange_list JSON,\n\t\t\tconfig_hash VARCHAR(64) NOT NULL DEFAULT '',\n\t\t\tbase_version_id VARCHAR(36) NOT NULL DEFAULT '',\n\t\t\tmin_kora_version VARCHAR(20) NOT NULL DEFAULT '',\n\t\t\tINDEX idx_site_status (site, status),\n\t\t\tUNIQUE INDEX idx_site_version_unique (site, version)\n\t\t) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci",
		"CREATE TABLE IF NOT EXISTS _kora_site_setting (\n\t\t\tsite VARCHAR(140) NOT NULL,\n\t\t\tsetting_key VARCHAR(140) NOT NULL,\n\t\t\tsetting_value VARCHAR(255) NOT NULL DEFAULT '',\n\t\t\tmodified DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),\n\t\t\tPRIMARY KEY (site, setting_key)\n\t\t) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci",

		// Backwards compat columns.
		"ALTER TABLE _kora_config_version ADD COLUMN status VARCHAR(20) NOT NULL DEFAULT 'Superseded'",
		"ALTER TABLE _kora_config_version ADD COLUMN is_active TINYINT(1) NOT NULL DEFAULT 0",
		"ALTER TABLE _kora_config_version ADD COLUMN change_list JSON",
		"ALTER TABLE _kora_config_version MODIFY COLUMN config LONGTEXT",
		"ALTER TABLE _kora_config_version ADD COLUMN config_hash VARCHAR(64) NOT NULL DEFAULT ''",
		"ALTER TABLE _kora_config_version ADD COLUMN base_version_id VARCHAR(36) NOT NULL DEFAULT ''",
		"ALTER TABLE _kora_config_version ADD COLUMN min_kora_version VARCHAR(20) NOT NULL DEFAULT ''",
		"UPDATE _kora_config_version SET status = 'Active' WHERE is_active = 1 AND status = 'Superseded'",

		// _kora_site_registry
		"CREATE TABLE IF NOT EXISTS _kora_site_registry (\n\t\t\tsite VARCHAR(140) PRIMARY KEY,\n\t\t\tdb_type VARCHAR(20) NOT NULL DEFAULT 'mysql',\n\t\t\tdb_host VARCHAR(255) NOT NULL DEFAULT '',\n\t\t\tdb_port INT NOT NULL DEFAULT 0,\n\t\t\tdb_name VARCHAR(255) NOT NULL DEFAULT '',\n\t\t\tdb_user VARCHAR(255) NOT NULL DEFAULT '',\n\t\t\tdb_password TEXT,\n\t\t\tdb_password_encrypted TINYINT(1) NOT NULL DEFAULT 0,\n\t\t\tfile_storage VARCHAR(20) NOT NULL DEFAULT 'local',\n\t\t\tstorage_bucket VARCHAR(63) NOT NULL DEFAULT '',\n\t\t\tdomains_json JSON,\n\t\t\tstatus VARCHAR(20) NOT NULL DEFAULT 'active',\n\t\t\tcreated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),\n\t\t\tupdated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),\n\t\t\tINDEX idx_site_registry_status (status)\n\t\t) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci",
		"ALTER TABLE _kora_site_registry ADD COLUMN db_password TEXT",
		"ALTER TABLE _kora_site_registry ADD COLUMN db_password_encrypted TINYINT(1) NOT NULL DEFAULT 0",
		"ALTER TABLE _kora_site_registry ADD COLUMN domains_json JSON",
		"ALTER TABLE _kora_site_registry ADD COLUMN status VARCHAR(20) NOT NULL DEFAULT 'active'",
		"ALTER TABLE _kora_site_registry ADD COLUMN created_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6)",
		"ALTER TABLE _kora_site_registry ADD COLUMN updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6)",
		"ALTER TABLE _kora_site_registry ADD COLUMN file_storage VARCHAR(20) NOT NULL DEFAULT 'local'",
		"ALTER TABLE _kora_site_registry ADD COLUMN storage_bucket VARCHAR(63) NOT NULL DEFAULT ''",
		"ALTER TABLE _kora_site_registry ADD COLUMN runtime_cell_id VARCHAR(80) NOT NULL DEFAULT ''",
		"CREATE INDEX idx_site_registry_status ON _kora_site_registry (status)",

		// _kora_user
		"CREATE TABLE IF NOT EXISTS _kora_user (\n\t\t\tname VARCHAR(140) PRIMARY KEY,\n\t\t\tsite VARCHAR(140) NOT NULL DEFAULT '',\n\t\t\temail VARCHAR(255) NOT NULL DEFAULT '',\n\t\t\tpassword_hash VARCHAR(255) NOT NULL,\n\t\t\tfull_name VARCHAR(255) NOT NULL DEFAULT '',\n\t\t\tenabled TINYINT(1) NOT NULL DEFAULT 1,\n\t\t\temail_verified_at DATETIME(6),\n\t\t\troles TEXT,\n\t\t\tcreation DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),\n\t\t\tmodified DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),\n\t\t\tUNIQUE KEY idx_site_email (site, email)\n\t\t) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci",
		"ALTER TABLE _kora_user ADD COLUMN site VARCHAR(140) NOT NULL DEFAULT ''",
		"ALTER TABLE _kora_user ADD COLUMN email_verified_at DATETIME(6)",
		"ALTER TABLE _kora_user DROP INDEX idx_email",
		"ALTER TABLE _kora_user ADD UNIQUE KEY idx_site_email (site, email)",
		"CREATE INDEX idx_user_picker_name ON _kora_user (site, enabled, full_name)",
		"CREATE INDEX idx_user_picker_email ON _kora_user (site, enabled, email)",

		// _kora_session
		"CREATE TABLE IF NOT EXISTS _kora_session (\n\t\t\tsid VARCHAR(255) PRIMARY KEY,\n\t\t\tsite VARCHAR(140) NOT NULL DEFAULT '',\n\t\t\tuser VARCHAR(140) NOT NULL,\n\t\t\tdata JSON,\n\t\t\texpires_at DATETIME(6) NOT NULL,\n\t\t\tcreated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),\n\t\t\tINDEX idx_user (user),\n\t\t\tINDEX idx_expires (expires_at)\n\t\t) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci",
		"ALTER TABLE _kora_session ADD COLUMN site VARCHAR(140) NOT NULL DEFAULT ''",

		// _kora_magic_link
		"CREATE TABLE IF NOT EXISTS _kora_magic_link (\n\t\t\tid VARCHAR(255) PRIMARY KEY,\n\t\t\tsite VARCHAR(140) NOT NULL DEFAULT '',\n\t\t\temail VARCHAR(255) NOT NULL DEFAULT '',\n\t\t\ttoken_hash VARCHAR(64) NOT NULL,\n\t\t\texpires_at DATETIME(6) NOT NULL,\n\t\t\tused_at DATETIME(6),\n\t\t\trevoked_at DATETIME(6),\n\t\t\tcreated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),\n\t\t\tUNIQUE KEY idx_magic_token_hash (token_hash),\n\t\t\tINDEX idx_magic_site_email (site, email),\n\t\t\tINDEX idx_magic_expires (expires_at)\n\t\t) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci",
		"CREATE TABLE IF NOT EXISTS _kora_magic_link_delivery (\n\t\t\toperation_id VARCHAR(255) PRIMARY KEY,\n\t\t\ttenant_id VARCHAR(140) NOT NULL,\n\t\t\temail VARCHAR(255) NOT NULL,\n\t\t\tmagic_link_id VARCHAR(255) NOT NULL,\n\t\t\tstatus VARCHAR(20) NOT NULL,\n\t\t\tworker_fence BIGINT NOT NULL,\n\t\t\tcreated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),\n\t\t\tupdated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),\n\t\t\tINDEX idx_magic_delivery_tenant_status (tenant_id, status)\n\t\t) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci",

		// _kora_secret
		"CREATE TABLE IF NOT EXISTS _kora_secret (\n\t\t\tsite VARCHAR(140) NOT NULL,\n\t\t\tkey_name VARCHAR(140) NOT NULL,\n\t\t\tencrypted_value BLOB NOT NULL,\n\t\t\tcreated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),\n\t\t\tupdated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),\n\t\t\tPRIMARY KEY (site, key_name)\n\t\t) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci",

		// _kora_view
		"CREATE TABLE IF NOT EXISTS _kora_view (\n\t\t\tname VARCHAR(140) NOT NULL,\n\t\t\tsite VARCHAR(140) NOT NULL DEFAULT '',\n\t\t\troute VARCHAR(255) NOT NULL,\n\t\t\ttype VARCHAR(50) NOT NULL DEFAULT 'custom',\n\t\t\tlayout VARCHAR(50) NOT NULL DEFAULT 'single',\n\t\t\tlabel VARCHAR(255) NOT NULL DEFAULT '',\n\t\t\tmodule VARCHAR(140) NOT NULL DEFAULT '',\n\t\t\tsource_doctype VARCHAR(140) NOT NULL DEFAULT '',\n\t\t\tpublic_enabled TINYINT(1) NOT NULL DEFAULT 0,\n\t\t\tpublic_components TEXT,\n\t\t\tpublic_allow_mutations TINYINT(1) NOT NULL DEFAULT 0,\n\t\t\tconfig_json JSON,\n\t\t\tidx INT NOT NULL DEFAULT 0,\n\t\t\tcreation DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),\n\t\t\tmodified DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),\n\t\t\tPRIMARY KEY (name),\n\t\t\tINDEX idx_view_site (site),\n\t\t\tUNIQUE INDEX idx_view_route_unique (site, route)\n\t\t) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci",

		// Backward compat: existing _kora_view tables may lack idx and PRIMARY KEY.
		"ALTER TABLE _kora_view ADD COLUMN idx INT NOT NULL DEFAULT 0",
		"ALTER TABLE _kora_view DROP PRIMARY KEY",
		"ALTER TABLE _kora_view ADD PRIMARY KEY (name)",
	}...), append(append(mysqlFieldTableSQL(), PaymentTablesMySQL()...), append(DashboardOverrideTablesMySQL(), SavedReportTablesMySQL()...)...)...)
}

// parseMySQLKeyField returns the field a duplicate-entry message names. MySQL 8
// reports the key as "<table>.uq_<table>_<field>", older servers as
// "uq_<table>_<field>" or "uq_<field>".
func parseMySQLKeyField(msg string, dt *doctype.DocType, limit IdentifierLimit) string {
	idx := strings.Index(msg, "key '")
	if idx < 0 {
		return ""
	}
	idx += len("key '")
	end := strings.IndexByte(msg[idx:], '\'')
	if end < 0 {
		return ""
	}
	key, table := msg[idx:idx+end], ""
	if dot := strings.LastIndexByte(key, '.'); dot >= 0 {
		key, table = key[dot+1:], key[:dot]
	}
	if field := uniqueIndexName(key).fieldOf(dt, table, limit); field != "" {
		return field
	}
	return strings.TrimPrefix(key, "uq_")
}

func parseMySQLNotNullField(msg string) string {
	for _, prefix := range []string{"Field '", "Column '"} {
		idx := strings.Index(msg, prefix)
		if idx >= 0 {
			start := idx + len(prefix)
			end := strings.IndexByte(msg[start:], '\'')
			if end >= 0 {
				return msg[start : start+end]
			}
		}
	}
	return ""
}

// mysqlFieldTableSQL creates _kora_field, the stored fields of each record
// type, and adds the columns later releases introduced.
func mysqlFieldTableSQL() []string {
	return []string{
		"CREATE TABLE IF NOT EXISTS _kora_field (\n\t\t\tname VARCHAR(140) PRIMARY KEY,\n\t\t\tsite VARCHAR(140) NOT NULL DEFAULT '',\n\t\t\tparent VARCHAR(140) NOT NULL,\n\t\t\tfieldname VARCHAR(140) NOT NULL,\n\t\t\tfieldtype VARCHAR(50) NOT NULL,\n\t\t\tlabel VARCHAR(255) NOT NULL DEFAULT '',\n\t\t\toptions TEXT,\n\t\t\treqd TINYINT(1) NOT NULL DEFAULT 0,\n\t\t\tunique_constraint TINYINT(1) NOT NULL DEFAULT 0,\n\t\t\tdefault_value VARCHAR(255),\n\t\t\thidden TINYINT(1) NOT NULL DEFAULT 0,\n\t\t\tread_only TINYINT(1) NOT NULL DEFAULT 0,\n\t\t\tbold TINYINT(1) NOT NULL DEFAULT 0,\n\t\t\tin_list_view TINYINT(1) NOT NULL DEFAULT 0,\n\t\t\tin_standard_filter TINYINT(1) NOT NULL DEFAULT 0,\n\t\t\tsearch_index TINYINT(1) NOT NULL DEFAULT 0,\n\t\t\tdescription TEXT,\n\t\t\tdepends_on TEXT,\n\t\t\tmandatory_depends_on TEXT,\n\t\t\tconstraints_json JSON,\n\t\t\trenamed_from VARCHAR(140),\n\t\t\tlinked_field VARCHAR(255) NOT NULL DEFAULT '',\n\t\t\tcomputed TEXT,\n\t\t\tidx INT NOT NULL DEFAULT 0,\n\t\t\tINDEX idx_parent (parent),\n\t\t\tINDEX idx_parent_fieldname (parent, fieldname)\n\t\t) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci",

		// Add columns for backwards compat.
		"ALTER TABLE _kora_field ADD COLUMN linked_field VARCHAR(255) NOT NULL DEFAULT ''",
		"ALTER TABLE _kora_field ADD COLUMN computed TEXT",
		"ALTER TABLE _kora_field ADD COLUMN accept TEXT",
		"ALTER TABLE _kora_field ADD COLUMN default_to_name TINYINT(1) NOT NULL DEFAULT 0",
		"ALTER TABLE _kora_field ADD COLUMN field_precision INT",
		"ALTER TABLE _kora_field ADD COLUMN site VARCHAR(140) NOT NULL DEFAULT ''",
	}
}

// mysqlRoleSQL is the _kora_role table and its column additions. It is created before the other system tables.
func mysqlRoleSQL() []string {
	return []string{
		"CREATE TABLE IF NOT EXISTS _kora_role (\n\t\t\tname VARCHAR(140) PRIMARY KEY,\n\t\t\tsite VARCHAR(140) NOT NULL DEFAULT '',\n\t\t\tworkspace_access TINYINT(1) NOT NULL DEFAULT 1,\n\t\t\tdescription TEXT\n\t\t) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci",
		"ALTER TABLE _kora_role ADD COLUMN site VARCHAR(140) NOT NULL DEFAULT ''",
		"ALTER TABLE _kora_role ADD COLUMN insights_access TINYINT(1) NOT NULL DEFAULT 1",
	}
}
