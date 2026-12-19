package cli

import (
	"fmt"
	"log/slog"

	"github.com/asenawritescode/kora/internal/envcompat"
	"github.com/spf13/cobra"
)

// Execute runs the root command. This is the main entry point for the CLI.
//
// ZANA_* environment variables are promoted to their KORA_* twins first, so
// every configuration reader below sees them.
func Execute() error {
	if _, err := envcompat.Apply(slog.Default()); err != nil {
		return fmt.Errorf("apply ZANA_* environment variables: %w", err)
	}
	return rootCmd.Execute()
}

var rootCmd = &cobra.Command{
	Use:   "kora",
	Short: "Kigae — Config-Driven Application Engine",
	Long: `Kigae is a config-driven application engine.
You define your application — its data model, rules, permissions, and workflows —
in structured configuration. The engine reads that configuration and provides a
fully functional backend: database schema, REST API, admin UI, and background jobs.`,
	SilenceUsage: true,
}

func init() {
	rootCmd.AddCommand(serveCmd)
	rootCmd.AddCommand(migrateCmd)
	rootCmd.AddCommand(siteDirectoryCmd)

	rootCmd.AddCommand(configCmd)
	rootCmd.AddCommand(secretCmd)
}

var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "Start the HTTP server",
	Long:  `Start the Kigae HTTP server, serving all configured sites.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runServe()
	},
}

var migrateCmd = &cobra.Command{
	Use:   "migrate",
	Short: "Apply schema migrations",
	Long:  `Apply pending schema migrations for one or all sites. Use --check for a read-only comparison against active versioned DocTypes.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runMigrate(cmd.Context())
	},
}

var configCmd = &cobra.Command{
	Use:   "config",
	Short: "Manage application configuration",
	Long:  `Import, export, diff, and apply config versions.`,
}
