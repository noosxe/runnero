package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/noosxe/runnero/internal/db"
)

const (
	importProfileYAML = `
auth_profiles:
  %NAME%:
    auth_method: pat
    token: "token123"
`
	importPoolYAML = `
pools:
  - name: "%NAME%"
    provider: github
    repository_url: "https://github.com/org/repo"
    auth_profile: "%PROFILE%"
    labels: ["linux"]
    runner_image: "ghcr.io/noosxe/runnero:latest"
`
)

func importProfiles(name string) string {
	return strings.ReplaceAll(importProfileYAML, "%NAME%", name)
}

func importPools(name, profile string) string {
	return strings.NewReplacer("%NAME%", name, "%PROFILE%", profile).Replace(importPoolYAML)
}

// importFixture is a throwaway database holding one pool (keep-pool) and one
// auth profile (keep-prof), plus the directory its files live in.
type importFixture struct {
	dir    string
	dbPath string
}

func newImportFixture(t *testing.T) importFixture {
	t.Helper()
	validKeyEnv(t)
	dir := t.TempDir()
	f := importFixture{dir: dir, dbPath: filepath.Join(dir, "supervisor.db")}
	t.Setenv("SUPERVISOR_DATA_DIR", dir)
	t.Setenv("SUPERVISOR_DB_PATH", f.dbPath)
	t.Setenv("SUPERVISOR_CONFIG", "")

	seed := f.file(t, "initial.yml", importProfiles("keep-prof")+importPools("keep-pool", "keep-prof"))
	if _, err := runImport(t, "", "import", "--config", seed, "--yes"); err != nil {
		t.Fatalf("populating the database: %v", err)
	}
	return f
}

func (f importFixture) file(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(f.dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("writing %s: %v", name, err)
	}
	return path
}

// assertContents checks the names of the pools and auth profiles in the database.
func (f importFixture) assertContents(t *testing.T, wantPools, wantProfiles []string) {
	t.Helper()
	database, err := db.Open(db.Options{Path: f.dbPath})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = database.Close() }()

	pools, err := database.ListRunnerPools(context.Background())
	if err != nil {
		t.Fatalf("ListRunnerPools: %v", err)
	}
	profiles, err := database.ListAuthProfiles(context.Background())
	if err != nil {
		t.Fatalf("ListAuthProfiles: %v", err)
	}
	var gotPools, gotProfiles []string
	for _, p := range pools {
		gotPools = append(gotPools, p.Name)
	}
	for _, p := range profiles {
		gotProfiles = append(gotProfiles, p.Name)
	}
	slices.Sort(gotPools)
	slices.Sort(gotProfiles)
	if !slices.Equal(gotPools, wantPools) || !slices.Equal(gotProfiles, wantProfiles) {
		t.Errorf("database holds pools %v and profiles %v, want %v and %v", gotPools, gotProfiles, wantPools, wantProfiles)
	}
}

// runImport runs the command line with stdin and returns what it printed.
func runImport(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	root := NewRootCommand()
	out := &strings.Builder{}
	root.SetOut(out)
	root.SetErr(out)
	root.SetIn(strings.NewReader(stdin))
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), err
}

