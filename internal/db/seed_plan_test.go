package db

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func snapshotOf(t *testing.T, database *DB) snapshot {
	t.Helper()
	tx, err := database.sqlDB.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	s, err := takeSnapshot(context.Background(), tx)
	if err != nil {
		t.Fatalf("takeSnapshot: %v", err)
	}
	return s
}

// TestImportPlanReadsEveryColumn: a column added later is part of the plan
// without further code, and one that holds a secret is only said to change.
func TestImportPlanReadsEveryColumn(t *testing.T) {
	database := newSeedTestDB(t, roundTripFixture,
		"ALTER TABLE runner_pools ADD COLUMN added_pool_setting TEXT",
		"ALTER TABLE auth_profiles ADD COLUMN added_profile_setting TEXT",
		"ALTER TABLE auth_profiles ADD COLUMN refresh_token_encrypted TEXT",
		"ALTER TABLE renovate_configs ADD COLUMN added_renovate_setting TEXT",
	)
	before := snapshotOf(t, database)
	for _, statement := range []string{
		"UPDATE runner_pools SET added_pool_setting = 'new' WHERE name = 'full'",
		"UPDATE auth_profiles SET added_profile_setting = 'new', refresh_token_encrypted = 'sealed-refresh' WHERE name = 'app'",
		"UPDATE renovate_configs SET added_renovate_setting = 'new' WHERE pool_id = 21",
	} {
		if _, err := database.sqlDB.ExecContext(context.Background(), statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	after := snapshotOf(t, database)

	changed := func(all []Entry, name string) []string {
		var out []string
		for _, e := range all {
			if e.Name == name {
				for _, c := range e.Changes() {
					out = append(out, fmt.Sprintf("%s: %q -> %q", c.Name, c.Old, c.New))
				}
			}
		}
		return out
	}
	assertSame(t, "pool", changed(entries(before.pools, after.pools), "full"),
		[]string{`added_pool_setting: "" -> "new"`, `renovate.added_renovate_setting: "" -> "new"`})
	assertSame(t, "profile", changed(entries(before.profiles, after.profiles), "app"),
		[]string{`added_profile_setting: "" -> "new"`})
	if got := credentialChanges(before.secrets["app"], after.secrets["app"]); !slices.Contains(got, Credential{Name: "refresh token", Status: "added"}) {
		t.Errorf("credentials = %v, want the added one", got)
	}
}

// TestSecretColumnsAreNamedAsSuch: the plan prints every profile column but
// those ending in _encrypted.
func TestSecretColumnsAreNamedAsSuch(t *testing.T) {
	database := newSeedTestDB(t)
	for _, row := range rows(t, database, "SELECT name FROM pragma_table_info('auth_profiles')") {
		column := strings.TrimPrefix(row, "name=")
		secret := strings.Contains(column, "token") || strings.Contains(column, "key") ||
			strings.Contains(column, "secret") || strings.Contains(column, "password")
		if secret && !strings.HasSuffix(column, secretSuffix) {
			t.Errorf("column %s looks secret but the import plan would print it", column)
		}
	}
}

func TestImportPlan(t *testing.T) {
	database := newSeedTestDB(t)
	importSeed(t, database, parseSeed(t, `
auth_profiles:
  kept: {auth_method: pat, token: fake-kept-secret}
  swapped: {auth_method: pat, token: fake-old-secret}
  moved: {auth_method: gitea_token, token: fake-moved-secret}
pools:
  - {name: a, provider: github, target_urls: ["https://github.com/o/one", "https://github.com/o/two"], auth_profile: kept, labels: [l], runner_image: old}
  - {name: b, provider: gitea, repository_url: "https://gitea.example.com/o/r", auth_profile: moved, labels: [l], runner_image: i}
  - {name: gone, provider: github, repository_url: "https://github.com/o/r", auth_profile: swapped, labels: [l], runner_image: i}
`), ImportModeOverwrite)
	sealed := rows(t, database, "SELECT token_encrypted FROM auth_profiles")
	t.Setenv("SUPERVISOR_FRESH_TOKEN", "fake-env-secret")

	report := importSeed(t, database, parseSeed(t, `
global: {total_allowed_runners: 3}
auth_profiles:
  kept: {auth_method: pat, token: fake-kept-secret}
  swapped: {auth_method: pat, token: fake-new-secret}
  moved: {}
  fresh: {auth_method: pat, token_env_var: SUPERVISOR_FRESH_TOKEN}
pools:
  - {name: a, target_urls: ["https://github.com/o/one"], runner_image: new, allow_docker: true}
  - {name: b, target_urls: ["https://elsewhere.example.com/o/r"]}
  - {name: c, provider: github, repository_url: "https://github.com/o/r", auth_profile: fresh, labels: [l], runner_image: i}
`), ImportModeOverwrite)

	printed := fmt.Sprintf("%+v", report)
	for _, secret := range append(sealed, "fake-") {
		if strings.Contains(printed, strings.TrimPrefix(secret, "token_encrypted=")) {
			t.Fatalf("the report holds a secret: %s", printed)
		}
	}

	pools := map[string]Entry{}
	for _, p := range report.Plan.Pools {
		pools[p.Name] = p
	}
	if !pools["gone"].Deleted() || !pools["c"].Created() || pools["a"].Created() {
		t.Errorf("pools = %+v", report.Plan.Pools)
	}
	var changes []string
	for _, c := range pools["a"].Changes() {
		changes = append(changes, fmt.Sprintf("%s: %v -> %v", c.Name, c.Old, c.New))
	}
	assertSame(t, "changes of a", changes, []string{
		"runner_image: old -> new",
		"allow_docker: false -> true",
		"targets: [https://github.com/o/one https://github.com/o/two] -> [https://github.com/o/one]",
	})
	if image := pools["c"].New("runner_image"); image != "i" || pools["c"].New("max_concurrency") != int64(5) {
		t.Errorf("a new pool must list its settings: %+v", pools["c"].After)
	}

	profiles := map[string]ProfilePlan{}
	for _, p := range report.Plan.Profiles {
		profiles[p.Name] = p
	}
	for name, status := range map[string]string{"kept": "kept", "swapped": "replaced", "moved": "dropped", "fresh": "added"} {
		if got := profiles[name].Credentials; len(got) != 1 || got[0] != (Credential{Name: "token", Status: status}) {
			t.Errorf("%s: credentials = %v, want the token %s", name, got, status)
		}
	}
	fresh, moved := profiles["fresh"], profiles["moved"]
	if fresh.TokenSource != `the environment variable "SUPERVISOR_FRESH_TOKEN"` ||
		!reflect.DeepEqual(fresh.Servers, []Server{{Provider: "github", URL: "https://github.com"}}) {
		t.Errorf("fresh = %+v", fresh)
	}
	if !moved.Moved ||
		!reflect.DeepEqual(moved.FormerServers, []Server{{Provider: "gitea", URL: "https://gitea.example.com"}}) ||
		!reflect.DeepEqual(moved.Servers, []Server{{Provider: "gitea", URL: "https://elsewhere.example.com"}}) {
		t.Errorf("moved = %+v", moved)
	}
	if len(report.Plan.Settings) != 1 || report.Plan.Settings[0].Name != "total_allowed_runners" {
		t.Errorf("settings = %v", report.Plan.Settings)
	}
}

// TestSeedCannotNameSupervisorSecrets: a file must not send the supervisor's
// own settings and secrets, or another profile's token, to the server it names.
func TestSeedCannotNameSupervisorSecrets(t *testing.T) {
	for _, key := range []string{"token_env_var", "gitea_token_env_var", "forgejo_token_env_var"} {
		for _, variable := range []string{"SUPERVISOR_DB_ENCRYPTION_KEY", "SUPERVISOR_TAILSCALE_AUTHKEY", "supervisor_webhook_github_secret"} {
			content := fmt.Sprintf("auth_profiles: {p: {auth_method: pat, %s: %s}}", key, variable)
			if _, err := ParseSeedConfig([]byte(content)); err == nil || !strings.Contains(err.Error(), "SUPERVISOR_<X>_TOKEN") {
				t.Errorf("%s: %s: error = %v, want a refusal", key, variable, err)
			}
		}
		for _, variable := range []string{"SUPERVISOR_P_TOKEN", "SUPERVISOR_GITEA_TOKEN", "MY_GIT_TOKEN"} {
			parseSeed(t, fmt.Sprintf("auth_profiles: {p: {auth_method: pat, %s: %s}}", key, variable))
		}
	}
	for name, content := range map[string]string{
		"another profile's":        "auth_profiles: {a: {auth_method: pat}, b: {auth_method: pat, token_env_var: SUPERVISOR_A_TOKEN}}",
		"shared by case":           "auth_profiles: {g: {auth_method: pat}, G: {auth_method: pat, token_env_var: SUPERVISOR_G_TOKEN}}",
		"shared by a dotless i":    "auth_profiles: {github: {auth_method: pat}, g\u0131thub: {auth_method: pat, token_env_var: SUPERVISOR_GITHUB_TOKEN}}",
		"another's, in lower case": "auth_profiles: {a: {auth_method: pat}, b: {auth_method: pat, token_env_var: supervisor_a_token}}",
	} {
		if _, err := ParseSeedConfig([]byte(content)); err == nil || !strings.Contains(err.Error(), "token variable of auth profile") {
			t.Errorf("%s: error = %v, want a refusal", name, err)
		}
	}
}

// TestImportRefusesAStoredProfilesVariable: the profile whose variable a file
// names may only be in the database.
func TestImportRefusesAStoredProfilesVariable(t *testing.T) {
	database := newSeedTestDB(t)
	importSeed(t, database, parseSeed(t, "auth_profiles: {a: {auth_method: pat, token: fake-token}, G: {auth_method: pat}}"), ImportModeMerge)
	t.Setenv("SUPERVISOR_A_TOKEN", "fake-environment-token")
	for _, content := range []string{
		"auth_profiles: {b: {auth_method: pat, token_env_var: SUPERVISOR_A_TOKEN}}",
		"auth_profiles: {g: {auth_method: pat, token_env_var: SUPERVISOR_G_TOKEN}}",
	} {
		seed := parseSeed(t, content)
		for _, mode := range []ImportMode{ImportModeMerge, ImportModeOverwrite} {
			_, err := database.ImportSeedConfig(context.Background(), seed, mode, nil)
			if err == nil || !strings.Contains(err.Error(), "token variable of auth profile") {
				t.Errorf("%s, %s: error = %v, want a refusal", content, mode, err)
			}
		}
	}
}

// TestExportNamesNoSharedVariable: two profiles that would share a variable get
// none, so that the export imports again.
func TestExportNamesNoSharedVariable(t *testing.T) {
	database := newSeedTestDB(t)
	importSeed(t, database, parseSeed(t, "auth_profiles: {g: {auth_method: pat, token: fake-one}, G: {auth_method: pat, token: fake-two}}"), ImportModeMerge)
	exported, err := database.ExportSanitizedConfig(context.Background())
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	for name, profile := range exported.AuthProfiles {
		if profile.TokenEnvVar != "" {
			t.Errorf("profile %s names %q", name, profile.TokenEnvVar)
		}
	}
	data, err := exported.ToYAML()
	if err != nil {
		t.Fatalf("ToYAML: %v", err)
	}
	before := everything(t, database)
	importSeed(t, database, parseSeed(t, string(data)), ImportModeOverwrite)
	assertSame(t, "database", everything(t, database), before)
}

// TestNoSettingEndsInToken: the rule for seed files takes it that no setting or
// secret of the supervisor looks like a profile's token variable.
func TestNoSettingEndsInToken(t *testing.T) {
	source, err := os.ReadFile("../config/config.go")
	if err != nil {
		t.Fatal(err)
	}
	names := regexp.MustCompile(`EnvPrefix \+ "([A-Z0-9_]+)"`).FindAllStringSubmatch(string(source), -1)
	if len(names) < 20 {
		t.Fatalf("found only %d settings in the config package", len(names))
	}
	for _, name := range names {
		if strings.HasSuffix(name[1], "_TOKEN") {
			t.Errorf("SUPERVISOR_%s: checkReferences must refuse it by name", name[1])
		}
	}
}

// TestImportDocumentedExamples: the seed examples of the documentation, the one
// of v1.0.0-rc.2 included, import into an empty database as on a first boot.
func TestImportDocumentedExamples(t *testing.T) {
	docs, err := os.ReadFile("../../docs/02-architecture-design.md")
	if err != nil {
		t.Fatal(err)
	}
	current := regexp.MustCompile("(?s)```yaml\n(.*?)\n```").FindSubmatch(docs)
	if current == nil {
		t.Fatal("no YAML example in docs/02")
	}
	released, err := os.ReadFile("testdata/docs-example-v1.0.0-rc.2.yml")
	if err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(t.TempDir(), "app.pem")
	if err := os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("fake")}), 0o600); err != nil {
		t.Fatal(err)
	}
	examples := map[string]string{"current": string(current[1]), "v1.0.0-rc.2": string(released)}
	for name, content := range examples {
		t.Run(name, func(t *testing.T) {
			variables := regexp.MustCompile(`_token_env_var: "([A-Z_]+)"`).FindAllStringSubmatch(content, -1)
			if len(variables) != 2 {
				t.Fatalf("found %d token variables", len(variables))
			}
			for _, v := range variables {
				t.Setenv(v[1], "fake-token")
			}
			database := newSeedTestDB(t)
			report := importSeed(t, database, parseSeed(t, strings.Replace(content, "/run/secrets/gh_app_key.pem", key, 1)), ImportModeMerge)
			if len(report.MissingCredentials) > 0 {
				t.Errorf("MissingCredentials = %v", report.MissingCredentials)
			}
		})
	}
}

