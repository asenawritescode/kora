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

	"github.com/asenawritescode/kora/internal/disposabledb"
	"github.com/asenawritescode/kora/internal/ingress"
	"github.com/asenawritescode/kora/internal/site"
)

// TestLiveSetupAssignsServedDeployment runs the setup registry write against a
// real platform database and proves kora serve's placement validation accepts
// the site it created: with a configured deployment the row names it, and
// without one the row keeps the legacy default assignment.
func TestLiveSetupAssignsServedDeployment(t *testing.T) {
	for _, dialect := range []struct{ driver, env string }{
		{"mysql", "KORA_SETUP_DEPLOYMENT_MYSQL_DSN"},
		{"postgres", "KORA_SETUP_DEPLOYMENT_POSTGRES_DSN"},
	} {
		t.Run(dialect.driver, func(t *testing.T) {
			dsn := strings.TrimSpace(os.Getenv(dialect.env))
			if dsn == "" {
				t.Skipf("set %s to a disposable %s server", dialect.env, dialect.driver)
			}
			for _, test := range []struct{ name, deployment, wantCell, engineCell string }{
				{name: "configured deployment", deployment: "deployment-local", wantCell: "deployment-local", engineCell: "deployment-local"},
				{name: "no deployment configured", deployment: "", wantCell: "", engineCell: "default"},
			} {
				t.Run(test.name, func(t *testing.T) {
					t.Setenv("KORA_ENGINE_LOCAL_DEPLOYMENT_ID", "")
					t.Setenv("KORA_ENGINE_CELL_ID", "")
					t.Setenv("KORA_ENGINE_DEPLOYMENT_ID", test.deployment)
					descriptors := runLiveSetupRegistryWrite(t, dialect.driver, dsn)
					if len(descriptors) != 1 || descriptors[0].Status != "active" {
						t.Fatalf("setup directory = %#v, want one active site", descriptors)
					}
					if got := descriptors[0].RuntimeCellID; got != test.wantCell {
						t.Fatalf("runtime_cell_id = %q, want %q", got, test.wantCell)
					}
					gateway, err := ingress.New(test.engineCell, nil)
					if err != nil {
						t.Fatal("configure Engine ingress:", err)
					}
					if err := gateway.ValidateDirectory(descriptors); err != nil {
						t.Fatalf("startup placement rejected setup-created site: %v", err)
					}
				})
			}
		})
	}
}

func runLiveSetupRegistryWrite(t *testing.T, driver, dsn string) []site.Descriptor {
	t.Helper()
	platform := disposabledb.Open(t, driver, dsn)
	stamp := time.Now().UnixNano()
	tenantDB := fmt.Sprintf("kora_setup_cell_%d", stamp)
	useLiveSetupCommand(t, driver, platform.DSN, fmt.Sprintf("setup-cell-%d.example.invalid", stamp), tenantDB)
	t.Cleanup(func() {
		quoted := "`" + tenantDB + "`"
		if driver == "postgres" {
			quoted = `"` + tenantDB + `" WITH (FORCE)`
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if _, dropErr := platform.DB.ExecContext(ctx, "DROP DATABASE IF EXISTS "+quoted); dropErr != nil {
			t.Logf("drop disposable tenant database %s: %v", tenantDB, dropErr)
		}
	})
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	setupConfigPath = t.TempDir()
	if err := runSetup(cmd, nil); err != nil {
		t.Fatal("kora setup:", err)
	}
	descriptors, err := site.NewSQLSiteRegistry(platform.DB, driver).GetDirectoryDescriptors()
	if err != nil {
		t.Fatal("read platform directory:", err)
	}
	return descriptors
}

// useLiveSetupCommand points the kora setup flags and platform environment at
// a disposable server the way an operator would: the database type comes from
// KORA_DB_TYPE and the server and credentials from DB_DSN.
func useLiveSetupCommand(t *testing.T, driver, platformDSN, hostname, tenantDB string) {
	t.Helper()
	saved := []string{setupSiteName, setupDBName, setupAdminEmail, setupCloudSubjectID, setupConfigPath}
	t.Cleanup(func() {
		setupSiteName, setupDBName, setupAdminEmail, setupCloudSubjectID, setupConfigPath = saved[0], saved[1], saved[2], saved[3], saved[4]
	})
	setupSiteName, setupDBName, setupAdminEmail, setupCloudSubjectID = hostname, tenantDB, "owner@"+hostname, "cloud-user-setup"
	for _, key := range []string{"KORA_DB_HOST", "KORA_DB_PORT", "KORA_DB_USER", "KORA_DB_PASSWORD"} {
		t.Setenv(key, "")
	}
	t.Setenv("KORA_DB_TYPE", driver)
	t.Setenv("DB_DSN", platformDSN)
}
