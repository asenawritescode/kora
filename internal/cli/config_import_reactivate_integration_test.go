//go:build integration

package cli

import (
	"context"
	"os"
	"strings"
	"testing"

	kdb "github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/disposabledb"
	"github.com/asenawritescode/kora/internal/site"
)

// Importing content that an earlier import activated, after another version
// replaced it, activates that content again as a new version; importing the
// content that is already active creates no version.
func TestConfigImportReactivatesEarlierContent(t *testing.T) {
	for driver, dsnVar := range map[string]string{"mysql": "KORA_CONFIG_REIMPORT_MYSQL_DSN", "postgres": "KORA_CONFIG_REIMPORT_POSTGRES_DSN"} {
		t.Run(driver, func(t *testing.T) {
			dsn := strings.TrimSpace(os.Getenv(dsnVar))
			if dsn == "" {
				t.Skipf("set %s to a disposable %s server", dsnVar, driver)
			}
			fixture := disposabledb.Open(t, driver, dsn)
			t.Setenv("DB_DSN", fixture.DSN)
			dialect := kdb.Resolve(driver)
			const siteName = "reimport.example.test"
			cfg := &site.Config{DBType: driver, DBName: fixture.Name}
			packA := writeShelfPack(t, nil)
			packB := writeShelfPack(t, map[string]string{"doctypes/bin.yaml": shelfPack["doctypes/bin.yaml"] +
				"  - {fieldname: note, fieldtype: Data, label: Note}\n"})
			steps := []struct {
				name     string
				dir      string
				fields   int
				versions int
			}{
				{name: "import A", dir: packA, fields: 1, versions: 1},
				{name: "import B", dir: packB, fields: 2, versions: 2},
				{name: "import A again", dir: packA, fields: 1, versions: 3},
				{name: "import active A", dir: packA, fields: 1, versions: 3},
			}
			for _, step := range steps {
				if err := runConfigImportForSiteContext(context.Background(), siteName, step.dir, cfg, "tenant-reimport"); err != nil {
					t.Fatalf("%s: %v", step.name, err)
				}
				snapshot, versions := activeShelfSnapshot(t, fixture.DB, dialect, siteName)
				if len(snapshot.DocTypes) != 1 {
					t.Fatalf("%s: active doctypes = %d, want 1", step.name, len(snapshot.DocTypes))
				}
				if fields := len(snapshot.DocTypes[0].Fields); fields != step.fields || versions != step.versions {
					t.Fatalf("%s: fields=%d versions=%d, want %d/%d", step.name, fields, versions, step.fields, step.versions)
				}
			}
		})
	}
}
