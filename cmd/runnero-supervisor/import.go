package main

import (
	"bufio"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"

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
Both modes say what they will delete or drop, and require confirmation unless
--yes is supplied.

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

			database, err := db.Open(db.Options{
				Path:          cfg.DBPath,
				EncryptionKey: derivedKeys.DBEncryptionKey,
			})
			if err != nil {
				return fmt.Errorf("opening database: %w", err)
			}
			defer func() { _ = database.Close() }()

			var approve func(db.ImportReport) error
			if yes {
				// No prompt to carry the warning; stderr keeps stdout as scripts expect it.
				approve = func(report db.ImportReport) error {
					if notes := importNotes(report, parsedMode); notes != "" {
						_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "WARNING:\n%s", notes)
					}
					return nil
				}
			} else {
				// A rolled back run of the import finds what to say, and
				// refuses a bad file, before the question is asked.
				var planned db.ImportReport
				if _, err := database.ImportSeedConfig(cmd.Context(), seedCfg, parsedMode, func(report db.ImportReport) error {
					planned = report
					return errPlanned
				}); !errors.Is(err, errPlanned) {
					return fmt.Errorf("importing seed config: %w", err)
				}

				action := fmt.Sprintf("merge %s into the existing database configuration", configPath)
				if parsedMode == db.ImportModeOverwrite {
					action = "overwrite the pool configuration with that in " + configPath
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

// importNotes lists, a line each, what an import does beyond writing what the
// file says. Overwrite mode always has something to say.
func importNotes(report db.ImportReport, mode db.ImportMode) string {
	var b strings.Builder
	line := func(format string, names []string) {
		if len(names) > 0 {
			_, _ = fmt.Fprintf(&b, format+"\n", strings.Join(names, ", "))
		}
	}
	overwrite := mode == db.ImportModeOverwrite
	if overwrite && len(report.DeletedPools) == 0 && len(report.DeletedProfiles) == 0 {
		b.WriteString("No pool or auth profile will be deleted.\n")
	}
	line("Pools to delete, with their job, Renovate run and name history: %s", report.DeletedPools)
	line("Auth profiles to delete, with their credentials: %s", report.DeletedProfiles)
	for _, pool := range slices.Sorted(maps.Keys(report.KeptTargets)) {
		line("Pool "+strings.ReplaceAll(pool, "%", "%%")+" keeps targets the file does not list: %s (list every target in target_urls to remove any)",
			report.KeptTargets[pool])
	}
	line("Stored credentials to drop, as their profile now reaches another provider or server, "+
		"or uses another auth method: %s", report.DroppedCredentials)
	line("Credentials from the file or environment now go to another provider or server, "+
		"or use another auth method: %s", report.RedirectedCredentials)
	line("Auth profiles left without a credential: %s (add it in the web UI, or import with it "+
		"supplied, such as in SUPERVISOR_<NAME>_TOKEN)", report.MissingCredentials)
	line("Runners already started keep the old definition until each has run a job, in pools: %s", report.ChangedPools)
	if overwrite {
		b.WriteString(exportIsNoBackup + "\n")
	}
	return b.String()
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