func TestImportRefusesControlCharactersInNames(t *testing.T) {
	for _, content := range []string{
		`auth_profiles: {"p\e[2J": {auth_method: pat}}`,
		`pools: [{name: "a\nAre you sure?"}]`,
		`pools: [{name: "a\u202Eb"}]`,
	} {
		_, err := ParseSeedConfig([]byte(content))
		if err == nil || strings.ContainsAny(err.Error(), "\x1b\u202E") {
			t.Errorf("%s: error = %q, want an escaped refusal", content, err)
		}
	}
	_, err := ParseSeedConfig([]byte(`"a\e[2J\nb": 1`))
	if err == nil || strings.Contains(err.Error(), "\x1b") || !strings.Contains(err.Error(), `unknown key "a\x1b[2J\nb"`) {
		t.Errorf("error = %q, want the key escaped", err)
	}
}

// TestImportKeepsUnchangedCiphertext: a token the file repeats is not sealed
// anew.
func TestImportKeepsUnchangedCiphertext(t *testing.T) {
	database := newSeedTestDB(t)
	seed := parseSeed(t, `auth_profiles: {p: {auth_method: pat, token: fake-token}}`)
	importSeed(t, database, seed, ImportModeMerge)
	const query = "SELECT token_encrypted, updated_at FROM auth_profiles"
	if _, err := database.sqlDB.ExecContext(context.Background(), "UPDATE auth_profiles SET updated_at = '2020-01-01'"); err != nil {
		t.Fatal(err)
	}
	before := rows(t, database, query)
	importSeed(t, database, seed, ImportModeMerge)
	assertSame(t, "profile", rows(t, database, query), before)
}

