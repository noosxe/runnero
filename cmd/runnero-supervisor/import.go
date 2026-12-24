package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/noosxe/runnero/internal/db"
	"github.com/noosxe/runnero/internal/keys"
	"github.com/noosxe/runnero/internal/server"
)

// overwriteLoss names what an overwrite import loses beyond the pools and auth
// profiles it replaces (docs/02 §4).
const overwriteLoss = "Overwrite also loses stored credentials the file does not supply, job and Renovate run history, " +
	"and pool targets the file does not hold. --mode merge keeps these, but is not lossless: both modes " +
	"reset pool settings the file omits or cannot carry (such as poll_fallback), and some set to 0. " +
	"A YAML export is not a backup: take a database snapshot first with the backup command."

// newImportCommand creates the `supervisor import` subcommand: an explicit
// and destructive re-import of pool configuration from a YAML file into
// the database (docs/02-architecture-design.md §4).
func newImportCommand() *cobra.Command {
	var mode string
	var yes bool
	var configPath string

	cmd := &cobra.Command{
		Use:   "import",
		Short: "Import pool configuration from a YAML file into the database",
		Long: `Import merges or overwrites database state from the YAML file given by this
--config. There is no default: SUPERVISOR_CONFIG names the settings file and is
never imported in its place.

Overwrite mode (the default) deletes all existing pools and auth profiles first.
It refuses the settings file, and a file that declares neither pools nor auth
profiles. Both modes require confirmation unless --yes is supplied.

Overwrite also loses stored credentials the file does not supply, job and
Renovate run history, and pool targets the file does not hold. Both modes reset
pool settings the file omits or cannot carry (such as poll_fallback), and some
set to 0. A YAML export holds no secrets and is not a full backup: use the backup
command for that.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if configPath == "" {
				return errors.New("import: the --config flag is required (path to the YAML file to import); the settings file is not used in its place")
			}

			parsedMode := db.ImportMode(strings.ToLower(mode))
			if parsedMode != db.ImportModeOverwrite && parsedMode != db.ImportModeMerge {
				return fmt.Errorf("import: invalid --mode %q (must be 'overwrite' or 'merge')", mode)
			}

			// Everything that can refuse the file runs before the prompt and
			// before the database is opened.
			if parsedMode == db.ImportModeOverwrite && isSettingsFile(configPath) {
				return fmt.Errorf("import: %q is the settings file, not a seed file; overwriting from it would delete all pools and auth profiles (nothing was changed)", configPath)
			}

			content, err := os.ReadFile(configPath)
			if err != nil {
				return fmt.Errorf("reading config file %q: %w", configPath, err)
			}

			seedCfg, err := db.ParseSeedConfig(content)
			if err != nil {
				return fmt.Errorf("parsing configuration: %w", err)
			}

			if parsedMode == db.ImportModeOverwrite && len(seedCfg.Pools) == 0 && len(seedCfg.AuthProfiles) == 0 {
				return fmt.Errorf("import: %q declares no pools and no auth profiles; overwriting from it would delete all existing ones (nothing was changed)", configPath)
			}

			// Interactive confirmation unless --yes is provided
			if !yes {
				action := fmt.Sprintf("merge %s into the existing database configuration", configPath)
				if parsedMode == db.ImportModeOverwrite {
					action = fmt.Sprintf("DELETE all existing pools and auth profiles and replace them with those in %s.\n%s\n", configPath, overwriteLoss)
				} else {
					action += ". "
				}
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "WARNING: This will %sAre you sure? [y/N]: ", action)
				reader := bufio.NewReader(cmd.InOrStdin())
				answer, err := reader.ReadString('\n')
				if err != nil {
					return fmt.Errorf("reading confirmation: %w", err)
				}
				answer = strings.TrimSpace(strings.ToLower(answer))
				if answer != "y" && answer != "yes" {
					return errors.New("import cancelled by user")
				}
			} else if parsedMode == db.ImportModeOverwrite {
				// No prompt to carry the warning; stderr keeps stdout as scripts expect it.
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "WARNING: Deleting all existing pools and auth profiles.\n%s\n", overwriteLoss)
			}

			derivedKeys, err := keys.Derive(cfg.DBEncryptionKey)
			if err != nil {
				return fmt.Errorf("deriving database encryption key: %w", err)
			}

			database, err := db.Open(db.Options{
				Path:          cfg.DBPath,
				EncryptionKey: derivedKeys.DBEncryptionKey,
			})
			if err != nil {
				return fmt.Errorf("opening database: %w", err)
			}
			defer func() { _ = database.Close() }()

			if err := database.ImportSeedConfig(cmd.Context(), seedCfg, parsedMode); err != nil {
				return fmt.Errorf("importing seed config: %w", err)
			}

			server.RecordAuditLog(cmd.Context(), database, "config.import", "configuration", nil, map[string]any{
				"config_path": configPath,
				"mode":        parsedMode,
				"source":      "cli",
			})

			logger.Info("configuration imported successfully", "config", configPath, "mode", parsedMode)
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Successfully imported configuration from %s (mode: %s)\n", configPath, parsedMode)
			return nil
		},
	}

	cmd.Flags().StringVarP(&configPath, "config", "c", "", "path to the YAML configuration file to import")
	cmd.Flags().StringVarP(&mode, "mode", "m", string(db.ImportModeOverwrite), "import mode: 'overwrite' or 'merge'")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip interactive confirmation prompt")
	return cmd
}

// isSettingsFile reports whether path names the settings file the daemon is
// configured from, by whatever route (symlink, relative path).
func isSettingsFile(path string) bool {
	if cfg.ConfigFile == "" {
		return false
	}
	settings, err := os.Stat(cfg.ConfigFile)
	if err != nil {
		return false
	}
	file, err := os.Stat(path)
	return err == nil && os.SameFile(settings, file)
}
