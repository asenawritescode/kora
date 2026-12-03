package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/spf13/cobra"

	kdb "github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/dbaccess"
	"github.com/asenawritescode/kora/internal/site"
)

var (
	setupDBHost         string
	setupDBPort         int
	setupDBUser         string
	setupDBPass         string
	setupDBName         string
	setupAdminEmail     string
	setupCloudSubjectID string
	setupConfigPath     string
	setupSiteName       string
)

func init() {
	setupCmd := &cobra.Command{
		Use:   "setup --site <hostname> --path <config_dir>",
		Short: "One-command setup: create DB, import config, migrate, create admin",
		Long: `Set up a complete Kigae site from scratch with zero manual SQL.

Creates the database, bootstraps system tables, imports application config,
runs schema migrations, and creates an admin user — all in one command.`,
		RunE: runSetup,
	}

	setupCmd.Flags().StringVar(&setupDBHost, "db-host", "", "MySQL host (default: $KORA_DB_HOST or 127.0.0.1)")
	setupCmd.Flags().IntVar(&setupDBPort, "db-port", 0, "MySQL port (default: $KORA_DB_PORT or 3306)")
	setupCmd.Flags().StringVar(&setupDBUser, "db-user", "", "MySQL user (default: $KORA_DB_USER or root)")
	setupCmd.Flags().StringVar(&setupDBPass, "db-pass", "", "MySQL password")
	setupCmd.Flags().StringVar(&setupDBName, "db-name", "", "Database name (default: derived from site hostname)")
	setupCmd.Flags().StringVar(&setupAdminEmail, "admin-email", "", "Admin user email (required)")
	setupCmd.Flags().StringVar(&setupCloudSubjectID, "cloud-subject-id", "", "Stable Cloud user subject ID (required)")
	setupCmd.Flags().StringVar(&setupConfigPath, "path", "", "Path to config directory (required)")
	setupCmd.Flags().StringVar(&setupSiteName, "site", "", "Site hostname (required)")

	setupCmd.MarkFlagRequired("site")
	setupCmd.MarkFlagRequired("path")
	setupCmd.MarkFlagRequired("admin-email")
	setupCmd.MarkFlagRequired("cloud-subject-id")

	rootCmd.AddCommand(setupCmd)
}

func runSetup(cmd *cobra.Command, args []string) error {
	slog.Info("starting setup", "site", setupSiteName, "config", setupConfigPath)
	createInput, err := setupCreateInput()
	if err != nil {
		return err
	}
	result, err := setupSite(cmd.Context(), createInput, &configImport{path: setupConfigPath}, importConfigForSite)
	if err != nil {
		return err
	}
	defer result.DB.Close()
	printSetupComplete(setupSiteName, result.Config.DBName)
	return nil
}

// applySetupConfig activates a parsed config on the site setup created.
type applySetupConfig func(ctx context.Context, siteName string, siteCfg *site.Config, tenantID string, in *configImport) error

// setupSite plans config before anything exists, so a config that cannot
// activate leaves no registry row and no database behind. It then creates the
// site and applies config; if applying fails it removes what this run created.
func setupSite(ctx context.Context, createInput site.CreateSiteInput, config *configImport, apply applySetupConfig) (*site.CreateSiteResult, error) {
	tenantConfig := createInput.ResolvedTenantConfig()
	platformDriver := createInput.PlatformDBType
	if platformDriver == "" {
		platformDriver = tenantConfig.DBType
	}
	if err := config.parse(); err != nil {
		return nil, fmt.Errorf("importing config: %w", err)
	}
	if err := site.PlanNewSiteConfig(config.snapshot, kdb.Resolve(tenantConfig.DBType)); err != nil {
		return nil, fmt.Errorf("planning config: %w", err)
	}
	result, err := runSetupSiteCreation(ctx, tenantConfig, platformDriver, createInput.PlatformDBDSN, func() (*site.CreateSiteResult, error) { //nolint:contextcheck // as before: an interrupt does not stop creation midway
		return site.CreateSite(context.Background(), createInput)
	})
	if err != nil {
		return nil, fmt.Errorf("creating site: %w", err)
	}
	announceDirectoryRevision(platformDriver, createInput.PlatformDBDSN)
	fmt.Printf("  ✓ Site %s created (database: %s)\n", createInput.Hostname, result.Config.DBName)
	fmt.Printf("  ✓ Admin user: %s\n", createInput.AdminEmail)

	slog.Info("importing config", "path", config.path)
	if err := apply(ctx, createInput.Hostname, result.Config, result.SiteID, config); err != nil {
		err = fmt.Errorf("importing config: %w", err)
		undoErr := undoSetupSite(ctx, platformDriver, createInput.PlatformDBDSN, result)
		_ = result.DB.Close() // the run failed; the database may already be dropped
		return nil, errors.Join(err, undoErr)
	}
	return result, nil
}