// TestImportRefusals covers docs/02 §4: none of these invocations may change
// the database.
func TestImportRefusals(t *testing.T) {
	const needsConfig = "the --config flag is required"
	const isSettings = "is the settings file"
	const declaresNothing = "declares no pools and no auth profiles"
	const unknownLogLevel = `unknown key "log-level"`

	tests := []struct {
		name string
		// run prepares files and returns the command line; it may set
		// SUPERVISOR_CONFIG.
		run  func(t *testing.T, f importFixture) []string
		want string
	}{
		{
			name: "settings file from the environment only",
			run: func(t *testing.T, f importFixture) []string {
				t.Setenv("SUPERVISOR_CONFIG", f.file(t, "settings.yml", "log-level: info\n"))
				return []string{"import"}
			},
			want: needsConfig,
		},
		{
			name: "comment-only TOML settings file from the environment",
			run: func(t *testing.T, f importFixture) []string {
				t.Setenv("SUPERVISOR_CONFIG", f.file(t, "settings.toml", "# nothing set\n"))
				return []string{"import"}
			},
			want: needsConfig,
		},
		{
			// A --config before the subcommand is still import's own flag.
			name: "settings file before the subcommand",
			run: func(t *testing.T, f importFixture) []string {
				return []string{"--config", f.file(t, "settings.yml", "log-level: info\n"), "import"}
			},
			want: unknownLogLevel,
		},
		{
			name: "settings file before the subcommand with an equals sign",
			run: func(t *testing.T, f importFixture) []string {
				return []string{"--config=" + f.file(t, "settings.yml", "log-level: info\n"), "import"}
			},
			want: unknownLogLevel,
		},
		{
			name: "comment-only TOML settings file before the subcommand",
			run: func(t *testing.T, f importFixture) []string {
				return []string{"--config", f.file(t, "settings.toml", "# nothing set\n"), "import"}
			},
			want: declaresNothing,
		},
		{
			name: "settings file in the environment and before the subcommand",
			run: func(t *testing.T, f importFixture) []string {
				path := f.file(t, "settings.yml", "log-level: info\n")
				t.Setenv("SUPERVISOR_CONFIG", path)
				return []string{"--config", path, "import"}
			},
			want: isSettings,
		},
		{
			name: "a boolean root flag before the subcommand",
			run: func(_ *testing.T, _ importFixture) []string {
				return []string{"--trusted-proxy", "import"}
			},
			want: needsConfig,
		},
		{
			name: "settings file named explicitly",
			run: func(t *testing.T, f importFixture) []string {
				path := f.file(t, "settings.yml", "log-level: info\n")
				t.Setenv("SUPERVISOR_CONFIG", path)
				return []string{"import", "--config", path}
			},
			want: isSettings,
		},
		{
			name: "settings file through a symlink",
			run: func(t *testing.T, f importFixture) []string {
				path := f.file(t, "settings.yml", "log-level: info\n")
				t.Setenv("SUPERVISOR_CONFIG", path)
				link := filepath.Join(f.dir, "seed.yml")
				if err := os.Symlink(path, link); err != nil {
					t.Fatalf("Symlink: %v", err)
				}
				return []string{"import", "--config", link}
			},
			want: isSettings,
		},
		{
			name: "settings file by a relative path",
			run: func(t *testing.T, f importFixture) []string {
				t.Setenv("SUPERVISOR_CONFIG", f.file(t, "settings.yml", "log-level: info\n"))
				t.Chdir(f.dir)
				return []string{"import", "--config", "settings.yml"}
			},
			want: isSettings,
		},
		{
			name: "empty file",
			run: func(t *testing.T, f importFixture) []string {
				return []string{"import", "--config", f.file(t, "empty.yml", "")}
			},
			want: declaresNothing,
		},
		{
			name: "file with neither pools nor profiles",
			run: func(t *testing.T, f importFixture) []string {
				return []string{"import", "--config", f.file(t, "other.yml", "version: \"1.0\"\n")}
			},
			want: declaresNothing,
		},
		{
			name: "both sections empty",
			run: func(t *testing.T, f importFixture) []string {
				return []string{"import", "--config", f.file(t, "none.yml", "auth_profiles: {}\npools: []\n")}
			},
			want: declaresNothing,
		},
		{
			name: "a misspelled section",
			run: func(t *testing.T, f importFixture) []string {
				typo := strings.Replace(importPools("keep-pool", "keep-prof"), "pools:", "pool:", 1)
				return []string{"import", "--config", f.file(t, "typo.yml", importProfiles("keep-prof")+typo)}
			},
			want: `line 7: unknown key "pool"`,
		},
		{
			// Allowed by the guard, rejected by the import itself: overwrite
			// removes the profile the pool refers to, and rolls back.
			name: "pools referring to a profile that overwrite would delete",
			run: func(t *testing.T, f importFixture) []string {
				return []string{"import", "--config", f.file(t, "pools.yml", importProfiles("new-prof")+importPools("new-pool", "keep-prof"))}
			},
			want: "overwrite would delete it",
		},
	}
	for _, tt := range tests {
		for _, confirm := range []struct {
			name, stdin string
			args        []string
		}{
			{name: "yes flag", args: []string{"--yes"}},
			{name: "answered y", stdin: "y\n"},
		} {
			t.Run(tt.name+"/"+confirm.name, func(t *testing.T) {
				f := newImportFixture(t)
				args := append(tt.run(t, f), confirm.args...)
				_, err := runImport(t, confirm.stdin, args...)
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Errorf("error = %v, want one containing %q", err, tt.want)
				}
				f.assertContents(t, []string{"keep-pool"}, []string{"keep-prof"})
			})
		}
	}
}

