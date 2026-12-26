package db

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/noosxe/runnero/internal/labels"
	"github.com/noosxe/runnero/internal/limits"
)

// Defaults for a new pool, for the settings its file leaves out (docs/02 §4).
const (
	seedDefaultMinIdle      = 1
	seedDefaultMaxConc      = 5
	seedDefaultLifetime     = 7200
	seedDefaultPollInterval = 30
)

// DefaultRenovateImage is the image of a Renovate configuration that names none.
const DefaultRenovateImage = "renovate/renovate:latest"

// ImportReport names what an import does beyond writing what the file says.
type ImportReport struct {
	DeletedPools    []string
	DeletedProfiles []string
	// KeptTargets holds, by pool, the targets that stay although a file naming
	// only repository_url does not list them.
	KeptTargets map[string][]string
	// DroppedCredentials lists the profiles whose stored credential is
	// discarded, because it would now be sent somewhere else.
	DroppedCredentials []string
	// RedirectedCredentials lists the profiles that now use the credential the
	// file or the environment supplies somewhere else.
	RedirectedCredentials []string
	// MissingCredentials lists the profiles left without the credential their
	// auth method needs.
	MissingCredentials []string
	// ChangedPools lists the existing pools whose runners would now start
	// differently. The supervisor replaces their idle runners.
	ChangedPools []string
	// Plan is everything the import writes.
	Plan ImportPlan
}

// destination is what a profile's credential is used against: a provider and
// the server of a pool target. Renovate gets the credential with the target as
// its endpoint, so the server counts for every auth method.
type destination struct{ provider, origin string }

// targetOrigin returns the scheme and host of a target URL, or the whole
// string if it has none, which then only matches itself.
func targetOrigin(raw string) string {
	s := strings.TrimSpace(raw)
	if rest, ok := strings.CutPrefix(s, "git@"); ok {
		host, _, _ := strings.Cut(rest, ":")
		s = "https://" + host
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return raw
	}
	host := u.Host
	// Folding non-ASCII characters could make two hosts look like one.
	if !strings.ContainsFunc(host, func(r rune) bool { return r > unicode.MaxASCII }) {
		host = strings.ToLower(host)
	}
	return strings.ToLower(u.Scheme) + "://" + host
}

// profileDestinations returns where each auth profile's credential is used.
func profileDestinations(ctx context.Context, q *Queries) (map[int64]map[destination]bool, error) {
	pools, err := q.ListRunnerPools(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing pools: %w", err)
	}
	found := make(map[int64]map[destination]bool)
	for _, p := range pools {
		targets, err := q.ListPoolTargetsByPoolId(ctx, p.ID)
		if err != nil {
			return nil, fmt.Errorf("listing targets of pool %q: %w", p.Name, err)
		}
		for _, t := range targets {
			if found[p.AuthProfileID] == nil {
				found[p.AuthProfileID] = make(map[destination]bool)
			}
			found[p.AuthProfileID][destination{p.Provider, targetOrigin(t.TargetUrl)}] = true
		}
	}
	return found, nil
}

// reachesNewDestination reports whether a credential with the auth method,
// used against before, would be sent somewhere else in after. A GitHub profile
// no pool uses is meant for github.com. For another one nothing says where its
// token belongs, so any server it gains is new.
func reachesNewDestination(method string, before, after map[destination]bool) bool {
	if len(before) == 0 && (method == "pat" || method == "github_app") {
		before = map[destination]bool{{"github", "https://github.com"}: true}
	}
	for d := range after {
		if !before[d] {
			return true
		}
	}
	return false
}

// servers returns the destinations in a stable order.
func servers(set map[destination]bool) []Server {
	var out []Server
	for d := range set {
		out = append(out, Server{Provider: d.provider, URL: d.origin})
	}
	slices.SortFunc(out, func(a, b Server) int {
		return cmp.Or(cmp.Compare(a.Provider, b.Provider), cmp.Compare(a.URL, b.URL))
	})
	return out
}

