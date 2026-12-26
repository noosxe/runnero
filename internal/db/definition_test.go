package db

import (
	"database/sql"
	"maps"
	"reflect"
	"slices"
	"testing"
	"time"
)

// TestPoolDefinitionCoversEveryColumn: a new column of runner_pools has to be
// sorted into what runners are started with and what only steers the control
// loop, so that idle runners are replaced when it should be.
func TestPoolDefinitionCoversEveryColumn(t *testing.T) {
	started := []string{
		"Provider", "Scope", "AuthProfileID", "Labels", "RunnerImage", "AllowDocker",
		"CpuLimit", "MemoryLimit", "MemorySwapLimit", "PidsLimit",
	}
	steering := []string{
		"ID", "Name", "MinIdleRunners", "MaxConcurrency", "MaxRunnerLifetimeSeconds",
		"PollFallback", "PollIntervalSeconds", "CreatedAt", "UpdatedAt",
	}
	changed := map[reflect.Type]any{
		reflect.TypeFor[int64]():          int64(7),
		reflect.TypeFor[string]():         "x",
		reflect.TypeFor[bool]():           true,
		reflect.TypeFor[sql.NullString](): sql.NullString{String: "x", Valid: true},
		reflect.TypeFor[sql.NullInt64]():  sql.NullInt64{Int64: 7, Valid: true},
		reflect.TypeFor[time.Time]():      time.Unix(1, 0),
	}
	targets := []string{"https://github.com/o/r"}
	base := RunnerPool{}.Definition(targets)
	for field := range reflect.TypeFor[RunnerPool]().Fields() {
		pool := RunnerPool{}
		value, ok := changed[field.Type]
		if !ok {
			t.Fatalf("%s: no test value for %s", field.Name, field.Type)
		}
		reflect.ValueOf(&pool).Elem().FieldByIndex(field.Index).Set(reflect.ValueOf(value))
		differs := pool.Definition(targets) != base
		switch {
		case slices.Contains(started, field.Name):
			if !differs {
				t.Errorf("%s: a change must change the definition", field.Name)
			}
		case slices.Contains(steering, field.Name):
			if differs {
				t.Errorf("%s: a change must not replace runners", field.Name)
			}
		default:
			t.Errorf("new column %s: add it to Definition or to the steering settings", field.Name)
		}
	}
}

func TestPoolDefinition(t *testing.T) {
	pool := RunnerPool{Labels: "a,b"}
	base := pool.Definition([]string{"one", "two"})
	// Order and encoding of labels and targets do not matter.
	same := RunnerPool{Labels: `["b","a"]`}
	if got := same.Definition([]string{"two", "one"}); got != base {
		t.Errorf("the same labels and targets gave %q and %q", base, got)
	}
	if pool.Definition([]string{"one"}) == base {
		t.Errorf("a removed target must change the definition")
	}
	outdated := map[string]bool{
		"": false, "0:abc": false, base: false, pool.Definition(nil): true,
	}
	for _, started := range slices.Sorted(maps.Keys(outdated)) {
		if got := DefinitionOutdated(started, base); got != outdated[started] {
			t.Errorf("DefinitionOutdated(%q) = %v", started, got)
		}
	}
}

// TestPoolDefinitionIsPinned: runners carry the definition of the version that
// started them. If this value changes, every idle runner is replaced on an
// upgrade, so definitionVersion has to change with it.
func TestPoolDefinitionIsPinned(t *testing.T) {
	pool := RunnerPool{
		Provider: "github", Scope: "repo", AuthProfileID: 3, Labels: "self-hosted,linux",
		RunnerImage: "example.com/runner:1", AllowDocker: true,
		CpuLimit:        sql.NullString{String: "2", Valid: true},
		MemoryLimit:     sql.NullString{String: "4g", Valid: true},
		MemorySwapLimit: sql.NullString{String: "6g", Valid: true},
		PidsLimit:       sql.NullInt64{Int64: 512, Valid: true},
	}
	targets := []string{"https://github.com/o/b", "https://github.com/o/a"}
	if got, want := pool.Definition(targets), "1:0dac95fac0b96bba87a6edef0f04d1c5"; got != want {
		t.Errorf("Definition = %q, want %q", got, want)
	}
}
