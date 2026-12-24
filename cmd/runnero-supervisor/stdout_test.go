package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/noosxe/runnero/internal/db"
)

const stdoutSeedYAML = `version: "1.0"
auth_profiles:
  first_pat:
    auth_method: pat
    token: "first-token"
  second_pat:
    auth_method: pat
    token: "second-token"
pools:
  - name: "first-pool"
    provider: github
    repository_url: "https://github.com/org/first"
    auth_profile: "first_pat"
    labels: ["self-hosted"]
    runner_image: "ghcr.io/noosxe/runnero:latest"
  - name: "second-pool"
    provider: github
    repository_url: "https://github.com/org/second"
    auth_profile: "second_pat"
    labels: ["linux"]
    runner_image: "ghcr.io/noosxe/runnero:latest"
`

// captureProcessStreams runs the CLI with the process's real stdout and
// stderr redirected to files, so that log lines, which do not go through
// the command's own writers by default, are seen where a shell would see
// them.
func captureProcessStreams(t *testing.T, args ...string) (stdout, stderr string) {
	t.Helper()
	dir := t.TempDir()
	outFile, err := os.Create(filepath.Join(dir, "stdout"))
	if err != nil {
		t.Fatalf("creating stdout file: %v", err)
	}
	errFile, err := os.Create(filepath.Join(dir, "stderr"))
	if err != nil {
		t.Fatalf("creating stderr file: %v", err)
	}

	savedOut, savedErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = outFile, errFile
	defer func() {
		os.Stdout, os.Stderr = savedOut, savedErr
		_ = outFile.Close()
		_ = errFile.Close()
	}()

	root := NewRootCommand()
	root.SetArgs(args)
	runErr := root.Execute()

	out, err := os.ReadFile(outFile.Name())
	if err != nil {
		t.Fatalf("reading stdout file: %v", err)
	}
	logs, err := os.ReadFile(errFile.Name())
	if err != nil {
		t.Fatalf("reading stderr file: %v", err)
	}
	if runErr != nil {
		t.Fatalf("running %v: %v\nstderr:\n%s", args, runErr, logs)
	}
	return string(out), string(logs)
}

// useStdoutTestDatabase points the CLI at an empty database of its own.
func useStdoutTestDatabase(t *testing.T) (dbPath string) {
	t.Helper()
	dir := t.TempDir()
	dbPath = filepath.Join(dir, "supervisor.db")
	t.Setenv("SUPERVISOR_DATA_DIR", dir)
	t.Setenv("SUPERVISOR_DB_PATH", dbPath)
	return dbPath
}

func poolAndProfileNames(t *testing.T, dbPath string) (pools, profiles []string) {
	t.Helper()
	database, err := db.Open(db.Options{Path: dbPath})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = database.Close() }()

	poolRows, err := database.ListRunnerPools(context.Background())
	if err != nil {
		t.Fatalf("ListRunnerPools: %v", err)
	}
	for _, p := range poolRows {
		pools = append(pools, p.Name)
	}
	profileRows, err := database.ListAuthProfiles(context.Background())
	if err != nil {
		t.Fatalf("ListAuthProfiles: %v", err)
	}
	for _, p := range profileRows {
		profiles = append(profiles, p.Name)
	}
	slices.Sort(pools)
	slices.Sort(profiles)
	return pools, profiles
}