// seedImport is one import inside its transaction.
type seedImport struct {
	q         *Queries
	encryptor *Encryptor
	cfg       *SeedConfig
	report    ImportReport
	// supplied holds what the file or the environment gave for each profile,
	// and moved the profiles that now use a credential somewhere else.
	supplied map[string]credentials
	moved    map[string]bool
}

// ImportSeedConfig imports cfg into the database in one transaction: on any
// error nothing changes. Pools and auth profiles are matched by name and
// updated in place; a setting the file leaves out keeps its value. Overwrite
// mode also deletes those a section of the file does not list (docs/02 §4).
//
// approve, if not nil, sees what the import does before it is committed; its
// error rolls everything back.
func (d *DB) ImportSeedConfig(ctx context.Context, cfg *SeedConfig, mode ImportMode, approve func(ImportReport) error) (ImportReport, error) {
	if d.encryptor == nil {
		return ImportReport{}, ErrNoEncryptor
	}
	if err := cfg.Validate(); err != nil {
		return ImportReport{}, err
	}

	tx, err := d.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return ImportReport{}, fmt.Errorf("starting transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	im := &seedImport{
		q:         d.WithTx(tx),
		encryptor: d.encryptor,
		cfg:       cfg,
		supplied:  make(map[string]credentials),
		moved:     make(map[string]bool),
	}
	if err := im.checkStoredReferences(ctx); err != nil {
		return ImportReport{}, err
	}
	before, err := takeSnapshot(ctx, tx)
	if err != nil {
		return ImportReport{}, err
	}
	destinationsBefore, err := profileDestinations(ctx, im.q)
	if err != nil {
		return ImportReport{}, err
	}
	definitionsBefore, err := poolDefinitions(ctx, im.q)
	if err != nil {
		return ImportReport{}, err
	}
	if err := im.run(ctx, mode, destinationsBefore); err != nil {
		return ImportReport{}, err
	}
	if err := im.plan(ctx, tx, before, destinationsBefore); err != nil {
		return ImportReport{}, err
	}
	definitionsAfter, err := poolDefinitions(ctx, im.q)
	if err != nil {
		return ImportReport{}, err
	}
	for _, name := range slices.Sorted(maps.Keys(definitionsAfter)) {
		if old, existed := definitionsBefore[name]; existed && old != definitionsAfter[name] {
			im.report.ChangedPools = append(im.report.ChangedPools, name)
		}
	}
	// A file with nothing in it is no seed: the first boot still waits for one.
	if !cfg.Empty() {
		if _, err := im.q.SetAppSetting(ctx, SetAppSettingParams{Key: AppSettingSeedImported, Value: "true"}); err != nil {
			return ImportReport{}, fmt.Errorf("marking the seed as imported: %w", err)
		}
	}
	if approve != nil {
		if err := approve(im.report); err != nil {
			return ImportReport{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return ImportReport{}, fmt.Errorf("committing import transaction: %w", err)
	}
	return im.report, nil
}

// checkStoredReferences is checkReferences with the profiles of the database,
// which the file alone does not show.
func (im *seedImport) checkStoredReferences(ctx context.Context) error {
	stored, err := im.q.ListAuthProfiles(ctx)
	if err != nil {
		return fmt.Errorf("listing auth profiles: %w", err)
	}
	profiles := slices.Collect(maps.Keys(im.cfg.AuthProfiles))
	for _, p := range stored {
		profiles = append(profiles, p.Name)
	}
	for _, name := range slices.Sorted(maps.Keys(im.cfg.AuthProfiles)) {
		if err := checkReferences(name, im.cfg.AuthProfiles[name], profiles); err != nil {
			return err
		}
	}
	return nil
}

// plan records what the import wrote.
func (im *seedImport) plan(ctx context.Context, tx *sql.Tx, before snapshot, destinationsBefore map[int64]map[destination]bool) error {
	after, err := takeSnapshot(ctx, tx)
	if err != nil {
		return err
	}
	destinationsAfter, err := profileDestinations(ctx, im.q)
	if err != nil {
		return err
	}
	plan := &im.report.Plan

	for _, entry := range entries(before.pools, after.pools) {
		if !entry.Created() && !entry.Deleted() && len(entry.Changes()) == 0 {
			continue
		}
		plan.Pools = append(plan.Pools, entry)
	}

	ids := make(map[string]int64)
	profiles, err := im.q.ListAuthProfiles(ctx)
	if err != nil {
		return fmt.Errorf("listing auth profiles: %w", err)
	}
	for _, p := range profiles {
		ids[p.Name] = p.ID
	}
	for _, entry := range entries(before.profiles, after.profiles) {
		profile := ProfilePlan{
			Entry:       entry,
			Credentials: credentialChanges(before.secrets[entry.Name], after.secrets[entry.Name]),
			KeySource:   im.supplied[entry.Name].keySource,
			TokenSource: im.supplied[entry.Name].tokenSource,
			Moved:       im.moved[entry.Name],
		}
		// A new profile has no destinations before, and a deleted one none after.
		if id, ok := ids[entry.Name]; ok {
			if !entry.Created() {
				profile.FormerServers = servers(destinationsBefore[id])
			}
			profile.Servers = servers(destinationsAfter[id])
		}
		_, listed := im.cfg.AuthProfiles[entry.Name]
		if listed || entry.Deleted() || profile.Moved || len(entry.Changes()) > 0 {
			plan.Profiles = append(plan.Profiles, profile)
		}
	}

	for _, setting := range after.settings {
		if old := lookup(before.settings, setting.Name); old != setting.Value {
			plan.Settings = append(plan.Settings, Change{Name: setting.Name, Old: old, New: setting.Value})
		}
	}
	return nil
}

// poolDefinitions returns, by pool, what its runners are started with.
func poolDefinitions(ctx context.Context, q *Queries) (map[string]string, error) {
	pools, err := q.ListRunnerPools(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing pools: %w", err)
	}
	found := make(map[string]string, len(pools))
	for _, p := range pools {
		targets, err := q.ListPoolTargetsByPoolId(ctx, p.ID)
		if err != nil {
			return nil, fmt.Errorf("listing targets of pool %q: %w", p.Name, err)
		}
		urls := make([]string, len(targets))
		for i, t := range targets {
			urls[i] = t.TargetUrl
		}
		found[p.Name] = p.Definition(urls)
	}
	return found, nil
}

func (im *seedImport) run(ctx context.Context, mode ImportMode, destinationsBefore map[int64]map[destination]bool) error {
	profilesBefore, err := im.q.ListAuthProfiles(ctx)
	if err != nil {
		return fmt.Errorf("listing auth profiles: %w", err)
	}

	if err := im.globals(ctx); err != nil {
		return err
	}
	// A section the file does not have is left alone.
	overwritePools := mode == ImportModeOverwrite && im.cfg.Pools != nil
	overwriteProfiles := mode == ImportModeOverwrite && im.cfg.AuthProfiles != nil
	if overwritePools {
		if err := im.deleteUnlistedPools(ctx); err != nil {
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(im.cfg.AuthProfiles)) {
		if err := im.profile(ctx, name, im.cfg.AuthProfiles[name]); err != nil {
			return err
		}
	}
	for _, pool := range im.cfg.Pools {
		if err := im.pool(ctx, pool); err != nil {
			return err
		}
	}

	destinationsAfter, err := profileDestinations(ctx, im.q)
	if err != nil {
		return err
	}
	for _, before := range profilesBefore {
		if _, listed := im.cfg.AuthProfiles[before.Name]; overwriteProfiles && !listed {
			continue // deleted below
		}
		if err := im.dropMovedCredentials(ctx, before, destinationsBefore[before.ID], destinationsAfter[before.ID]); err != nil {
			return err
		}
	}
	if overwriteProfiles {
		if err := im.deleteUnlistedProfiles(ctx); err != nil {
			return err
		}
	}
	return im.findMissingCredentials(ctx)
}

func (im *seedImport) globals(ctx context.Context) error {
	for key, field := range im.cfg.Global.settings() {
		if *field == nil {
			continue
		}
		value := **field
		current, err := im.q.GetAppSetting(ctx, key)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("reading %s: %w", key, err)
		}
		if err == nil {
			if n, convErr := strconv.Atoi(current.Value); convErr == nil && n == value {
				continue
			}
		}
		if value < 0 {
			return fmt.Errorf("global %s must not be negative", key)
		}
		if _, err := im.q.SetAppSetting(ctx, SetAppSettingParams{Key: key, Value: strconv.Itoa(value)}); err != nil {
			return fmt.Errorf("setting %s: %w", key, err)
		}
	}
	return nil
}

func (im *seedImport) deleteUnlistedPools(ctx context.Context) error {
	pools, err := im.q.ListRunnerPools(ctx)
	if err != nil {
		return fmt.Errorf("listing pools for overwrite: %w", err)
	}
	for _, p := range pools {
		if slices.ContainsFunc(im.cfg.Pools, func(s SeedPool) bool { return s.Name == p.Name }) {
			continue
		}
		// Tombstone in the same transaction (docs/33 section 3.1): the old
		// pool id's leftovers stay drainable as removed pools instead of
		// looking foreign.
		if err := im.q.InsertPoolTombstone(ctx, InsertPoolTombstoneParams{PoolID: p.ID, PoolName: p.Name}); err != nil {
			return fmt.Errorf("tombstoning pool %q: %w", p.Name, err)
		}
		if err := im.q.DeleteRunnerPool(ctx, p.ID); err != nil {
			return fmt.Errorf("deleting pool %q: %w", p.Name, err)
		}
		im.report.DeletedPools = append(im.report.DeletedPools, p.Name)
	}
	return nil
}

func (im *seedImport) profile(ctx context.Context, name string, seed SeedAuthProfile) error {
	supplied, err := resolveCredentials(seed)
	if err != nil {
		return fmt.Errorf("auth_profile %q: resolving credentials: %w", name, err)
	}

	existing, err := im.q.GetAuthProfileByName(ctx, name)
	isNew := errors.Is(err, sql.ErrNoRows)
	if err != nil && !isNew {
		return fmt.Errorf("checking auth profile %q: %w", name, err)
	}
	if isNew && seed.AuthMethod == "" {
		return fmt.Errorf("auth_profile %q is new and has no auth_method", name)
	}

	next := UpdateAuthProfileParams{
		ID:                  existing.ID,
		Name:                name,
		AuthMethod:          existing.AuthMethod,
		AppID:               existing.AppID,
		PrivateKeyEncrypted: existing.PrivateKeyEncrypted,
		TokenEncrypted:      existing.TokenEncrypted,
	}
	if seed.AuthMethod != "" && seed.AuthMethod != existing.AuthMethod {
		next.AuthMethod = seed.AuthMethod
		next.AppID = sql.NullInt64{} // belongs to the old method
	}
	if seed.AppID != nil && *seed.AppID != next.AppID.Int64 {
		next.AppID = sql.NullInt64{Int64: *seed.AppID, Valid: *seed.AppID > 0}
	}
	if next.AuthMethod == "github_app" && next.AppID.Int64 <= 0 &&
		(next.AuthMethod != existing.AuthMethod || next.AppID != existing.AppID) {
		return fmt.Errorf("auth_profile %q: github_app requires non-zero app_id", name)
	}

	// A credential that is already stored keeps its ciphertext.
	store := func(column *sql.NullString, plain string) error {
		if plain == "" {
			return nil
		}
		if column.Valid {
			if old, err := im.encryptor.Decrypt(column.String); err == nil && old == plain {
				return nil
			}
		}
		encrypted, err := im.encryptor.EncryptNullString(sql.NullString{String: plain, Valid: true})
		if err != nil {
			return fmt.Errorf("encrypting a credential of %q: %w", name, err)
		}
		*column = encrypted
		return nil
	}
	if err := store(&next.PrivateKeyEncrypted, supplied.privateKey); err != nil {
		return err
	}
	if err := store(&next.TokenEncrypted, supplied.token); err != nil {
		return err
	}

	im.supplied[name] = supplied
	switch {
	case isNew:
		_, err := im.q.CreateAuthProfile(ctx, CreateAuthProfileParams{
			Name:                name,
			AuthMethod:          next.AuthMethod,
			AppID:               next.AppID,
			PrivateKeyEncrypted: next.PrivateKeyEncrypted,
			TokenEncrypted:      next.TokenEncrypted,
		})
		if err != nil {
			return fmt.Errorf("creating auth profile %q: %w", name, err)
		}
	case next.AuthMethod != existing.AuthMethod || next.AppID != existing.AppID ||
		next.PrivateKeyEncrypted != existing.PrivateKeyEncrypted || next.TokenEncrypted != existing.TokenEncrypted:
		if _, err := im.q.UpdateAuthProfile(ctx, next); err != nil {
			return fmt.Errorf("updating auth profile %q: %w", name, err)
		}
	}
	return nil
}

// dropMovedCredentials discards the stored credential of a profile that
// existed before, if its auth method changed or it now reaches a provider or
// server it did not reach. What the file or environment supplied stays.
func (im *seedImport) dropMovedCredentials(ctx context.Context, before AuthProfile, from, to map[destination]bool) error {
	current, err := im.q.GetAuthProfileById(ctx, before.ID)
	if err != nil {
		return fmt.Errorf("reading auth profile %q: %w", before.Name, err)
	}
	if current.AuthMethod == before.AuthMethod && !reachesNewDestination(before.AuthMethod, from, to) {
		return nil
	}

	im.moved[current.Name] = true
	supplied := im.supplied[current.Name]
	dropped := false
	if current.PrivateKeyEncrypted.String != "" && supplied.privateKey == "" {
		current.PrivateKeyEncrypted, dropped = sql.NullString{}, true
	}
	if current.TokenEncrypted.String != "" && supplied.token == "" {
		current.TokenEncrypted, dropped = sql.NullString{}, true
	}
	if supplied.privateKey != "" || supplied.token != "" {
		im.report.RedirectedCredentials = append(im.report.RedirectedCredentials, current.Name)
	}
	if !dropped {
		return nil
	}
	if _, err := im.q.UpdateAuthProfile(ctx, UpdateAuthProfileParams{
		ID:                  current.ID,
		Name:                current.Name,
		AuthMethod:          current.AuthMethod,
		AppID:               current.AppID,
		PrivateKeyEncrypted: current.PrivateKeyEncrypted,
		TokenEncrypted:      current.TokenEncrypted,
	}); err != nil {
		return fmt.Errorf("dropping the credential of auth profile %q: %w", current.Name, err)
	}
	im.report.DroppedCredentials = append(im.report.DroppedCredentials, current.Name)
	return nil
}

func (im *seedImport) deleteUnlistedProfiles(ctx context.Context) error {
	profiles, err := im.q.ListAuthProfiles(ctx)
	if err != nil {
		return fmt.Errorf("listing auth profiles for overwrite: %w", err)
	}
	pools, err := im.q.ListRunnerPools(ctx)
	if err != nil {
		return fmt.Errorf("listing pools: %w", err)
	}
	for _, p := range profiles {
		if _, listed := im.cfg.AuthProfiles[p.Name]; listed {
			continue
		}
		var users []string
		for _, pool := range pools {
			if pool.AuthProfileID == p.ID {
				users = append(users, strconv.Quote(pool.Name))
			}
		}
		if len(users) > 0 {
			return fmt.Errorf("auth_profile %q is not in the file, so overwrite would delete it, but pools still use it: %s; "+
				"add it to auth_profiles, or leave that section out to keep every profile", p.Name, strings.Join(users, ", "))
		}
		if err := im.q.DeleteAuthProfile(ctx, p.ID); err != nil {
			return fmt.Errorf("deleting auth profile %q: %w", p.Name, err)
		}
		im.report.DeletedProfiles = append(im.report.DeletedProfiles, p.Name)
	}
	return nil
}

func (im *seedImport) findMissingCredentials(ctx context.Context) error {
	names := slices.Concat(slices.Collect(maps.Keys(im.cfg.AuthProfiles)), im.report.DroppedCredentials)
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		p, err := im.q.GetAuthProfileByName(ctx, name)
		if err != nil {
			return fmt.Errorf("reading auth profile %q: %w", name, err)
		}
		needed := p.TokenEncrypted
		if p.AuthMethod == "github_app" {
			needed = p.PrivateKeyEncrypted
		}
		if needed.String == "" {
			im.report.MissingCredentials = append(im.report.MissingCredentials, name)
		}
	}
	return nil
}

// pool creates or updates one pool with its targets and Renovate settings.
func (im *seedImport) pool(ctx context.Context, seed SeedPool) error {
	existing, err := im.q.GetRunnerPoolByName(ctx, seed.Name)
	isNew := errors.Is(err, sql.ErrNoRows)
	if err != nil && !isNew {
		return fmt.Errorf("checking pool %q: %w", seed.Name, err)
	}

	if isNew {
		for key, missing := range map[string]bool{
			"provider":     seed.Provider == nil,
			"target_urls":  seed.TargetURLs == nil && (seed.RepositoryURL == nil || *seed.RepositoryURL == ""),
			"auth_profile": seed.AuthProfile == nil,
			"labels":       seed.Labels == nil,
			"runner_image": seed.RunnerImage == nil,
		} {
			if missing {
				return fmt.Errorf("pool %q is new and has no %s", seed.Name, key)
			}
		}
		existing = RunnerPool{
			Name:                     seed.Name,
			Scope:                    "repo",
			MinIdleRunners:           seedDefaultMinIdle,
			MaxConcurrency:           seedDefaultMaxConc,
			MaxRunnerLifetimeSeconds: seedDefaultLifetime,
			PidsLimit:                sql.NullInt64{Int64: limits.DefaultPidsLimit, Valid: true},
			PollIntervalSeconds:      seedDefaultPollInterval,
		}
	}

	before := UpdateRunnerPoolParams{
		ID:                       existing.ID,
		Name:                     existing.Name,
		Provider:                 existing.Provider,
		Scope:                    existing.Scope,
		AuthProfileID:            existing.AuthProfileID,
		MinIdleRunners:           existing.MinIdleRunners,
		MaxConcurrency:           existing.MaxConcurrency,
		Labels:                   existing.Labels,
		RunnerImage:              existing.RunnerImage,
		AllowDocker:              existing.AllowDocker,
		MaxRunnerLifetimeSeconds: existing.MaxRunnerLifetimeSeconds,
		CpuLimit:                 existing.CpuLimit,
		MemoryLimit:              existing.MemoryLimit,
		MemorySwapLimit:          existing.MemorySwapLimit,
		PidsLimit:                existing.PidsLimit,
		PollFallback:             existing.PollFallback,
		PollIntervalSeconds:      existing.PollIntervalSeconds,
	}
	next := before

	overlay(&next.Provider, seed.Provider)
	if seed.Scope != nil && *seed.Scope != "" {
		next.Scope = *seed.Scope
	}
	overlay(&next.MinIdleRunners, seed.MinIdleRunners)
	overlay(&next.MaxConcurrency, seed.MaxConcurrency)
	overlay(&next.RunnerImage, seed.RunnerImage)
	overlay(&next.AllowDocker, seed.AllowDocker)
	overlay(&next.MaxRunnerLifetimeSeconds, seed.MaxRunnerLifetimeSeconds)
	overlay(&next.PollFallback, seed.PollFallback)
	overlay(&next.PollIntervalSeconds, seed.PollIntervalSeconds)
	overlayText(&next.CpuLimit, seed.CPULimit)
	overlayText(&next.MemoryLimit, seed.MemoryLimit)
	overlayText(&next.MemorySwapLimit, seed.MemorySwapLimit)
	// A new pool that only limits memory gets no extra swap (RUN-147).
	if isNew && seed.MemorySwapLimit == nil {
		next.MemorySwapLimit = next.MemoryLimit
	}
	if seed.PidsLimit != nil {
		next.PidsLimit = sql.NullInt64{Int64: *seed.PidsLimit, Valid: true}
	}
	// Labels that are already stored keep their exact encoding.
	wanted := labels.Split(seed.Labels...)
	if wanted != nil && !slices.Equal(labels.Parse(next.Labels), wanted) {
		next.Labels = labels.Join(wanted)
	}
	// An empty list is what export writes for a pool without labels, which the
	// API can create. It does not remove any.
	if seed.Labels != nil && wanted == nil && len(labels.Parse(next.Labels)) > 0 {
		return fmt.Errorf("pool %q: labels must not be empty", seed.Name)
	}
	if seed.AuthProfile != nil {
		profile, err := im.q.GetAuthProfileByName(ctx, *seed.AuthProfile)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("pool %q references unknown auth_profile %q: it is in neither the file nor the database", seed.Name, *seed.AuthProfile)
		}
		if err != nil {
			return fmt.Errorf("pool %q: reading auth_profile %q: %w", seed.Name, *seed.AuthProfile, err)
		}
		next.AuthProfileID = profile.ID
	}
	if err := checkPool(before, next, isNew); err != nil {
		return fmt.Errorf("pool %q: %w", seed.Name, err)
	}

	switch {
	case isNew:
		created, err := im.q.CreateRunnerPool(ctx, CreateRunnerPoolParams{
			Name:                     next.Name,
			Provider:                 next.Provider,
			Scope:                    next.Scope,
			AuthProfileID:            next.AuthProfileID,
			MinIdleRunners:           next.MinIdleRunners,
			MaxConcurrency:           next.MaxConcurrency,
			Labels:                   next.Labels,
			RunnerImage:              next.RunnerImage,
			AllowDocker:              next.AllowDocker,
			MaxRunnerLifetimeSeconds: next.MaxRunnerLifetimeSeconds,
			CpuLimit:                 next.CpuLimit,
			MemoryLimit:              next.MemoryLimit,
			MemorySwapLimit:          next.MemorySwapLimit,
			PidsLimit:                next.PidsLimit,
			PollFallback:             next.PollFallback,
			PollIntervalSeconds:      next.PollIntervalSeconds,
		})
		if err != nil {
			return fmt.Errorf("creating pool %q: %w", seed.Name, err)
		}
		next.ID = created.ID
	case next != before:
		if _, err := im.q.UpdateRunnerPool(ctx, next); err != nil {
			return fmt.Errorf("updating pool %q: %w", seed.Name, err)
		}
	}

	if err := im.targets(ctx, next.ID, seed); err != nil {
		return err
	}
	return im.renovate(ctx, next.ID, seed)
}

