//go:build integration

package cli

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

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
	host, port, user, password := liveSetupServer(t, driver, platform.DSN)
	stamp := time.Now().UnixNano()
	tenantDB := fmt.Sprintf("kora_setup_cell_%d", stamp)
	saved := []string{setupSiteName, setupDBName, setupAdminEmail, setupCloudSubjectID}
	t.Cleanup(func() {
		setupSiteName, setupDBName, setupAdminEmail, setupCloudSubjectID = saved[0], saved[1], saved[2], saved[3]
	})
	setupSiteName = fmt.Sprintf("setup-cell-%d.example.invalid", stamp)
	setupDBName, setupAdminEmail, setupCloudSubjectID = tenantDB, "owner@"+setupSiteName, "cloud-user-setup-cell"
	t.Setenv("DB_DSN", platform.DSN)

	input, err := setupCreateInput()
	if err != nil {
		t.Fatal("build setup input:", err)
	}
	input.DBType, input.PlatformDBType = driver, driver
	input.DBHost, input.DBPort, input.DBUser, input.DBPassword = host, port, user, password
	result, err := site.CreateSite(t.Context(), input)
	t.Cleanup(func() {
		if result != nil && result.DB != nil {
			_ = result.DB.Close()
		}
		quoted := "`" + tenantDB + "`"
		if driver == "postgres" {
			quoted = `"` + tenantDB + `" WITH (FORCE)`
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, dropErr := platform.DB.ExecContext(ctx, "DROP DATABASE IF EXISTS "+quoted); dropErr != nil {
			t.Logf("drop disposable tenant database %s: %v", tenantDB, dropErr)
		}
	})
	if err != nil {
		t.Fatal("setup site creation:", err)
	}
	descriptors, err := site.NewSQLSiteRegistry(platform.DB, driver).GetDirectoryDescriptors()
	if err != nil {
		t.Fatal("read platform directory:", err)
	}
	return descriptors
}

func liveSetupServer(t *testing.T, driver, dsn string) (string, int, string, string) {
	t.Helper()
	if driver == "mysql" {
		parsed, err := mysql.ParseDSN(dsn)
		if err != nil {
			t.Fatal("parse MySQL DSN:", err)
		}
		host, rawPort, _ := strings.Cut(parsed.Addr, ":")
		port, err := strconv.Atoi(rawPort)
		if err != nil {
			t.Fatal("parse MySQL port:", err)
		}
		return host, port, parsed.User, parsed.Passwd
	}
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal("parse PostgreSQL DSN:", err)
	}
	port := 5432
	if parsed.Port() != "" {
		if port, err = strconv.Atoi(parsed.Port()); err != nil {
			t.Fatal("parse PostgreSQL port:", err)
		}
	}
	password, _ := parsed.User.Password()
	return parsed.Hostname(), port, parsed.User.Username(), password
}
