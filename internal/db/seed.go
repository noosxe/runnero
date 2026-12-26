package db

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"

	"github.com/noosxe/runnero/internal/labels"
)

const (
	AppSettingSeedImported = "seed_imported"

	// SanitizedRedactedPlaceholder is placed in exported YAML where raw secrets would otherwise exist.
	SanitizedRedactedPlaceholder = "${REDACTED}"
)

type ImportMode string

const (
	ImportModeOverwrite ImportMode = "overwrite"
	ImportModeMerge     ImportMode = "merge"
)

// SeedConfig represents the top-level YAML configuration schema per docs/02 §4.
//
// A nil field, map or slice means the file does not say, and import leaves
// what it describes alone; an empty one is what the file says (docs/02 §4).
// Export writes every stored setting, zeros included.
type SeedConfig struct {
	Version      string                     `yaml:"version"`
	Global       GlobalConfig               `yaml:"global,omitempty"`
	AuthProfiles map[string]SeedAuthProfile `yaml:"auth_profiles"`
	Pools        []SeedPool                 `yaml:"pools"`
}

// GlobalConfig holds the global settings. CheckIntervalSeconds and
// DefaultLabels are accepted and ignored: the database holds neither.
type GlobalConfig struct {
	CheckIntervalSeconds   *int     `yaml:"check_interval_seconds,omitempty"`
	DefaultLabels          []string `yaml:"default_labels,omitempty"`
	TotalAllowedRunners    *int     `yaml:"total_allowed_runners,omitempty"`
	TotalIdleWarmPool      *int     `yaml:"total_idle_warm_pool,omitempty"`
	ShutdownTimeoutSeconds *int     `yaml:"shutdown_timeout_seconds,omitempty"`
	JobRetentionDays       *int     `yaml:"job_retention_days,omitempty"`
}

// settings maps the app_settings keys a seed file carries to their fields.
func (g *GlobalConfig) settings() map[string]**int {
	return map[string]**int{
		"total_allowed_runners":    &g.TotalAllowedRunners,
		"total_idle_warm_pool":     &g.TotalIdleWarmPool,
		"shutdown_timeout_seconds": &g.ShutdownTimeoutSeconds,
		"job_retention_days":       &g.JobRetentionDays,
	}
}

type SeedAuthProfile struct {
	AuthMethod         string `yaml:"auth_method,omitempty"`
	AppID              *int64 `yaml:"app_id,omitempty"`
	PrivateKeyPath     string `yaml:"private_key_path,omitempty"`
	PrivateKey         string `yaml:"private_key,omitempty"`
	GiteaTokenEnvVar   string `yaml:"gitea_token_env_var,omitempty"`
	ForgejoTokenEnvVar string `yaml:"forgejo_token_env_var,omitempty"`
	TokenEnvVar        string `yaml:"token_env_var,omitempty"`
	Token              string `yaml:"token,omitempty"`
}

type SeedPool struct {
	Name     string  `yaml:"name"`
	Provider *string `yaml:"provider,omitempty"`
	// RepositoryURL is how files up to v1.0.0-rc.2 name a pool's first target.
	// It adds that target and removes none. TargetURLs is the whole set.
	RepositoryURL            *string       `yaml:"repository_url,omitempty"`
	TargetURLs               []string      `yaml:"target_urls,omitempty"`
	Scope                    *string       `yaml:"scope,omitempty"`
	AuthProfile              *string       `yaml:"auth_profile,omitempty"`
	MinIdleRunners           *int64        `yaml:"min_idle_runners,omitempty"`
	MaxConcurrency           *int64        `yaml:"max_concurrency,omitempty"`
	Labels                   []string      `yaml:"labels"`
	RunnerImage              *string       `yaml:"runner_image,omitempty"`
	AllowDocker              *bool         `yaml:"allow_docker,omitempty"`
	MaxRunnerLifetimeSeconds *int64        `yaml:"max_runner_lifetime_seconds,omitempty"`
	CPULimit                 *string       `yaml:"cpu_limit,omitempty"`
	MemoryLimit              *string       `yaml:"memory_limit,omitempty"`
	MemorySwapLimit          *string       `yaml:"memory_swap_limit,omitempty"`
	PidsLimit                *int64        `yaml:"pids_limit,omitempty"`
	PollFallback             *bool         `yaml:"poll_fallback,omitempty"`
	PollIntervalSeconds      *int64        `yaml:"poll_interval_seconds,omitempty"`
	Renovate                 *SeedRenovate `yaml:"renovate,omitempty"`
}

