//go:build integration

package schema

import (
	"os"
	"strings"
	"testing"

	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/disposabledb"
	"github.com/asenawritescode/kora/internal/doctype"
)

func TestMySQLInspectSiteSchemaReportsDriftWithoutApplyingIt(t *testing.T) {
	dsn := os.Getenv("KORA_TEST_DSN")
	if dsn == "" {
		dsn = "root:kora123@tcp(127.0.0.1:3306)/?parseTime=true&charset=utf8mb4"
	}
	fixture := disposabledb.Open(t, "mysql", dsn)
	if _, err := fixture.DB.Exec(`CREATE TABLE tabTask (
		name VARCHAR(140) NOT NULL PRIMARY KEY,
		owner VARCHAR(140) NOT NULL DEFAULT '',
		creation DATETIME(6) NOT NULL,
		modified DATETIME(6) NOT NULL,
		modified_by VARCHAR(140) NOT NULL DEFAULT '',
		doc_status TINYINT(1) NOT NULL DEFAULT 0,
		idx INT NOT NULL DEFAULT 0,
		revision BIGINT NOT NULL DEFAULT 1,
		title TEXT,
		email VARCHAR(255),
		legacy_note TEXT
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`); err != nil {
		t.Fatal("create drift fixture:", err)
	}

	registry := doctype.NewRegistry()
	registry.Register(&doctype.DocType{Name: "Task", Fields: []doctype.Field{
		{Fieldname: "title", Fieldtype: "Data", Reqd: true},
		{Fieldname: "email", Fieldtype: "Data"},
		{Fieldname: "description", Fieldtype: "Text"},
	}})
	inspection, err := InspectSiteSchema(fixture.DB, fixture.Name, registry, &db.MySQLDialect{})
	if err != nil {
		t.Fatal("inspect schema:", err)
	}
	if len(inspection.DDL) != 1 || !strings.Contains(inspection.DDL[0], "ADD COLUMN `description` TEXT") {
		t.Fatalf("planned DDL = %#v, want one description column addition", inspection.DDL)
	}
	if len(inspection.Diff.Orphaned) != 1 || inspection.Diff.Orphaned[0] != (OrphanedColumn{Table: "tabTask", Column: "legacy_note"}) {
		t.Fatalf("orphaned columns = %#v, want tabTask.legacy_note", inspection.Diff.Orphaned)
	}
	if len(inspection.Mismatches) != 3 {
		t.Fatalf("column mismatches = %#v, want title type/nullability and email length mismatches", inspection.Mismatches)
	}
	gotProperties := map[string]map[string]bool{}
	for _, mismatch := range inspection.Mismatches {
		if mismatch.Table != "tabTask" {
			t.Fatalf("unexpected column mismatch: %#v", mismatch)
		}
		if gotProperties[mismatch.Column] == nil {
			gotProperties[mismatch.Column] = map[string]bool{}
		}
		gotProperties[mismatch.Column][mismatch.Property] = true
	}
	if !gotProperties["title"]["type"] || !gotProperties["title"]["nullability"] || !gotProperties["email"]["type"] {
		t.Fatalf("mismatch properties = %#v, want title type/nullability and email type", gotProperties)
	}

	var descriptionCount, legacyCount int
	if err := fixture.DB.QueryRow(`SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'tabTask' AND COLUMN_NAME = 'description'`).Scan(&descriptionCount); err != nil {
		t.Fatal("check proposed column was not applied:", err)
	}
	if err := fixture.DB.QueryRow(`SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'tabTask' AND COLUMN_NAME = 'legacy_note'`).Scan(&legacyCount); err != nil {
		t.Fatal("check orphan column remains:", err)
	}
	if descriptionCount != 0 || legacyCount != 1 {
		t.Fatalf("inspection mutated schema: description count=%d legacy count=%d", descriptionCount, legacyCount)
	}
}

func TestPostgresInspectSiteSchemaReportsDriftWithoutApplyingIt(t *testing.T) {
	dsn := os.Getenv("KORA_SCHEMA_DISPOSABLE_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("KORA_SCHEMA_DISPOSABLE_POSTGRES_DSN is not configured")
	}
	fixture := disposabledb.Open(t, "postgres", dsn)
	if _, err := fixture.DB.Exec(`CREATE TABLE "tabTask" (
		name VARCHAR(140) NOT NULL PRIMARY KEY,
		owner VARCHAR(140) NOT NULL DEFAULT '',
		creation TIMESTAMP(6) NOT NULL,
		modified TIMESTAMP(6) NOT NULL,
		modified_by VARCHAR(140) NOT NULL DEFAULT '',
		doc_status BOOLEAN NOT NULL DEFAULT FALSE,
		idx INTEGER NOT NULL DEFAULT 0,
		revision BIGINT NOT NULL DEFAULT 1,
		title TEXT,
		email VARCHAR(255),
		legacy_note TEXT
	)`); err != nil {
		t.Fatal("create drift fixture:", err)
	}

	registry := doctype.NewRegistry()
	registry.Register(&doctype.DocType{Name: "Task", Fields: []doctype.Field{
		{Fieldname: "title", Fieldtype: "Data", Reqd: true},
		{Fieldname: "email", Fieldtype: "Data"},
		{Fieldname: "description", Fieldtype: "Text"},
	}})
	inspection, err := InspectSiteSchema(fixture.DB, fixture.Name, registry, &db.PostgresDialect{})
	if err != nil {
		t.Fatal("inspect schema:", err)
	}
	if len(inspection.DDL) != 1 || !strings.Contains(inspection.DDL[0], `ADD COLUMN "description" TEXT`) {
		t.Fatalf("planned DDL = %#v, want one description column addition", inspection.DDL)
	}
	if len(inspection.Diff.Orphaned) != 1 || inspection.Diff.Orphaned[0] != (OrphanedColumn{Table: "tabTask", Column: "legacy_note"}) {
		t.Fatalf("orphaned columns = %#v, want tabTask.legacy_note", inspection.Diff.Orphaned)
	}
	gotProperties := map[string]map[string]bool{}
	for _, mismatch := range inspection.Mismatches {
		if mismatch.Table != "tabTask" {
			t.Fatalf("unexpected column mismatch: %#v", mismatch)
		}
		if gotProperties[mismatch.Column] == nil {
			gotProperties[mismatch.Column] = map[string]bool{}
		}
		gotProperties[mismatch.Column][mismatch.Property] = true
	}
	if !gotProperties["title"]["type"] || !gotProperties["title"]["nullability"] || !gotProperties["email"]["type"] {
		t.Fatalf("mismatch properties = %#v, want title type/nullability and email length", gotProperties)
	}

	var descriptionCount, legacyCount int
	if err := fixture.DB.QueryRow(`SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'tabTask' AND column_name = 'description'`).Scan(&descriptionCount); err != nil {
		t.Fatal("check proposed column was not applied:", err)
	}
	if err := fixture.DB.QueryRow(`SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'tabTask' AND column_name = 'legacy_note'`).Scan(&legacyCount); err != nil {
		t.Fatal("check orphan column remains:", err)
	}
	if descriptionCount != 0 || legacyCount != 1 {
		t.Fatalf("inspection mutated schema: description count=%d legacy count=%d", descriptionCount, legacyCount)
	}
}
