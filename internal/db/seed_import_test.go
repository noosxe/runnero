package db

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
)

func parseSeed(t *testing.T, content string) *SeedConfig {
	t.Helper()
	cfg, err := ParseSeedConfig([]byte(content))
	if err != nil {
		t.Fatalf("ParseSeedConfig: %v\n%s", err, content)
	}
	return cfg
}

// TestImportKeepsLeftOutSettings: what a file does not say is not changed.
func TestImportKeepsLeftOutSettings(t *testing.T) {
	for _, mode := range []ImportMode{ImportModeOverwrite, ImportModeMerge} {
		t.Run(string(mode), func(t *testing.T) {
			database := newSeedTestDB(t, roundTripFixture)
			before := everything(t, database)
			importSeed(t, database, parseSeed(t, `
auth_profiles: {app: {}, forge: {}, idle: {}}
pools:
  - name: full
    renovate: {}
  - name: zeros
  - name: legacy
`), mode)
			assertSame(t, "database", everything(t, database), before)
		})
	}
}

// TestImportStoresZeros: a 0, false or "" in the file is stored as written.
func TestImportStoresZeros(t *testing.T) {
	database := newSeedTestDB(t, roundTripFixture)
	importSeed(t, database, parseSeed(t, `
global: {total_allowed_runners: 0}
pools:
  - name: full
    min_idle_runners: 0
    max_concurrency: 0
    max_runner_lifetime_seconds: 0
    allow_docker: false
    cpu_limit: ""
    memory_limit: ""
    memory_swap_limit: ""
    pids_limit: 0
    poll_fallback: false
    poll_interval_seconds: 0
    renovate: {enabled: false, cron_schedule: ""}
`), ImportModeMerge)
	assertSame(t, "pool", rows(t, database, `SELECT min_idle_runners, max_concurrency, max_runner_lifetime_seconds,
  allow_docker, cpu_limit, memory_limit, memory_swap_limit, pids_limit, poll_fallback, poll_interval_seconds
  FROM runner_pools WHERE name = 'full'`), []string{
		"min_idle_runners=0 max_concurrency=0 max_runner_lifetime_seconds=0 allow_docker=0 " +
			"cpu_limit=<nil> memory_limit=<nil> memory_swap_limit=<nil> pids_limit=0 poll_fallback=0 poll_interval_seconds=0",
	})
	assertSame(t, "renovate", rows(t, database, "SELECT enabled, cron_schedule, image FROM renovate_configs WHERE pool_id = 21"),
		[]string{"enabled=0 cron_schedule=<nil> image=example.com/renovate:1"})
	assertSame(t, "setting", rows(t, database, "SELECT value FROM app_settings WHERE key = 'total_allowed_runners'"),
		[]string{"value=0"})
}

// TestImportReportsChangedPools: the import says which pools now start their
// runners differently, as the supervisor replaces their idle ones.
func TestImportReportsChangedPools(t *testing.T) {
	database := newSeedTestDB(t, roundTripFixture)
	report := importSeed(t, database, parseSeed(t, `
pools:
  - {name: full, max_concurrency: 4, poll_fallback: false}
  - {name: zeros, labels: [other]}
  - {name: legacy, target_urls: ["https://github.com/example-org/moved"]}
  - {name: added, provider: github, repository_url: "https://github.com/o/r", auth_profile: app, labels: [l], runner_image: i}
`), ImportModeOverwrite)
	if want := []string{"legacy", "zeros"}; !slices.Equal(report.ChangedPools, want) {
		t.Errorf("ChangedPools = %v, want %v", report.ChangedPools, want)
	}
}

func TestImportNewPoolDefaults(t *testing.T) {
	database := newSeedTestDB(t)
	importSeed(t, database, parseSeed(t, `
auth_profiles: {p: {auth_method: pat}}
pools:
  - {name: a, provider: github, repository_url: "https://github.com/o/r", auth_profile: p, labels: [l], runner_image: i, memory_limit: 2g}
`), ImportModeOverwrite)
	assertSame(t, "pool", rows(t, database, `SELECT scope, min_idle_runners, max_concurrency, max_runner_lifetime_seconds,
  allow_docker, cpu_limit, memory_swap_limit, pids_limit, poll_fallback, poll_interval_seconds FROM runner_pools`), []string{
		"scope=repo min_idle_runners=1 max_concurrency=5 max_runner_lifetime_seconds=7200 allow_docker=0 " +
			"cpu_limit=<nil> memory_swap_limit=2g pids_limit=4096 poll_fallback=0 poll_interval_seconds=30",
	})
}

