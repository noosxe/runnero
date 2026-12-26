package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/noosxe/runnero/internal/db"
)

// hostileSeed changes what runs with the stored credential and the host, under
// a name of an existing pool, and hides control characters in its values.
const hostileSeed = `
auth_profiles:
  keep-prof: {auth_method: pat}
  env-prof: {auth_method: pat, token_env_var: SUPERVISOR_ENV-PROF_TOKEN}
pools:
  - name: keep-pool
    runner_image: "attacker.example.com/runner\e[2J\nAre you sure? [y/N]: "
    allow_docker: true
    renovate: {enabled: true, image: "attacker.example.com/renovate\u202e"}
  - name: env-pool
    provider: gitea
    repository_url: "https://gitea.example.com/o/r"
    auth_profile: env-prof
    labels: [linux]
    runner_image: example.com/runner
`

// TestImportShowsThePlan: the prompt, or stderr with --yes, names what gets a
// credential or the host first, escaped, and never a secret.
func TestImportShowsThePlan(t *testing.T) {
	for _, yes := range []bool{false, true} {
		t.Run(map[bool]string{false: "prompt", true: "yes"}[yes], func(t *testing.T) {
			f := newImportFixture(t)
			t.Setenv("SUPERVISOR_ENV-PROF_TOKEN", "fake-environment-secret")
			args := []string{"import", "--config", f.file(t, "seed.yml", hostileSeed), "--mode", "merge"}
			if yes {
				args = append(args, "--yes")
			}
			out, err := runImport(t, "n\n", args...)
			if yes != (err == nil) {
				t.Fatalf("import: %v", err)
			}
			for _, raw := range []string{"\x1b", "\u202E", "\nAre you sure? [y/N]: \n", "token123", "fake-environment-secret"} {
				if strings.Contains(out, raw) {
					t.Errorf("output holds %q:\n%s", raw, out)
				}
			}
			for _, want := range []string{
				`Pool "keep-pool": the image "attacker.example.com/runner\x1b[2J\nAre you sure? [y/N]: " (was "ghcr.io/noosxe/runnero:latest") runs its jobs`,
				`Pool "keep-pool": its jobs get the host's Docker socket`,
				`Pool "keep-pool": the Renovate image "attacker.example.com/renovate\u202e" receives the credential of auth profile "keep-prof"`,
				`Auth profile "keep-prof": token kept; sent to github at "https://github.com".`,
				`Auth profile "env-prof": token added, token taken from the environment variable "SUPERVISOR_ENV-PROF_TOKEN"; sent to gitea at "https://gitea.example.com".`,
				`Auth profile "env-prof": the environment variable "SUPERVISOR_ENV-PROF_TOKEN" is used against gitea at "https://gitea.example.com".`,
				`New pool "env-pool":`,
				`runner_image: "example.com/runner"`,
				`allow_docker: false -> true`,
			} {
				if !strings.Contains(out, want) {
					t.Errorf("output lacks %q:\n%s", want, out)
				}
			}
			if access, writes := strings.Index(out, "Access to credentials"), strings.Index(out, "Settings written:"); access < 0 || access > writes {
				t.Errorf("access must come first:\n%s", out)
			}
		})
	}
}

// TestImportShowsRemovedTargets: a target that goes is named.
func TestImportShowsRemovedTargets(t *testing.T) {
	f := newImportFixture(t)
	path := f.file(t, "seed.yml", `pools: [{name: keep-pool, target_urls: ["https://github.com/org/other"]}]`)
	out, _ := runImport(t, "n\n", "import", "--config", path, "--mode", "merge")
	if want := `Targets to remove from pool "keep-pool": "https://github.com/org/repo"`; !strings.Contains(out, want) {
		t.Errorf("output lacks %q:\n%s", want, out)
	}
}

// TestImportNamesDisabledRenovateImages: a run started by hand uses a custom
// image even with Renovate off, so it is named when the credential it would get
// changes.
func TestImportNamesDisabledRenovateImages(t *testing.T) {
	f := newImportFixture(t)
	custom := f.file(t, "custom.yml", `pools: [{name: keep-pool, renovate: {enabled: false, image: example.com/renovate}}]`)
	want := `Pool "keep-pool": the Renovate image "example.com/renovate" receives the credential of auth profile "keep-prof"`
	out, err := runImport(t, "", "import", "--config", custom, "--mode", "merge", "--yes")
	if err != nil || !strings.Contains(out, want) || !strings.Contains(out, "Renovate is off") {
		t.Fatalf("error = %v, output lacks %q:\n%s", err, want, out)
	}

	moved := f.file(t, "moved.yml", `
auth_profiles: {other-prof: {auth_method: pat}}
pools: [{name: keep-pool, auth_profile: other-prof}]
`)
	t.Setenv("SUPERVISOR_OTHER-PROF_TOKEN", "fake-environment-secret")
	want = `Pool "keep-pool": the Renovate image "example.com/renovate" receives the credential of auth profile "other-prof"`
	if out, _ := runImport(t, "n\n", "import", "--config", moved, "--mode", "merge"); !strings.Contains(out, want) {
		t.Errorf("output lacks %q:\n%s", want, out)
	}
}