func TestImportAccepted(t *testing.T) {
	tests := []struct {
		name         string
		mode         string
		content      string
		wantPools    []string
		wantProfiles []string
	}{
		{
			name:         "overwrite",
			mode:         "overwrite",
			content:      importProfiles("new-prof") + importPools("new-pool", "new-prof"),
			wantPools:    []string{"new-pool"},
			wantProfiles: []string{"new-prof"},
		},
		{
			name:         "overwrite with profiles only",
			mode:         "overwrite",
			content:      importProfiles("keep-prof"),
			wantPools:    []string{"keep-pool"},
			wantProfiles: []string{"keep-prof"},
		},
		{
			name:         "overwrite with pools only",
			mode:         "overwrite",
			content:      importPools("new-pool", "keep-prof"),
			wantPools:    []string{"new-pool"},
			wantProfiles: []string{"keep-prof"},
		},
		{
			name:         "merge",
			mode:         "merge",
			content:      importProfiles("new-prof") + importPools("new-pool", "new-prof"),
			wantPools:    []string{"keep-pool", "new-pool"},
			wantProfiles: []string{"keep-prof", "new-prof"},
		},
		{
			name:         "merge with pools only",
			mode:         "merge",
			content:      importPools("new-pool", "keep-prof"),
			wantPools:    []string{"keep-pool", "new-pool"},
			wantProfiles: []string{"keep-prof"},
		},
		{
			name:         "merge with nothing declared",
			mode:         "merge",
			content:      "version: \"1.0\"\n",
			wantPools:    []string{"keep-pool"},
			wantProfiles: []string{"keep-prof"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newImportFixture(t)
			// A settings file in the environment must not get in the way.
			t.Setenv("SUPERVISOR_CONFIG", f.file(t, "settings.yml", "log-level: info\n"))
			path := f.file(t, "seed.yml", tt.content)
			if _, err := runImport(t, "", "import", "--config", path, "--mode", tt.mode, "--yes"); err != nil {
				t.Fatalf("import: %v", err)
			}
			f.assertContents(t, tt.wantPools, tt.wantProfiles)
		})
	}
}

// TestImportConfirmationPrompt checks that the prompt names what goes, and
// that declining changes nothing.
func TestImportConfirmationPrompt(t *testing.T) {
	for _, mode := range []string{"overwrite", "merge"} {
		t.Run(mode, func(t *testing.T) {
			f := newImportFixture(t)
			path := f.file(t, "seed.yml", importProfiles("new-prof")+importPools("new-pool", "new-prof"))
			out, err := runImport(t, "n\n", "import", "--config", path, "--mode", mode)
			if err == nil || !strings.Contains(err.Error(), "cancelled") {
				t.Errorf("error = %v, want a cancellation", err)
			}
			for _, text := range []string{
				`Pools to delete, with their job, Renovate run and name history: "keep-pool"`,
				`Auth profiles to delete, with their credentials: "keep-prof"`,
				exportIsNoBackup,
			} {
				if got := strings.Contains(out, text); got != (mode == "overwrite") {
					t.Errorf("prompt contains %q = %v in %s mode: %q", text, got, mode, out)
				}
			}
			f.assertContents(t, []string{"keep-pool"}, []string{"keep-prof"})
		})
	}
}