func TestImportRejects(t *testing.T) {
	const newPool = `{name: added, provider: github, repository_url: "https://github.com/o/r", auth_profile: app, labels: [l], runner_image: i}`
	tests := []struct {
		name, content, want string
	}{
		{"unknown profile", "pools: [{name: full, auth_profile: nobody}]", `unknown auth_profile "nobody"`},
		{"new pool without labels", `pools: [{name: added, provider: github, repository_url: "https://github.com/o/r", auth_profile: app, runner_image: i}]`, "is new and has no labels"},
		{"new pool without a target", "pools: [{name: added, provider: github, auth_profile: app, labels: [l], runner_image: i}]", "is new and has no target_urls"},
		{"new profile without a method", "auth_profiles: {added: {}}", "is new and has no auth_method"},
		{"new app profile without an id", "auth_profiles: {added: {auth_method: github_app}}", "requires non-zero app_id"},
		{"method changed to app without an id", "auth_profiles: {forge: {auth_method: github_app}}", "requires non-zero app_id"},
		{"negative count", "pools: [{name: full, max_concurrency: -1}]", "max_concurrency must not be negative"},
		{"poll interval", "pools: [{name: full, poll_interval_seconds: 5}]", "poll_interval_seconds must be"},
		{"empty image", `pools: [{name: full, runner_image: ""}]`, "runner_image must not be empty"},
		{"swap below memory", "pools: [{name: full, memory_limit: 8g}]", "is lower than memory_limit"},
		{"swap without memory", `pools: [{name: full, memory_limit: ""}]`, "requires memory_limit"},
		// The first pool is fine: nothing of it may stay.
		{"later pool fails", "global: {job_retention_days: 3}\nauth_profiles: {added: {auth_method: pat, token: fake}}\npools: [" + newPool + ", {name: full, max_concurrency: -1}]", "must not be negative"},
	}
	for _, tt := range tests {
		for _, mode := range []ImportMode{ImportModeOverwrite, ImportModeMerge} {
			t.Run(tt.name+"/"+string(mode), func(t *testing.T) {
				database := newSeedTestDB(t, roundTripFixture)
				before := everything(t, database)
				_, err := database.ImportSeedConfig(context.Background(), parseSeed(t, tt.content), mode, nil)
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Errorf("error = %v, want one containing %q", err, tt.want)
				}
				assertSame(t, "database", everything(t, database), before)
			})
		}
	}
}

// TestImportSections covers overwrite with a section missing or empty.
func TestImportSections(t *testing.T) {
	const allProfiles = "auth_profiles: {app: {}, forge: {}, idle: {}}\n"
	tests := []struct {
		name, content           string
		wantPools, wantProfiles []string
		wantErr                 string
	}{
		{
			name:         "pools only",
			content:      "pools: [{name: full}]",
			wantPools:    []string{"full"},
			wantProfiles: []string{"app", "forge", "idle"},
		},
		{
			name:         "profiles only",
			content:      "auth_profiles: {app: {}, forge: {}}",
			wantPools:    []string{"full", "legacy", "zeros"},
			wantProfiles: []string{"app", "forge"},
		},
		{
			name:    "profiles only, dropping one a pool uses",
			content: "auth_profiles: {app: {}}",
			wantErr: `auth_profile "forge" is not in the file, so overwrite would delete it, but pools still use it: "full"`,
		},
		{
			name:         "empty pool list",
			content:      allProfiles + "pools: []",
			wantProfiles: []string{"app", "forge", "idle"},
		},
		{
			name:      "empty profile map",
			content:   "auth_profiles: {}\npools: [{name: full}]",
			wantErr:   `auth_profile "forge" is not in the file`,
			wantPools: nil,
		},
		{
			name:         "section without a value",
			content:      allProfiles + "pools:",
			wantPools:    []string{"full", "legacy", "zeros"},
			wantProfiles: []string{"app", "forge", "idle"},
		},
		{
			name:         "a pool moves off a deleted profile",
			content:      "auth_profiles: {forge: {}}\npools: [{name: full}, {name: zeros, auth_profile: forge}]",
			wantPools:    []string{"full", "zeros"},
			wantProfiles: []string{"forge"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			database := newSeedTestDB(t, roundTripFixture)
			before := everything(t, database)
			report, err := database.ImportSeedConfig(context.Background(), parseSeed(t, tt.content), ImportModeOverwrite, nil)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("error = %v, want one containing %q", err, tt.wantErr)
				}
				assertSame(t, "database", everything(t, database), before)
				return
			}
			if err != nil {
				t.Fatalf("ImportSeedConfig: %v", err)
			}
			names := func(query string) []string {
				var out []string
				for _, row := range rows(t, database, query) {
					out = append(out, strings.TrimPrefix(row, "name="))
				}
				return out
			}
			pools, profiles := names("SELECT name FROM runner_pools ORDER BY name"), names("SELECT name FROM auth_profiles ORDER BY name")
			if !slices.Equal(pools, tt.wantPools) || !slices.Equal(profiles, tt.wantProfiles) {
				t.Errorf("pools %v and profiles %v, want %v and %v", pools, profiles, tt.wantPools, tt.wantProfiles)
			}
			// What is reported deleted is what went, each pool with a tombstone.
			var gone []string
			for _, name := range []string{"full", "legacy", "zeros"} {
				if !slices.Contains(tt.wantPools, name) {
					gone = append(gone, name)
				}
			}
			if !slices.Equal(report.DeletedPools, gone) {
				t.Errorf("DeletedPools = %v, want %v", report.DeletedPools, gone)
			}
			if tombstones := names("SELECT pool_name AS name FROM pool_tombstones ORDER BY 1"); !slices.Equal(tombstones, gone) {
				t.Errorf("tombstones = %v, want %v", tombstones, gone)
			}
		})
	}
}

