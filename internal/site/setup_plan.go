package site

import (
	"context"
	"database/sql"
	"fmt"

	sqlDialect "github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/schema"
)

// PlanNewSiteConfig runs every check of config activation that needs no tenant
// database, as activation would run it for a site with no config yet: command,
// print and query definitions, references and facts, workflow definitions and
// the schema plan against an empty schema. Setup calls it before it creates
// anything, so a config that cannot activate leaves no site behind.
func PlanNewSiteConfig(snapshot *doctype.ConfigSnapshot, dialect sqlDialect.Dialect) error {
	if snapshot == nil || dialect == nil {
		return fmt.Errorf("config planning requires a snapshot and dialect")
	}
	if err := validateSnapshotDefinitions(snapshot); err != nil {
		return err
	}
	empty := doctype.NewRegistry()
	empty.LoadFull(nil, nil, nil)
	if err := checkSnapshotReferences(snapshot, empty); err != nil {
		return err
	}
	registry := doctype.NewRegistry()
	registry.LoadFull(snapshot.DocTypes, snapshot.Roles, snapshot.Permissions)
	registry.Views.LoadFromDB(snapshot.Views)
	if len(snapshot.WorkflowDefinitions) > 0 {
		if err := ValidateWorkflowDefinitions(snapshot.WorkflowDefinitions, registry); err != nil {
			return fmt.Errorf("validating Engine v2 workflows: %w", err)
		}
	}
	if _, err := schema.GenerateSnapshotActivationDDL(snapshot, registry.Get, map[string]*schema.TableInfo{}, dialect, "", ""); err != nil {
		return fmt.Errorf("planning schema: %w", err)
	}
	return nil
}

func checkSnapshotReferences(snapshot *doctype.ConfigSnapshot, live *doctype.Registry) error {
	if findings := doctype.ValidateSnapshotReferences(snapshot, live); len(findings) > 0 {
		return fmt.Errorf("configuration references are invalid: %s at %s targets %q: %s", findings[0].Code, findings[0].Path, findings[0].Target, findings[0].Message)
	}
	return nil
}

// UndoCreateSite removes what created reports this run created: the tenant
// database and the registry row. A registry row found from an earlier run
// keeps the site, and a database found from an earlier run is kept, so
// nothing that existed before the run is removed. It closes created.DB.
func UndoCreateSite(ctx context.Context, platformDB *sql.DB, platformDBType string, created *CreateSiteResult) error {
	if created == nil || created.Config == nil || !created.CreatedRegistration {
		return nil
	}
	cfg := created.Config
	if !created.CreatedDatabase {
		if created.DB != nil {
			_ = created.DB.Close() // the run is being abandoned; a close error changes nothing
		}
		return removePlatformSiteRegistrationByID(platformDB, platformDBType, created.SiteID, cfg.Hostname)
	}
	// Mark the row deleting first: if the drop fails, serve's pending-deletion
	// retry finishes it instead of serving a half-created site.
	if _, err := NewSQLSiteRegistry(platformDB, platformDBType).SetStatusContext(ctx, created.SiteID, "deleting"); err != nil {
		return fmt.Errorf("marking site for removal: %w", err)
	}
	return DeleteSite(DeleteSiteInput{
		DB: created.DB, Dialect: sqlDialect.Resolve(cfg.DBType), Hostname: cfg.Hostname, SiteID: created.SiteID,
		PlatformDB: platformDB, PlatformDBType: platformDBType,
		DBType: cfg.DBType, DBName: cfg.DBName, DBHost: cfg.DBHost, DBPort: cfg.DBPort,
		DBUser: cfg.DBUser, DBPassword: cfg.DBPassword, DBDSN: cfg.DSN(),
	})
}