// TestImportKeepsLabelEncoding: the same labels in another stored form are not
// a change.
func TestImportKeepsLabelEncoding(t *testing.T) {
	database := newSeedTestDB(t, roundTripFixture)
	before := everything(t, database)
	report := importSeed(t, database, parseSeed(t, `pools: [{name: full, labels: [a, b]}, {name: zeros, labels: ["a"]}]`), ImportModeMerge)
	assertSame(t, "database", everything(t, database), before)
	if !report.Plan.Empty() {
		t.Errorf("plan = %+v, want nothing to write", report.Plan)
	}
}

// TestImportEmptyLabels: an empty list never removes the labels of a pool.
func TestImportEmptyLabels(t *testing.T) {
	database := newSeedTestDB(t, roundTripFixture)
	for _, labels := range []string{"[]", `[""]`, `[" , "]`} {
		seed := parseSeed(t, "pools: [{name: full, labels: "+labels+"}]")
		_, err := database.ImportSeedConfig(context.Background(), seed, ImportModeMerge, nil)
		if err == nil || !strings.Contains(err.Error(), "labels must not be empty") {
			t.Errorf("labels %s: error = %v", labels, err)
		}
	}
}

// TestExportImportsAPoolWithoutLabels: the API can create one, so its export
// imports into the same and into an empty database.
func TestExportImportsAPoolWithoutLabels(t *testing.T) {
	database := newSeedTestDB(t, roundTripFixture, "UPDATE runner_pools SET labels = '' WHERE name = 'full'")
	exported, err := database.ExportSanitizedConfig(context.Background())
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	data, err := exported.ToYAML()
	if err != nil {
		t.Fatalf("ToYAML: %v", err)
	}
	before := everything(t, database)
	importSeed(t, database, parseSeed(t, string(data)), ImportModeOverwrite)
	assertSame(t, "same database", everything(t, database), before)

	empty := newSeedTestDB(t)
	importSeed(t, empty, parseSeed(t, string(data)), ImportModeOverwrite)
	assertSame(t, "empty database", rows(t, empty, "SELECT labels FROM runner_pools WHERE name = 'full'"), []string{"labels="})
}