func printSetupComplete(siteName, dbName string) {
	fmt.Println()
	fmt.Println("┌─────────────────────────────────────────────────────┐")
	fmt.Println("│            Kigae setup complete!                     │")
	fmt.Printf("│  Site:     %-40s │\n", siteName)
	fmt.Printf("│  Database: %-40s │\n", dbName)
	fmt.Printf("│  Admin:    %-40s │\n", setupAdminEmail)
	fmt.Println("│                                                     │")
	fmt.Println("│  Start: kora serve                              │")
	fmt.Println("└─────────────────────────────────────────────────────┘")
}

// setupCreateInput builds the site creation request from the setup flags and
// the platform environment. The site is assigned to the deployment this Engine
// serves, resolved by the same rule as kora serve, so a restart finds it in a
// local cell instead of the legacy "default" one. Unset deployment settings
// keep the legacy empty assignment, which a cell-less Engine serves. The
// database type is KORA_DB_TYPE, as for kora serve; unset keeps MySQL.
func setupCreateInput() (site.CreateSiteInput, error) {
	deploymentID, err := localDeploymentIDFromEnv()
	if err != nil {
		return site.CreateSiteInput{}, fmt.Errorf("resolve setup deployment: %w", err)
	}
	return site.CreateSiteInput{
		Hostname:           setupSiteName,
		RuntimeCellID:      deploymentID,
		DBHost:             setupDBHost,
		DBPort:             setupDBPort,
		DBName:             setupDBName,
		DBUser:             setupDBUser,
		DBPassword:         setupDBPass,
		AdminEmail:         setupAdminEmail,
		CloudSubjectID:     setupCloudSubjectID,
		PlatformDBType:     os.Getenv("KORA_DB_TYPE"),
		PlatformDBHost:     os.Getenv("KORA_DB_HOST"),
		PlatformDBPort:     envIntDefault("KORA_DB_PORT", 0),
		PlatformDBUser:     os.Getenv("KORA_DB_USER"),
		PlatformDBPassword: os.Getenv("KORA_DB_PASSWORD"),
		PlatformDBDSN:      os.Getenv("DB_DSN"),
	}, nil
}

func runSetupSiteCreation(ctx context.Context, tenantConfig *site.Config, platformDriver, platformDSN string, createSite func() (*site.CreateSiteResult, error)) (*site.CreateSiteResult, error) {
	if ctx == nil || tenantConfig == nil || createSite == nil {
		return nil, fmt.Errorf("setup site creation requires context, tenant configuration, and operation")
	}
	release, err := acquireSiteCreationWork(ctx, tenantConfig, platformDriver, platformDSN)
	if err != nil {
		return nil, err
	}
	defer release()
	return createSite()
}

// undoSetupSite removes the registry row and database this setup run created
// after its config failed to apply. Anything found from an earlier run stays.
func undoSetupSite(ctx context.Context, platformDriver, platformDSN string, created *site.CreateSiteResult) error {
	if !created.CreatedRegistration {
		return nil
	}
	platformDB, err := dbaccess.Open(platformDriver, platformDSN)
	if err != nil {
		return fmt.Errorf("removing half-created site: %w", err)
	}
	defer platformDB.Close()
	// Cleanup still runs after an interrupt.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if err := site.UndoCreateSite(ctx, platformDB, platformDriver, created); err != nil {
		return fmt.Errorf("removing half-created site: %w", err)
	}
	fmt.Printf("  ✓ Removed half-created site %s\n", created.Config.Hostname)
	return nil
}

func envIntDefault(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		n := 0
		// Parse manually to avoid strconv import.
		for _, c := range v {
			if c >= '0' && c <= '9' {
				n = n*10 + int(c-'0')
			}
		}
		return n
	}
	return fallback
}
