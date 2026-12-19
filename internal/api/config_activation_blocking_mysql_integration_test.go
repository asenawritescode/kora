//go:build integration

package api

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/asenawritescode/kora/internal/configstore"
	kdb "github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/disposabledb"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/orm"
	"github.com/asenawritescode/kora/internal/schema"
	"github.com/asenawritescode/kora/internal/site"
	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"
)

// TestMySQLConfigActivationRejectsBlockedTypeChange verifies activation fails
// before journaling or applying a blocked field type change.
func TestMySQLConfigActivationRejectsBlockedTypeChange(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("KORA_CONFIG_DISPOSABLE_MYSQL_DSN"))
	if dsn == "" {
		t.Skip("set KORA_CONFIG_DISPOSABLE_MYSQL_DSN to a disposable loopback MySQL service")
	}
	if !strings.Contains(dsn, "tcp(127.0.0.1:") && !strings.Contains(dsn, "tcp(localhost:") {
		t.Fatalf("refusing non-loopback MySQL DSN for destructive integration test")
	}
	rootConfig, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal("parse disposable MySQL DSN:", err)
	}
	rootConfig.DBName = ""
	root, err := sql.Open("mysql", rootConfig.FormatDSN())
	if err != nil {
		t.Fatal("open disposable MySQL server:", err)
	}
	if err := root.Ping(); err != nil {
		root.Close()
		t.Fatal("ping disposable MySQL server:", err)
	}
	databaseName := fmt.Sprintf("kora_blocked_%d", time.Now().UnixNano()%1_000_000_000)
	if _, err := root.Exec("CREATE DATABASE `" + databaseName + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci"); err != nil {
		root.Close()
		t.Fatal("create isolated database:", err)
	}
	t.Cleanup(func() {
		_, _ = root.Exec("DROP DATABASE IF EXISTS `" + databaseName + "`")
		_ = root.Close()
	})
	tenantConfig := *rootConfig
	tenantConfig.DBName = databaseName
	database, err := sql.Open("mysql", tenantConfig.FormatDSN())
	if err != nil {
		t.Fatal("open isolated database:", err)
	}
	defer database.Close()
	database.SetMaxOpenConns(1)
	if err := database.Ping(); err != nil {
		t.Fatal("ping isolated database:", err)
	}
	dialect := kdb.Resolve("mysql")
	if err := site.BootstrapSystemTables(database, dialect); err != nil {
		t.Fatal("bootstrap system tables:", err)
	}
	oldDocType := &doctype.DocType{Name: "ActivationSafetyProbe", Module: "Test", Fields: []doctype.Field{{Fieldname: "amount", Fieldtype: "Data"}}}
	newDocType := &doctype.DocType{Name: "ActivationSafetyProbe", Module: "Test", Fields: []doctype.Field{{Fieldname: "amount", Fieldtype: "Int"}}}
	oldSnapshot := &doctype.ConfigSnapshot{DocTypes: []*doctype.DocType{oldDocType}}
	newSnapshot := &doctype.ConfigSnapshot{DocTypes: []*doctype.DocType{newDocType}}
	for _, statement := range dialect.CreateTable(oldDocType) {
		if _, err := database.Exec(statement); err != nil {
			t.Fatal("create live DocType table:", err)
		}
	}
	var originalColumnType string
	if err := database.QueryRow(`SELECT DATA_TYPE FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND COLUMN_NAME = ?`, oldDocType.RawTableName(), "amount").Scan(&originalColumnType); err != nil {
		t.Fatal("read initial live column type:", err)
	}
	oldConfig := doctype.ToSExpr(oldSnapshot)
	newConfig := doctype.ToSExpr(newSnapshot)
	_, err = database.Exec(`INSERT INTO _kora_config_version
		(id, site, version, created_at, created_by, label, status, is_active, config)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?), (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"safety-active", "safety-site", 1, time.Now(), "tester", "Active", "Active", 1, oldConfig,
		"safety-draft", "safety-site", 2, time.Now(), "tester", "Draft", "Draft", 0, newConfig)
	if err != nil {
		t.Fatal("insert config version fixtures:", err)
	}

	registry := doctype.NewRegistry()
	registry.Register(oldDocType)
	handler := NewHandler(registry, &orm.TxManager{DB: database, Registry: registry, Dialect: dialect})
	recorder := httptest.NewRecorder()
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/system/config/versions/safety-draft/activate", nil)
	ctx.Params = gin.Params{{Key: "id", Value: "safety-draft"}}
	ctx.Set("site_db", database)
	ctx.Set("site_registry", registry)
	ctx.Set("site_name", "safety-site")
	ctx.Set("site_db_type", "mysql")
	ctx.Set("user", "tester")
	ctx.Set("user_roles", []string{doctype.AdminRole})
	handler.HandleConfigVersionActivate(ctx)
	if recorder.Code != http.StatusConflict || !strings.Contains(recorder.Body.String(), "configuration.activation_blocked") {
		t.Fatalf("blocked activation returned HTTP %d: %s", recorder.Code, recorder.Body.String())
	}
	var operationCount int
	if err := database.QueryRow(`SELECT COUNT(*) FROM _kora_config_operation WHERE site = ? AND version_id = ? AND kind = 'activate'`, "safety-site", "safety-draft").Scan(&operationCount); err != nil {
		t.Fatal("check activation journal:", err)
	}
	if operationCount != 0 {
		t.Fatalf("blocked activation created %d operation journal rows, want 0", operationCount)
	}
	var columnType string
	if err := database.QueryRow(`SELECT DATA_TYPE FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND COLUMN_NAME = ?`, oldDocType.RawTableName(), "amount").Scan(&columnType); err != nil {
		t.Fatal("read live column type:", err)
	}
	if columnType != originalColumnType {
		t.Fatalf("live column type after blocked activation = %q, want unchanged type %q", columnType, originalColumnType)
	}
	var status string
	if err := database.QueryRow(`SELECT status FROM _kora_config_version WHERE id = ?`, "safety-draft").Scan(&status); err != nil {
		t.Fatal("read draft status:", err)
	}
	if status != "Draft" {
		t.Fatalf("draft status after blocked activation = %q, want Draft", status)
	}
	if _, _, err := configstore.NewStore(database, dialect).LoadActiveSnapshot("safety-site"); err != nil {
		t.Fatal("active configuration was not preserved:", err)
	}
	if _, err := database.Exec("ALTER TABLE " + dialect.QuoteIdent(oldDocType.RawTableName()) + " ADD COLUMN legacy_note TEXT NULL"); err != nil {
		t.Fatal("introduce live schema drift:", err)
	}
	safeDocType := &doctype.DocType{Name: "ActivationSafetyProbe", Module: "Test", Fields: []doctype.Field{
		{Fieldname: "amount", Fieldtype: "Data"}, {Fieldname: "notes", Fieldtype: "Small Text"},
	}}
	safeConfig := doctype.ToSExpr(&doctype.ConfigSnapshot{DocTypes: []*doctype.DocType{safeDocType}})
	if _, err := database.Exec(`INSERT INTO _kora_config_version
		(id, site, version, created_at, created_by, label, status, is_active, config)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, "safety-drift-draft", "safety-site", 3, time.Now(), "tester", "Safe draft over drift", "Draft", 0, safeConfig); err != nil {
		t.Fatal("insert draft over drifted schema:", err)
	}
	driftRecorder := httptest.NewRecorder()
	driftContext, _ := gin.CreateTestContext(driftRecorder)
	driftContext.Request = httptest.NewRequest(http.MethodPost, "/api/system/config/versions/safety-drift-draft/activate", nil)
	driftContext.Params = gin.Params{{Key: "id", Value: "safety-drift-draft"}}
	driftContext.Set("site_db", database)
	driftContext.Set("site_registry", registry)
	driftContext.Set("site_name", "safety-site")
	driftContext.Set("site_db_type", "mysql")
	driftContext.Set("user", "tester")
	driftContext.Set("user_roles", []string{doctype.AdminRole})
	handler.HandleConfigVersionActivate(driftContext)
	if driftRecorder.Code != http.StatusConflict || !strings.Contains(driftRecorder.Body.String(), "configuration.schema_drift") {
		t.Fatalf("activation over drifted MySQL schema returned HTTP %d: %s", driftRecorder.Code, driftRecorder.Body.String())
	}
	var driftOperationCount, addedColumnCount int
	if err := database.QueryRow(`SELECT COUNT(*) FROM _kora_config_operation WHERE site = ? AND version_id = ? AND kind = 'activate'`, "safety-site", "safety-drift-draft").Scan(&driftOperationCount); err != nil {
		t.Fatal("check drift activation journal:", err)
	}
	if err := database.QueryRow(`SELECT COUNT(*) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND COLUMN_NAME = 'notes'`, oldDocType.RawTableName()).Scan(&addedColumnCount); err != nil {
		t.Fatal("check drift activation schema was not changed:", err)
	}
	if driftOperationCount != 0 || addedColumnCount != 0 {
		t.Fatalf("drift-blocked MySQL activation wrote %d journal rows and added %d columns; want neither", driftOperationCount, addedColumnCount)
	}
	if _, err := database.Exec("ALTER TABLE " + dialect.QuoteIdent(oldDocType.RawTableName()) + " DROP COLUMN legacy_note"); err != nil {
		t.Fatal("remove test schema drift:", err)
	}
}

