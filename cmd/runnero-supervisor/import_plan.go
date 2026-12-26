package main

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/noosxe/runnero/internal/db"
)

// The import command prints its plan before asking. Everything in it that comes
// from the file or the database is quoted, so that no control or look-alike
// character can rewrite what the question is about.

// quoteName quotes a pool, profile or setting name.
func quoteName(name string) string { return strconv.Quote(name) }

// quote quotes a value that decides where something is sent or what runs, with
// every character outside ASCII escaped.
func quote(value string) string { return strconv.QuoteToASCII(value) }

// show renders a stored setting.
func show(value any) string {
	switch v := value.(type) {
	case nil:
		return "none"
	case string:
		return quote(v)
	case []string:
		if len(v) == 0 {
			return "none"
		}
		quoted := make([]string, len(v))
		for i, s := range v {
			quoted[i] = quote(s)
		}
		return strings.Join(quoted, ", ")
	default:
		return fmt.Sprint(v)
	}
}

func showServers(servers []db.Server) string {
	out := make([]string, len(servers))
	for i, s := range servers {
		out[i] = s.Provider + " at " + quote(s.URL)
	}
	return strings.Join(out, ", ")
}

func list(value any) []string {
	out, _ := value.([]string)
	return out
}

func text(value any) string {
	out, _ := value.(string)
	return out
}

// added returns the entries of now that before does not hold.
func added(before, now []string) []string {
	var out []string
	for _, s := range now {
		if !slices.Contains(before, s) {
			out = append(out, s)
		}
	}
	return out
}

// accessLines says, for every pool, what newly runs with a credential or with
// access to the host.
func accessLines(plan db.ImportPlan) []string {
	var lines []string
	say := func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	for _, pool := range plan.Pools {
		if pool.Deleted() {
			continue
		}
		name := "Pool " + quoteName(pool.Name)
		targets := list(pool.New("targets"))
		moreTargets := len(added(list(pool.Old("targets")), targets)) > 0
		image := text(pool.New("runner_image"))
		newImage := pool.Created() || image != text(pool.Old("runner_image"))

		if newImage {
			was := ""
			if !pool.Created() {
				was = " (was " + quote(text(pool.Old("runner_image"))) + ")"
			}
			say("%s: the image %s%s runs its jobs and receives a runner registration token, for %s.", name, quote(image), was, show(targets))
		}
		if docker := pool.New("allow_docker") == true; docker && (newImage || moreTargets || pool.Old("allow_docker") != true) {
			say("%s: its jobs get the host's Docker socket, which is full control of this host: image %s, jobs of %s.", name, quote(image), show(targets))
		}

		renovate := text(pool.New("renovate.image"))
		if pool.New("renovate.image") == nil {
			continue
		}
		on := pool.New("renovate.enabled") == true
		// The image can get a credential: Renovate is on, or a run started by
		// hand would use an image that is not the default.
		reachable := on || renovate != db.DefaultRenovateImage
		profile := text(pool.New("auth_profile"))
		changed := renovate != text(pool.Old("renovate.image")) || profile != text(pool.Old("auth_profile")) || moreTargets
		if reachable && (changed || (on && pool.Old("renovate.enabled") != true)) {
			state := "Renovate is on"
			if !on {
				state = "Renovate is off, but a run started by hand uses this image"
			}
			say("%s: the Renovate image %s receives the credential of auth profile %s, for %s (%s).",
				name, quote(renovate), quoteName(profile), show(targets), state)
		}
	}
	return lines
}

// credentialLines says, for every auth profile, what happens to its credential
// and where it is sent.
func credentialLines(report db.ImportReport) []string {
	var lines []string
	for _, p := range report.Plan.Profiles {
		if p.Deleted() {
			continue
		}
		var parts []string
		for _, c := range p.Credentials {
			parts = append(parts, c.Name+" "+c.Status)
		}
		if slices.Contains(report.MissingCredentials, p.Name) {
			parts = append(parts, "credential missing")
		}
		if p.TokenSource != "" {
			parts = append(parts, "token taken from "+asciiOnly(p.TokenSource))
		}
		if p.KeySource != "" {
			parts = append(parts, "private key taken from "+asciiOnly(p.KeySource))
		}

		where := "no pool uses it"
		if len(p.Servers) > 0 {
			where = "sent to " + showServers(p.Servers)
		}
		if p.Moved && !p.Created() {
			before := "no pool used it"
			if len(p.FormerServers) > 0 {
				before = showServers(p.FormerServers)
			}
			where += " (before: " + before + ")"
		}
		lines = append(lines, fmt.Sprintf("Auth profile %s: %s; %s.", quoteName(p.Name), strings.Join(parts, ", "), where))
	}
	return lines
}