// checkPool rejects values an import would set that no pool can run with.
// Values already stored are not judged, so an export always imports again.
func checkPool(before, next UpdateRunnerPoolParams, isNew bool) error {
	for _, n := range []struct {
		key      string
		old, new int64
	}{
		{"min_idle_runners", before.MinIdleRunners, next.MinIdleRunners},
		{"max_concurrency", before.MaxConcurrency, next.MaxConcurrency},
		{"max_runner_lifetime_seconds", before.MaxRunnerLifetimeSeconds, next.MaxRunnerLifetimeSeconds},
		{"pids_limit", before.PidsLimit.Int64, next.PidsLimit.Int64},
	} {
		if n.new < 0 && n.new != n.old {
			return fmt.Errorf("%s must not be negative", n.key)
		}
	}
	if s := next.PollIntervalSeconds; s != before.PollIntervalSeconds && s != 0 && (s < 15 || s > 3600) {
		return errors.New("poll_interval_seconds must be 0 or between 15 and 3600")
	}
	if next.RunnerImage != before.RunnerImage || isNew {
		if strings.TrimSpace(next.RunnerImage) == "" {
			return errors.New("runner_image must not be empty")
		}
	}

	// The container engine refuses these (RUN-147).
	swap := next.MemorySwapLimit.String
	if (!isNew && next.MemoryLimit == before.MemoryLimit && next.MemorySwapLimit == before.MemorySwapLimit) ||
		swap == "" || swap == "-1" {
		return nil
	}
	if next.MemoryLimit.String == "" {
		return fmt.Errorf("memory_swap_limit %q requires memory_limit; set memory_swap_limit to \"\" to remove it", swap)
	}
	memory, memoryErr := limits.ParseMemoryLimit(next.MemoryLimit.String)
	total, swapErr := limits.ParseMemoryLimit(swap)
	if memoryErr == nil && swapErr == nil && total < memory {
		return fmt.Errorf("memory_swap_limit %q is lower than memory_limit %q; set both in the file", swap, next.MemoryLimit.String)
	}
	return nil
}

