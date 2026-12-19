package api

import (
	"database/sql"
	"errors"

	"github.com/asenawritescode/kora/internal/configstore"
	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/schema"
)

func analyzeConfigActivationImpact(database *sql.DB, dialect db.QueryDialect, siteName string, registry *doctype.Registry, target *doctype.ConfigSnapshot) (*doctype.ImpactResult, error) {
	if database == nil || dialect == nil || target == nil {
		return nil, errors.New("config activation impact requires a database, dialect, and target snapshot")
	}
	store := configstore.NewStore(database, dialect)
	active, _, err := store.LoadActiveSnapshot(siteName)
	var currentDocTypes []*doctype.DocType
	switch {
	case err == nil:
		currentDocTypes = active.DocTypes
	case errors.Is(err, sql.ErrNoRows):
		// Sites created before versioned snapshots remain activatable. Their
		// routed registry is the live configuration baseline.
		if registry != nil {
			currentDocTypes = registry.All()
		}
	default:
		return nil, err
	}
	diff := doctype.DiffConfigs(currentDocTypes, target.DocTypes)
	changes := doctype.ConvertConfigChanges(diff.Changes, nil, target)
	return doctype.AnalyzeImpactFromChanges(changes), nil
}

func configActivationChangeListExpression(dialect db.Dialect) string {
	if dialect != nil && dialect.DriverName() == "postgres" {
		// change_list is JSONB on PostgreSQL. Cast before coalescing with the
		// empty string so legacy rows with NULL change lists remain readable.
		return "COALESCE(change_list::text, '')"
	}
	return "COALESCE(change_list, '')"
}

func inspectConfigActivationBaseline(database *sql.DB, dbName, siteName string, dialect db.Dialect, registry *doctype.Registry) (*schema.SchemaInspection, error) {
	if database == nil || dialect == nil || siteName == "" {
		return nil, errors.New("config activation schema inspection requires a database, dialect, and tenant")
	}
	active, _, err := configstore.NewStore(database, dialect).LoadActiveSnapshot(siteName)
	var baselineDocTypes []*doctype.DocType
	switch {
	case err == nil:
		baselineDocTypes = active.DocTypes
	case errors.Is(err, sql.ErrNoRows):
		// Older tenants may not have a versioned snapshot yet. The currently
		// routed registry is their only available baseline.
		if registry != nil {
			baselineDocTypes = registry.All()
		}
	default:
		return nil, err
	}
	baseline := doctype.NewRegistry()
	baseline.LoadFromDB(baselineDocTypes)
	return schema.InspectSiteSchema(database, dbName, baseline, dialect)
}

func configActivationBaselineHasDrift(inspection *schema.SchemaInspection) bool {
	return inspection == nil || inspection.Diff == nil || len(inspection.DDL) > 0 || len(inspection.Diff.Orphaned) > 0 || len(inspection.Mismatches) > 0
}
