package db

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// seedColumns says, for each table a seed file configures, which columns the
// file carries and which it cannot. A column in neither list fails the tests:
// add it to export and import, then to covered and to roundTripFixture.
var seedColumns = map[string]struct{ covered, left []string }{
	"runner_pools": {
		covered: []string{
			"name", "provider", "scope", "auth_profile_id", "min_idle_runners", "max_concurrency", "labels",
			"runner_image", "allow_docker", "max_runner_lifetime_seconds", "cpu_limit", "memory_limit",
			"memory_swap_limit", "pids_limit", "poll_fallback", "poll_interval_seconds",
		},
		left: []string{"id", "created_at", "updated_at"},
	},
	"auth_profiles": {
		covered: []string{"name", "auth_method", "app_id"},
		left:    []string{"id", "private_key_encrypted", "token_encrypted", "created_at", "updated_at"},
	},
	"renovate_configs": {
		covered: []string{"enabled", "cron_schedule", "image"},
		left:    []string{"id", "pool_id", "created_at", "updated_at"},
	},
	"pool_targets": {
		covered: []string{"target_url"},
		left:    []string{"id", "pool_id", "created_at"},
	},
}

// roundTripFixture gives every covered column of the pool "full" a value no
// new pool gets by itself, and the pool "zeros" the zero of each. Timestamps
// are old, so that any rewrite of a row shows.
const roundTripFixture = `
UPDATE app_settings SET value = '7' WHERE key = 'total_allowed_runners';
UPDATE app_settings SET value = '0' WHERE key = 'total_idle_warm_pool';
UPDATE app_settings SET value = '11' WHERE key = 'shutdown_timeout_seconds';
UPDATE app_settings SET value = '0' WHERE key = 'job_retention_days';
UPDATE app_settings SET updated_at = '2020-01-01 00:00:00';

INSERT INTO auth_profiles (id, name, auth_method, app_id, private_key_encrypted, token_encrypted, created_at, updated_at) VALUES
  (11, 'app', 'github_app', 12345, 'sealed-key', NULL, '2020-01-01 00:00:00', '2020-01-01 00:00:00'),
  (12, 'forge', 'forgejo_token', NULL, NULL, 'sealed-token', '2020-01-01 00:00:00', '2020-01-01 00:00:00'),
  (13, 'idle', 'gitea_token', NULL, NULL, NULL, '2020-01-01 00:00:00', '2020-01-01 00:00:00');

INSERT INTO runner_pools (id, name, provider, scope, auth_profile_id, min_idle_runners, max_concurrency, labels,
  runner_image, allow_docker, max_runner_lifetime_seconds, cpu_limit, memory_limit, memory_swap_limit, pids_limit,
  poll_fallback, poll_interval_seconds, created_at, updated_at) VALUES
  (21, 'full', 'forgejo', 'org', 12, 3, 9, 'a,b', 'example.com/runner:1', 1, 600, '2.5', '4g', '6g', 128,
   1, 120, '2020-01-01 00:00:00', '2020-01-01 00:00:00'),
  (22, 'zeros', 'github', 'repo', 11, 0, 0, '["a"]', 'example.com/runner:1', 0, 0, NULL, NULL, NULL, 0,
   0, 0, '2020-01-01 00:00:00', '2020-01-01 00:00:00'),
  (23, 'legacy', 'github', 'repo', 11, 1, 5, '["a"]', 'example.com/runner:1', 0, 7200, NULL, NULL, NULL, NULL,
   0, 30, '2020-01-01 00:00:00', '2020-01-01 00:00:00');

INSERT INTO renovate_configs (pool_id, enabled, cron_schedule, image, created_at, updated_at) VALUES
  (21, 1, '0 2 * * *', 'example.com/renovate:1', '2020-01-01 00:00:00', '2020-01-01 00:00:00'),
  (22, 0, NULL, 'renovate/renovate:latest', '2020-01-01 00:00:00', '2020-01-01 00:00:00');

INSERT INTO pool_targets (pool_id, target_url) VALUES
  (21, 'https://forgejo.example.com/example-org'),
  (21, 'https://forgejo.example.com/other-org'),
  (22, 'https://github.com/example-org/one'),
  (22, 'https://github.com/example-org/two'),
  (23, 'https://github.com/example-org/three');

INSERT INTO job_history (pool_id, runner_name, status) VALUES (21, 'full-1', 'success');
INSERT INTO renovate_runs (pool_id, status) VALUES (21, 'success');
INSERT INTO pool_name_history (pool_id, pool_name) VALUES (21, 'fuller');
`

