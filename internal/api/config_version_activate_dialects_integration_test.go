//go:build integration

package api

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	kdb "github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/disposabledb"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/orm"
	"github.com/asenawritescode/kora/internal/site"
	"github.com/gin-gonic/gin"
)

// TestConfigVersionActivateAcrossDialects activates a Draft version through the
// HTTP handler on the real bootstrap schema. change_list is non-NULL, as a Draft
// saved by the config store always has it: on PostgreSQL it is JSONB, and the
// activate load query must read it without an ALTER workaround.
func TestConfigVersionActivateAcrossDialects(t *testing.T) {
	dialects := []struct {
		name, driver, dsnEnv string
	}{
		{name: "mysql", driver: "mysql", dsnEnv: "KORA_ACTIVATE_DISPOSABLE_MYSQL_DSN"},
		{name: "postgres", driver: "postgres", dsnEnv: "KORA_ACTIVATE_DISPOSABLE_POSTGRES_DSN"},
	}
	for _, d := range dialects {
		t.Run(d.name, func(t *testing.T) {
			dsn := os.Getenv(d.dsnEnv)
			if dsn == "" {
				t.Skipf("set %s to a disposable %s server", d.dsnEnv, d.name)
			}
			database := disposabledb.Open(t, d.driver, dsn)
			dialect := kdb.Resolve(d.name)
			if err := site.BootstrapSystemTables(context.Background(), database.DB, dialect); err != nil {
				t.Fatal("bootstrap system tables:", err)
			}
			const siteName = "site-activate"
			insertDraftVersionFixture(t, database.DB, dialect, siteName)

			registry := doctype.NewRegistry()
			handler := NewHandler(registry, &orm.TxManager{DB: database.DB, Registry: registry, Dialect: dialect})
			recorder := httptest.NewRecorder()
			gin.SetMode(gin.TestMode)
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/api/system/config/versions/draft-activate/activate", nil)
			c.Params = gin.Params{{Key: "id", Value: "draft-activate"}}
			c.Set("site_db", database.DB)
			c.Set("site_registry", registry)
			c.Set("site_name", siteName)
			c.Set("site_db_type", d.name)
			c.Set("user", "tester")
			c.Set("user_roles", []string{"Administrator"})
			handler.HandleConfigVersionActivate(c)

			if recorder.Code != http.StatusOK {
				t.Fatalf("activate draft = %d, want 200: %s", recorder.Code, recorder.Body.String())
			}
			// Activation writes an Active row labelled "Activated version <draft id>"
			// and supersedes the Draft itself.
			var activeRows int
			if err := database.DB.QueryRow(kdb.Rebind(dialect, `SELECT COUNT(*) FROM _kora_config_version WHERE site = ? AND status = 'Active' AND label = ?`), siteName, "Activated version draft-activate").Scan(&activeRows); err != nil {
				t.Fatal("read activated version:", err)
			}
			if activeRows != 1 {
				t.Fatalf("activated version rows = %d, want 1", activeRows)
			}
		})
	}
}

// insertDraftVersionFixture seeds an Active version and a Draft that points at it,
// with the change_list a Draft saved by the config store carries.
func insertDraftVersionFixture(t *testing.T, database *sql.DB, dialect kdb.Dialect, siteName string) {
	t.Helper()
	activeConfig := doctype.ToSExpr(&doctype.ConfigSnapshot{})
	draftConfig := doctype.ToSExpr(&doctype.ConfigSnapshot{DocTypes: []*doctype.DocType{{
		Name: "ActivateProbe", Module: "Test", Fields: []doctype.Field{{Fieldname: "subject", Fieldtype: "Data"}},
	}}})
	const insert = `INSERT INTO _kora_config_version
		(id, site, version, created_at, created_by, label, status, is_active, config, change_list, base_version_id)
		VALUES (?, ?, ?, CURRENT_TIMESTAMP, ?, ?, ?, ?, ?, ?, ?)`
	if _, err := database.Exec(kdb.Rebind(dialect, insert),
		"active-activate", siteName, 1, "tester", "Active", "Active", 1, activeConfig, `{"changes":[]}`, "",
	); err != nil {
		t.Fatal("insert active version fixture:", err)
	}
	if _, err := database.Exec(kdb.Rebind(dialect, insert),
		"draft-activate", siteName, 2, "tester", "Draft", "Draft", 0, draftConfig, `{"changes":[{"op":"add","doctype":"ActivateProbe"}]}`, "active-activate",
	); err != nil {
		t.Fatal("insert draft version fixture:", err)
	}
}
