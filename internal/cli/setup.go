package cli

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"github.com/spf13/cobra"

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
	siteName := setupSiteName

	slog.Info("starting setup", "site", siteName, "config", setupConfigPath)

	createInput, err := setupCreateInput()
	if err != nil {
		return err
	}
	tenantConfig := createInput.ResolvedTenantConfig()
	platformDriver := createInput.PlatformDBType
	if platformDriver == "" {
		platformDriver = tenantConfig.DBType
	}
	result, err := runSetupSiteCreation(cmd.Context(), tenantConfig, platformDriver, createInput.PlatformDBDSN, func() (*site.CreateSiteResult, error) {
		return site.CreateSite(context.Background(), createInput)
	})
	if err != nil {
		return fmt.Errorf("creating site: %w", err)
	}
	defer result.DB.Close()
	announceDirectoryRevision(platformDriver, createInput.PlatformDBDSN)

	fmt.Printf("  ✓ Site %s created (database: %s)\n", siteName, result.Config.DBName)
	fmt.Printf("  ✓ Admin user: %s\n", setupAdminEmail)

	// Import YAML config.
	slog.Info("importing config", "path", setupConfigPath)
	if err := runConfigImportForSiteContext(cmd.Context(), siteName, setupConfigPath, result.Config, result.SiteID); err != nil {
		return fmt.Errorf("importing config: %w", err)
	}

	fmt.Println()
	fmt.Println("┌─────────────────────────────────────────────────────┐")
	fmt.Println("│            Kigae setup complete!                     │")
	fmt.Printf("│  Site:     %-40s │\n", siteName)
	fmt.Printf("│  Database: %-40s │\n", result.Config.DBName)
	fmt.Printf("│  Admin:    %-40s │\n", setupAdminEmail)
	fmt.Println("│                                                     │")
	fmt.Println("│  Start: kora serve                              │")
	fmt.Println("└─────────────────────────────────────────────────────┘")

	return nil
}

// setupCreateInput builds the site creation request from the setup flags and
// the platform environment. The site is assigned to the deployment this Engine
// serves, resolved by the same rule as kora serve, so a restart finds it in a
// local cell instead of the legacy "default" one. Unset deployment settings
// keep the legacy empty assignment, which a cell-less Engine serves.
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