type SeedRenovate struct {
	Enabled      *bool   `yaml:"enabled,omitempty"`
	CronSchedule *string `yaml:"cron_schedule,omitempty"`
	Image        *string `yaml:"image,omitempty"`
}

// ParseSeedConfig unmarshals YAML into SeedConfig and validates its structure.
// An unknown key is an error: ignoring a misspelled one would import something
// else than the file says.
func ParseSeedConfig(data []byte) (*SeedConfig, error) {
	var cfg SeedConfig
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	// io.EOF: a file with nothing but comments, or nothing at all.
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parsing YAML config: %s", describeYAMLError(err))
	}
	// Only the first document is read, so a later one must be empty.
	for {
		var extra any
		if err := dec.Decode(&extra); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("parsing YAML config: %w", err)
		} else if extra != nil {
			return nil, errors.New("parsing YAML config: the file holds more than one YAML document")
		}
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("validating config: %w", err)
	}
	return &cfg, nil
}

// unknownFieldPattern matches the decoder's wording for an unknown key, which
// names a Go type.
var unknownFieldPattern = regexp.MustCompile(`(?s)field (.*?) not found in type db\.\w+`)

// describeYAMLError rewords the decoder's error and escapes what it quotes from
// the file.
func describeYAMLError(err error) string {
	message := unknownFieldPattern.ReplaceAllStringFunc(err.Error(), func(found string) string {
		return "unknown key " + strconv.Quote(unknownFieldPattern.FindStringSubmatch(found)[1])
	})
	var b strings.Builder
	for _, r := range message {
		if r == '\n' || unicode.IsPrint(r) {
			b.WriteRune(r)
		} else {
			b.WriteString(strings.Trim(strconv.QuoteRune(r), "'"))
		}
	}
	return b.String()
}

// ToYAML serializes the SeedConfig to YAML bytes.
func (s *SeedConfig) ToYAML() ([]byte, error) {
	return yaml.Marshal(s)
}

// Empty reports whether the file holds nothing that would be imported.
func (s *SeedConfig) Empty() bool {
	for _, v := range s.Global.settings() {
		if *v != nil {
			return false
		}
	}
	return len(s.AuthProfiles) == 0 && len(s.Pools) == 0
}

// Validate checks the values the file gives. What a new pool or auth profile
// must have is checked on import, which knows what is new.
func (s *SeedConfig) Validate() error {
	validAuthMethods := []string{"", "github_app", "gitea_token", "forgejo_token", "pat"}
	for name, prof := range s.AuthProfiles {
		if strings.TrimSpace(name) == "" {
			return errors.New("auth_profile name must not be empty")
		}
		if !printable(name) {
			return fmt.Errorf("auth_profile %q: the name must not hold control characters", name)
		}
		if !slices.Contains(validAuthMethods, prof.AuthMethod) {
			return fmt.Errorf("auth_profile %q: invalid auth_method %q (allowed: github_app, gitea_token, forgejo_token, pat)", name, prof.AuthMethod)
		}
		if err := checkReferences(name, prof, slices.Collect(maps.Keys(s.AuthProfiles))); err != nil {
			return err
		}
	}

	poolNames := make(map[string]bool)
	for i, pool := range s.Pools {
		if strings.TrimSpace(pool.Name) == "" {
			return fmt.Errorf("pool[%d]: name must not be empty", i)
		}
		if !printable(pool.Name) {
			return fmt.Errorf("pool %q: the name must not hold control characters", pool.Name)
		}
		if poolNames[pool.Name] {
			return fmt.Errorf("duplicate pool name %q", pool.Name)
		}
		poolNames[pool.Name] = true

		if pool.Provider != nil && !slices.Contains([]string{"github", "gitea", "forgejo"}, *pool.Provider) {
			return fmt.Errorf("pool %q: invalid provider %q (allowed: github, gitea, forgejo)", pool.Name, *pool.Provider)
		}
		if pool.Scope != nil && !slices.Contains([]string{"", "repo", "org", "global"}, *pool.Scope) {
			return fmt.Errorf("pool %q: invalid scope %q (allowed: repo, org, global)", pool.Name, *pool.Scope)
		}
		if pool.TargetURLs != nil {
			if pool.RepositoryURL != nil {
				return fmt.Errorf("pool %q: use either target_urls or repository_url, not both", pool.Name)
			}
			if len(pool.TargetURLs) == 0 {
				return fmt.Errorf("pool %q: target_urls must not be empty", pool.Name)
			}
			for _, target := range pool.TargetURLs {
				if strings.TrimSpace(target) == "" {
					return fmt.Errorf("pool %q: target_urls must not hold an empty entry", pool.Name)
				}
			}
		}
		targets := pool.TargetURLs
		// An empty repository_url names no target.
		if pool.RepositoryURL != nil && *pool.RepositoryURL != "" {
			targets = []string{*pool.RepositoryURL}
		}
		for _, target := range targets {
			if err := checkTarget(target); err != nil {
				return fmt.Errorf("pool %q: %w", pool.Name, err)
			}
		}
	}
	return nil
}