// targets writes the pool's targets.
func (im *seedImport) targets(ctx context.Context, poolID int64, seed SeedPool) error {
	current, err := im.q.ListPoolTargetsByPoolId(ctx, poolID)
	if err != nil {
		return fmt.Errorf("listing targets of pool %q: %w", seed.Name, err)
	}
	have := make(map[string]bool, len(current))
	for _, t := range current {
		have[t.TargetUrl] = true
	}

	wanted := seed.TargetURLs
	if wanted == nil {
		// An older file names the first target only: keep the others.
		if seed.RepositoryURL == nil || *seed.RepositoryURL == "" {
			return nil
		}
		wanted = []string{*seed.RepositoryURL}
		for _, t := range current {
			if t.TargetUrl != *seed.RepositoryURL {
				if im.report.KeptTargets == nil {
					im.report.KeptTargets = make(map[string][]string)
				}
				im.report.KeptTargets[seed.Name] = append(im.report.KeptTargets[seed.Name], t.TargetUrl)
			}
		}
	} else {
		for _, t := range current {
			if !slices.Contains(wanted, t.TargetUrl) {
				if err := im.q.DeletePoolTarget(ctx, DeletePoolTargetParams{PoolID: poolID, TargetUrl: t.TargetUrl}); err != nil {
					return fmt.Errorf("removing a target of pool %q: %w", seed.Name, err)
				}
			}
		}
	}
	for _, target := range wanted {
		if have[target] {
			continue
		}
		have[target] = true
		if _, err := im.q.AddPoolTarget(ctx, AddPoolTargetParams{PoolID: poolID, TargetUrl: target}); err != nil {
			return fmt.Errorf("adding pool target for pool %q: %w", seed.Name, err)
		}
	}
	return nil
}

