package db

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/noosxe/runnero/internal/labels"
)

// The plan of an import is what differs between the database before and after
// it. It is read column by column from the tables themselves, so that a column
// added later is part of it without further code.

// Field is one stored setting. Value is a string, an int64, a bool, a list of
// strings, or nil.
type Field struct {
	Name  string
	Value any
}

// Change is a setting that an import writes: Old is nil for a new entry.
type Change struct {
	Name     string
	Old, New any
}

// Entry is a pool or auth profile before and after an import. Before is nil for
// one the import creates, and After for one it deletes.
type Entry struct {
	Name          string
	Before, After []Field
}

// Created reports whether the import creates the entry.
func (e Entry) Created() bool { return e.Before == nil }

// Deleted reports whether the import deletes the entry.
func (e Entry) Deleted() bool { return e.After == nil }

// Old returns a setting as it was, or nil.
func (e Entry) Old(name string) any { return lookup(e.Before, name) }

// New returns a setting as it will be, or nil.
func (e Entry) New(name string) any { return lookup(e.After, name) }

// Changes returns the settings that differ, and every setting of a new entry.
func (e Entry) Changes() []Change {
	if e.Deleted() {
		return nil
	}
	var changes []Change
	for _, f := range e.After {
		old := lookup(e.Before, f.Name)
		if e.Created() || !reflect.DeepEqual(old, f.Value) {
			changes = append(changes, Change{Name: f.Name, Old: old, New: f.Value})
		}
	}
	for _, f := range e.Before {
		if !slices.ContainsFunc(e.After, func(a Field) bool { return a.Name == f.Name }) {
			changes = append(changes, Change{Name: f.Name, Old: f.Value})
		}
	}
	return changes
}

func lookup(fields []Field, name string) any {
	for _, f := range fields {
		if f.Name == name {
			return f.Value
		}
	}
	return nil
}

// Server is where the credential of an auth profile is used: a provider and the
// scheme and host of a pool target.
type Server struct{ Provider, URL string }

// Credential says what an import does to one stored secret. The secret itself
// is never part of a plan.
type Credential struct{ Name, Status string }

// The statuses of a Credential.
const (
	CredentialKept     = "kept"
	CredentialAdded    = "added"
	CredentialReplaced = "replaced"
	CredentialDropped  = "dropped"
)

// ProfilePlan is an auth profile an import lists or affects.
type ProfilePlan struct {
	Entry
	Credentials []Credential
	// KeySource and TokenSource say where the file takes a credential from,
	// and are empty if it supplies none.
	KeySource, TokenSource string
	// FormerServers and Servers are where the pools of the profile reach before
	// and after the import.
	FormerServers, Servers []Server
	// Moved reports that the profile now uses its credential somewhere it did
	// not, or in another way.
	Moved bool
}

// ImportPlan is everything an import writes.
type ImportPlan struct {
	Pools    []Entry
	Profiles []ProfilePlan
	Settings []Change
}

// Empty reports whether the import writes nothing.
func (p ImportPlan) Empty() bool {
	return len(p.Pools) == 0 && len(p.Settings) == 0 && !slices.ContainsFunc(p.Profiles, func(profile ProfilePlan) bool {
		return profile.Created() || profile.Deleted() || len(profile.Changes()) > 0 ||
			slices.ContainsFunc(profile.Credentials, func(c Credential) bool { return c.Status != CredentialKept })
	})
}

// secretSuffix marks the columns that hold a secret: a plan only says what
// happens to them.
const secretSuffix = "_encrypted"

// snapshot is the part of the database an import writes.
type snapshot struct {
	pools    map[string][]Field
	profiles map[string][]Field
	// secrets holds, by profile and column, the stored ciphertext.
	secrets  map[string]map[string]string
	targets  map[string][]string
	settings []Field
}

// row is a table row: its settings, and apart from them the columns that
// identify it.
type row struct {
	fields []Field
	keys   map[string]any
}

