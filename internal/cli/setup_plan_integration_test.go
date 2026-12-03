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

	kdb "github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/disposabledb"
	"github.com/asenawritescode/kora/internal/site"
)

// setupProbe runs kora setup against one disposable platform database and
// reports what it left behind.
type setupProbe struct {
	t        *testing.T
	driver   string
	platform *sql.DB
	input    site.CreateSiteInput
}

func newSetupProbe(t *testing.T, driver, dsn string) *setupProbe {
	t.Helper()
	platform := disposabledb.Open(t, driver, dsn)
	host, port, user, password := liveSetupServer(t, driver, platform.DSN)
	stamp := time.Now().UnixNano()
	hostname := fmt.Sprintf("setup-undo-%d.example.invalid", stamp)
	tenantDB := fmt.Sprintf("kora_setup_undo_%d", stamp)
	p := &setupProbe{t: t, driver: driver, platform: platform.DB, input: site.CreateSiteInput{
		Hostname: hostname, DBType: driver, DBHost: host, DBPort: port, DBName: tenantDB, DBUser: user, DBPassword: password,
		AdminEmail: "owner@" + hostname, CloudSubjectID: "cloud-user-setup-undo",
		PlatformDBType: driver, PlatformDBDSN: platform.DSN,
	}}
	t.Cleanup(func() { p.exec("DROP DATABASE IF EXISTS " + p.quotedTenant()) })
	return p
}

func (p *setupProbe) quotedTenant() string {
	if p.driver == "postgres" {
		return `"` + p.input.DBName + `" WITH (FORCE)`
	}
	return "`" + p.input.DBName + "`"
}

func (p *setupProbe) exec(query string) {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if _, err := p.platform.ExecContext(ctx, query); err != nil {
		p.t.Fatalf("%s: %v", query, err)
	}
}

func (p *setupProbe) setup(dir string) error {
	result, err := setupSite(p.t.Context(), p.input, &configImport{path: dir})
	if result != nil {
		_ = result.DB.Close()
	}
	return err
}

func (p *setupProbe) registered() bool {
	p.t.Helper()
	var n int
	query := kdb.Rebind(kdb.Resolve(p.driver), "SELECT COUNT(*) FROM _kora_site_registry WHERE site = ?")
	if err := p.platform.QueryRow(query, p.input.Hostname).Scan(&n); err != nil && !strings.Contains(err.Error(), "_kora_site_registry") {
		p.t.Fatal("read registry:", err)
	}
	return n > 0
}

func (p *setupProbe) databaseExists() bool {
	p.t.Helper()
	query := "SELECT COUNT(*) FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = ?"
	if p.driver == "postgres" {
		query = "SELECT COUNT(*) FROM pg_database WHERE datname = $1"
	}
	var n int
	if err := p.platform.QueryRow(query, p.input.DBName).Scan(&n); err != nil {
		p.t.Fatal("read databases:", err)
	}
	return n > 0
}

func (p *setupProbe) wantLeft(registered, database bool) {
	p.t.Helper()
	if got := p.registered(); got != registered {
		p.t.Fatalf("registry row present = %v, want %v", got, registered)
	}
	if got := p.databaseExists(); got != database {
		p.t.Fatalf("tenant database present = %v, want %v", got, database)
	}
}

// kora setup plans config before it creates the site, so an invalid config
// leaves no registry row and no database, and a rerun with a valid config
// succeeds.
func TestLiveSetupLeavesNoHalfCreatedSite(t *testing.T) {
	for _, dialect := range []struct{ driver, env string }{
		{"mysql", "KORA_SETUP_DEPLOYMENT_MYSQL_DSN"},
		{"postgres", "KORA_SETUP_DEPLOYMENT_POSTGRES_DSN"},
	} {
		t.Run(dialect.driver, func(t *testing.T) {
			dsn := strings.TrimSpace(os.Getenv(dialect.env))
			if dsn == "" {
				t.Skipf("set %s to a disposable %s server", dialect.env, dialect.driver)
			}
			t.Setenv("KORA_ENGINE_DEPLOYMENT_ID", "")
			for _, test := range []struct{ name, file, body, wantErr string }{
				{"unparsable print format", "print_formats/bin_label.yaml", "name: bin_label\n", "importing config"},
				{"link to a missing record type", "doctypes/slot.yaml", "name: Slot\nmodule: Shelf\nfields:\n  - {fieldname: bin, fieldtype: Link, label: Bin, options: Nowhere}\n", "planning config"},
			} {
				t.Run(test.name, func(t *testing.T) {
					p := newSetupProbe(t, dialect.driver, dsn)
					err := p.setup(writeShelfPack(t, map[string]string{test.file: test.body}))
					if err == nil || !strings.Contains(err.Error(), test.wantErr) {
						t.Fatalf("setup error = %v, want %q", err, test.wantErr)
					}
					p.wantLeft(false, false)
					if err := p.setup(writeShelfPack(t, nil)); err != nil {
						t.Fatal("rerun with a valid config:", err)
					}
					p.wantLeft(true, true)
				})
			}
		})
	}
}