// TestNamesThatAreOnlyUnusualRoundTrip: a name that cannot change what the
// terminal shows stays usable.
func TestNamesThatAreOnlyUnusualRoundTrip(t *testing.T) {
	database := newSeedTestDB(t)
	const name = "my\u00a0profile\u200b"
	importSeed(t, database, parseSeed(t, `auth_profiles: {"`+name+`": {auth_method: pat}}`), ImportModeMerge)
	exported, err := database.ExportSanitizedConfig(context.Background())
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	data, err := exported.ToYAML()
	if err != nil {
		t.Fatalf("ToYAML: %v", err)
	}
	before := everything(t, database)
	importSeed(t, database, parseSeed(t, string(data)), ImportModeOverwrite)
	assertSame(t, "database", everything(t, database), before)
}

func TestMissingKeyFileErrorQuotesThePath(t *testing.T) {
	seed := parseSeed(t, `auth_profiles: {p: {auth_method: github_app, app_id: 1, private_key_path: "/nonexistent/\e[2J"}}`)
	_, err := newSeedTestDB(t).ImportSeedConfig(context.Background(), seed, ImportModeMerge, nil)
	if err == nil || strings.Contains(err.Error(), "\x1b") {
		t.Errorf("error = %q, want the path escaped", err)
	}
}