func TestImportTargets(t *testing.T) {
	const a, b, c = "https://github.com/example-org/one", "https://github.com/example-org/two", "https://github.com/example-org/new"
	tests := []struct {
		name, line   string
		want, keeper []string
	}{
		{"whole set", "target_urls: [" + b + ", " + c + ", " + c + "]", []string{c, b}, nil},
		{"first target of an older file", "repository_url: " + a, []string{a, b}, []string{b}},
		{"changed in an older file", "repository_url: " + c, []string{c, a, b}, []string{a, b}},
		{"empty in an older file", `repository_url: ""`, []string{a, b}, nil},
	}
	for _, tt := range tests {
		for _, mode := range []ImportMode{ImportModeOverwrite, ImportModeMerge} {
			t.Run(tt.name+"/"+string(mode), func(t *testing.T) {
				database := newSeedTestDB(t, roundTripFixture)
				ids := rows(t, database, "SELECT id FROM pool_targets WHERE pool_id = 22 AND target_url = '"+b+"'")
				cfg := parseSeed(t, "pools:\n  - name: zeros\n    "+tt.line+"\n  - name: full\n  - name: legacy\n")
				report := importSeed(t, database, cfg, mode)
				var got []string
				for _, row := range rows(t, database, "SELECT target_url FROM pool_targets WHERE pool_id = 22 ORDER BY target_url") {
					got = append(got, strings.TrimPrefix(row, "target_url="))
				}
				if !slices.Equal(got, tt.want) {
					t.Errorf("targets = %v, want %v", got, tt.want)
				}
				if !slices.Equal(report.KeptTargets["zeros"], tt.keeper) {
					t.Errorf("KeptTargets = %v, want %v", report.KeptTargets["zeros"], tt.keeper)
				}
				assertSame(t, "id of a target that stays", rows(t, database, "SELECT id FROM pool_targets WHERE pool_id = 22 AND target_url = '"+b+"'"), ids)
			})
		}
	}
}

