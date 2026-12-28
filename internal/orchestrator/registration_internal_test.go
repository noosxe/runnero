package orchestrator

import (
	"testing"

	"github.com/noosxe/runnero/internal/provider"
)

func TestRegistration(t *testing.T) {
	const repo, org = "https://github.com/owner/repo", "https://github.com/owner"
	cases := map[string]struct {
		recorded, target, poolScope string
		scope                       provider.RegistrationScope
		certain                     bool
	}{
		"recorded":                      {"repo", repo, "org", provider.ScopeRepo, true},
		"recorded, global":              {"global", org, "org", provider.ScopeGlobal, true},
		"recorded, no target":           {"org", "", "org", provider.ScopeOrg, false},
		"repository":                    {"", repo, "repo", provider.ScopeRepo, true},
		"repository, pool since org":    {"", repo, "org", provider.ScopeRepo, true},
		"repository, slash":             {"", repo + "/", "org", provider.ScopeRepo, true},
		"repository, .git":              {"", repo + ".git", "org", provider.ScopeRepo, true},
		"repository, .git and slash":    {"", repo + ".git/", "org", provider.ScopeRepo, true},
		"repository, scp form":          {"", "git@github.com:owner/repo.git", "org", provider.ScopeRepo, true},
		"repository, other host":        {"", "https://ghe.example.com:8443/owner/repo", "repo", provider.ScopeRepo, true},
		"organization":                  {"", org, "org", provider.ScopeOrg, true},
		"organization, pool since repo": {"", org, "repo", provider.ScopeOrg, true},
		"organization, slash":           {"", org + "/", "org", provider.ScopeOrg, true},
		"organization, other host":      {"", "http://ghe.example.com/owner", "org", provider.ScopeOrg, true},
		"global pool, owner":            {"", org, "global", provider.ScopeGlobal, false},
		"global pool, repository":       {"", repo, "global", provider.ScopeGlobal, false},
		"enterprise path":               {"", "https://github.com/enterprises/acme", "org", provider.ScopeOrg, false},
		"enterprise path, global pool":  {"", "https://github.com/enterprises/acme", "global", provider.ScopeGlobal, false},
		"enterprise path, capitals":     {"", "https://github.com/Enterprises/acme", "repo", provider.ScopeRepo, false},
		"no target":                     {"", "", "org", provider.ScopeOrg, false},
		"no path":                       {"", "https://github.com", "org", provider.ScopeOrg, false},
		"too long a path":               {"", repo + "/tree", "repo", provider.ScopeRepo, false},
		"empty segment":                 {"", "https://github.com/owner//repo", "repo", provider.ScopeRepo, false},
		"no scheme":                     {"", "github.com/owner/repo", "org", provider.ScopeOrg, false},
		"not a URL":                     {"", "://owner", "repo", provider.ScopeRepo, false},
		"scp form without a path":       {"", "git@github.com", "org", provider.ScopeOrg, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := RunnerStatus{Scope: tc.recorded, TargetURL: tc.target}
			scope, certain := registration(r, tc.target, tc.poolScope)
			if scope != tc.scope || certain != tc.certain {
				t.Errorf("registration = %q, %v, want %q, %v", scope, certain, tc.scope, tc.certain)
			}
		})
	}
}
