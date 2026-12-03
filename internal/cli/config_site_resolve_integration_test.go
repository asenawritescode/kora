//go:build integration

package cli

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	kdb "github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/disposabledb"
	"github.com/asenawritescode/kora/internal/site"
)

// Every config subcommand reaches a registered site whose tenant database name
// differs from the one its site name would give.
func TestConfigSubcommandsResolveRegisteredSite(t *testing.T) {
	for driver, dsnVar := range map[string]string{"mysql": "KORA_CONFIG_SITE_RESOLVE_MYSQL_DSN", "postgres": "KORA_CONFIG_SITE_RESOLVE_POSTGRES_DSN"} {
		t.Run(driver, func(t *testing.T) {
			dsn := strings.TrimSpace(os.Getenv(dsnVar))
			if dsn == "" {
				t.Skipf("set %s to a disposable %s server", dsnVar, driver)
			}
			platform := disposabledb.Open(t, driver, dsn)
			stamp := time.Now().UnixNano()
			hostname := fmt.Sprintf("cfg-%d.invalid", stamp%1_000_000_000)
			tenantDB := fmt.Sprintf("kora_cfg_resolve_%d", stamp)
			useLiveSetupCommand(t, driver, platform.DSN, hostname, tenantDB)
			t.Cleanup(func() {
				quoted := "`" + tenantDB + "`"
				if driver == "postgres" {
					quoted = `"` + tenantDB + `" WITH (FORCE)`
				}
				if _, err := platform.DB.ExecContext(context.Background(), "DROP DATABASE IF EXISTS "+quoted); err != nil {
					t.Logf("drop tenant database %s: %v", tenantDB, err)
				}
			})
			cmd := &cobra.Command{}
			cmd.SetContext(t.Context())
			setupConfigPath = writeShelfPack(t, nil)
			if err := runSetup(cmd, nil); err != nil {
				t.Fatal("kora setup:", err)
			}
			ctx := t.Context()
			packB := writeShelfPack(t, map[string]string{"doctypes/bin.yaml": shelfPack["doctypes/bin.yaml"] +
				"  - {fieldname: note, fieldtype: Data, label: Note}\n"})
			steps := []struct {
				name string
				run  func() error
			}{
				{"import", func() error { return runConfigImport(ctx, hostname, packB, "") }},
				{"versions", func() error { return runConfigVersionsContext(ctx, hostname) }},
				{"diff", func() error {
					return runConfigDiffContext(ctx, hostname, "cv-"+hostname+"-2", "cv-"+hostname+"-3")
				}},
				{"rollback", func() error { return runConfigRollbackContext(ctx, hostname, 2) }},
				{"export", func() error { return runConfigExportContext(ctx, hostname, t.TempDir()) }},
			}
			for _, step := range steps {
				if err := step.run(); err != nil {
					t.Fatalf("config %s: %v", step.name, err)
				}
			}
			cfg := resolveConfigSiteContext(ctx, hostname, "", site.CommonConfigFromEnv())
			if cfg.DBName != tenantDB {
				t.Fatalf("resolved database = %q, want %q", cfg.DBName, tenantDB)
			}
			conn, err := site.Connect(ctx, cfg)
			if err != nil {
				t.Fatal("connect tenant:", err)
			}
			defer conn.Close()
			snapshot, versions := activeShelfSnapshot(t, conn, kdb.Resolve(driver), hostname)
			if versions != 4 || len(snapshot.DocTypes) != 1 || len(snapshot.DocTypes[0].Fields) != 1 {
				t.Fatalf("after rollback: versions=%d doctypes=%d, want 4 versions and the one-field Bin", versions, len(snapshot.DocTypes))
			}
		})
	}
}