// asciiOnly escapes what a source holds outside ASCII: its variable or path is
// already quoted.
func asciiOnly(s string) string {
	quoted := strconv.QuoteToASCII(s)
	return strings.ReplaceAll(quoted[1:len(quoted)-1], `\"`, `"`)
}

// importNotes is the plan of an import as the command prints it.
func importNotes(report db.ImportReport, mode db.ImportMode) string {
	var b strings.Builder
	section := func(title string, lines []string) {
		if len(lines) == 0 {
			return
		}
		b.WriteString(title + "\n")
		for _, line := range lines {
			b.WriteString("  " + line + "\n")
		}
	}
	plan := report.Plan
	overwrite := mode == db.ImportModeOverwrite

	section("Access to credentials and to the host, check each:", accessLines(plan))
	section("Credentials:", credentialLines(report))

	var removed []string
	names := func(format string, values []string) {
		if len(values) > 0 {
			quoted := make([]string, len(values))
			for i, v := range values {
				quoted[i] = quoteName(v)
			}
			removed = append(removed, fmt.Sprintf(format, strings.Join(quoted, ", ")))
		}
	}
	names("Pools to delete, with their job, Renovate run and name history: %s", report.DeletedPools)
	names("Auth profiles to delete, with their credentials: %s", report.DeletedProfiles)
	for _, pool := range plan.Pools {
		if gone := added(list(pool.New("targets")), list(pool.Old("targets"))); !pool.Deleted() && len(gone) > 0 {
			removed = append(removed, fmt.Sprintf("Targets to remove from pool %s: %s", quoteName(pool.Name), show(gone)))
		}
	}
	for _, pool := range slices.Sorted(maps.Keys(report.KeptTargets)) {
		removed = append(removed, fmt.Sprintf("Pool %s keeps targets the file does not list: %s (list every target in target_urls to remove any)",
			quoteName(pool), show(report.KeptTargets[pool])))
	}
	if overwrite && len(report.DeletedPools) == 0 && len(report.DeletedProfiles) == 0 {
		removed = append([]string{"No pool or auth profile will be deleted."}, removed...)
	}
	section("Removals:", removed)

	var writes []string
	entry := func(kind string, e db.Entry) {
		changes := e.Changes()
		if e.Deleted() || len(changes) == 0 {
			return
		}
		verb := "Change"
		if e.Created() {
			verb = "New"
		}
		writes = append(writes, fmt.Sprintf("%s %s %s:", verb, kind, quoteName(e.Name)))
		for _, c := range changes {
			if e.Created() {
				writes = append(writes, fmt.Sprintf("  %s: %s", c.Name, show(c.New)))
			} else {
				writes = append(writes, fmt.Sprintf("  %s: %s -> %s", c.Name, show(c.Old), show(c.New)))
			}
		}
	}
	for _, p := range plan.Profiles {
		entry("auth profile", p.Entry)
	}
	for _, p := range plan.Pools {
		entry("pool", p)
	}
	for _, s := range plan.Settings {
		writes = append(writes, fmt.Sprintf("Global setting %s: %s -> %s", quoteName(s.Name), show(s.Old), show(s.New)))
	}
	section("Settings written:", writes)
	if plan.Empty() {
		b.WriteString("Nothing in the database will change.\n")
	}

	if len(report.ChangedPools) > 0 {
		quoted := make([]string, len(report.ChangedPools))
		for i, v := range report.ChangedPools {
			quoted[i] = quoteName(v)
		}
		_, _ = fmt.Fprintf(&b, "The supervisor replaces the idle runners of these pools; busy ones finish their job: %s. "+
			"Runners started by an earlier version are replaced only after they have run a job.\n", strings.Join(quoted, ", "))
	}
	if overwrite {
		b.WriteString(exportIsNoBackup + "\n")
	}
	return b.String()
}
