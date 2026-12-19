package cli

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/asenawritescode/kora/internal/configstore"
	kdb "github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/schema"
	"github.com/asenawritescode/kora/internal/site"
)

var (
	migrateSiteFlag   string
	migrateAllFlag    bool
	migrateCheckFlag  bool
	allowBreakingFlag bool
)

func init() {
	migrateCmd.Flags().StringVar(&migrateSiteFlag, "site", "", "Target site info.Name")
	migrateCmd.Flags().BoolVar(&migrateAllFlag, "all", false, "Migrate all sites")
	migrateCmd.Flags().BoolVar(&migrateCheckFlag, "check", false, "Compare active versioned DocTypes with the live schema without applying changes")
	migrateCmd.Flags().BoolVar(&allowBreakingFlag, "allow-breaking", false, "Allow breaking schema changes")
}

func runMigrate(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if migrateSiteFlag == "" && !migrateAllFlag {
		return fmt.Errorf("specify --site <info.Name> or --all")
	}

	common := site.CommonConfigFromEnv()

	var dbSites []site.DBSiteInfo
	if migrateAllFlag {
		// Discover sites from database.
		cfg := site.ReconstructSiteConfig("_discovery_", common, nil)
		release, err := acquireSiteCLIWork(ctx, cfg, false)
		if err != nil {
			return err
		}
		db, err := site.Connect(ctx, cfg)
		if err != nil {
			release()
			return fmt.Errorf("connecting to platform db: %w", err)
		}
		dbSites, err = site.DiscoverSitesFromDB(ctx, db)
		closeErr := db.Close()
		release()
		if err != nil {
			return fmt.Errorf("discovering sites: %w", err)
		}
		if closeErr != nil {
			return fmt.Errorf("closing platform db: %w", closeErr)
		}
	} else {
		dbSites = []site.DBSiteInfo{{Name: migrateSiteFlag}}
	}

	var driftSites []string
	for _, info := range dbSites {
		if migrateCheckFlag {
			slog.Info("checking site schema", "site", info.Name)
		} else {
			slog.Info("migrating site", "site", info.Name)
		}

		siteCfg := site.ReconstructSiteConfig(info.Name, common, info.Domains)
		release, err := acquireSiteCLIWork(ctx, siteCfg, true)
		if err != nil {
			return err
		}
		db, err := site.Connect(ctx, siteCfg)
		if err != nil {
			release()
			return fmt.Errorf("connecting to %s: %w", info.Name, err)
		}

		dialect := kdb.Resolve(siteCfg.DBType)
		// A check must remain read-only: in particular, do not bootstrap system
		// tables before inspecting the config and live tenant schema.
		if !migrateCheckFlag {
			if err := site.BootstrapSystemTables(ctx, db, dialect); err != nil {
				db.Close()
				release()
				return fmt.Errorf("bootstrapping %s: %w", info.Name, err)
			}
		}

		// Load config from DB.
		store := configstore.NewStore(db, kdb.Resolve(siteCfg.DBType))
		var doctypes []*doctype.DocType
		activeConfigVersion := ""
		if migrateCheckFlag {
			snapshot, versionID, err := store.LoadActiveSnapshot(info.Name)
			if err != nil {
				db.Close()
				release()
				return fmt.Errorf("checking %s: loading active versioned config: %w", info.Name, err)
			}
			doctypes = snapshot.DocTypes
			activeConfigVersion = versionID
		} else {
			doctypes, err = store.LoadAll(info.Name)
			if err != nil {
				db.Close()
				release()
				return fmt.Errorf("loading config for %s: %w", info.Name, err)
			}
		}

		if len(doctypes) == 0 {
			slog.Warn("no DocTypes found", "site", info.Name)
			db.Close()
			release()
			if migrateCheckFlag {
				return fmt.Errorf("checking %s: no DocTypes found; cannot verify schema", info.Name)
			}
			continue
		}

		registry := doctype.NewRegistry()
		registry.LoadFromDB(doctypes)

		if migrateCheckFlag {
			fmt.Printf("  Active config version: %s\n", activeConfigVersion)
			inspection, err := schema.InspectSiteSchema(db, siteCfg.DBName, registry, dialect)
			if err != nil {
				db.Close()
				release()
				return fmt.Errorf("checking live schema for %s: %w", info.Name, err)
			}
			if len(inspection.DDL) > 0 || len(inspection.Diff.Orphaned) > 0 || len(inspection.Mismatches) > 0 {
				driftSites = append(driftSites, info.Name)
				fmt.Printf("  ✗ %s has schema drift (%d pending schema statements, %d orphaned columns, %d column mismatches):\n", info.Name, len(inspection.DDL), len(inspection.Diff.Orphaned), len(inspection.Mismatches))
				for _, statement := range inspection.DDL {
					fmt.Printf("    %s\n", statement)
				}
				for _, orphan := range inspection.Diff.Orphaned {
					fmt.Printf("    orphaned column: %s.%s\n", orphan.Table, orphan.Column)
				}
				for _, mismatch := range inspection.Mismatches {
					fmt.Printf("    column mismatch: %s.%s %s (expected %s, actual %s)\n", mismatch.Table, mismatch.Column, mismatch.Property, mismatch.Expected, mismatch.Actual)
				}
			} else {
				fmt.Printf("  ✓ %s schema is up to date\n", info.Name)
			}
		} else if err := schema.MigrateSiteFromRegistry(db, siteCfg.DBName, registry, dialect); err != nil {
			db.Close()
			release()
			return fmt.Errorf("migrating %s: %w", info.Name, err)
		}

		if err := db.Close(); err != nil {
			release()
			return fmt.Errorf("closing %s database: %w", info.Name, err)
		}
		release()
		if !migrateCheckFlag {
			fmt.Printf("  ✓ %s migrated\n", info.Name)
		}
	}

	if migrateCheckFlag {
		if len(driftSites) > 0 {
			return fmt.Errorf("schema drift detected for site(s): %s", strings.Join(driftSites, ", "))
		}
		fmt.Println("Schema check complete; no pending schema changes.")
		return nil
	}
	fmt.Println("Migration complete.")
	return nil
}
