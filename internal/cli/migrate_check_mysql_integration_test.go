//go:build integration

package cli

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/asenawritescode/kora/internal/configstore"
	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/disposabledb"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/site"
	"github.com/go-sql-driver/mysql"
)

// TestMySQLMigrateCheckGatesOnActiveSnapshot exercises the operator-facing
// command against an isolated tenant database. It verifies both a clean pass
// and a drift failure without applying the proposed schema change.
func TestMySQLMigrateCheckGatesOnActiveSnapshot(t *testing.T) {
	rawDSN := strings.TrimSpace(os.Getenv("KORA_TEST_DSN"))
	if rawDSN == "" {
		t.Skip("set KORA_TEST_DSN to a disposable loopback MySQL service")
	}
	if !strings.Contains(rawDSN, "tcp(127.0.0.1:") && !strings.Contains(rawDSN, "tcp(localhost:") {
		t.Fatalf("refusing non-loopback MySQL DSN for destructive integration test")
	}
	adminConfig, err := mysql.ParseDSN(rawDSN)
	if err != nil {
		t.Fatal("parse disposable MySQL DSN:", err)
	}
	adminConfig.DBName = ""
	adminDB, err := sql.Open("mysql", adminConfig.FormatDSN())
	if err != nil {
		t.Fatal("open disposable MySQL admin connection:", err)
	}
	if err := adminDB.Ping(); err != nil {
		adminDB.Close()
		t.Fatal("ping disposable MySQL:", err)
	}
	databaseName := fmt.Sprintf("kora_migrate_check_%d", time.Now().UnixNano()%1_000_000_000)
	if _, err := adminDB.Exec("CREATE DATABASE `" + databaseName + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci"); err != nil {
		adminDB.Close()
		t.Fatal("create isolated tenant database:", err)
	}
	t.Cleanup(func() {
		_, _ = adminDB.Exec("DROP DATABASE IF EXISTS `" + databaseName + "`")
		_ = adminDB.Close()
	})

	tenantConfig := *adminConfig
	tenantConfig.DBName = databaseName
	t.Setenv("KORA_DB_TYPE", "mysql")
	t.Setenv("DB_DSN", tenantConfig.FormatDSN())
	database, err := sql.Open("mysql", tenantConfig.FormatDSN())
	if err != nil {
		t.Fatal("open isolated tenant database:", err)
	}
	defer database.Close()
	database.SetMaxOpenConns(1)
	dialect := db.MySQL()
	if err := site.BootstrapSystemTables(database, dialect); err != nil {
		t.Fatal("bootstrap tenant configuration tables:", err)
	}
	dt := &doctype.DocType{Name: "Task", Module: "Test", Fields: []doctype.Field{{Fieldname: "title", Fieldtype: "Data"}}}
	for _, statement := range dialect.CreateTable(dt) {
		if _, err := database.Exec(statement); err != nil {
			t.Fatalf("create active DocType table: %v\n%s", err, statement)
		}
	}
	snapshot := &doctype.ConfigSnapshot{DocTypes: []*doctype.DocType{dt}}
	if _, _, err := configstore.NewStore(database, dialect).CreateConfigVersionWithBase(databaseName, "tester", "Active schema", "Active", snapshot, ""); err != nil {
		t.Fatal("persist active versioned tenant configuration:", err)
	}

	previousSite, previousAll, previousCheck := migrateSiteFlag, migrateAllFlag, migrateCheckFlag
	t.Cleanup(func() {
		migrateSiteFlag, migrateAllFlag, migrateCheckFlag = previousSite, previousAll, previousCheck
	})
	migrateSiteFlag, migrateAllFlag, migrateCheckFlag = databaseName, false, true
	if err := runMigrate(context.Background()); err != nil {
		t.Fatalf("clean active schema check failed: %v", err)
	}

	if _, err := database.Exec("ALTER TABLE `" + dt.RawTableName() + "` ADD COLUMN legacy_note TEXT NULL"); err != nil {
		t.Fatal("introduce disposable schema drift:", err)
	}
	err = runMigrate(context.Background())
	if err == nil || !strings.Contains(err.Error(), "schema drift detected") {
		t.Fatalf("drifted active schema check error = %v, want schema drift failure", err)
	}
	var orphanCount int
	if err := database.QueryRow(`SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? AND column_name = 'legacy_note'`, dt.RawTableName()).Scan(&orphanCount); err != nil {
		t.Fatal("verify read-only check preserved orphan column:", err)
	}
	if orphanCount != 1 {
		t.Fatalf("read-only check changed drifted schema: legacy_note count=%d, want 1", orphanCount)
	}
}