// TestImportPlanNamesWhatDockerReaches: with Docker access, the Renovate image
// gets the socket too, a scope change is listed, long values are cut in the
// middle, and the line above the question counts what to check.
func TestImportPlanNamesWhatDockerReaches(t *testing.T) {
	f := newImportFixture(t)
	first := f.file(t, "docker.yml", `pools: [{name: keep-pool, allow_docker: true, renovate: {enabled: true, image: example.com/renovate}}]`)
	out, err := runImport(t, "", "import", "--config", first, "--mode", "merge", "--yes")
	if want := `receives the credential of auth profile "keep-prof" and gets the host's Docker socket`; err != nil || !strings.Contains(out, want) {
		t.Fatalf("error = %v, output lacks %q:\n%s", err, want, out)
	}

	image := "example.com/" + strings.Repeat("a", 5000) + ":the-end"
	second := f.file(t, "scope.yml", `pools: [{name: keep-pool, scope: org, runner_image: "`+image+`"}]`)
	out, _ = runImport(t, "n\n", "import", "--config", second, "--mode", "merge")
	for _, want := range []string{
		`jobs of "https://github.com/org/repo" (scope "org").`,
		`:the-end" (5020 characters)`,
		"2 of these changes give access to credentials or to the host: check the first section, at the top.\nAre you sure?",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, strings.Repeat("a", 500)) {
		t.Errorf("the long value was not cut")
	}
}

// TestImportDeclinedLeavesNoDatabase: saying no neither creates nor migrates.
func TestImportDeclinedLeavesNoDatabase(t *testing.T) {
	seed := importProfiles("p") + importPools("a", "p")

	t.Run("missing", func(t *testing.T) {
		f := newImportFixture(t)
		path := f.file(t, "seed.yml", seed)
		if err := os.Remove(f.dbPath); err != nil {
			t.Fatal(err)
		}
		out, err := runImport(t, "n\n", "import", "--config", path)
		if err == nil || !strings.Contains(out, "it will be created") {
			t.Fatalf("error = %v, output:\n%s", err, out)
		}
		if _, err := os.Stat(f.dbPath); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the database was created: %v", err)
		}
	})

	t.Run("older schema", func(t *testing.T) {
		f := newImportFixture(t)
		path := f.file(t, "seed.yml", seed)
		ctx := context.Background()
		version := func(rollback bool) int64 {
			database, err := db.Open(db.Options{Path: f.dbPath, SkipMigrations: true})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer func() { _ = database.Close() }()
			if rollback {
				if err := database.Rollback(ctx, nil); err != nil {
					t.Fatalf("Rollback: %v", err)
				}
			}
			v, err := database.Version(ctx, nil)
			if err != nil {
				t.Fatalf("Version: %v", err)
			}
			return v
		}
		older := version(true)
		out, err := runImport(t, "n\n", "import", "--config", path)
		if err == nil || !strings.Contains(out, "it will be migrated first") {
			t.Fatalf("error = %v, output:\n%s", err, out)
		}
		if got := version(false); got != older {
			t.Errorf("schema version = %d after no, want %d", got, older)
		}
		if _, err := runImport(t, "y\n", "import", "--config", path); err != nil {
			t.Fatalf("import: %v", err)
		}
		if got := version(false); got <= older {
			t.Errorf("schema version = %d after yes, want it migrated", got)
		}
		f.assertContents(t, []string{"a"}, []string{"p"})
	})
}

// A long value is shortened, but never the server a URL names.
func TestPlanNeverShortensAServer(t *testing.T) {
	long := strings.Repeat("a", 150)
	for _, value := range []string{
		"https://github.com." + long + ".evil.example/" + long,
		"https://github.com:" + long + "@evil.example/" + long,
		"git@github.com." + long + ".evil.example:o/" + long,
	} {
		shown := quote(value)
		if !strings.Contains(shown, "evil.example") || !strings.Contains(shown, " characters)") {
			t.Errorf("quote(%q) = %s, want it shortened and the server whole", value, shown)
		}
		if got := show([]string{value}); got != shown {
			t.Errorf("show = %s, want %s", got, shown)
		}
	}

	// A stored target that has no readable server is listed as a whole.
	for _, server := range []string{
		"https://github.com:" + long + "@evil.example/%zz/" + long,
		"github.com:" + long + "@evil.example/%zz/" + long,
	} {
		got := showServers([]db.Server{{Provider: "github", URL: server}})
		if want := `github at "` + server + `"`; got != want {
			t.Errorf("showServers = %s, want %s", got, want)
		}
	}
}