// changingReader changes the database while the prompt waits for its answer.
type changingReader struct {
	change func()
	answer *strings.Reader
}

func (r *changingReader) Read(p []byte) (int, error) {
	if r.change != nil {
		r.change()
		r.change = nil
	}
	return r.answer.Read(p)
}

// TestImportChangedWhileAsking: a yes covers only what the prompt named.
func TestImportChangedWhileAsking(t *testing.T) {
	f := newImportFixture(t)
	path := f.file(t, "seed.yml", importProfiles("keep-prof")+importPools("new-pool", "keep-prof"))
	added := f.file(t, "added.yml", importPools("added-pool", "keep-prof"))

	root := NewRootCommand()
	root.SetOut(&strings.Builder{})
	root.SetErr(&strings.Builder{})
	root.SetIn(&changingReader{
		answer: strings.NewReader("y\n"),
		change: func() {
			if _, err := runImport(t, "", "import", "--config", added, "--mode", "merge", "--yes"); err != nil {
				t.Errorf("adding a pool: %v", err)
			}
		},
	})
	root.SetArgs([]string{"import", "--config", path})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "changed while waiting") {
		t.Errorf("error = %v, want a refusal", err)
	}
	f.assertContents(t, []string{"added-pool", "keep-pool"}, []string{"keep-prof"})
}

// TestImportWarnsOnStderrWithYes checks that an unprompted overwrite still says
// what it deletes, without touching stdout.
func TestImportWarnsOnStderrWithYes(t *testing.T) {
	for _, mode := range []string{"overwrite", "merge"} {
		t.Run(mode, func(t *testing.T) {
			f := newImportFixture(t)
			path := f.file(t, "seed.yml", importProfiles("new-prof")+importPools("new-pool", "new-prof"))
			root := NewRootCommand()
			stdout, stderr := &strings.Builder{}, &strings.Builder{}
			root.SetOut(stdout)
			root.SetErr(stderr)
			root.SetArgs([]string{"import", "--config", path, "--mode", mode, "--yes"})
			if err := root.Execute(); err != nil {
				t.Fatalf("import: %v", err)
			}
			if got := strings.Contains(stderr.String(), "keep-pool"); got != (mode == "overwrite") {
				t.Errorf("stderr names the deleted pool = %v in %s mode: %q", got, mode, stderr)
			}
			want := "Successfully imported configuration from " + path + " (mode: " + mode + ")\n"
			if stdout.String() != want {
				t.Errorf("stdout = %q, want %q", stdout, want)
			}
		})
	}
}

// TestExportImportKeepsTheDatabase runs both commands: rows, ids and
// credentials are the same afterwards.
func TestExportImportKeepsTheDatabase(t *testing.T) {
	for _, mode := range []string{"overwrite", "merge"} {
		t.Run(mode, func(t *testing.T) {
			f := newImportFixture(t)
			snapshot := func() (db.RunnerPool, db.AuthProfile, []db.PoolTarget) {
				database, err := db.Open(db.Options{Path: f.dbPath})
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				defer func() { _ = database.Close() }()
				ctx := context.Background()
				pool, err := database.GetRunnerPoolByName(ctx, "keep-pool")
				if err != nil {
					t.Fatalf("GetRunnerPoolByName: %v", err)
				}
				profile, err := database.GetAuthProfileByName(ctx, "keep-prof")
				if err != nil {
					t.Fatalf("GetAuthProfileByName: %v", err)
				}
				targets, err := database.ListPoolTargetsByPoolId(ctx, pool.ID)
				if err != nil {
					t.Fatalf("ListPoolTargetsByPoolId: %v", err)
				}
				return pool, profile, targets
			}
			pool, profile, targets := snapshot()

			path := filepath.Join(f.dir, "export.yml")
			if _, err := runImport(t, "", "export", "--output", path); err != nil {
				t.Fatalf("export: %v", err)
			}
			out, err := runImport(t, "y\n", "import", "--config", path, "--mode", mode)
			if err != nil {
				t.Fatalf("import: %v", err)
			}
			if strings.Contains(out, "without a credential") {
				t.Errorf("a credential is reported missing: %q", out)
			}

			poolAfter, profileAfter, targetsAfter := snapshot()
			if poolAfter != pool || profileAfter != profile || !slices.Equal(targetsAfter, targets) {
				t.Errorf("changed:\n%+v\n%+v\n%+v\nbefore:\n%+v\n%+v\n%+v",
					poolAfter, profileAfter, targetsAfter, pool, profile, targets)
			}
		})
	}
}

