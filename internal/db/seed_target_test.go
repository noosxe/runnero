package db

import (
	"context"
	"strings"
	"testing"
)

func targetSeed(key, value string) string {
	return "pools:\n  - name: p\n    " + key + ": " + value + "\n"
}

func TestSeedRefusesTargetsWithoutOneServer(t *testing.T) {
	long := strings.Repeat("a", 150)
	for name, target := range map[string]string{
		"no scheme":            "github.com/o/r",
		"no server":            "https:///o/r",
		"port only":            "https://:443/o/r",
		"opaque":               "https:github.com/o/r",
		"bad escape":           "https://github.com/%zz",
		"backslash":            `https://a.example.com\@b.example.com`,
		"user":                 "https://someone@github.com/o/r",
		"password":             "https://someone:hunter2@github.com/o/r",
		"hidden server":        "https://github.com:" + long + "@evil.example/%zz/" + long,
		"unparsable password":  "https://someone:hunter2@github.com/%zz",
		"password, no scheme":  "someone:hunter2://x@github.com/o/r",
		"git@ without a colon": "git@github.com",
		"git@ without a host":  "git@:o/r",
		"git@ with a path":     "git@github.com/o:r",
		"git@ with a user":     "git@someone:hunter2@github.com:o/r",
		"server too long":      "https://" + strings.Repeat("a.", 140) + "example/o/r",
	} {
		t.Run(name, func(t *testing.T) {
			for _, file := range []string{
				targetSeed("target_urls", "['https://github.com/o/r', '"+target+"']"),
				targetSeed("repository_url", "'"+target+"'"),
			} {
				_, err := ParseSeedConfig([]byte(file))
				if err == nil || !strings.Contains(err.Error(), `pool "p": target "`) {
					t.Fatalf("error = %v, want the target refused", err)
				}
				if strings.Contains(err.Error(), "hunter2") {
					t.Errorf("the error repeats the password: %v", err)
				}
				if name == "hidden server" && !strings.Contains(err.Error(), "@evil.example/") {
					t.Errorf("the error does not show the server: %v", err)
				}
			}
		})
	}
}

func TestSeedAcceptsTargetsWithOneServer(t *testing.T) {
	for _, target := range []string{
		"https://github.com/o/r",
		"https://github.com/o",
		"http://gitea.example.com:3000/o/r.git",
		"https://[::1]:3000/o/r",
		"https://github.com/o/r?a=b@c",
		"  https://github.com/o/r  ",
		"git@github.com:o/r.git",
		"git@gitea.example.com:o",
	} {
		if _, err := ParseSeedConfig([]byte(targetSeed("target_urls", "['"+target+"']"))); err != nil {
			t.Errorf("%q: %v", target, err)
		}
	}
	if _, err := ParseSeedConfig([]byte(targetSeed("repository_url", `""`))); err != nil {
		t.Errorf("an empty repository_url: %v", err)
	}
}

// A database can hold a target a file may not: the web UI has its own checks.
func TestStoredUnusableTargetStillExports(t *testing.T) {
	const bad = "https://someone@github.com/o/r"
	database := newSeedTestDB(t, roundTripFixture)
	if _, err := database.sqlDB.ExecContext(context.Background(),
		"INSERT INTO pool_targets (pool_id, target_url) VALUES (21, ?)", bad); err != nil {
		t.Fatalf("adding the target: %v", err)
	}
	exported, err := database.ExportSanitizedConfig(context.Background())
	if err != nil {
		t.Fatalf("ExportSanitizedConfig: %v", err)
	}
	data, err := exported.ToYAML()
	if err != nil {
		t.Fatalf("ToYAML: %v", err)
	}
	if !strings.Contains(string(data), bad) {
		t.Fatalf("the export does not hold the target:\n%s", data)
	}
	if _, err := ParseSeedConfig(data); err == nil || !strings.Contains(err.Error(), "holds a user name or password") {
		t.Errorf("error = %v, want the exported target refused", err)
	}
}
