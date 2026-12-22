package orchestrator_test

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/noosxe/runnero/internal/db"
	"github.com/noosxe/runnero/internal/orchestrator"
	"github.com/noosxe/runnero/internal/provider"
)

// editablePoolRepo is a pool repository whose pools change while reconciles
// run, as they do under the pool RPCs.
type editablePoolRepo struct {
	mu sync.Mutex
	mockPoolRepo
}

func (r *editablePoolRepo) set(pools ...db.RunnerPool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pools = pools
}

// fail makes listing the pools fail with err, until it is nil again.
func (r *editablePoolRepo) fail(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = err
}

// remove deletes a pool the way DeletePool does, leaving a tombstone.
func (r *editablePoolRepo) remove(id int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pools = slices.DeleteFunc(slices.Clone(r.pools), func(p db.RunnerPool) bool { return p.ID == id })
	r.tombstones[id] = true
}

func (r *editablePoolRepo) ListRunnerPools(ctx context.Context) ([]db.RunnerPool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.mockPoolRepo.ListRunnerPools(ctx)
}

func (r *editablePoolRepo) PoolTombstoneExists(ctx context.Context, poolID int64) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.mockPoolRepo.PoolTombstoneExists(ctx, poolID)
}

// engineGate holds the next engine call that reaches it until released.
type engineGate struct {
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func newEngineGate() *engineGate {
	return &engineGate{entered: make(chan struct{}), release: make(chan struct{})}
}

func (g *engineGate) pass() {
	if g.armed.CompareAndSwap(true, false) {
		close(g.entered)
		<-g.release
	}
}

func (g *engineGate) await(t *testing.T) {
	t.Helper()
	select {
	case <-g.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the held engine call never happened")
	}
}

type scheduleFixture struct {
	ctrl       *orchestrator.PoolController
	engine     *orchestrator.MockContainerProvider
	reconciler *orchestrator.Reconciler
	repo       *editablePoolRepo

	audit, spawn, removal *engineGate
	audits, removals      atomic.Int32
	dataDir               string

	mu   sync.Mutex
	live []orchestrator.RunnerStatus
}

// newScheduleFixture returns a booted controller without any pool or runner.
func newScheduleFixture(t *testing.T, options ...func(*orchestrator.ControllerOptions)) *scheduleFixture {
	t.Helper()
	f := &scheduleFixture{
		repo:    &editablePoolRepo{mockPoolRepo: mockPoolRepo{tombstones: map[int64]bool{}, targets: map[int64][]string{}}},
		audit:   newEngineGate(),
		spawn:   newEngineGate(),
		removal: newEngineGate(),
		dataDir: t.TempDir(),
	}
	for id := int64(1); id <= 3; id++ {
		f.repo.targets[id] = []string{"https://github.com/acme/widgets"}
	}
	engine := &orchestrator.MockContainerProvider{
		AuditRunnersFn: func(ctx context.Context) ([]orchestrator.RunnerStatus, error) {
			f.audits.Add(1)
			f.mu.Lock()
			live := slices.Clone(f.live)
			f.mu.Unlock()
			f.audit.pass()
			return live, nil
		},
		SpawnRunnerFn: func(ctx context.Context, cfg orchestrator.RunnerConfig) (string, error) {
			f.spawn.pass()
			id := "id-" + cfg.Name
			f.mu.Lock()
			defer f.mu.Unlock()
			f.live = append(f.live, orchestrator.RunnerStatus{
				ID: id, Name: cfg.Name, PoolID: cfg.PoolID, PoolName: cfg.PoolName,
				State: "running", SpawnedAt: time.Now(),
			})
			return id, nil
		},
		TerminateRunnerFn: func(ctx context.Context, id string) error {
			f.removals.Add(1)
			f.removal.pass()
			f.mu.Lock()
			defer f.mu.Unlock()
			f.live = slices.DeleteFunc(f.live, func(r orchestrator.RunnerStatus) bool { return r.ID == id })
			return nil
		},
	}
	f.engine = engine
	f.reconciler = orchestrator.NewReconciler(engine)
	opts := orchestrator.ControllerOptions{
		DB:               f.repo,
		ContainerEngine:  engine,
		Reconciler:       f.reconciler,
		ProviderResolver: &mockGitProviderResolver{providers: map[int64]provider.GitProvider{1: &mockGitProvider{}}},
		DataDir:          f.dataDir,
		RemovalLog:       orchestrator.NewRemovalLogger(f.dataDir, "bootid42"),
	}
	for _, o := range options {
		o(&opts)
	}
	f.ctrl = orchestrator.NewPoolController(opts)
	if err := f.ctrl.Boot(context.Background()); err != nil {
		t.Fatalf("Boot failed: %v", err)
	}
	f.audits.Store(0)
	return f
}

func schedPool(id int64, minIdle int64) db.RunnerPool {
	return db.RunnerPool{ID: id, Name: "sched-pool", Provider: "github", Scope: "repo", AuthProfileID: 1, MinIdleRunners: minIdle, MaxConcurrency: 8}
}

func (f *scheduleFixture) running(poolID int64) int {
	n := 0
	for _, r := range f.reconciler.TrackedPoolRunners(poolID) {
		if r.State == "running" {
			n++
		}
	}
	return n
}

// converge runs the scheduled reconcile and waits for it.
func (f *scheduleFixture) converge() {
	f.ctrl.ScheduleReconcile()
	f.ctrl.WaitForBackgroundForTest()
}

// A request made while a cycle that has already read the pools is running must
// cause another one.
func TestScheduledReconcileIsNotLostWhileOneRuns(t *testing.T) {
	f := newScheduleFixture(t)
	first, second := schedPool(1, 1), schedPool(2, 1)
	second.Name = "second-pool"

	f.repo.set(first)
	f.spawn.armed.Store(true)
	f.ctrl.ScheduleReconcile()
	f.spawn.await(t)

	f.repo.set(first, second)
	f.ctrl.ScheduleReconcile() // returns although the cycle is still held
	close(f.spawn.release)
	f.ctrl.WaitForBackgroundForTest()

	if got := f.running(2); got != 1 {
		t.Errorf("the pool added mid-cycle must be provisioned, got %d runners", got)
	}
}

func TestScheduledReconcilesCoalesce(t *testing.T) {
	f := newScheduleFixture(t)
	f.audit.armed.Store(true)
	f.ctrl.ScheduleReconcile()
	f.audit.await(t)

	for range 50 {
		f.ctrl.ScheduleReconcile()
	}
	close(f.audit.release)
	f.ctrl.WaitForBackgroundForTest()

	if got := f.audits.Load(); got != 2 {
		t.Errorf("requests made during a cycle must cause exactly one more, got %d cycles", got)
	}
}

func TestScheduledReconcileConvergesPoolChanges(t *testing.T) {
	f := newScheduleFixture(t)

	for _, minIdle := range []int64{2, 3, 1} {
		f.repo.set(schedPool(1, minIdle))
		f.converge()
		if got := f.running(1); got != int(minIdle) {
			t.Fatalf("min_idle %d: got %d runners", minIdle, got)
		}
	}

	// Deleted, then recreated under the same name before the drain has run.
	f.repo.remove(1)
	f.ctrl.SchedulePoolDrain(1, "sched-pool", 0, false)
	f.repo.set(schedPool(2, 1))
	f.ctrl.ScheduleReconcile()
	f.ctrl.WaitForBackgroundForTest()

	if old, current := f.running(1), f.running(2); old != 0 || current != 1 {
		t.Errorf("want only the new pool's runner, got %d of the deleted pool and %d of the new one", old, current)
	}
}

// A reconcile that runs while a deleted pool's drain is in flight must not
// drain the pool itself: it knows neither the drain mode nor the lifetime.
func TestReconcileLeavesDeletedPoolToItsScheduledDrain(t *testing.T) {
	f := newScheduleFixture(t)
	f.repo.set(schedPool(1, 2))
	f.converge()
	busy := f.reconciler.TrackedPoolRunners(1)[0]
	f.reconciler.MarkRunnerBusy(busy.ID, true)
	f.removals.Store(0)

	f.repo.remove(1)
	f.removal.armed.Store(true)
	f.ctrl.SchedulePoolDrain(1, "sched-pool", 8*time.Hour, true)
	f.removal.await(t)

	if err := f.ctrl.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	if got := f.removals.Load(); got != 1 {
		t.Errorf("the reconcile must not remove anything itself, got %d removals", got)
	}
	close(f.removal.release)
	f.ctrl.WaitForBackgroundForTest()

	if got := f.running(1); got != 1 {
		t.Errorf("graceful drain must leave the busy runner alone, got %d runners", got)
	}
	if got := f.ctrl.DrainLimitForTest(1); got != 8*time.Hour {
		t.Errorf("drain backstop must be the pool's lifetime, got %v", got)
	}
}

// A reconcile that read the pools before the delete may still spawn for the
// pool after its drain has looked at the runners.
func TestScheduledDrainRemovesRunnersSpawnedMeanwhile(t *testing.T) {
	for _, graceful := range []bool{false, true} {
		t.Run(map[bool]string{false: "hard", true: "graceful"}[graceful], func(t *testing.T) {
			f := newScheduleFixture(t)
			f.repo.set(schedPool(1, 2))
			f.converge()
			busy := f.reconciler.TrackedPoolRunners(1)[0]
			f.reconciler.MarkRunnerBusy(busy.ID, true)

			// The next cycle replaces the busy runner's standby.
			f.spawn.armed.Store(true)
			f.ctrl.ScheduleReconcile()
			f.spawn.await(t)

			f.repo.remove(1)
			f.removal.armed.Store(true)
			f.ctrl.SchedulePoolDrain(1, "sched-pool", 0, graceful)
			f.removal.await(t) // the drain has looked at the runners
			close(f.removal.release)
			close(f.spawn.release)
			f.ctrl.WaitForBackgroundForTest()

			want := 0
			if graceful {
				want = 1 // the busy runner
			}
			if got := f.running(1); got != want {
				t.Errorf("want %d runners left, got %d", want, got)
			}
		})
	}
}

// Shutdown with a reconcile scheduled and waiting for the lock: it must be
// waited for, and must spawn nothing.
func TestShutdownWithScheduledReconcilePending(t *testing.T) {
	f := newScheduleFixture(t)
	first, second := schedPool(1, 1), schedPool(2, 1)
	second.Name = "second-pool"

	// A cycle outside the background work holds the lock.
	f.repo.set(first)
	f.spawn.armed.Store(true)
	held := make(chan error, 1)
	go func() { held <- f.ctrl.Reconcile(context.Background()) }()
	f.spawn.await(t)

	f.repo.set(first, second)
	f.ctrl.ScheduleReconcile()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- f.ctrl.GracefulShutdown(ctx) }()
	<-f.ctrl.BackgroundDoneForTest()
	close(f.spawn.release)

	if err := <-stopped; err != nil {
		t.Fatalf("GracefulShutdown failed: %v", err)
	}
	if err := <-held; err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	// Shutdown has removed the idle runners since, so ask the engine what was
	// ever spawned.
	for _, cfg := range f.engine.SpawnedRunners {
		if cfg.PoolID == second.ID {
			t.Errorf("a reconcile pending at shutdown must spawn nothing, spawned %s", cfg.Name)
		}
	}

	// Later requests are dropped.
	f.ctrl.ScheduleReconcile()
	f.ctrl.SchedulePoolDrain(1, "sched-pool", 0, false)
	f.ctrl.WaitForBackgroundForTest()
}

// A pool no reconcile has reached yet is not reported ready while one is due.
func TestPoolDiagnosticsWhileReconcileIsPending(t *testing.T) {
	f := newScheduleFixture(t)
	f.audit.armed.Store(true)
	f.ctrl.ScheduleReconcile()
	f.audit.await(t)

	f.repo.set(schedPool(1, 1))
	f.ctrl.ScheduleReconcile()
	if got := f.ctrl.PoolDiagnostics(1); got.HealthStatus != string(orchestrator.HealthProvisioning) {
		t.Errorf("new pool must show as provisioning, got %+v", got)
	}

	close(f.audit.release)
	f.ctrl.WaitForBackgroundForTest()
	after := f.ctrl.PoolDiagnostics(1)
	if after.HealthStatus != string(orchestrator.HealthHealthy) {
		t.Errorf("provisioned pool must show as healthy, got %+v", after)
	}
}