// TestImportConfigBeforeSubcommand checks that a --config before the
// subcommand names the file to import, and that a settings file given that way
// is refused for its keys.
func TestImportConfigBeforeSubcommand(t *testing.T) {
	t.Run("seed file", func(t *testing.T) {
		f := newImportFixture(t)
		path := f.file(t, "seed.yml", importProfiles("new-prof")+importPools("new-pool", "new-prof"))
		if _, err := runImport(t, "", "--config", path, "import", "--yes"); err != nil {
			t.Fatalf("import: %v", err)
		}
		f.assertContents(t, []string{"new-pool"}, []string{"new-prof"})
	})
	t.Run("settings file in merge mode", func(t *testing.T) {
		f := newImportFixture(t)
		path := f.file(t, "settings.yml", "log-level: info\n")
		_, err := runImport(t, "", "--config", path, "import", "--mode", "merge", "--yes")
		if err == nil || !strings.Contains(err.Error(), `unknown key "log-level"`) {
			t.Errorf("error = %v, want the unknown key", err)
		}
		f.assertContents(t, []string{"keep-pool"}, []string{"keep-prof"})
	})
}

// Ctrl-C or SIGTERM during the preview ends it, not the process.
func TestImportInterruptedDuringPreview(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			f := newImportFixture(t)
			seed := f.file(t, "next.yml", importProfiles("next-prof")+importPools("next-pool", "next-prof"))
			t.Cleanup(func() { previewImport = planImport })
			previewImport = func(ctx context.Context, options db.Options, cfg *db.SeedConfig, mode db.ImportMode) (db.ImportReport, db.Pending, error) {
				// Unhandled, the signal would end the test run.
				if err := syscall.Kill(os.Getpid(), sig); err != nil {
					t.Fatalf("Kill: %v", err)
				}
				select {
				case <-ctx.Done():
				case <-time.After(10 * time.Second):
					t.Error("the signal did not end the preview")
				}
				return planImport(ctx, options, cfg, mode)
			}

			out, err := runImport(t, "y\n", "import", "--config", seed)
			if err == nil || err.Error() != "import interrupted: nothing was changed" {
				t.Fatalf("error = %v\n%s", err, out)
			}
			f.assertContents(t, []string{"keep-pool"}, []string{"keep-prof"})
		})
	}
}

// An import removes what a killed preview left, also with --yes, which has none.
func TestImportRemovesPreviewLeftovers(t *testing.T) {
	f := newImportFixture(t)
	leftover := filepath.Join(f.dir, ".runnero-preview-killed")
	other := filepath.Join(f.dir, ".preview-of-something-else")
	for _, dir := range []string{leftover, other} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	seed := f.file(t, "next.yml", importProfiles("next-prof")+importPools("next-pool", "next-prof"))
	if out, err := runImport(t, "", "import", "--config", seed, "--yes"); err != nil {
		t.Fatalf("import: %v\n%s", err, out)
	}
	if _, err := os.Stat(leftover); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the leftover is still there: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("another directory was removed: %v", err)
	}
}