// TestExportStdoutHoldsOnlyYAML covers `export > file.yml`: whichever way
// the log level is set, stdout is exactly the document `-o` writes, and it
// imports back into an empty database.
func TestExportStdoutHoldsOnlyYAML(t *testing.T) {
	for _, level := range []string{"info", "debug"} {
		for _, source := range []string{"flag", "environment", "settings file"} {
			t.Run(level+" from "+source, func(t *testing.T) {
				validKeyEnv(t)
				sourceDB := useStdoutTestDatabase(t)
				work := t.TempDir()
				seed := filepath.Join(work, "seed.yml")
				if err := os.WriteFile(seed, []byte(stdoutSeedYAML), 0o600); err != nil {
					t.Fatalf("writing seed: %v", err)
				}
				captureProcessStreams(t, "import", "--config", seed, "--yes")

				var levelArgs []string
				switch source {
				case "flag":
					levelArgs = []string{"--log-level", level}
				case "environment":
					t.Setenv("SUPERVISOR_LOG_LEVEL", level)
				case "settings file":
					settings := filepath.Join(work, "settings.yml")
					if err := os.WriteFile(settings, []byte("log-level: "+level+"\n"), 0o600); err != nil {
						t.Fatalf("writing settings: %v", err)
					}
					t.Setenv("SUPERVISOR_CONFIG", settings)
				}

				stdout, stderr := captureProcessStreams(t, append([]string{"export"}, levelArgs...)...)

				written := filepath.Join(work, "export.yml")
				captureProcessStreams(t, append([]string{"export", "-o", written}, levelArgs...)...)
				fromFile, err := os.ReadFile(written)
				if err != nil {
					t.Fatalf("reading -o output: %v", err)
				}
				if !bytes.Equal([]byte(stdout), fromFile) {
					t.Fatalf("stdout differs from the -o file\nstdout:\n%s\nfile:\n%s", stdout, fromFile)
				}
				if !strings.Contains(stderr, "database opened successfully") {
					t.Errorf("log lines are missing from stderr:\n%s", stderr)
				}
				if _, err := db.ParseSeedConfig([]byte(stdout)); err != nil {
					t.Fatalf("stdout does not parse: %v", err)
				}

				piped := filepath.Join(work, "piped.yml")
				if err := os.WriteFile(piped, []byte(stdout), 0o600); err != nil {
					t.Fatalf("writing piped export: %v", err)
				}
				targetDB := useStdoutTestDatabase(t)
				captureProcessStreams(t, "import", "--config", piped, "--mode", "merge", "--yes")

				wantPools, wantProfiles := poolAndProfileNames(t, sourceDB)
				gotPools, gotProfiles := poolAndProfileNames(t, targetDB)
				if len(gotPools) != 2 || !slices.Equal(gotPools, wantPools) || !slices.Equal(gotProfiles, wantProfiles) {
					t.Fatalf("imported pools %v and profiles %v, want %v and %v", gotPools, gotProfiles, wantPools, wantProfiles)
				}
			})
		}
	}
}

// TestOneShotCommandsKeepLogsOffStdout checks the other commands that both
// log and print a result: the result line stays on stdout, alone.
func TestOneShotCommandsKeepLogsOffStdout(t *testing.T) {
	validKeyEnv(t)
	useStdoutTestDatabase(t)
	seed := filepath.Join(t.TempDir(), "seed.yml")
	if err := os.WriteFile(seed, []byte(stdoutSeedYAML), 0o600); err != nil {
		t.Fatalf("writing seed: %v", err)
	}

	for _, tc := range []struct {
		args   []string
		result string
	}{
		{[]string{"import", "--config", seed, "--yes"}, "Successfully imported configuration from "},
		{[]string{"backup"}, "Successfully created backup snapshot at "},
		{[]string{"export", "-o", filepath.Join(t.TempDir(), "out.yml")}, "Successfully exported sanitized configuration to "},
	} {
		stdout, stderr := captureProcessStreams(t, tc.args...)
		if !strings.HasPrefix(stdout, tc.result) || strings.Count(stdout, "\n") != 1 {
			t.Errorf("%s: stdout = %q, want only the result line", tc.args[0], stdout)
		}
		if !strings.Contains(stderr, `"msg":"database opened successfully"`) {
			t.Errorf("%s: log lines are missing from stderr:\n%s", tc.args[0], stderr)
		}
	}
}

// TestDaemonLogsStayOnStdout pins the daemon's log destination, which the
// container logs and the systemd journal are read from.
func TestDaemonLogsStayOnStdout(t *testing.T) {
	for _, args := range [][]string{nil, {"daemon"}} {
		validKeyEnv(t)
		useStdoutTestDatabase(t)

		outFile, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
		if err != nil {
			t.Fatalf("creating stdout file: %v", err)
		}
		saved := os.Stdout
		os.Stdout = outFile
		t.Cleanup(func() { os.Stdout = saved })

		root := NewRootCommand()
		cmd, _, err := root.Find(args)
		if err != nil {
			t.Fatalf("Find(%v): %v", args, err)
		}
		var cmdErr bytes.Buffer
		root.SetErr(&cmdErr)
		if err := bindFlagsToConfig(cmd, nil); err != nil {
			t.Fatalf("loading configuration: %v", err)
		}
		logger.Info("daemon destination probe")
		os.Stdout = saved
		_ = outFile.Close()

		logged, err := os.ReadFile(outFile.Name())
		if err != nil {
			t.Fatalf("reading stdout file: %v", err)
		}
		if !strings.Contains(string(logged), "daemon destination probe") || cmdErr.Len() != 0 {
			t.Errorf("%v: daemon logs must go to stdout, got stdout %q, stderr %q", args, logged, cmdErr.String())
		}
	}
}