func TestPostgresMigrateCheckGatesOnActiveSnapshot(t *testing.T) {
	rawDSN := strings.TrimSpace(os.Getenv("KORA_SCHEMA_DISPOSABLE_POSTGRES_DSN"))
	if rawDSN == "" {
		t.Skip("set KORA_SCHEMA_DISPOSABLE_POSTGRES_DSN to a disposable loopback PostgreSQL service")
	}
	if !strings.Contains(rawDSN, "127.0.0.1:") && !strings.Contains(rawDSN, "localhost:") {
		t.Fatalf("refusing non-loopback PostgreSQL DSN for destructive integration test")
	}
	fixture := disposabledb.Open(t, "postgres", rawDSN)
	t.Setenv("KORA_DB_TYPE", "postgres")
	t.Setenv("KORA_DB_USER", "")
	t.Setenv("KORA_DB_PASSWORD", "")
	t.Setenv("DB_DSN", fixture.DSN)
	database := fixture.DB
	database.SetMaxOpenConns(1)
	dialect := db.Resolve("postgres")
	if err := site.BootstrapSystemTables(database, dialect); err != nil {
		t.Fatal("bootstrap tenant configuration tables:", err)
	}
	dt := &doctype.DocType{Name: "Task", Module: "Test", Fields: []doctype.Field{{Fieldname: "title", Fieldtype: "Data"}}}
	for _, statement := range dialect.CreateTable(dt) {
		if _, err := database.Exec(statement); err != nil {
			t.Fatalf("create active DocType table: %v\n%s", err, statement)
		}
	}
	snapshot := &doctype.ConfigSnapshot{DocTypes: []*doctype.DocType{dt}}
	if _, _, err := configstore.NewStore(database, dialect).CreateConfigVersionWithBase(fixture.Name, "tester", "Active schema", "Active", snapshot, ""); err != nil {
		t.Fatal("persist active versioned tenant configuration:", err)
	}

	previousSite, previousAll, previousCheck := migrateSiteFlag, migrateAllFlag, migrateCheckFlag
	t.Cleanup(func() {
		migrateSiteFlag, migrateAllFlag, migrateCheckFlag = previousSite, previousAll, previousCheck
	})
	migrateSiteFlag, migrateAllFlag, migrateCheckFlag = fixture.Name, false, true
	if err := runMigrate(context.Background()); err != nil {
		t.Fatalf("clean active schema check failed: %v", err)
	}
	if _, err := database.Exec(`ALTER TABLE "` + dt.RawTableName() + `" ADD COLUMN legacy_note TEXT NULL`); err != nil {
		t.Fatal("introduce disposable schema drift:", err)
	}
	err := runMigrate(context.Background())
	if err == nil || !strings.Contains(err.Error(), "schema drift detected") {
		t.Fatalf("drifted active schema check error = %v, want schema drift failure", err)
	}
	var orphanCount int
	if err := database.QueryRow(`SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1 AND column_name = 'legacy_note'`, dt.RawTableName()).Scan(&orphanCount); err != nil {
		t.Fatal("verify read-only check preserved orphan column:", err)
	}
	if orphanCount != 1 {
		t.Fatalf("read-only check changed drifted schema: legacy_note count=%d, want 1", orphanCount)
	}
}
