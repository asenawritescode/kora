package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/asenawritescode/kora/internal/configstore"
	kdb "github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/dbaccess"
	"github.com/asenawritescode/kora/internal/doctype"
	"github.com/asenawritescode/kora/internal/schema"
	"github.com/asenawritescode/kora/internal/site"
	"github.com/spf13/cobra"
)

func init() {
	// Add config subcommands.
	configCmd.AddCommand(configExportCmd)
}

var (
	configExportSite string
	configExportPath string
)

func init() {
	configExportCmd.Flags().StringVar(&configExportSite, "site", "", "Target site hostname")
	configExportCmd.Flags().StringVar(&configExportPath, "path", "", "Output directory path")
}

var configExportCmd = &cobra.Command{
	Use:   "export",
	Short: "Export active config to YAML files",
	Long:  `Export the active config version from the database to YAML files.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runConfigExportContext(cmd.Context(), configExportSite, configExportPath)
	},
}

func runConfigExportContext(ctx context.Context, siteName, path string) error {
	if siteName == "" || path == "" {
		return fmt.Errorf("--site and --path are required")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	siteCfg := resolveConfigSiteContext(ctx, siteName, "", site.CommonConfigFromEnv())

	release, err := acquireSiteCLIWork(ctx, siteCfg, false)
	if err != nil {
		return err
	}
	db, err := site.Connect(ctx, siteCfg)
	if err != nil {
		release()
		return fmt.Errorf("connecting to database: %w", err)
	}
	defer db.Close()
	defer release()

	store := configstore.NewStore(db, kdb.Resolve(siteCfg.DBType))
	doctypes, err := store.LoadAll(siteName)
	if err != nil {
		return fmt.Errorf("loading doctypes: %w", err)
	}

	roles, err := store.LoadRoles(siteName)
	if err != nil {
		return fmt.Errorf("loading roles: %w", err)
	}
	permissions, err := store.LoadPermissions(siteName)
	if err != nil {
		return fmt.Errorf("loading permissions: %w", err)
	}
	views, err := store.LoadViews(siteName)
	if err != nil {
		return fmt.Errorf("loading views: %w", err)
	}

	files := make(map[string][]byte)
	for _, dt := range doctypes {
		data, err := yaml.Marshal(dt)
		if err != nil {
			return fmt.Errorf("marshaling %s: %w", dt.Name, err)
		}
		name, err := configExportFilename("doctypes", dt.Name)
		if err != nil {
			return fmt.Errorf("naming doctype %q export: %w", dt.Name, err)
		}
		if err := addConfigExportFile(files, name, data); err != nil {
			return fmt.Errorf("doctype %q export: %w", dt.Name, err)
		}
	}
	if len(roles) > 0 {
		data, err := yaml.Marshal(roles)
		if err != nil {
			return fmt.Errorf("marshaling roles: %w", err)
		}
		if err := addConfigExportFile(files, "roles.yaml", data); err != nil {
			return err
		}
	}
	if len(permissions) > 0 {
		data, err := yaml.Marshal(permissions)
		if err != nil {
			return fmt.Errorf("marshaling permissions: %w", err)
		}
		if err := addConfigExportFile(files, "permissions.yaml", data); err != nil {
			return err
		}
	}
	for _, view := range views {
		if view != nil && view.PageManifest != nil {
			data, err := marshalPageManifestYAML(view.PageManifest)
			if err != nil {
				return fmt.Errorf("marshaling page manifest %s: %w", view.Name, err)
			}
			name, err := configExportFilename("pages", view.PageManifest.Metadata.Name)
			if err != nil {
				return fmt.Errorf("naming page manifest %q export: %w", view.Name, err)
			}
			if err := addConfigExportFile(files, name, data); err != nil {
				return fmt.Errorf("page manifest %q export: %w", view.Name, err)
			}
			continue
		}
		data, err := yaml.Marshal(view)
		if err != nil {
			return fmt.Errorf("marshaling view %s: %w", view.Name, err)
		}
		name, err := configExportFilename("views", view.Name)
		if err != nil {
			return fmt.Errorf("naming view %q export: %w", view.Name, err)
		}
		if err := addConfigExportFile(files, name, data); err != nil {
			return fmt.Errorf("view %q export: %w", view.Name, err)
		}
	}
	if err := publishConfigExport(path, files); err != nil {
		return fmt.Errorf("publishing config export: %w", err)
	}
	for name := range files {
		fmt.Printf("  ✓ %s\n", name)
	}

	fmt.Printf("\nExported %d doctypes, %d roles, %d permissions, %d views to %s\n",
		len(doctypes), len(roles), len(permissions), len(views), path)
	return nil
}

func marshalPageManifestYAML(manifest *doctype.PageManifest) ([]byte, error) {
	encoded, err := json.Marshal(manifest)
	if err != nil {
		return nil, err
	}
	var document any
	if err := json.Unmarshal(encoded, &document); err != nil {
		return nil, err
	}
	return yaml.Marshal(document)
}

func runConfigImport(ctx context.Context, siteName, path, dbName string) (returnErr error) { //nolint:contextcheck // tolerates a nil ctx from legacy callers
	if ctx == nil {
		ctx = context.Background()
	}
	// Load site config.
	common_cfg := site.CommonConfigFromEnv()
	siteCfg := resolveConfigSiteContext(ctx, siteName, dbName, common_cfg)
	tenantID := siteName
	if info, ok := lookupRegisteredSiteContext(ctx, siteName, common_cfg); ok && info.SiteID != "" {
		tenantID = info.SiteID
	}
	return runConfigImportForSiteContext(ctx, siteName, path, siteCfg, tenantID)
}

// loadMetricsAndDashboards reads a pack's metric and dashboard definitions.
func loadMetricsAndDashboards(path string, doctypes []*doctype.DocType) (metricDefs, dashboardDefs []json.RawMessage, err error) {
	return site.LoadPackMetricsAndDashboards(path, doctypes)
}
func runConfigImportForSiteContext(ctx context.Context, siteName, path string, siteCfg *site.Config, tenantID string) error {
	return importConfigForSite(ctx, siteName, siteCfg, tenantID, &configImport{path: path})
}

// importConfigForSite connects to the tenant, bootstraps its system tables,
// parses in unless it is parsed already, and activates it.
func importConfigForSite(ctx context.Context, siteName string, siteCfg *site.Config, tenantID string, in *configImport) (returnErr error) { //nolint:contextcheck // tolerates a nil ctx from legacy callers
	if ctx == nil {
		ctx = context.Background()
	}
	if siteName == "" || in == nil || in.path == "" || siteCfg == nil || tenantID == "" {
		return fmt.Errorf("config import requires site, path, tenant configuration, and tenant ID")
	}
	fmt.Printf("Import target: site=%s database=%s\n", siteName, siteCfg.DBName)

	// Connect to database.
	release, err := acquireSiteCLIWork(ctx, siteCfg, true)
	if err != nil {
		return err
	}
	db, err := site.Connect(ctx, siteCfg)
	if err != nil {
		release()
		return fmt.Errorf("connecting to database: %w", err)
	}
	defer db.Close()
	defer release()

	// Bootstrap system tables if needed.
	if err = site.BootstrapSystemTables(context.Background(), db, kdb.Resolve(siteCfg.DBType)); err != nil {
		return fmt.Errorf("bootstrapping: %w", err)
	}
	if err := in.parse(); err != nil {
		return err
	}
	dialect := kdb.Resolve(siteCfg.DBType)
	registry := doctype.NewRegistry()
	if err := site.ImportConfigFromSnapshotContext(ctx, db, registry, siteCfg.DBName, siteName, tenantID, "Config import from "+in.path, in.snapshot, dialect, in.scripts); err != nil {
		return fmt.Errorf("activating imported config: %w", err)
	}
	fmt.Println("Config imported successfully.")
	return nil
}

// configImport is a config directory and, once parsed, its snapshot and
// script bodies by hash.
type configImport struct {
	path     string
	snapshot *doctype.ConfigSnapshot
	scripts  map[string]string
}

// parse reads the whole directory before the first tenant-config write, so a
// bad optional file cannot leave an import half-applied. It does nothing when
// the directory is parsed already.
func (in *configImport) parse() error {
	if in.snapshot != nil {
		return nil
	}
	path := in.path
	// Parse DocType config files.
	doctypes, err := doctype.ParseConfigTree(path)
	if err != nil {
		return fmt.Errorf("parsing config: %w", err)
	}
	fmt.Printf("Found %d DocTypes in %s\n", len(doctypes), path)

	// Parse roles.
	roles, permissions, err := doctype.ParseRolesDirectory(path)
	if err != nil {
		return fmt.Errorf("parsing roles: %w", err)
	}
	if len(roles) > 0 {
		fmt.Printf("Found %d roles\n", len(roles))
	}
	if len(permissions) > 0 {
		fmt.Printf("Found %d permissions\n", len(permissions))
	}

	views, err := parseImportViews(path)
	if err != nil {
		return err
	}
	if len(views) > 0 {
		fmt.Printf("Found %d views\n", len(views))
	}
	metricDefs, dashboardDefs, err := loadMetricsAndDashboards(path, doctypes)
	if err != nil {
		return err
	}
	snapshot := &doctype.ConfigSnapshot{DocTypes: doctypes, Roles: roles, Permissions: permissions, Views: views, Metrics: metricDefs, Dashboards: dashboardDefs, MinKoraVersion: Version}
	scriptBodies, err := addImportDefinitions(path, snapshot)
	if err != nil {
		return err
	}
	in.snapshot, in.scripts = snapshot, scriptBodies
	return nil
}

// parseImportViews reads a directory's views/ and pages/; a page may not reuse
// a view's name.
func parseImportViews(path string) ([]*doctype.View, error) {
	views, err := doctype.ParseViewsDirectory(path + "/views")
	if err != nil {
		return nil, fmt.Errorf("parsing views: %w", err)
	}
	pageManifests, err := doctype.ParsePageManifestsDirectory(path + "/pages")
	if err != nil {
		return nil, fmt.Errorf("parsing page manifests: %w", err)
	}
	viewNames := make(map[string]struct{}, len(views))
	for _, view := range views {
		if view != nil {
			viewNames[strings.ToLower(strings.TrimSpace(view.Name))] = struct{}{}
		}
	}
	for _, manifest := range pageManifests {
		key := strings.ToLower(strings.TrimSpace(manifest.Metadata.Name))
		if _, exists := viewNames[key]; exists {
			return nil, fmt.Errorf("page manifest %q duplicates a view name; define it in pages/ or views/, not both", manifest.Metadata.Name)
		}
		viewNames[key] = struct{}{}
		views = append(views, manifest.ToView())
	}
	return views, nil
}

// addImportDefinitions completes a directory import's snapshot with its workflow
// definitions, its commands/, queries/, print_formats/ and scripts/ folders and
// its pack.yaml modules, read with the package path's rules, and returns the
// script bodies by hash for activation.
func addImportDefinitions(path string, snapshot *doctype.ConfigSnapshot) (map[string]string, error) {
	workflowDefinitions, err := site.ParseWorkflowDefinitionsDirectory(path + "/workflows")
	if err != nil {
		return nil, fmt.Errorf("parsing Engine v2 workflow definitions: %w", err)
	}
	if len(workflowDefinitions) > 0 {
		fmt.Printf("Found %d workflow definitions\n", len(workflowDefinitions))
	}
	snapshot.WorkflowDefinitions = workflowDefinitions
	if opsErr := site.AddConfigDirOperations(path, snapshot); opsErr != nil {
		return nil, opsErr
	}
	if n := len(snapshot.Commands) + len(snapshot.Queries) + len(snapshot.PrintFormats); n > 0 {
		fmt.Printf("Found %d commands, %d queries, %d print formats\n", len(snapshot.Commands), len(snapshot.Queries), len(snapshot.PrintFormats))
	}
	scripts, bodies, err := site.ParseConfigDirScripts(path, snapshot.DocTypes)
	if err != nil {
		return nil, fmt.Errorf("parsing scripts: %w", err)
	}
	if len(scripts) > 0 {
		fmt.Printf("Found %d scripts\n", len(scripts))
	}
	snapshot.Scripts = scripts
	return bodies, nil
}

// resolveConfigSiteContext finds a site through _kora_site_registry, the way
// serve does, so every config subcommand reaches the tenant database the site
// was created with. An unregistered site falls back to the name-derived
// database; a non-empty dbName overrides either.
func resolveConfigSiteContext(ctx context.Context, siteName, dbName string, commonCfg *site.CommonConfig) *site.Config {
	if info, ok := lookupRegisteredSiteContext(ctx, siteName, commonCfg); ok {
		cfg := site.ReconstructSiteConfigFromDBInfo(info, commonCfg)
		if dbName != "" {
			cfg.DBName = dbName
		}
		return cfg
	}

	cfg := site.ReconstructSiteConfig(siteName, commonCfg, nil)
	if dbName != "" {
		cfg.DBName = dbName
	}
	return cfg
}

func lookupRegisteredSiteContext(ctx context.Context, siteName string, commonCfg *site.CommonConfig) (site.DBSiteInfo, bool) {
	db, err := openSiteDiscoveryDBContext(ctx, commonCfg)
	if err != nil {
		return site.DBSiteInfo{}, false
	}
	defer db.Close()

	var sites []site.DBSiteInfo
	var release func()
	if dsn := os.Getenv("DB_DSN"); dsn != "" {
		driver := commonCfg.DBType
		if driver == "" {
			driver = os.Getenv("KORA_DB_TYPE")
		}
		if driver == "" {
			driver = "mysql"
		}
		release, err = acquireCLIWork(ctx, driver, dsn, false)
	} else {
		config := site.ReconstructSiteConfig("_discovery_", commonCfg, nil)
		release, err = acquireSiteCLIWork(ctx, config, false)
	}
	if err != nil {
		return site.DBSiteInfo{}, false
	}
	err = func() error {
		defer release()
		var discoverErr error
		sites, discoverErr = site.DiscoverSitesFromDB(ctx, db)
		return discoverErr
	}()
	if err != nil {
		return site.DBSiteInfo{}, false
	}
	for _, info := range sites {
		if info.Name == siteName {
			return info, true
		}
		for _, domain := range info.Domains {
			if domain == siteName {
				return info, true
			}
		}
	}
	return site.DBSiteInfo{}, false
}

func openSiteDiscoveryDBContext(ctx context.Context, commonCfg *site.CommonConfig) (*sql.DB, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if dsn := os.Getenv("DB_DSN"); dsn != "" {
		driver := commonCfg.DBType
		if driver == "" {
			driver = os.Getenv("KORA_DB_TYPE")
		}
		if driver == "" {
			driver = "mysql"
		}
		db, err := dbaccess.Open(driver, dsn)
		if err != nil {
			return nil, err
		}
		release, err := acquireCLIWork(ctx, driver, dsn, false)
		if err != nil {
			db.Close()
			return nil, err
		}
		pingErr := db.PingContext(ctx)
		release()
		if pingErr != nil {
			db.Close()
			return nil, pingErr
		}
		return db, nil
	}

	discoveryCfg := site.ReconstructSiteConfig("_discovery_", commonCfg, nil)
	release, err := acquireSiteCLIWork(ctx, discoveryCfg, false)
	if err != nil {
		return nil, err
	}
	db, err := site.Connect(ctx, discoveryCfg)
	release()
	return db, err
}

// --- Config versioning CLI subcommands ---

var configVersionsSite string
var configDiffSite, configDiffFrom, configDiffTo string
var configRollbackSite string
var configRollbackToVersion int

func init() {
	versionsCmd := &cobra.Command{
		Use:   "versions",
		Short: "List config version history",
		RunE: func(cmd *cobra.Command, args []string) error {
			if configVersionsSite == "" {
				return fmt.Errorf("--site is required")
			}
			return runConfigVersionsContext(cmd.Context(), configVersionsSite)
		},
	}
	versionsCmd.Flags().StringVar(&configVersionsSite, "site", "", "Site hostname")
	configCmd.AddCommand(versionsCmd)

	diffCmd := &cobra.Command{
		Use:   "diff",
		Short: "Diff two config versions",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runConfigDiffContext(cmd.Context(), configDiffSite, configDiffFrom, configDiffTo)
		},
	}
	diffCmd.Flags().StringVar(&configDiffSite, "site", "", "Site hostname")
	diffCmd.Flags().StringVar(&configDiffFrom, "from", "", "From version ID")
	diffCmd.Flags().StringVar(&configDiffTo, "to", "", "To version ID")
	configCmd.AddCommand(diffCmd)

	rollbackCmd := &cobra.Command{
		Use:   "rollback",
		Short: "Rollback to a previous config version",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runConfigRollbackContext(cmd.Context(), configRollbackSite, configRollbackToVersion)
		},
	}
	rollbackCmd.Flags().StringVar(&configRollbackSite, "site", "", "Site hostname")
	rollbackCmd.Flags().IntVar(&configRollbackToVersion, "to-version", 0, "Target version number")
	configCmd.AddCommand(rollbackCmd)
}

func runConfigVersionsContext(ctx context.Context, siteName string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	siteCfg := resolveConfigSiteContext(ctx, siteName, "", site.CommonConfigFromEnv())
	release, err := acquireSiteCLIWork(ctx, siteCfg, false)
	if err != nil {
		return err
	}
	db, err := site.Connect(ctx, siteCfg)
	if err != nil {
		release()
		return err
	}
	defer db.Close()
	defer release()

	rows, err := db.QueryContext(ctx,
		kdb.Rebind(kdb.Resolve(siteCfg.DBType), "SELECT version, created_at, created_by, label, status FROM _kora_config_version WHERE site = ? ORDER BY version DESC"),
		siteName,
	)
	if err != nil {
		return err
	}
	defer rows.Close()

	fmt.Printf("%-8s %-20s %-15s %s\n", "VERSION", "CREATED", "BY", "LABEL")
	fmt.Println(strings.Repeat("-", 80))
	for rows.Next() {
		var version int
		var createdAt, createdBy, label string
		var status string
		if err := rows.Scan(&version, &createdAt, &createdBy, &label, &status); err != nil {
			return fmt.Errorf("reading config version row: %w", err)
		}
		active := ""
		if status == "Active" {
			active = " (active)"
		} else if status == "Draft" {
			active = " (draft)"
		}
		fmt.Printf("%-8d %-20s %-15s %s%s\n", version, createdAt[:min19(createdAt)], createdBy, label, active)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating config versions: %w", err)
	}
	return nil
}

func min19(s string) int {
	if len(s) > 19 {
		return 19
	}
	return len(s)
}

func runConfigDiffContext(ctx context.Context, siteName, fromID, toID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if fromID == "" || toID == "" {
		return fmt.Errorf("--from and --to are required")
	}
	siteCfg := resolveConfigSiteContext(ctx, siteName, "", site.CommonConfigFromEnv())
	release, err := acquireSiteCLIWork(ctx, siteCfg, false)
	if err != nil {
		return err
	}
	db, err := site.Connect(ctx, siteCfg)
	if err != nil {
		release()
		return fmt.Errorf("connecting to site database: %w", err)
	}
	defer db.Close()
	defer release()

	var fromJSON, toJSON string
	dialect := kdb.Resolve(siteCfg.DBType)
	if err := db.QueryRowContext(ctx, kdb.Rebind(dialect, "SELECT config FROM _kora_config_version WHERE id = ?"), fromID).Scan(&fromJSON); err != nil {
		return fmt.Errorf("reading source config version %q: %w", fromID, err)
	}
	if err := db.QueryRowContext(ctx, kdb.Rebind(dialect, "SELECT config FROM _kora_config_version WHERE id = ?"), toID).Scan(&toJSON); err != nil {
		return fmt.Errorf("reading target config version %q: %w", toID, err)
	}

	fromSnapshot, err := doctype.ParseConfig(fromJSON)
	if err != nil {
		return fmt.Errorf("parsing source config version %q: %w", fromID, err)
	}
	toSnapshot, err := doctype.ParseConfig(toJSON)
	if err != nil {
		return fmt.Errorf("parsing target config version %q: %w", toID, err)
	}

	diff := doctype.DiffConfigs(fromSnapshot.DocTypes, toSnapshot.DocTypes)
	fmt.Printf("Changes from version %s to %s: %s\n", fromID, toID, diff.Summary())
	for _, c := range diff.Changes {
		flag := " "
		if c.Breaking {
			flag = "⚠"
		}
		fmt.Printf("  %s %s\n", flag, c.Message)
	}
	return nil
}

func runConfigRollbackContext(ctx context.Context, siteName string, toVersion int) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if toVersion < 1 {
		return fmt.Errorf("--to-version must be >= 1")
	}
	siteCfg := resolveConfigSiteContext(ctx, siteName, "", site.CommonConfigFromEnv())
	release, err := acquireSiteCLIWork(ctx, siteCfg, true)
	if err != nil {
		return err
	}
	db, err := site.Connect(ctx, siteCfg)
	if err != nil {
		release()
		return err
	}
	defer db.Close()
	defer release()

	var targetJSON string
	var targetVersionID string
	dialect := kdb.Resolve(siteCfg.DBType)
	err = db.QueryRowContext(ctx, kdb.Rebind(dialect,
		"SELECT id, config FROM _kora_config_version WHERE site = ? AND version = ?"),
		siteName, toVersion,
	).Scan(&targetVersionID, &targetJSON)
	if err != nil {
		return fmt.Errorf("version %d not found: %w", toVersion, err)
	}

	// Parse the version snapshot with backward compatibility.
	snapshot, err := doctype.ParseConfig(targetJSON)
	if err != nil {
		return fmt.Errorf("parsing version %d: %w", toVersion, err)
	}

	fmt.Printf("Rolling back to version %d (%d doctypes)...\n", toVersion, len(snapshot.DocTypes))

	store := configstore.NewStore(db, dialect)

	// Build a temporary registry and run migration.
	reg := doctype.NewRegistry()
	for _, dt := range snapshot.DocTypes {
		reg.Register(dt)
	}
	reg.Permissions.LoadPermissionsFromDB(snapshot.Roles, snapshot.Permissions)

	dbName := siteCfg.DBName
	if err := schema.MigrateSiteFromRegistry(db, dbName, reg, dialect); err != nil {
		return fmt.Errorf("migration failed during rollback: %w", err)
	}
	// Run DDL before opening the transaction: MySQL may implicitly commit DDL.
	// The config snapshot and version are then restored atomically as DML.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin rollback transaction: %w", err)
	}
	defer tx.Rollback()
	for _, dt := range snapshot.DocTypes {
		if err := store.SaveDocTypeTx(tx, dt, siteName); err != nil {
			return fmt.Errorf("saving doctype %s: %w", dt.Name, err)
		}
	}
	if len(snapshot.Roles) > 0 {
		if err := store.SaveRolesTx(tx, snapshot.Roles, siteName); err != nil {
			return fmt.Errorf("restoring roles: %w", err)
		}
	}
	if len(snapshot.Permissions) > 0 {
		if err := store.SavePermissionsTx(tx, snapshot.Permissions, siteName); err != nil {
			return fmt.Errorf("restoring permissions: %w", err)
		}
	}
	if err := configstore.BumpAuthorizationRevisionTx(tx, dialect, true, false); err != nil {
		return fmt.Errorf("advancing authorization revision during rollback: %w", err)
	}

	// Create a new Active version to record the rollback.
	if _, _, err := store.CreateConfigVersionTx(tx, siteName, "system", fmt.Sprintf("Rollback to version %d", toVersion), "Active", snapshot, targetVersionID); err != nil {
		return fmt.Errorf("recording rollback version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing rollback: %w", err)
	}

	fmt.Println("Rollback complete.")
	return nil
}