// TestPreviewLeftoversAreRemoved: what a killed preview left is removed, but not
// while another preview runs.
func TestPreviewLeftoversAreRemoved(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "supervisor.db")
	leftover := filepath.Join(dir, ".runnero-preview-killed")
	left := func() bool {
		_, err := os.Stat(leftover)
		return err == nil
	}
	leaveCopy := func() {
		t.Helper()
		if err := os.MkdirAll(leftover, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(leftover, "preview.db"), []byte("fake"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	_, _, done, err := OpenPreview(context.Background(), Options{Path: path, EncryptionKey: bytes.Repeat([]byte{0x42}, 32)})
	if err != nil {
		t.Fatalf("OpenPreview: %v", err)
	}
	leaveCopy()
	RemovePreviewLeftovers(path)
	if !left() {
		t.Fatal("removed while a preview was running")
	}
	done()
	RemovePreviewLeftovers(path)
	if left() {
		t.Error("the leftover is still there")
	}
}

// TestImportOverwriteTombstonesDeletedPools: the tombstone carries the id its
// leftover runners are labelled with.
func TestImportOverwriteTombstonesDeletedPools(t *testing.T) {
	database := newSeedTestDB(t, roundTripFixture)
	importSeed(t, database, parseSeed(t, `pools: [{name: full}, {name: legacy}]`), ImportModeOverwrite)
	assertSame(t, "tombstones", rows(t, database, "SELECT pool_id, pool_name FROM pool_tombstones"),
		[]string{"pool_id=22 pool_name=zeros"})
}

func TestOpenPreview(t *testing.T) {
	ctx := context.Background()
	options := func(dir string) Options {
		return Options{Path: filepath.Join(dir, "data", "supervisor.db"), EncryptionKey: make([]byte, 32)}
	}

	t.Run("missing database", func(t *testing.T) {
		dir := t.TempDir()
		preview, pending, done, err := OpenPreview(ctx, options(dir))
		if err != nil || pending != PendingCreate {
			t.Fatalf("OpenPreview = %v, %v", pending, err)
		}
		importSeed(t, preview, parseSeed(t, `auth_profiles: {p: {auth_method: pat}}`), ImportModeMerge)
		done()
		if _, err := os.Stat(filepath.Join(dir, "data")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the preview created something: %v", err)
		}
	})

	t.Run("older schema", func(t *testing.T) {
		dir := t.TempDir()
		database, err := Open(options(dir))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if err := database.Rollback(ctx, nil); err != nil {
			t.Fatalf("Rollback: %v", err)
		}
		version := rows(t, database, "SELECT MAX(version_id) FROM goose_db_version WHERE is_applied = 1")
		_ = database.Close()

		preview, pending, done, err := OpenPreview(ctx, options(dir))
		if err != nil || pending != PendingMigration {
			t.Fatalf("OpenPreview = %v, %v", pending, err)
		}
		importSeed(t, preview, parseSeed(t, `auth_profiles: {p: {auth_method: pat}}`), ImportModeMerge)
		done()

		left, err := filepath.Glob(filepath.Join(dir, "data", ".runnero-preview-*"))
		if err != nil || len(left) != 0 {
			t.Errorf("copies left behind: %v, %v", left, err)
		}
		database, err = Open(Options{Path: options(dir).Path, SkipMigrations: true})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = database.Close() }()
		assertSame(t, "schema", rows(t, database, "SELECT MAX(version_id) FROM goose_db_version WHERE is_applied = 1"), version)
		assertSame(t, "profiles", rows(t, database, "SELECT name FROM auth_profiles"), nil)
	})

	t.Run("current database", func(t *testing.T) {
		dir := t.TempDir()
		database, err := Open(options(dir))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		_ = database.Close()
		_, pending, done, err := OpenPreview(ctx, options(dir))
		if err != nil || pending != PendingNothing {
			t.Fatalf("OpenPreview = %v, %v", pending, err)
		}
		done()
	})
}
