package provider_test

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"

	"github.com/noosxe/runnero/internal/db"
	"github.com/noosxe/runnero/internal/provider"
)

func openSeedDB(t *testing.T) *db.DB {
	t.Helper()
	database, err := db.Open(db.Options{
		Path:          filepath.Join(t.TempDir(), "seed.db"),
		EncryptionKey: bytes.Repeat([]byte{0x42}, 32),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database
}

func storedLabels(t *testing.T, database *db.DB) string {
	t.Helper()
	pool, err := database.GetRunnerPoolByName(context.Background(), "p")
	if err != nil {
		t.Fatalf("reading pool: %v", err)
	}
	return pool.Labels
}

// TestExportedLabelsStillMatchJobs: a pool keeps matching its jobs through an
// export and import, whichever form its labels are stored in.
func TestExportedLabelsStillMatchJobs(t *testing.T) {
	ctx := context.Background()
	wanted := []string{"self-hosted", "linux", "arm64"}
	for name, stored := range map[string]string{
		"web UI":            "self-hosted,linux,arm64",
		"older import":      `["self-hosted","linux","arm64"]`,
		"corrupted by rc.2": `["self-hosted,linux,arm64"]`,
	} {
		t.Run(name, func(t *testing.T) {
			source := openSeedDB(t)
			profile, err := source.CreateAuthProfile(ctx, db.CreateAuthProfileParams{Name: "a", AuthMethod: "pat"})
			if err != nil {
				t.Fatalf("CreateAuthProfile: %v", err)
			}
			pool, err := source.CreateRunnerPool(ctx, db.CreateRunnerPoolParams{
				Name: "p", Provider: "github", Scope: "repo", AuthProfileID: profile.ID,
				Labels: stored, RunnerImage: "example.com/runner",
			})
			if err != nil {
				t.Fatalf("CreateRunnerPool: %v", err)
			}
			if _, err := source.AddPoolTarget(ctx, db.AddPoolTargetParams{PoolID: pool.ID, TargetUrl: "https://github.com/o/r"}); err != nil {
				t.Fatalf("AddPoolTarget: %v", err)
			}
			if !provider.LabelsMatch(stored, wanted) {
				t.Errorf("stored labels %q do not match their job", stored)
			}

			exported, err := source.ExportSanitizedConfig(ctx)
			if err != nil {
				t.Fatalf("ExportSanitizedConfig: %v", err)
			}
			data, err := exported.ToYAML()
			if err != nil {
				t.Fatalf("ToYAML: %v", err)
			}
			cfg, err := db.ParseSeedConfig(data)
			if err != nil {
				t.Fatalf("ParseSeedConfig: %v\n%s", err, data)
			}

			// Importing back rewrites nothing.
			report, err := source.ImportSeedConfig(ctx, cfg, db.ImportModeOverwrite, nil)
			if err != nil {
				t.Fatalf("import into the same database: %v", err)
			}
			if got := storedLabels(t, source); got != stored || !report.Plan.Empty() {
				t.Errorf("labels = %q, plan = %+v; want %q left as it was", got, report.Plan, stored)
			}

			target := openSeedDB(t)
			if _, err := target.ImportSeedConfig(ctx, cfg, db.ImportModeOverwrite, nil); err != nil {
				t.Fatalf("import into an empty database: %v", err)
			}
			got := storedLabels(t, target)
			if got != "self-hosted,linux,arm64" {
				t.Errorf("labels in a new database = %q, want the form the web UI writes", got)
			}
			if !provider.LabelsMatch(got, wanted) {
				t.Errorf("imported labels %q do not match their job", got)
			}
		})
	}
}
