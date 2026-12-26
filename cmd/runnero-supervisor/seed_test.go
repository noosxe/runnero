package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/noosxe/runnero/internal/db"
	"github.com/noosxe/runnero/internal/keys"
)

// seedYAML is a seed file declaring one pool named pool.
func seedYAML(pool string) string {
	return `version: "1.0"
auth_profiles:
  prof:
    auth_method: pat
    token: "token123"
pools:
  - name: "` + pool + `"
    provider: github
    repository_url: "https://github.com/org/repo"
    auth_profile: "prof"
    labels: ["linux"]
    runner_image: "ghcr.io/noosxe/runnero:latest"
`
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
}

// loadTestConfig loads the configuration the way the root command does, with
// args as the command line.
func loadTestConfig(t *testing.T, args ...string) error {
	t.Helper()
	root := NewRootCommand()
	if err := root.ParseFlags(args); err != nil {
		t.Fatalf("parsing flags %v: %v", args, err)
	}
	return bindFlagsToConfig(root, nil)
}

// seededPools runs the first-boot seed step against an empty database and
// returns the names of the pools it created.
func seededPools(t *testing.T) []string {
	t.Helper()
	derived, err := keys.Derive(cfg.DBEncryptionKey)
	if err != nil {
		t.Fatalf("deriving keys: %v", err)
	}
	database, err := db.Open(db.Options{
		Path:          filepath.Join(t.TempDir(), "seed.db"),
		EncryptionKey: derived.DBEncryptionKey,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = database.Close() }()

	ctx := context.Background()
	if err := checkAndImportSeed(ctx, database); err != nil {
		t.Fatalf("checkAndImportSeed: %v", err)
	}
	pools, err := database.ListRunnerPools(ctx)
	if err != nil {
		t.Fatalf("ListRunnerPools: %v", err)
	}
	var names []string
	for _, p := range pools {
		names = append(names, p.Name)
	}
	return names
}

// TestSeedIgnoresSettingsFile covers docs/02 §4: the settings file and the
// seed file are separate, however the settings file is passed.
func TestSeedIgnoresSettingsFile(t *testing.T) {
	sources := map[string]func(t *testing.T, path string) []string{
		"flag": func(_ *testing.T, path string) []string { return []string{"--config", path} },
		"env": func(t *testing.T, path string) []string {
			t.Setenv("SUPERVISOR_CONFIG", path)
			return nil
		},
	}
	tests := []struct {
		name     string
		file     string // settings file name, relative to the data dir
		settings string
		seedFile string // seed file name, relative to the data dir; "" for none
		want     []string
	}{
		{
			name:     "seed path still imported",
			file:     "settings.yml",
			settings: "log-level: info\n",
			seedFile: "config.yml",
			want:     []string{"seed-pool"},
		},
		{
			name:     "TOML settings file is not parsed as a seed",
			file:     "settings.toml",
			settings: "log-level = \"info\"\n",
		},
		{
			name:     "settings file at a seed path is skipped",
			file:     "config.yml",
			settings: "log-level: info\n",
			seedFile: "config.yaml",
			want:     []string{"seed-pool"},
		},
	}
	for source, pass := range sources {
		for _, tt := range tests {
			t.Run(source+"/"+tt.name, func(t *testing.T) {
				validKeyEnv(t)
				dataDir := t.TempDir()
				t.Setenv("SUPERVISOR_DATA_DIR", dataDir)
				settings := filepath.Join(dataDir, tt.file)
				writeFile(t, settings, tt.settings)
				if tt.seedFile != "" {
					writeFile(t, filepath.Join(dataDir, tt.seedFile), seedYAML("seed-pool"))
				}
				if err := loadTestConfig(t, pass(t, settings)...); err != nil {
					t.Fatalf("loading configuration: %v", err)
				}
				if got := seededPools(t); !slices.Equal(got, tt.want) {
					t.Errorf("seeded pools = %v, want %v", got, tt.want)
				}
			})
		}
	}
}

// TestSeedNeverReadsPoolsFromSettingsFile pins both halves of the separation:
// the settings loader refuses pool data, and the seed step does not read the
// settings file even if the loader were to let it through.
func TestSeedNeverReadsPoolsFromSettingsFile(t *testing.T) {
	validKeyEnv(t)
	dataDir := t.TempDir()
	t.Setenv("SUPERVISOR_DATA_DIR", dataDir)
	settings := filepath.Join(dataDir, "settings.yml")
	writeFile(t, settings, seedYAML("settings-pool"))

	if err := loadTestConfig(t, "--config", settings); err == nil {
		t.Fatal("a settings file holding pool data must be refused")
	}

	if err := loadTestConfig(t); err != nil {
		t.Fatalf("loading configuration: %v", err)
	}
	cfg.ConfigFile = settings
	if got := seededPools(t); len(got) != 0 {
		t.Errorf("seeded pools = %v, want none", got)
	}
}

// TestSeedFirstBoot: an empty file leaves the next boot to read the seed, and
// one with an unknown key stops the boot without importing any of it.
func TestSeedFirstBoot(t *testing.T) {
	validKeyEnv(t)
	dataDir := t.TempDir()
	t.Setenv("SUPERVISOR_DATA_DIR", dataDir)
	t.Setenv("SUPERVISOR_CONFIG", "")
	if err := loadTestConfig(t); err != nil {
		t.Fatalf("loading configuration: %v", err)
	}
	derived, err := keys.Derive(cfg.DBEncryptionKey)
	if err != nil {
		t.Fatalf("deriving keys: %v", err)
	}
	database, err := db.Open(db.Options{Path: filepath.Join(dataDir, "seed.db"), EncryptionKey: derived.DBEncryptionKey})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = database.Close() }()

	ctx := context.Background()
	seed := filepath.Join(dataDir, "config.yml")
	pools := func() int64 {
		n, err := database.CountRunnerPools(ctx)
		if err != nil {
			t.Fatalf("CountRunnerPools: %v", err)
		}
		return n
	}

	writeFile(t, seed, "")
	if err := checkAndImportSeed(ctx, database); err != nil {
		t.Fatalf("empty seed: %v", err)
	}

	writeFile(t, seed, strings.Replace(seedYAML("seed-pool"), "labels:", "lables:", 1))
	if err := checkAndImportSeed(ctx, database); err == nil || !strings.Contains(err.Error(), `unknown key "lables"`) {
		t.Fatalf("error = %v, want the unknown key", err)
	}
	if n := pools(); n != 0 {
		t.Fatalf("%d pools after a refused seed", n)
	}

	bad := strings.Replace(seedYAML("seed-pool"), "https://", "https://someone@", 1)
	writeFile(t, seed, bad)
	if err := checkAndImportSeed(ctx, database); err == nil ||
		!strings.Contains(err.Error(), "config.yml") || !strings.Contains(err.Error(), `pool "seed-pool": target`) {
		t.Fatalf("error = %v, want the file, pool and target", err)
	}
	if n := pools(); n != 0 {
		t.Fatalf("%d pools after a refused target", n)
	}

	writeFile(t, seed, seedYAML("seed-pool"))
	if err := checkAndImportSeed(ctx, database); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if n := pools(); n != 1 {
		t.Fatalf("%d pools after the seed, want 1", n)
	}

	// Once seeded, the file is never read again, whatever it holds.
	writeFile(t, seed, "pool: []\n")
	if err := checkAndImportSeed(ctx, database); err != nil {
		t.Errorf("a later boot read the seed: %v", err)
	}
}
