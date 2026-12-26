package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"reflect"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/noosxe/runnero/internal/db"
	"github.com/noosxe/runnero/internal/keys"
	"github.com/noosxe/runnero/internal/server"
)

// exportIsNoBackup is said before every overwrite.
const exportIsNoBackup = "A YAML export holds no secrets and no history, so it is not a backup: " +
	"take a database snapshot first with the backup command."

// errPlanned rolls back the import that only finds out what there is to say.
var errPlanned = errors.New("import planned")

// newImportCommand creates the `supervisor import` subcommand: an explicit
// re-import of pool configuration from a YAML file into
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

Pools and auth profiles are matched by name and updated in place. A setting the
file leaves out keeps its value; a 0 or false in the file is stored as written.
An unknown key fails the import. Overwrite mode (the default) also deletes the
pools and auth profiles that a section of the file does not list, and refuses
the settings file and a file that declares neither pools nor auth profiles.
Before asking for confirmation, both modes show everything they will write,
delete or drop, and which images and pools get a credential or access to the
host. --yes skips the question and means the file was checked: the same plan
goes to stderr, and the import goes ahead.

A stored credential is dropped when its profile's auth method changes, or its
pools reach another provider or server. A YAML export holds no secrets and no
history, so it is not a backup: use the backup command for that.`,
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

			derivedKeys, err := keys.Derive(cfg.DBEncryptionKey)
			if err != nil {
				return fmt.Errorf("deriving database encryption key: %w", err)
			}

			options := db.Options{Path: cfg.DBPath, EncryptionKey: derivedKeys.DBEncryptionKey}
			db.RemovePreviewLeftovers(cfg.DBPath)

			var approve func(db.ImportReport) error
			if yes {
				// --yes says the file was checked: the plan is only reported,
				// on stderr so that stdout stays as scripts expect it.
				approve = func(report db.ImportReport) error {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "WARNING:\n%s", importNotes(report, parsedMode))
					return nil
				}
			} else {
				// An interrupt ends the preview instead of the process, so that
				// no copy of the database stays behind.
				interruptible, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
				planned, pending, err := previewImport(interruptible, options, seedCfg, parsedMode)
				interrupted := interruptible.Err() != nil
				stop()
				if interrupted {
					return errors.New("import interrupted: nothing was changed")
				}
				if err != nil {
					return err
				}

				action := fmt.Sprintf("merge %s into the existing database configuration", quoteName(configPath))
				if parsedMode == db.ImportModeOverwrite {
					action = "overwrite the pool configuration with that in " + quoteName(configPath)
				}
				switch pending {
				case db.PendingCreate:
					action += fmt.Sprintf(".\nThere is no database at %s yet: it will be created", quoteName(cfg.DBPath))
				case db.PendingMigration:
					action += fmt.Sprintf(".\nThe database at %s has an older schema: it will be migrated first", quoteName(cfg.DBPath))
				}
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "WARNING: This will %s.\n%sAre you sure? [y/N]: ", action, importNotes(planned, parsedMode))
				reader := bufio.NewReader(cmd.InOrStdin())
				answer, err := reader.ReadString('\n')
				if err != nil {
					return fmt.Errorf("reading confirmation: %w", err)
				}
				answer = strings.TrimSpace(strings.ToLower(answer))
				if answer != "y" && answer != "yes" {
					return errors.New("import cancelled by user")
				}
				approve = func(report db.ImportReport) error {
					if !reflect.DeepEqual(report, planned) {
						return errors.New("the configuration changed while waiting for the answer, so nothing was changed; run import again")
					}
					return nil
				}
			}

			database, err := db.Open(options)
			if err != nil {
				return fmt.Errorf("opening database: %w", err)
			}
			defer func() { _ = database.Close() }()

			if _, err := database.ImportSeedConfig(cmd.Context(), seedCfg, parsedMode, approve); err != nil {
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

// previewImport is planImport, which a test interrupts.
var previewImport = planImport

// planImport finds what an import would do, and refuses a bad file, without
// creating, migrating or writing the database: the import runs and is rolled
// back.
func planImport(ctx context.Context, options db.Options, seed *db.SeedConfig, mode db.ImportMode) (db.ImportReport, db.Pending, error) {
	preview, pending, closePreview, err := db.OpenPreview(ctx, options)
	if err != nil {
		return db.ImportReport{}, pending, fmt.Errorf("opening database: %w", err)
	}
	defer closePreview()

	var planned db.ImportReport
	if _, err := preview.ImportSeedConfig(ctx, seed, mode, func(report db.ImportReport) error {
		planned = report
		return errPlanned
	}); !errors.Is(err, errPlanned) {
		return db.ImportReport{}, pending, fmt.Errorf("importing seed config: %w", err)
	}
	return planned, pending, nil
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