// readRows reads every column of every row. The named columns identify a row,
// and are no settings of it.
func readRows(ctx context.Context, tx DBTX, query string, keys ...string) ([]row, error) {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	columns, err := rows.ColumnTypes()
	if err != nil {
		return nil, err
	}
	var out []row
	for rows.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, err
		}
		r := row{keys: make(map[string]any)}
		for i, column := range columns {
			name, value := column.Name(), values[i]
			kind := strings.ToUpper(column.DatabaseTypeName())
			switch v := value.(type) {
			case []byte:
				value = string(v)
			case int64:
				if kind == "BOOLEAN" {
					value = v != 0
				}
			case nil:
				// A text setting reads the same as NULL and as "".
				if kind == "TEXT" {
					value = ""
				}
			}
			switch {
			case slices.Contains(keys, name):
				r.keys[name] = value
			case name == "created_at" || name == "updated_at":
			default:
				r.fields = append(r.fields, Field{Name: name, Value: value})
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// takeSnapshot reads the pools with their targets and Renovate settings, the
// auth profiles and the global settings.
func takeSnapshot(ctx context.Context, tx *sql.Tx) (snapshot, error) {
	s := snapshot{
		pools:    make(map[string][]Field),
		profiles: make(map[string][]Field),
		secrets:  make(map[string]map[string]string),
		targets:  make(map[string][]string),
	}

	profiles, err := readRows(ctx, tx, "SELECT * FROM auth_profiles ORDER BY name", "id", "name")
	if err != nil {
		return s, fmt.Errorf("reading auth profiles: %w", err)
	}
	profileNames := make(map[any]string, len(profiles))
	for _, p := range profiles {
		name, _ := p.keys["name"].(string)
		profileNames[p.keys["id"]] = name
		s.secrets[name] = make(map[string]string)
		fields := []Field{}
		for _, f := range p.fields {
			if strings.HasSuffix(f.Name, secretSuffix) {
				s.secrets[name][f.Name], _ = f.Value.(string)
				continue
			}
			fields = append(fields, f)
		}
		s.profiles[name] = fields
	}

	targets, err := readRows(ctx, tx, "SELECT pool_id, target_url FROM pool_targets ORDER BY target_url", "pool_id")
	if err != nil {
		return s, fmt.Errorf("reading pool targets: %w", err)
	}
	targetsByPool := make(map[any][]string)
	for _, t := range targets {
		url, _ := t.fields[0].Value.(string)
		targetsByPool[t.keys["pool_id"]] = append(targetsByPool[t.keys["pool_id"]], url)
	}

	renovate, err := readRows(ctx, tx, "SELECT * FROM renovate_configs", "id", "pool_id")
	if err != nil {
		return s, fmt.Errorf("reading renovate configs: %w", err)
	}
	renovateByPool := make(map[any][]Field)
	for _, r := range renovate {
		for _, f := range r.fields {
			renovateByPool[r.keys["pool_id"]] = append(renovateByPool[r.keys["pool_id"]], Field{Name: "renovate." + f.Name, Value: f.Value})
		}
	}

	pools, err := readRows(ctx, tx, "SELECT * FROM runner_pools ORDER BY name", "id", "name")
	if err != nil {
		return s, fmt.Errorf("reading pools: %w", err)
	}
	for _, p := range pools {
		name, _ := p.keys["name"].(string)
		fields := []Field{}
		for _, f := range p.fields {
			switch f.Name {
			case "auth_profile_id":
				f = Field{Name: "auth_profile", Value: profileNames[f.Value]}
			case "labels":
				stored, _ := f.Value.(string)
				f.Value = labels.Parse(stored)
			}
			fields = append(fields, f)
		}
		s.targets[name] = targetsByPool[p.keys["id"]]
		fields = append(fields, Field{Name: "targets", Value: s.targets[name]})
		s.pools[name] = append(fields, renovateByPool[p.keys["id"]]...)
	}

	settings, err := readRows(ctx, tx, "SELECT key, value FROM app_settings ORDER BY key", "key")
	if err != nil {
		return s, fmt.Errorf("reading settings: %w", err)
	}
	for _, setting := range settings {
		if key, _ := setting.keys["key"].(string); key != AppSettingSeedImported {
			s.settings = append(s.settings, Field{Name: key, Value: setting.fields[0].Value})
		}
	}
	return s, nil
}

// entries pairs the entries of two snapshots by name.
func entries(before, after map[string][]Field) []Entry {
	names := make([]string, 0, len(after))
	for name := range after {
		names = append(names, name)
	}
	for name := range before {
		if _, ok := after[name]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	out := make([]Entry, len(names))
	for i, name := range names {
		out[i] = Entry{Name: name, Before: before[name], After: after[name]}
	}
	return out
}

// credentialChanges says what happened to each secret of a profile.
func credentialChanges(before, after map[string]string) []Credential {
	columns := make([]string, 0, len(before)+len(after))
	for column := range before {
		columns = append(columns, column)
	}
	for column := range after {
		if _, ok := before[column]; !ok {
			columns = append(columns, column)
		}
	}
	slices.Sort(columns)

	var out []Credential
	for _, column := range columns {
		was, is := before[column], after[column]
		status := CredentialKept
		switch {
		case was == "" && is == "":
			continue
		case was == "":
			status = CredentialAdded
		case is == "":
			status = CredentialDropped
		case was != is:
			status = CredentialReplaced
		}
		name := strings.ReplaceAll(strings.TrimSuffix(column, secretSuffix), "_", " ")
		out = append(out, Credential{Name: name, Status: status})
	}
	return out
}
