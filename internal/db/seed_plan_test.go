package db

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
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
// own secrets, or another profile's token, to the server it names.
func TestSeedCannotNameSupervisorSecrets(t *testing.T) {
	for _, key := range []string{"token_env_var", "gitea_token_env_var", "forgejo_token_env_var"} {
		for _, variable := range []string{"SUPERVISOR_DB_ENCRYPTION_KEY", "SUPERVISOR_TAILSCALE_AUTHKEY", "SUPERVISOR_OTHER_TOKEN", "supervisor_p_token"} {
			content := fmt.Sprintf("auth_profiles: {p: {auth_method: pat, %s: %s}}", key, variable)
			if _, err := ParseSeedConfig([]byte(content)); err == nil || !strings.Contains(err.Error(), "SUPERVISOR_P_TOKEN") {
				t.Errorf("%s: %s: error = %v, want a refusal", key, variable, err)
			}
		}
		parseSeed(t, fmt.Sprintf("auth_profiles: {p: {auth_method: pat, %s: SUPERVISOR_P_TOKEN}}", key))
		parseSeed(t, fmt.Sprintf("auth_profiles: {p: {auth_method: pat, %s: MY_GIT_TOKEN}}", key))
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

func TestImportRejectsEmptyLabels(t *testing.T) {
	for _, labels := range []string{"[]", `[""]`, `[" , "]`} {
		_, err := ParseSeedConfig([]byte("pools: [{name: p, labels: " + labels + "}]"))
		if err == nil || !strings.Contains(err.Error(), "labels must not be empty") {
			t.Errorf("labels %s: error = %v", labels, err)
		}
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

		left, err := filepath.Glob(filepath.Join(dir, "data", ".preview-*"))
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