func (im *seedImport) renovate(ctx context.Context, poolID int64, seed SeedPool) error {
	if seed.Renovate == nil {
		return nil
	}
	existing, err := im.q.GetRenovateConfigByPoolId(ctx, poolID)
	isNew := errors.Is(err, sql.ErrNoRows)
	if err != nil && !isNew {
		return fmt.Errorf("checking renovate config for pool %q: %w", seed.Name, err)
	}
	if isNew {
		existing = RenovateConfig{Image: DefaultRenovateImage}
	}

	next := UpdateRenovateConfigParams{
		PoolID:       poolID,
		Enabled:      existing.Enabled,
		CronSchedule: existing.CronSchedule,
		Image:        existing.Image,
	}
	overlay(&next.Enabled, seed.Renovate.Enabled)
	overlayText(&next.CronSchedule, seed.Renovate.CronSchedule)
	overlay(&next.Image, seed.Renovate.Image)
	if next.Image == "" && existing.Image != "" {
		next.Image = DefaultRenovateImage
	}

	switch {
	case isNew:
		_, err = im.q.CreateRenovateConfig(ctx, CreateRenovateConfigParams{
			PoolID:       poolID,
			Enabled:      next.Enabled,
			CronSchedule: next.CronSchedule,
			Image:        next.Image,
		})
	case next.Enabled != existing.Enabled || next.CronSchedule != existing.CronSchedule || next.Image != existing.Image:
		_, err = im.q.UpdateRenovateConfig(ctx, next)
	}
	if err != nil {
		return fmt.Errorf("writing renovate config for pool %q: %w", seed.Name, err)
	}
	return nil
}

// overlay sets the value the file gives, if it gives one.
func overlay[T any](column *T, value *T) {
	if value != nil {
		*column = *value
	}
}

// overlayText is overlay for a nullable text column: "" clears it, and NULL
// and "" already read the same, so neither replaces the other.
func overlayText(column *sql.NullString, value *string) {
	if value != nil && *value != column.String {
		*column = sql.NullString{String: *value, Valid: *value != ""}
	}
}
