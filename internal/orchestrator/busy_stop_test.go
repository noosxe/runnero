package orchestrator_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/noosxe/runnero/internal/db"
	"github.com/noosxe/runnero/internal/orchestrator"
	"github.com/noosxe/runnero/internal/provider"
	"github.com/noosxe/runnero/internal/server"
)

// RUN-319: stopping a runner that has a job waits for the job to be cancelled,
// so it must not happen under the lock that spawning needs.
func TestLifetimeStopDoesNotBlockProvisioning(t *testing.T) {
	ctx := context.Background()
	pool := db.RunnerPool{
		ID: 319, Name: "slow-stop-pool", Provider: "github", Scope: "repo",
		AuthProfileID: 10, MaxConcurrency: 5, MaxRunnerLifetimeSeconds: 60,
	}
	repo := &mockPoolRepo{pools: []db.RunnerPool{pool}, targets: map[int64][]string{pool.ID: {"https://github.com/owner/repo"}}}

	stopping, release := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var stopped []string
	engine := &orchestrator.MockContainerProvider{
		TerminateRunnerFn: func(_ context.Context, id string) error {
			mu.Lock()
			stopped = append(stopped, id)
			mu.Unlock()
			close(stopping)
			<-release
			return nil
		},
		PingFn: func(context.Context) error { return nil },
	}
	reconciler := orchestrator.NewReconciler(engine)
	ctrl := orchestrator.NewPoolController(orchestrator.ControllerOptions{
		DB: repo, ContainerEngine: engine, Reconciler: reconciler,
		ProviderResolver: &mockGitProviderResolver{providers: map[int64]provider.GitProvider{10: &mockGitProvider{}}},
	})
	// A stopped controller ignores events and reconcile calls.
	if err := ctrl.Boot(ctx); err != nil {
		t.Fatalf("Boot failed: %v", err)
	}
	now := time.Now().UTC()
	reconciler.TrackRunner(orchestrator.RunnerStatus{
		PoolID: pool.ID, ID: "hung", Name: "hung", PoolName: pool.Name, State: "running",
		IsBusy: true, SpawnedAt: now.Add(-time.Hour), BusySince: now.Add(-time.Hour),
	})

	done := make(chan error, 1)
	go func() { done <- ctrl.CheckHungRunners(ctx) }()
	<-stopping

	// While the stop is in flight, work that needs the provisioning lock runs:
	// the runner's own die event, which is left to the stop, and another check,
	// which does not stop it again.
	unblocked := make(chan struct{})
	go func() {
		defer close(unblocked)
		if err := ctrl.HandleContainerEvent(ctx, orchestrator.ContainerEvent{
			Action: "die", ContainerID: "hung", PoolID: pool.ID, PoolName: pool.Name,
		}); err != nil {
			t.Errorf("HandleContainerEvent failed: %v", err)
		}
		if err := ctrl.CheckHungRunners(ctx); err != nil {
			t.Errorf("CheckHungRunners failed: %v", err)
		}
	}()
	select {
	case <-unblocked:
	case <-time.After(10 * time.Second):
		t.Fatal("the lifetime stop holds the provisioning lock")
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("CheckHungRunners failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(stopped) != 1 {
		t.Errorf("expected exactly one stop, got %v", stopped)
	}
}

// RUN-319: a hard drain stops all runners at once, so deleting a pool costs one
// runner stop, not one per busy runner.
func TestHardDrainStopsRunnersInParallel(t *testing.T) {
	ctx := context.Background()
	const runners = 3
	var arrived sync.WaitGroup
	arrived.Add(runners)
	all := make(chan struct{})
	go func() {
		arrived.Wait()
		close(all)
	}()
	engine := &orchestrator.MockContainerProvider{
		TerminateRunnerFn: func(context.Context, string) error {
			arrived.Done()
			select {
			case <-all:
			case <-time.After(10 * time.Second):
				t.Error("runner stops are not parallel")
			}
			return nil
		},
		PingFn: func(context.Context) error { return nil },
	}
	reconciler := orchestrator.NewReconciler(engine)
	ctrl := orchestrator.NewPoolController(orchestrator.ControllerOptions{
		DB: &mockPoolRepo{}, ContainerEngine: engine, Reconciler: reconciler,
	})
	for _, id := range []string{"a", "b", "c"} {
		reconciler.TrackRunner(orchestrator.RunnerStatus{
			PoolID: 7, ID: id, Name: id, PoolName: "doomed", State: "running", IsBusy: true,
		})
	}

	ctrl.DrainPool(ctx, 7, "doomed", 0, false)

	if got := len(reconciler.TrackedPoolRunners(7)); got != 0 {
		t.Errorf("expected every runner untracked, got %d", got)
	}
}

// RUN-319: the loop waits for lifetime stops, so the heartbeat limit allows one
// stop on top, and no more: a stop that never returns must still show.
func TestLifetimeStopHeartbeatAllowance(t *testing.T) {
	ctx := context.Background()
	pool := db.RunnerPool{
		ID: 320, Name: "heartbeat-pool", Provider: "github", Scope: "repo",
		AuthProfileID: 10, MaxConcurrency: 5, MaxRunnerLifetimeSeconds: 60,
	}
	repo := &mockPoolRepo{pools: []db.RunnerPool{pool}, targets: map[int64][]string{pool.ID: {"https://github.com/owner/repo"}}}

	now := time.Now().UTC()
	hung := orchestrator.RunnerStatus{
		PoolID: pool.ID, ID: "hung", Name: "hung", PoolName: pool.Name, State: "running",
		IsBusy: true, SpawnedAt: now.Add(-time.Hour), BusySince: now.Add(-time.Hour),
	}
	stopping, release := make(chan struct{}), make(chan struct{})
	engine := &orchestrator.MockContainerProvider{
		AuditRunnersFn: func(context.Context) ([]orchestrator.RunnerStatus, error) {
			return []orchestrator.RunnerStatus{hung}, nil
		},
		TerminateRunnerFn: func(context.Context, string) error {
			close(stopping)
			<-release
			return nil
		},
		PingFn: func(context.Context) error { return nil },
	}
	reconciler := orchestrator.NewReconciler(engine)
	ctrl := orchestrator.NewPoolController(orchestrator.ControllerOptions{
		DB: repo, ContainerEngine: engine, Reconciler: reconciler,
		ProviderResolver: &mockGitProviderResolver{providers: map[int64]provider.GitProvider{10: &mockGitProvider{}}},
	})
	// A stopped controller ignores events and reconcile calls.
	if err := ctrl.Boot(ctx); err != nil {
		t.Fatalf("Boot failed: %v", err)
	}
	reconciler.TrackRunner(hung)
	probe := ctrl.ReadinessCheck()
	expect := func(age time.Duration, want server.Status) {
		t.Helper()
		ctrl.AgeHeartbeatForTest(age)
		if got := probe.Check(ctx); got != want {
			t.Errorf("heartbeat %s old: status %v, want %v", age, got, want)
		}
	}

	done := make(chan error, 1)
	go func() { done <- ctrl.Reconcile(ctx) }()
	select {
	case <-stopping:
	case err := <-done:
		t.Fatalf("Reconcile returned without stopping the runner: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("no lifetime stop")
	}
	expect(45*time.Second, server.StatusOK)
	expect(61*time.Second, server.StatusDegraded)

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	if got := probe.Check(ctx); got != server.StatusOK {
		t.Errorf("after the stops returned: status %v, want ok", got)
	}
	expect(31*time.Second, server.StatusDegraded)
}
