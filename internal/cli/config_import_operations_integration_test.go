//go:build integration

package cli

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"

	kdb "github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/disposabledb"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/print"
	"github.com/asenawritescode/kora/internal/site"
)

// activeShelfSnapshot returns the active config snapshot of siteName and its number of versions.
func activeShelfSnapshot(t *testing.T, conn *sql.DB, dialect kdb.Dialect, siteName string) (*doctype.ConfigSnapshot, int) {
	t.Helper()
	var raw string
	if err := conn.QueryRow(kdb.Rebind(dialect, `SELECT config FROM _kora_config_version WHERE site = ? AND status = 'Active'`), siteName).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	snapshot, err := doctype.ParseConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	var versions int
	if err := conn.QueryRow(kdb.Rebind(dialect, `SELECT COUNT(*) FROM _kora_config_version WHERE site = ?`), siteName).Scan(&versions); err != nil {
		t.Fatal(err)
	}
	return snapshot, versions
}

// The CLI directory import (config import and setup) activates a directory's
// commands, queries and print formats on both dialects; re-import is idempotent
// and an invalid print format fails the import without a new version.
func TestConfigDirImportLoadsOperations(t *testing.T) {
	for _, tc := range []struct{ driver, env string }{
		{"mysql", "KORA_CONFIG_DIR_OPS_MYSQL_DSN"},
		{"postgres", "KORA_CONFIG_DIR_OPS_POSTGRES_DSN"},
	} {
		driver := tc.driver
		t.Run(driver, func(t *testing.T) {
			dsn := strings.TrimSpace(os.Getenv(tc.env))
			if dsn == "" {
				t.Skipf("set %s to a disposable %s server", tc.env, driver)
			}
			fixture := disposabledb.Open(t, driver, dsn)
			t.Setenv("DB_DSN", fixture.DSN)
			dialect := kdb.Resolve(driver)
			const siteName = "dir-ops.example.test"
			cfg := &site.Config{DBType: driver, DBName: fixture.Name}
			importDir := func(dir string) error {
				return runConfigImportForSiteContext(context.Background(), siteName, dir, cfg, "tenant-dir-ops")
			}
			dir := writeShelfPack(t, nil)
			for attempt := 1; attempt <= 2; attempt++ {
				if err := importDir(dir); err != nil {
					t.Fatalf("import %d: %v", attempt, err)
				}
			}
			snapshot, versions := activeShelfSnapshot(t, fixture.DB, dialect, siteName)
			if len(snapshot.Commands) != 1 || len(snapshot.Queries) != 1 || len(snapshot.PrintFormats) != 1 || len(snapshot.Modules) == 0 {
				t.Fatalf("commands/queries/print/modules = %d/%d/%d/%d", len(snapshot.Commands), len(snapshot.Queries), len(snapshot.PrintFormats), len(snapshot.Modules))
			}
			if f, err := print.Decode(snapshot.PrintFormats[0]); err != nil || f.For.Operation != "shelf.core~shelf.bins~add_bin" {
				t.Fatalf("print operation = %q, %v", f.For.Operation, err)
			}
			bad := writeShelfPack(t, map[string]string{"print_formats/bin_label.yaml": "name: bin_label\n"})
			if err := importDir(bad); err == nil || !strings.Contains(err.Error(), print.ErrTemplateInvalid) {
				t.Fatalf("invalid print format import err = %v", err)
			}
			if _, after := activeShelfSnapshot(t, fixture.DB, dialect, siteName); after != versions {
				t.Fatalf("versions after failed import = %d, want %d", after, versions)
			}
		})
	}
}