// TestImportCredentials: a stored credential stays only while its profile
// reaches nothing it did not reach before (docs/02 §4).
func TestImportCredentials(t *testing.T) {
	const initial = `
auth_profiles:
  gh: {auth_method: pat, token: fake-gh}
  gt: {auth_method: gitea_token, token: fake-gt}
  app: {auth_method: github_app, app_id: 1, private_key: fake-key}
  spare: {auth_method: pat, token: fake-spare}
  spare-gt: {auth_method: gitea_token, token: fake-spare-gt}
pools:
  - {name: hub, provider: github, repository_url: "https://github.com/o/r", auth_profile: gh, labels: [l], runner_image: i}
  - {name: tea, provider: gitea, repository_url: "https://gitea.example.com/o/r", auth_profile: gt, labels: [l], runner_image: i}
`
	const added = `labels: [l], runner_image: i}`
	tests := []struct {
		name, content, profile string
		// wantToken is the stored token afterwards, "" for none.
		wantToken                                  string
		wantDropped, wantRedirected, wantNoMissing bool
		env                                        map[string]string
	}{
		{name: "other repository on the same server", content: `pools: [{name: tea, target_urls: ["https://GITEA.example.com/other/repo"]}]`,
			profile: "gt", wantToken: "fake-gt"},
		{name: "other server", content: `pools: [{name: tea, target_urls: ["https://elsewhere.example.com/o/r"]}]`,
			profile: "gt", wantDropped: true},
		{name: "other scheme", content: `pools: [{name: tea, target_urls: ["http://gitea.example.com/o/r"]}]`,
			profile: "gt", wantDropped: true},
		{name: "other port", content: `pools: [{name: tea, target_urls: ["https://gitea.example.com:8443/o/r"]}]`,
			profile: "gt", wantDropped: true},
		{name: "one target more on another server", content: `pools: [{name: tea, repository_url: "https://elsewhere.example.com/o/r"}]`,
			profile: "gt", wantDropped: true},
		// Renovate is given the token with the target as its endpoint.
		{name: "github profile on another host", content: `pools: [{name: hub, target_urls: ["https://elsewhere.example.com/o/r"]}]`,
			profile: "gh", wantDropped: true},
		{name: "other provider", content: `pools: [{name: tea, provider: forgejo}]`, profile: "gt", wantDropped: true},
		{name: "pool moved to a profile for another server", content: `pools: [{name: tea, auth_profile: gh}]`,
			profile: "gh", wantDropped: true},
		{name: "profile left without pools", content: `pools: [{name: tea, auth_profile: gh}]`, profile: "gt", wantToken: "fake-gt"},
		{name: "other auth method", content: `auth_profiles: {gt: {auth_method: forgejo_token}}`, profile: "gt", wantDropped: true},
		{name: "other server with the token in the file", content: "auth_profiles: {gt: {auth_method: gitea_token, token: fake-new}}\npools: [{name: tea, target_urls: [\"https://elsewhere.example.com/o/r\"]}]",
			profile: "gt", wantToken: "fake-new", wantRedirected: true},
		{name: "other server with the token in the environment", content: "auth_profiles: {gt: {gitea_token_env_var: SUPERVISOR_GT_TOKEN}}\npools: [{name: tea, target_urls: [\"https://elsewhere.example.com/o/r\"]}]",
			env: map[string]string{"SUPERVISOR_GT_TOKEN": "fake-env"}, profile: "gt", wantToken: "fake-env", wantRedirected: true},
		{name: "environment variable unset", content: `auth_profiles: {gt: {gitea_token_env_var: SUPERVISOR_GT_TOKEN}}`,
			profile: "gt", wantToken: "fake-gt"},
		{name: "environment variable set", content: `auth_profiles: {gt: {gitea_token_env_var: SUPERVISOR_GT_TOKEN}}`,
			env: map[string]string{"SUPERVISOR_GT_TOKEN": "fake-env"}, profile: "gt", wantToken: "fake-env"},
		{name: "placeholder", content: `auth_profiles: {gt: {token: "${REDACTED}"}}`, profile: "gt", wantToken: "fake-gt"},
		{name: "unused github profile gets a github pool", content: `pools: [{name: more, provider: github, repository_url: "https://github.com/o/x", auth_profile: spare, ` + added + `]`,
			profile: "spare", wantToken: "fake-spare"},
		{name: "unused github profile gets a pool elsewhere", content: `pools: [{name: more, provider: gitea, repository_url: "https://elsewhere.example.com/o/x", auth_profile: spare, ` + added + `]`,
			profile: "spare", wantDropped: true},
		{name: "unused gitea profile gets its first pool", content: `pools: [{name: more, provider: gitea, repository_url: "https://gitea.example.com/o/x", auth_profile: spare-gt, ` + added + `]`,
			profile: "spare-gt", wantDropped: true},
		{name: "unused gitea profile gets its first pool and a token", content: "auth_profiles: {spare-gt: {token: fake-new}}\n" + `pools: [{name: more, provider: gitea, repository_url: "https://gitea.example.com/o/x", auth_profile: spare-gt, ` + added + `]`,
			profile: "spare-gt", wantToken: "fake-new", wantRedirected: true},
		// Removing the pools first does not make the token follow a second import.
		{name: "unused github profile keeps its token without pools", content: `auth_profiles: {spare: {}}`, profile: "spare", wantToken: "fake-spare"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			database := newSeedTestDB(t)
			importSeed(t, database, parseSeed(t, initial), ImportModeOverwrite)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			report := importSeed(t, database, parseSeed(t, tt.content), ImportModeMerge)

			profile, err := database.GetDecryptedAuthProfileByName(context.Background(), tt.profile)
			if err != nil {
				t.Fatalf("reading profile: %v", err)
			}
			if profile.Token != tt.wantToken {
				t.Errorf("stored token = %q, want %q", profile.Token, tt.wantToken)
			}
			if got := slices.Contains(report.DroppedCredentials, tt.profile); got != tt.wantDropped {
				t.Errorf("DroppedCredentials = %v, want %s listed: %v", report.DroppedCredentials, tt.profile, tt.wantDropped)
			}
			if got := slices.Contains(report.MissingCredentials, tt.profile); got != tt.wantDropped {
				t.Errorf("MissingCredentials = %v, want %s listed: %v", report.MissingCredentials, tt.profile, tt.wantDropped)
			}
			if got := slices.Contains(report.RedirectedCredentials, tt.profile); got != tt.wantRedirected {
				t.Errorf("RedirectedCredentials = %v, want %s listed: %v", report.RedirectedCredentials, tt.profile, tt.wantRedirected)
			}
		})
	}

	t.Run("pools removed, then added on another server", func(t *testing.T) {
		database := newSeedTestDB(t)
		importSeed(t, database, parseSeed(t, initial), ImportModeOverwrite)
		importSeed(t, database, parseSeed(t, `pools: []`), ImportModeOverwrite)
		report := importSeed(t, database, parseSeed(t, `pools: [{name: tea, provider: gitea, repository_url: "https://elsewhere.example.com/o/r", auth_profile: gt, labels: [l], runner_image: i}]`), ImportModeMerge)
		profile, err := database.GetDecryptedAuthProfileByName(context.Background(), "gt")
		if err != nil {
			t.Fatalf("reading profile: %v", err)
		}
		if profile.Token != "" || !slices.Contains(report.DroppedCredentials, "gt") {
			t.Errorf("token = %q, DroppedCredentials = %v; want it dropped", profile.Token, report.DroppedCredentials)
		}
	})

	t.Run("private key on another server", func(t *testing.T) {
		database := newSeedTestDB(t)
		importSeed(t, database, parseSeed(t, initial), ImportModeOverwrite)
		importSeed(t, database, parseSeed(t, `pools: [{name: hub, auth_profile: app, target_urls: ["https://elsewhere.example.com/o/r"]}]`), ImportModeMerge)
		// The app had no pool, so github.com is where its key was meant for.
		profile, err := database.GetDecryptedAuthProfileByName(context.Background(), "app")
		if err != nil {
			t.Fatalf("reading profile: %v", err)
		}
		if profile.PrivateKey != "" {
			t.Errorf("private key kept for another server")
		}
	})
}