// maxServer is the most characters a target's server can have: the longest DNS
// name and a port. The plan of an import shows the server whole.
const maxServer = 253 + len(":65535")

// checkTarget refuses a pool target whose server cannot be told for certain. A
// credential is sent there, and the plan of an import has to name it.
func checkTarget(target string) error {
	s := strings.TrimSpace(target)
	refused := func(why string) error {
		return fmt.Errorf("target %s %s", strconv.QuoteToASCII(redactTarget(s)), why)
	}
	var server string
	if rest, ok := strings.CutPrefix(s, "git@"); ok {
		host, path, found := strings.Cut(rest, ":")
		// The host must be all a URL would take for one, and the path a
		// repository's: a second ":" or "@" would leave the server in doubt.
		u, err := url.Parse("https://" + host)
		if found && !strings.ContainsAny(path, ":@") && err == nil && u.Host == host && u.Hostname() != "" {
			server = host
		}
	} else if u, err := url.Parse(s); err == nil && u.Scheme != "" && u.Hostname() != "" {
		if u.User != nil {
			return refused("holds a user name or password: a credential belongs in an auth profile")
		}
		server = u.Host
	}
	switch {
	case server == "":
		return refused("is not a URL with a server: use https://host/owner/repo or git@host:owner/repo")
	case len(server) > maxServer:
		return refused("names a server longer than a host name can be")
	}
	return nil
}

var urlScheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`)

// redactTarget hides what a refused target holds before its last "@", where a
// password would be, and keeps the scheme.
func redactTarget(s string) string {
	at := strings.LastIndex(s, "@")
	if at < 0 || (at == len("git") && strings.HasPrefix(s, "git@")) {
		return s
	}
	return urlScheme.FindString(s[:at]) + "..." + s[at:]
}

// printable reports whether a name can be shown: a control character, a
// bidirectional override or a line separator in it could rewrite or hide what a
// command prints. Other unusual characters are escaped where they are shown.
func printable(name string) bool {
	return !strings.ContainsFunc(name, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) || r == '\u2028' || r == '\u2029'
	})
}

// TokenEnvVar is the variable export names for a profile's token. Profiles
// whose names differ only in case can share one.
func TokenEnvVar(profile string) string {
	return "SUPERVISOR_" + strings.ToUpper(profile) + "_TOKEN"
}

// checkReferences keeps a seed from naming as a token the supervisor's own
// settings and secrets, or the variable of another profile, which would then be
// sent to the server the seed names. Every setting and secret of the supervisor
// is a SUPERVISOR_ variable, and none of them ends in _TOKEN. profiles are
// those of the file and the database.
func checkReferences(name string, prof SeedAuthProfile, profiles []string) error {
	slices.Sort(profiles)
	for _, ref := range []struct{ key, variable string }{
		{"gitea_token_env_var", prof.GiteaTokenEnvVar},
		{"forgejo_token_env_var", prof.ForgejoTokenEnvVar},
		{"token_env_var", prof.TokenEnvVar},
	} {
		upper := strings.ToUpper(ref.variable)
		if !strings.HasPrefix(upper, "SUPERVISOR_") {
			continue
		}
		if !strings.HasSuffix(upper, "_TOKEN") {
			return fmt.Errorf("auth_profile %q: %s must not name %q: of the SUPERVISOR_ variables only a SUPERVISOR_<X>_TOKEN one can supply a token",
				name, ref.key, ref.variable)
		}
		for _, other := range profiles {
			if other != name && TokenEnvVar(other) == upper {
				return fmt.Errorf("auth_profile %q: %s must not name %q: it is the token variable of auth profile %q",
					name, ref.key, ref.variable, other)
			}
		}
	}
	return nil
}

// ShouldAutoImportSeed determines if an initial seed import is needed on boot.
func (d *DB) ShouldAutoImportSeed(ctx context.Context) (bool, error) {
	setting, err := d.GetAppSetting(ctx, AppSettingSeedImported)
	if err == nil && setting.Value == "true" {
		return false, nil
	}

	poolsCount, err := d.CountRunnerPools(ctx)
	if err != nil {
		return false, err
	}
	profilesCount, err := d.CountAuthProfiles(ctx)
	if err != nil {
		return false, err
	}

	return poolsCount == 0 && profilesCount == 0, nil
}

// MarkSeedImported records that seed data was imported so subsequent boots ignore YAML.
func (d *DB) MarkSeedImported(ctx context.Context) error {
	_, err := d.SetAppSetting(ctx, SetAppSettingParams{
		Key:   AppSettingSeedImported,
		Value: "true",
	})
	return err
}

// ExportSanitizedConfig exports current database state into a sanitized SeedConfig,
// with all raw secrets replaced by placeholders (SanitizedRedactedPlaceholder / reference keys).
// Zero plaintext credentials are ever exported.
func (d *DB) ExportSanitizedConfig(ctx context.Context) (*SeedConfig, error) {
	cfg := &SeedConfig{
		Version:      "1.0",
		AuthProfiles: make(map[string]SeedAuthProfile),
		Pools:        make([]SeedPool, 0),
	}

	// 1. Export Global settings
	settings, err := d.ListAppSettings(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing app settings: %w", err)
	}
	global := cfg.Global.settings()
	for _, s := range settings {
		// A value that is not a number is left out, so that import keeps it.
		if field, ok := global[s.Key]; ok {
			if val, err := strconv.Atoi(s.Value); err == nil {
				*field = &val
			}
		}
	}

	// 2. Export Auth Profiles (sanitized)
	profiles, err := d.ListAuthProfiles(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing auth profiles: %w", err)
	}

	sharing := make(map[string]int, len(profiles))
	for _, p := range profiles {
		sharing[TokenEnvVar(p.Name)]++
	}
	authProfileNameByID := make(map[int64]string)
	for _, p := range profiles {
		authProfileNameByID[p.ID] = p.Name

		sanitized := SeedAuthProfile{
			AuthMethod: p.AuthMethod,
		}
		if p.AppID.Valid {
			sanitized.AppID = &p.AppID.Int64
		}

		// Sanitize credentials: placeholders only, ZERO plaintext secrets
		if p.PrivateKeyEncrypted.Valid && p.PrivateKeyEncrypted.String != "" {
			sanitized.PrivateKeyPath = SanitizedRedactedPlaceholder
		}
		// A variable that two profiles would share is not named: an import
		// refuses it, and would give both the same token.
		if envVar := TokenEnvVar(p.Name); p.TokenEncrypted.Valid && p.TokenEncrypted.String != "" && sharing[envVar] == 1 {
			switch p.AuthMethod {
			case "gitea_token":
				sanitized.GiteaTokenEnvVar = envVar
			case "forgejo_token":
				sanitized.ForgejoTokenEnvVar = envVar
			default:
				sanitized.TokenEnvVar = envVar
			}
		}

		cfg.AuthProfiles[p.Name] = sanitized
	}

	// 3. Export Pools
	pools, err := d.ListRunnerPools(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing runner pools: %w", err)
	}

	for _, p := range pools {
		targets, err := d.ListPoolTargetsByPoolId(ctx, p.ID)
		if err != nil {
			return nil, fmt.Errorf("listing targets of pool %q: %w", p.Name, err)
		}
		var targetURLs []string
		for _, t := range targets {
			targetURLs = append(targetURLs, t.TargetUrl)
		}
		authProfile := authProfileNameByID[p.AuthProfileID]

		pool := SeedPool{
			Name:                     p.Name,
			Provider:                 &p.Provider,
			TargetURLs:               targetURLs,
			Scope:                    &p.Scope,
			AuthProfile:              &authProfile,
			MinIdleRunners:           &p.MinIdleRunners,
			MaxConcurrency:           &p.MaxConcurrency,
			Labels:                   labels.Parse(p.Labels),
			RunnerImage:              &p.RunnerImage,
			AllowDocker:              &p.AllowDocker,
			MaxRunnerLifetimeSeconds: &p.MaxRunnerLifetimeSeconds,
			CPULimit:                 &p.CpuLimit.String,
			MemoryLimit:              &p.MemoryLimit.String,
			MemorySwapLimit:          &p.MemorySwapLimit.String,
			PollFallback:             &p.PollFallback,
			PollIntervalSeconds:      &p.PollIntervalSeconds,
		}
		// NULL legacy rows omit the field (RUN-148), so a new pool made from
		// them gets the shipped default; 0 (unlimited) is written out.
		if p.PidsLimit.Valid {
			pool.PidsLimit = &p.PidsLimit.Int64
		}

		renovate, err := d.GetRenovateConfigByPoolId(ctx, p.ID)
		switch {
		case err == nil:
			pool.Renovate = &SeedRenovate{
				Enabled:      &renovate.Enabled,
				CronSchedule: &renovate.CronSchedule.String,
				Image:        &renovate.Image,
			}
		case !errors.Is(err, sql.ErrNoRows):
			return nil, fmt.Errorf("reading renovate config of pool %q: %w", p.Name, err)
		}

		cfg.Pools = append(cfg.Pools, pool)
	}

	return cfg, nil
}

// SourceFile is the source of a credential that the seed file itself holds.
const SourceFile = "the file"

// credentials are what a seed profile supplies, and where each came from: ""
// if it supplies none.
type credentials struct {
	privateKey, keySource string
	token, tokenSource    string
}

// resolveCredentials extracts plaintext credentials from either inline values,
// file paths, or environment variable references specified in the seed profile.
func resolveCredentials(prof SeedAuthProfile) (credentials, error) {
	var c credentials
	if prof.PrivateKey != "" && prof.PrivateKey != SanitizedRedactedPlaceholder {
		c.privateKey, c.keySource = prof.PrivateKey, SourceFile
	} else if prof.PrivateKeyPath != "" && prof.PrivateKeyPath != SanitizedRedactedPlaceholder {
		content, err := os.ReadFile(filepath.Clean(prof.PrivateKeyPath))
		if err != nil {
			// The path is the file's, so it is only printed quoted.
			var failed *fs.PathError
			if errors.As(err, &failed) {
				err = failed.Err
			}
			return credentials{}, fmt.Errorf("reading private_key_path %q: %w", prof.PrivateKeyPath, err)
		}
		// Anything else on disk could be one of the supervisor's secrets.
		if block, _ := pem.Decode(content); !bytes.HasPrefix(bytes.TrimSpace(content), []byte("-----BEGIN")) ||
			block == nil || !strings.HasSuffix(block.Type, "PRIVATE KEY") {
			return credentials{}, fmt.Errorf("private_key_path %q does not hold a PEM private key", prof.PrivateKeyPath)
		}
		c.privateKey, c.keySource = string(content), fmt.Sprintf("the key file %q", prof.PrivateKeyPath)
	}

	if prof.Token != "" && prof.Token != SanitizedRedactedPlaceholder {
		c.token, c.tokenSource = prof.Token, SourceFile
		return c, nil
	}
	for _, variable := range []string{prof.GiteaTokenEnvVar, prof.ForgejoTokenEnvVar, prof.TokenEnvVar} {
		if variable == "" {
			continue
		}
		if c.token = os.Getenv(variable); c.token != "" {
			c.tokenSource = fmt.Sprintf("the environment variable %q", variable)
		}
		break
	}
	return c, nil
}
