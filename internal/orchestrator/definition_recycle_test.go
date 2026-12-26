package orchestrator_test

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/noosxe/runnero/internal/db"
	"github.com/noosxe/runnero/internal/orchestrator"
	"github.com/noosxe/runnero/internal/provider"
)

// TestReconcileReplacesRunnersOfAnOlderDefinition: a change made while the
// supervisor was not told, as by an import, replaces the idle runners started
// with the older definition, whether it was running then or not.
func TestReconcileReplacesRunnersOfAnOlderDefinition(t *testing.T) {
	const poolID = 601
	targets := []string{"https://github.com/o/r"}
	pool := db.RunnerPool{
		ID: poolID, Name: "p", Provider: "github", Scope: "repo", AuthProfileID: 1,
		MinIdleRunners: 3, MaxConcurrency: 6, Labels: "self-hosted,linux", RunnerImage: "example.com/runner:2",
	}
	before := pool
	before.RunnerImage = "example.com/runner:1"
	current, older := pool.Definition(targets), before.Definition(targets)

	runner := func(id, definition string) orchestrator.RunnerStatus {
		return orchestrator.RunnerStatus{
			PoolID: poolID, PoolName: "p", ID: id, Name: "runnero-p-" + id, State: "running",
			TargetURL: targets[0], Definition: definition,
		}
	}
	var mu sync.Mutex
	live := []orchestrator.RunnerStatus{
		runner("old", older),
		runner("old-target", pool.Definition(append([]string{"https://github.com/o/removed"}, targets...))),
		runner("old-busy", older),
		// Started by a version that did not mark its runners.
		runner("unmarked", ""),
		runner("current", current),
	}
	spawned := 0
	engine := &orchestrator.MockContainerProvider{}
	engine.AuditRunnersFn = func(context.Context) ([]orchestrator.RunnerStatus, error) {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(live), nil
	}
	engine.SpawnRunnerFn = func(_ context.Context, config orchestrator.RunnerConfig) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		spawned++
		id := fmt.Sprintf("new-%d", spawned)
		live = append(live, runner(id, config.Definition))
		return id, nil
	}
	engine.TerminateRunnerFn = func(_ context.Context, id string) error {
		mu.Lock()
		defer mu.Unlock()
		live = slices.DeleteFunc(live, func(r orchestrator.RunnerStatus) bool { return r.ID == id })
		return nil
	}

	ctx := context.Background()
	repo := &mockPoolRepo{pools: []db.RunnerPool{pool}, targets: map[int64][]string{poolID: targets}}
	reconciler := orchestrator.NewReconciler(engine)
	controller := orchestrator.NewPoolController(orchestrator.ControllerOptions{
		DB:               repo,
		ContainerEngine:  engine,
		Reconciler:       reconciler,
		ProviderResolver: &mockGitProviderResolver{providers: map[int64]provider.GitProvider{1: &provider.MockProvider{}}},
	})
	if _, err := reconciler.RebuildState(ctx); err != nil {
		t.Fatalf("RebuildState: %v", err)
	}
	reconciler.MarkRunnerBusy("old-busy", true)

	ids := func() []string {
		mu.Lock()
		defer mu.Unlock()
		var out []string
		for _, r := range live {
			out = append(out, r.ID)
		}
		slices.Sort(out)
		return out
	}
	reconcile := func() {
		t.Helper()
		if err := controller.Reconcile(ctx); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
	}

	// A restarted supervisor adopts the runners.
	if err := controller.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	reconcile()
	if got, want := ids(), []string{"current", "new-1", "old-busy", "unmarked"}; !slices.Equal(got, want) {
		t.Fatalf("after a restart, runners = %v, want %v", got, want)
	}

	// The definition changes while it runs.
	repo.pools[0].AllowDocker = true
	reconcile()
	if got, want := ids(), []string{"new-2", "new-3", "old-busy", "unmarked"}; !slices.Equal(got, want) {
		t.Fatalf("after a change, runners = %v, want %v", got, want)
	}

	// Nothing more to replace.
	reconcile()
	if got, want := ids(), []string{"new-2", "new-3", "old-busy", "unmarked"}; !slices.Equal(got, want) {
		t.Errorf("runners = %v, want them left as %v", got, want)
	}
}
