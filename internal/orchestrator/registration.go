package orchestrator

import (
	"errors"
	"net/url"
	"strings"

	"github.com/noosxe/runnero/internal/provider"
)

// errGuessedRegistration marks a provider error about a runner whose place of
// registration is a guess: it may only mean that the provider was asked in the
// wrong one, so it says nothing about the runner.
var errGuessedRegistration = errors.New("asked where the runner is only guessed to be registered")

// registration returns the scope to ask the provider in about a runner at
// targetURL, and whether the runner is certain to be registered there. A later
// pool edit does not move a registration (docs/19 §2.7).
//
// It is certain for what the container records. A container without the scope
// label leaves it to its target URL: owner/repo can only be a repository
// registration and a lone owner an organization one, unless the pool is of
// global scope or the path is an enterprise's. Everything else is a guess.
func registration(r RunnerStatus, targetURL, poolScope string) (provider.RegistrationScope, bool) {
	pool := provider.RegistrationScope(poolScope)
	// Without a recorded target, targetURL is one of the pool's.
	certain := r.TargetURL != ""
	if r.Scope != "" {
		return provider.RegistrationScope(r.Scope), certain
	}
	if pool == provider.ScopeGlobal {
		return provider.ScopeGlobal, false
	}
	parts := targetPath(targetURL)
	switch {
	case len(parts) == 0 || strings.EqualFold(parts[0], "enterprises"):
		return pool, false
	case len(parts) == 1:
		return provider.ScopeOrg, certain
	case len(parts) == 2:
		return provider.ScopeRepo, certain
	}
	return pool, false
}

// targetPath returns the path segments of a target in the URL or the
// git@host:path form, or nil if it is neither.
func targetPath(targetURL string) []string {
	target := strings.TrimSpace(targetURL)
	path := ""
	if rest, ok := strings.CutPrefix(target, "git@"); ok {
		_, path, _ = strings.Cut(rest, ":")
	} else if u, err := url.Parse(target); err == nil && u.Scheme != "" && u.Host != "" {
		path = u.Path
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	if path == "" {
		return nil
	}
	parts := strings.Split(path, "/")
	for _, part := range parts {
		if part == "" {
			return nil
		}
	}
	return parts
}