// TestPostgresConfigActivationRejectsBlockedTypeChange checks the same safety
// boundary using PostgreSQL's schema introspection and query binding.
func TestPostgresConfigActivationRejectsBlockedTypeChange(t *testing.T) {
	rawDSN := strings.TrimSpace(os.Getenv("KORA_SCHEMA_DISPOSABLE_POSTGRES_DSN"))
	if rawDSN == "" {
		t.Skip("set KORA_SCHEMA_DISPOSABLE_POSTGRES_DSN to a disposable loopback PostgreSQL service")
	}
	if !strings.Contains(rawDSN, "127.0.0.1:") && !strings.Contains(rawDSN, "localhost:") {
		t.Fatalf("refusing non-loopback PostgreSQL DSN for destructive integration test")
	}
	fixture := disposabledb.Open(t, "postgres", rawDSN)
	database := fixture.DB
	database.SetMaxOpenConns(1)
	dialect := kdb.Resolve("postgres")
	if err := site.BootstrapSystemTables(database, dialect); err != nil {
		t.Fatal("bootstrap system tables:", err)
	}
	oldDocType := &doctype.DocType{Name: "ActivationSafetyProbe", Module: "Test", Fields: []doctype.Field{{Fieldname: "amount", Fieldtype: "Data"}}}
	newDocType := &doctype.DocType{Name: "ActivationSafetyProbe", Module: "Test", Fields: []doctype.Field{{Fieldname: "amount", Fieldtype: "Int"}}}
	oldSnapshot := &doctype.ConfigSnapshot{DocTypes: []*doctype.DocType{oldDocType}}
	newSnapshot := &doctype.ConfigSnapshot{DocTypes: []*doctype.DocType{newDocType}}
	for _, statement := range dialect.CreateTable(oldDocType) {
		if _, err := database.Exec(statement); err != nil {
			t.Fatal("create live DocType table:", err)
		}
	}
	readColumnType := func() string {
		t.Helper()
		live, err := schema.LoadLiveSchema(database, fixture.Name, dialect)
		if err != nil {
			t.Fatal("read live schema:", err)
		}
		table := live[oldDocType.RawTableName()]
		if table == nil || table.Columns["amount"] == nil {
			t.Fatal("live schema is missing the ActivationSafetyProbe.amount column")
		}
		return table.Columns["amount"].Type
	}
	originalColumnType := readColumnType()
	oldConfig := doctype.ToSExpr(oldSnapshot)
	newConfig := doctype.ToSExpr(newSnapshot)
	_, err := database.Exec(kdb.Rebind(dialect, `INSERT INTO _kora_config_version
		(id, site, version, created_at, created_by, label, status, is_active, config)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?), (?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		"safety-active", "safety-site", 1, time.Now().UTC(), "tester", "Active", "Active", 1, oldConfig,
		"safety-draft", "safety-site", 2, time.Now().UTC(), "tester", "Draft", "Draft", 0, newConfig)
	if err != nil {
		t.Fatal("insert config version fixtures:", err)
	}
	registry := doctype.NewRegistry()
	registry.Register(oldDocType)
	handler := NewHandler(registry, &orm.TxManager{DB: database, Registry: registry, Dialect: dialect})
	recorder := httptest.NewRecorder()
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/system/config/versions/safety-draft/activate", nil)
	ctx.Params = gin.Params{{Key: "id", Value: "safety-draft"}}
	ctx.Set("site_db", database)
	ctx.Set("site_registry", registry)
	ctx.Set("site_name", "safety-site")
	ctx.Set("site_db_type", "postgres")
	ctx.Set("user", "tester")
	ctx.Set("user_roles", []string{doctype.AdminRole})
	handler.HandleConfigVersionActivate(ctx)
	if recorder.Code != http.StatusConflict || !strings.Contains(recorder.Body.String(), "configuration.activation_blocked") {
		t.Fatalf("blocked activation returned HTTP %d: %s", recorder.Code, recorder.Body.String())
	}
	var operationCount int
	if err := database.QueryRow(kdb.Rebind(dialect, `SELECT COUNT(*) FROM _kora_config_operation WHERE site = ? AND version_id = ? AND kind = 'activate'`), "safety-site", "safety-draft").Scan(&operationCount); err != nil {
		t.Fatal("check activation journal:", err)
	}
	if operationCount != 0 {
		t.Fatalf("blocked activation created %d operation journal rows, want 0", operationCount)
	}
	if columnType := readColumnType(); columnType != originalColumnType {
		t.Fatalf("live column type after blocked activation = %q, want unchanged type %q", columnType, originalColumnType)
	}
	var status string
	if err := database.QueryRow(kdb.Rebind(dialect, `SELECT status FROM _kora_config_version WHERE id = ?`), "safety-draft").Scan(&status); err != nil {
		t.Fatal("read draft status:", err)
	}
	if status != "Draft" {
		t.Fatalf("draft status after blocked activation = %q, want Draft", status)
	}
	if _, _, err := configstore.NewStore(database, dialect).LoadActiveSnapshot("safety-site"); err != nil {
		t.Fatal("active configuration was not preserved:", err)
	}

	// A safe additive change exercises the successful activation path too. In
	// particular, PostgreSQL must read a NULL JSONB change_list before it can
	// reach the safety analysis and activation journal.
	safeDocType := &doctype.DocType{Name: "ActivationSafetyProbe", Module: "Test", Fields: []doctype.Field{
		{Fieldname: "amount", Fieldtype: "Data"}, {Fieldname: "notes", Fieldtype: "Small Text"},
	}}
	safeConfig := doctype.ToSExpr(&doctype.ConfigSnapshot{DocTypes: []*doctype.DocType{safeDocType}})
	if _, err := database.Exec(kdb.Rebind(dialect, `INSERT INTO _kora_config_version
		(id, site, version, created_at, created_by, label, status, is_active, config)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`), "safety-safe-draft", "safety-site", 3, time.Now().UTC(), "tester", "Safe additive draft", "Draft", 0, safeConfig); err != nil {
		t.Fatal("insert safe config version fixture:", err)
	}
	safeRecorder := httptest.NewRecorder()
	safeContext, _ := gin.CreateTestContext(safeRecorder)
	safeContext.Request = httptest.NewRequest(http.MethodPost, "/api/system/config/versions/safety-safe-draft/activate", nil)
	safeContext.Params = gin.Params{{Key: "id", Value: "safety-safe-draft"}}
	safeContext.Set("site_db", database)
	safeContext.Set("site_registry", registry)
	safeContext.Set("site_name", "safety-site")
	safeContext.Set("site_db_type", "postgres")
	safeContext.Set("user", "tester")
	safeContext.Set("user_roles", []string{doctype.AdminRole})
	handler.HandleConfigVersionActivate(safeContext)
	if safeRecorder.Code != http.StatusOK {
		t.Fatalf("safe PostgreSQL activation returned HTTP %d: %s", safeRecorder.Code, safeRecorder.Body.String())
	}
	if _, err := database.Exec("ALTER TABLE " + dialect.QuoteIdent(oldDocType.RawTableName()) + " ADD COLUMN legacy_note TEXT NULL"); err != nil {
		t.Fatal("introduce live PostgreSQL schema drift:", err)
	}
	driftDocType := &doctype.DocType{Name: "ActivationSafetyProbe", Module: "Test", Fields: []doctype.Field{
		{Fieldname: "amount", Fieldtype: "Data"}, {Fieldname: "notes", Fieldtype: "Small Text"}, {Fieldname: "detail", Fieldtype: "Small Text"},
	}}
	driftConfig := doctype.ToSExpr(&doctype.ConfigSnapshot{DocTypes: []*doctype.DocType{driftDocType}})
	if _, err := database.Exec(kdb.Rebind(dialect, `INSERT INTO _kora_config_version
		(id, site, version, created_at, created_by, label, status, is_active, config)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`), "safety-drift-draft", "safety-site", 5, time.Now().UTC(), "tester", "Draft over drift", "Draft", 0, driftConfig); err != nil {
		t.Fatal("insert PostgreSQL draft over drifted schema:", err)
	}
	driftRecorder := httptest.NewRecorder()
	driftContext, _ := gin.CreateTestContext(driftRecorder)
	driftContext.Request = httptest.NewRequest(http.MethodPost, "/api/system/config/versions/safety-drift-draft/activate", nil)
	driftContext.Params = gin.Params{{Key: "id", Value: "safety-drift-draft"}}
	driftContext.Set("site_db", database)
	driftContext.Set("site_registry", registry)
	driftContext.Set("site_name", "safety-site")
	driftContext.Set("site_db_type", "postgres")
	driftContext.Set("user", "tester")
	driftContext.Set("user_roles", []string{doctype.AdminRole})
	handler.HandleConfigVersionActivate(driftContext)
	if driftRecorder.Code != http.StatusConflict || !strings.Contains(driftRecorder.Body.String(), "configuration.schema_drift") {
		t.Fatalf("activation over drifted PostgreSQL schema returned HTTP %d: %s", driftRecorder.Code, driftRecorder.Body.String())
	}
	var driftOperationCount, addedColumnCount int
	if err := database.QueryRow(kdb.Rebind(dialect, `SELECT COUNT(*) FROM _kora_config_operation WHERE site = ? AND version_id = ? AND kind = 'activate'`), "safety-site", "safety-drift-draft").Scan(&driftOperationCount); err != nil {
		t.Fatal("check PostgreSQL drift activation journal:", err)
	}
	if err := database.QueryRow(`SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1 AND column_name = 'detail'`, oldDocType.RawTableName()).Scan(&addedColumnCount); err != nil {
		t.Fatal("check PostgreSQL drift activation schema was not changed:", err)
	}
	if driftOperationCount != 0 || addedColumnCount != 0 {
		t.Fatalf("drift-blocked PostgreSQL activation wrote %d journal rows and added %d columns; want neither", driftOperationCount, addedColumnCount)
	}
}