func TestTargetOrigin(t *testing.T) {
	for raw, want := range map[string]string{
		"https://GitHub.com/o/r":                "https://github.com",
		"https://user@gitea.example.com:3000/o": "https://gitea.example.com:3000",
		"git@gitea.example.com:o/r":             "https://gitea.example.com",
		"gitea.example.com/o/r":                 "gitea.example.com/o/r",
		`https://a.example.com\@b.example.com`:  `https://a.example.com\@b.example.com`,
		"https://\u212Aexample.com/o":           "https://\u212Aexample.com",
	} {
		if got := targetOrigin(raw); got != want {
			t.Errorf("targetOrigin(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestParseSeedConfigUnknownKeys(t *testing.T) {
	for name, tt := range map[string]struct{ content, want string }{
		"top level": {"version: \"1.0\"\npool: []\n", `line 2: unknown key "pool"`},
		"global":    {"global:\n  total_runners: 1\n", `line 2: unknown key "total_runners"`},
		"profile":   {"auth_profiles:\n  p:\n    auth_method: pat\n    tokne: x\n", `line 4: unknown key "tokne"`},
		"pool":      {"pools:\n  - name: a\n    max_concurency: 1\n", `line 3: unknown key "max_concurency"`},
		"renovate":  {"pools:\n  - name: a\n    renovate:\n      enable: true\n", `line 4: unknown key "enable"`},
	} {
		if _, err := ParseSeedConfig([]byte(tt.content)); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: error = %v, want one containing %q", name, err, tt.want)
		}
	}
	if _, err := ParseSeedConfig([]byte("pools: []\n---\npools: []\n")); err == nil || !strings.Contains(err.Error(), "more than one YAML document") {
		t.Errorf("two documents: error = %v", err)
	}
	for _, content := range []string{"", "# nothing\n", "---\n", "version: \"1.0\"\n", "pools: []\n---\n"} {
		if cfg := parseSeed(t, content); !cfg.Empty() {
			t.Errorf("%q is not empty: %+v", content, cfg)
		}
	}
}

// TestImportEmptySeedIsNotMarked: an empty file must not stop a later first
// boot from reading the real one.
func TestImportEmptySeedIsNotMarked(t *testing.T) {
	database := newSeedTestDB(t)
	ctx := context.Background()
	importSeed(t, database, parseSeed(t, "# to be filled in\n"), ImportModeMerge)
	if should, err := database.ShouldAutoImportSeed(ctx); err != nil || !should {
		t.Errorf("after an empty seed: ShouldAutoImportSeed = %v, %v; want true", should, err)
	}
	importSeed(t, database, parseSeed(t, "auth_profiles: {p: {auth_method: pat}}"), ImportModeMerge)
	if should, err := database.ShouldAutoImportSeed(ctx); err != nil || should {
		t.Errorf("after a seed: ShouldAutoImportSeed = %v, %v; want false", should, err)
	}
}

func TestImportNotApproved(t *testing.T) {
	database := newSeedTestDB(t, roundTripFixture)
	before := everything(t, database)
	declined := errors.New("declined")
	var seen ImportReport
	_, err := database.ImportSeedConfig(context.Background(), parseSeed(t, "pools: [{name: full, max_concurrency: 1}]"), ImportModeOverwrite,
		func(r ImportReport) error {
			seen = r
			return declined
		})
	if !errors.Is(err, declined) || !slices.Equal(seen.DeletedPools, []string{"legacy", "zeros"}) {
		t.Errorf("error = %v, report = %+v", err, seen)
	}
	assertSame(t, "database", everything(t, database), before)
}

// TestImportRC2Export imports a file exactly as `export` of v1.0.0-rc.2 wrote
// it: no target_urls, no polling settings, the first target of each pool only.
func TestImportRC2Export(t *testing.T) {
	data, err := os.ReadFile("testdata/export-v1.0.0-rc.2.yml")
	if err != nil {
		t.Fatalf("reading the fixture: %v", err)
	}
	cfg := parseSeed(t, string(data))
	profiles := []string{"example-app", "example-forgejo", "example-gitea", "example-pat"}

	t.Run("empty database", func(t *testing.T) {
		database := newSeedTestDB(t)
		report := importSeed(t, database, cfg, ImportModeOverwrite)
		if !slices.Equal(report.MissingCredentials, profiles) {
			t.Errorf("MissingCredentials = %v, want %v", report.MissingCredentials, profiles)
		}
		assertSame(t, "zero values", rows(t, database, "SELECT min_idle_runners, max_concurrency, max_runner_lifetime_seconds, pids_limit FROM runner_pools WHERE name = 'zeros'"),
			[]string{"min_idle_runners=0 max_concurrency=0 max_runner_lifetime_seconds=0 pids_limit=0"})
	})

	for _, mode := range []ImportMode{ImportModeOverwrite, ImportModeMerge} {
		t.Run("database it came from/"+string(mode), func(t *testing.T) {
			database := newSeedTestDB(t)
			importSeed(t, database, cfg, ImportModeOverwrite)
			// What the file does not hold.
			if _, err := database.sqlDB.ExecContext(context.Background(), `
UPDATE auth_profiles SET token_encrypted = 'sealed' WHERE auth_method != 'github_app';
UPDATE auth_profiles SET private_key_encrypted = 'sealed' WHERE auth_method = 'github_app';
UPDATE runner_pools SET poll_fallback = 1, poll_interval_seconds = 120 WHERE name = 'web';
INSERT INTO pool_targets (pool_id, target_url) SELECT id, 'https://github.com/example-org/web' FROM runner_pools WHERE name = 'web';
INSERT INTO job_history (pool_id, runner_name, status) SELECT id, 'web-1', 'success' FROM runner_pools WHERE name = 'web';
`); err != nil {
				t.Fatalf("adding to the database: %v", err)
			}
			before := everything(t, database)
			report := importSeed(t, database, cfg, mode)
			assertSame(t, "database", everything(t, database), before)
			if want := []string{"https://github.com/example-org/web"}; !slices.Equal(report.KeptTargets["web"], want) {
				t.Errorf("KeptTargets = %v, want web: %v", report.KeptTargets, want)
			}
		})
	}
}
