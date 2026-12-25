// Package redact strips credentials from error messages before they are shown.
package redact

import (
	"regexp"
	"strings"
)

var (
	tokenRegex  = regexp.MustCompile(`(?i)(gh[pousr]_[A-Za-z0-9_]{20,}|github_pat_[A-Za-z0-9_]{20,}|glpat-[A-Za-z0-9_\-]{20,}|bearer\s+[A-Za-z0-9\-._~+/]+=*)`)
	pemRegex    = regexp.MustCompile(`(?s)-----BEGIN[^-]+-----.*?-----END[^-]+-----`)
	secretRegex = regexp.MustCompile(`(?i)\b(password|secret|api_key)[:=]\s*["']?[^"'\s]+["']?`)
)

// Error strips sensitive credentials, private keys, and tokens from error messages (docs/16 §5).
func Error(raw string) string {
	if raw == "" {
		return ""
	}
	s := pemRegex.ReplaceAllString(raw, "[REDACTED_PRIVATE_KEY]")
	s = tokenRegex.ReplaceAllString(s, "[REDACTED_TOKEN]")
	s = secretRegex.ReplaceAllString(s, "$1=[REDACTED]")

	// Clean up redundant error wrappers for cleaner display
	s = strings.TrimSpace(s)
	return s
}

var (
	urlUserinfoRegex = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.\-]*://)[^/\s"'?#]*@`)
	urlQueryRegex    = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.\-]*://[^\s"'?#]*)\?[^\s"']+`)
	basicAuthRegex   = regexp.MustCompile(`(?i)\bbasic\s+[A-Za-z0-9+/]{8,}=*`)
)

// WithURLs is Error plus the credentials URLs carry: userinfo and query
// strings, where registries and storage backends put signatures and tokens.
func WithURLs(raw string) string {
	s := urlUserinfoRegex.ReplaceAllString(raw, "${1}[REDACTED]@")
	s = urlQueryRegex.ReplaceAllString(s, "${1}?[REDACTED]")
	s = basicAuthRegex.ReplaceAllString(s, "[REDACTED_TOKEN]")
	return Error(s)
}