func newSeedTestDB(t *testing.T, statements ...string) *DB {
	t.Helper()
	database, err := Open(Options{
		Path:          filepath.Join(t.TempDir(), "seed.db"),
		EncryptionKey: bytes.Repeat([]byte{0x42}, 32),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	for _, s := range statements {
		if _, err := database.sqlDB.ExecContext(context.Background(), s); err != nil {
			t.Fatalf("executing %q: %v", s, err)
		}
	}
	return database
}

// rows returns a query's result, one line per row.
func rows(t *testing.T, database *DB, query string) []string {
	t.Helper()
	result, err := database.sqlDB.QueryContext(context.Background(), query)
	if err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	defer func() { _ = result.Close() }()
	columns, err := result.Columns()
	if err != nil {
		t.Fatalf("columns of %q: %v", query, err)
	}
	var out []string
	for result.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := result.Scan(pointers...); err != nil {
			t.Fatalf("scanning %q: %v", query, err)
		}
		cells := make([]string, len(columns))
		for i, v := range values {
			cells[i] = fmt.Sprintf("%s=%v", columns[i], v)
		}
		out = append(out, strings.Join(cells, " "))
	}
	if err := result.Err(); err != nil {
		t.Fatalf("reading %q: %v", query, err)
	}
	return out
}

// everything is the whole of every table an import could touch.
func everything(t *testing.T, database *DB) []string {
	t.Helper()
	var out []string
	for _, table := range []string{
		"app_settings", "auth_profiles", "runner_pools", "pool_targets", "renovate_configs",
		"job_history", "renovate_runs", "pool_name_history", "pool_tombstones",
	} {
		for _, row := range rows(t, database, "SELECT * FROM "+table+" ORDER BY 1, 2") {
			if table == "app_settings" && strings.HasPrefix(row, "key="+AppSettingSeedImported+" ") {
				continue // the import's own marker
			}
			out = append(out, table+": "+row)
		}
	}
	return out
}

// configured is every covered column, naming pools and profiles rather than
// their ids, which differ between databases, and reading labels in either
// stored form.
func configured(t *testing.T, database *DB) []string {
	t.Helper()
	list := func(table string, skip ...string) string {
		var cols []string
		for _, c := range seedColumns[table].covered {
			if !slices.Contains(skip, c) {
				if c == "labels" {
					cols = append(cols, `replace(replace(replace(t.labels, '[', ''), ']', ''), '"', '') AS labels`)
					continue
				}
				cols = append(cols, "t."+c)
			}
		}
		return strings.Join(cols, ", ")
	}
	var out []string
	for _, query := range []string{
		"SELECT key, value FROM app_settings WHERE key IN ('total_allowed_runners','total_idle_warm_pool','shutdown_timeout_seconds','job_retention_days') ORDER BY key",
		"SELECT " + list("auth_profiles") + " FROM auth_profiles t ORDER BY t.name",
		"SELECT " + list("runner_pools", "auth_profile_id") + ", a.name AS auth_profile FROM runner_pools t JOIN auth_profiles a ON a.id = t.auth_profile_id ORDER BY t.name",
		"SELECT p.name AS pool, " + list("renovate_configs") + " FROM renovate_configs t JOIN runner_pools p ON p.id = t.pool_id ORDER BY p.name",
		"SELECT p.name AS pool, " + list("pool_targets") + " FROM pool_targets t JOIN runner_pools p ON p.id = t.pool_id ORDER BY p.name, t.target_url",
	} {
		out = append(out, rows(t, database, query)...)
	}
	return out
}

// exportFile is the database's export as a later import reads it.
func exportFile(t *testing.T, database *DB) *SeedConfig {
	t.Helper()
	exported, err := database.ExportSanitizedConfig(context.Background())
	if err != nil {
		t.Fatalf("ExportSanitizedConfig: %v", err)
	}
	data, err := exported.ToYAML()
	if err != nil {
		t.Fatalf("ToYAML: %v", err)
	}
	parsed, err := ParseSeedConfig(data)
	if err != nil {
		t.Fatalf("ParseSeedConfig of the export: %v\n%s", err, data)
	}
	return parsed
}

func importSeed(t *testing.T, database *DB, cfg *SeedConfig, mode ImportMode) ImportReport {
	t.Helper()
	report, err := database.ImportSeedConfig(context.Background(), cfg, mode, nil)
	if err != nil {
		t.Fatalf("ImportSeedConfig: %v", err)
	}
	return report
}

func assertSame(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s differs\ngot:\n  %s\nwant:\n  %s", what, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// TestSeedColumnsAreAccountedFor fails when a column is added to a table that
// export and import configure.
func TestSeedColumnsAreAccountedFor(t *testing.T) {
	database := newSeedTestDB(t)
	for _, table := range slices.Sorted(maps.Keys(seedColumns)) {
		var want []string
		want = append(want, seedColumns[table].covered...)
		want = append(want, seedColumns[table].left...)
		var got []string
		for _, row := range rows(t, database, "SELECT name FROM pragma_table_info('"+table+"')") {
			got = append(got, strings.TrimPrefix(row, "name="))
		}
		slices.Sort(got)
		slices.Sort(want)
		assertSame(t, table+": columns (export and import must handle a new one)", got, want)
	}
}

// TestSeedFixtureUsesNoDefault keeps the round trip tests honest: a covered
// column that held what a new pool gets anyway would survive being forgotten.
func TestSeedFixtureUsesNoDefault(t *testing.T) {
	fixture := newSeedTestDB(t, roundTripFixture)
	minimal := newSeedTestDB(t)
	cfg, err := ParseSeedConfig([]byte(`
auth_profiles:
  other: {auth_method: pat}
pools:
  - name: minimal
    provider: github
    repository_url: https://github.com/example-org/minimal
    auth_profile: other
    labels: [minimal]
    runner_image: example.com/minimal
    renovate: {}
`))
	if err != nil {
		t.Fatalf("ParseSeedConfig: %v", err)
	}
	importSeed(t, minimal, cfg, ImportModeMerge)

	for table, columns := range seedColumns {
		where := map[string]string{
			"runner_pools": " WHERE id = 21", "auth_profiles": " WHERE id = 11",
			"renovate_configs": " WHERE pool_id = 21", "pool_targets": " WHERE pool_id = 21",
		}[table]
		for _, column := range columns.covered {
			query := "SELECT " + column + " FROM " + table
			a, b := rows(t, fixture, query+where), rows(t, minimal, query)
			// Ids say nothing across databases; configured compares the name.
			if column != "auth_profile_id" && (len(b) != 1 || slices.Contains(a, b[0])) {
				t.Errorf("%s.%s: the fixture holds %v, which a new row gets too (%v)", table, column, a, b)
			}
		}
	}
}

// TestSeedRoundTripSameDatabase: export then import changes nothing at all.
func TestSeedRoundTripSameDatabase(t *testing.T) {
	for _, mode := range []ImportMode{ImportModeOverwrite, ImportModeMerge} {
		t.Run(string(mode), func(t *testing.T) {
			database := newSeedTestDB(t, roundTripFixture)
			before := everything(t, database)
			report := importSeed(t, database, exportFile(t, database), mode)
			assertSame(t, "database", everything(t, database), before)
			if len(report.DeletedPools)+len(report.DeletedProfiles)+len(report.DroppedCredentials)+
				len(report.RedirectedCredentials)+len(report.KeptTargets)+len(report.ChangedPools) != 0 {
				t.Errorf("report = %+v, want nothing to say", report)
			}
			// The profile that never had a credential.
			if !slices.Equal(report.MissingCredentials, []string{"idle"}) {
				t.Errorf("MissingCredentials = %v, want [idle]", report.MissingCredentials)
			}
		})
	}
}

// TestSeedRoundTripRestores: an export brings every covered column back.
func TestSeedRoundTripRestores(t *testing.T) {
	for _, mode := range []ImportMode{ImportModeOverwrite, ImportModeMerge} {
		t.Run(string(mode), func(t *testing.T) {
			database := newSeedTestDB(t, roundTripFixture)
			want := configured(t, database)
			exported := exportFile(t, database)
			if _, err := database.sqlDB.ExecContext(context.Background(), `
UPDATE app_settings SET value = '99' WHERE key != 'instance_id';
UPDATE runner_pools SET provider = 'gitea', scope = 'global', min_idle_runners = 2, max_concurrency = 4,
  labels = '["z"]', runner_image = 'example.com/other', allow_docker = NOT allow_docker,
  max_runner_lifetime_seconds = 5, cpu_limit = '1', memory_limit = '1g', memory_swap_limit = '1g',
  pids_limit = 7, poll_fallback = NOT poll_fallback, poll_interval_seconds = 3600, auth_profile_id = 13;
UPDATE renovate_configs SET enabled = NOT enabled, cron_schedule = '1 1 * * *', image = 'example.com/other';
DELETE FROM pool_targets;
INSERT INTO pool_targets (pool_id, target_url) VALUES (21, 'https://forgejo.example.com/elsewhere');
UPDATE auth_profiles SET auth_method = 'pat', app_id = 4 WHERE name = 'idle';
`); err != nil {
				t.Fatalf("changing the database: %v", err)
			}
			ids := rows(t, database, "SELECT id, name FROM runner_pools ORDER BY id")

			importSeed(t, database, exported, mode)

			got := configured(t, database)
			// "legacy" had no PIDs cap stored and "idle" no app id; a file has
			// no way to say that about an existing row, so both keep theirs.
			for i := range got {
				got[i] = strings.Replace(got[i], "pids_limit=7 ", "pids_limit=<nil> ", 1)
				got[i] = strings.Replace(got[i], "name=idle auth_method=gitea_token app_id=4", "name=idle auth_method=gitea_token app_id=<nil>", 1)
			}
			assertSame(t, "configuration", got, want)
			assertSame(t, "pool ids", rows(t, database, "SELECT id, name FROM runner_pools ORDER BY id"), ids)
		})
	}
}

// TestSeedRoundTripEmptyDatabase: an export recreates the configuration.
func TestSeedRoundTripEmptyDatabase(t *testing.T) {
	// The pool without a stored PIDs cap gets the default when new.
	source := newSeedTestDB(t, roundTripFixture, "UPDATE runner_pools SET pids_limit = 4096 WHERE name = 'legacy'")
	target := newSeedTestDB(t)
	report := importSeed(t, target, exportFile(t, source), ImportModeOverwrite)
	assertSame(t, "configuration", configured(t, target), configured(t, source))
	if want := []string{"app", "forge", "idle"}; !slices.Equal(report.MissingCredentials, want) {
		t.Errorf("MissingCredentials = %v, want %v", report.MissingCredentials, want)
	}
}
