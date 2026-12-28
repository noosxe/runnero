package orchestrator_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/noosxe/runnero/internal/db"
	"github.com/noosxe/runnero/internal/orchestrator"
	"github.com/noosxe/runnero/internal/provider"
)

// A runner adopted after a restart is in an unknown state until something
// shows what it is doing (docs/19 §2.6). Nothing may stop it as idle before.

const (
	adoptedBusy  = "cnt-runnero-restart-pool-busy"
	adoptedIdle1 = "cnt-runnero-restart-pool-idle1"
	adoptedIdle2 = "cnt-runnero-restart-pool-idle2"
)

// showAdopted records evidence of what each adopted runner is doing, as a
// runner listing or a webhook would: busy where the engine listing says so,
// idle otherwise. Tests about runners whose state is known start from it.
func showAdopted(t *testing.T, rec *orchestrator.Reconciler) {
	t.Helper()
	report, err := rec.Audit(context.Background())
	if err != nil {
		t.Fatalf("Audit: %v", err)
	}
	for _, r := range report.Adopted {
		rec.MarkRunnerBusy(r.ID, r.IsBusy)
	}
}

// idleCapable gives the mock the deregistration that reports whether the
// provider really removed the registration, as the GitHub provider does.
type idleCapable struct{ *mockGitProvider }

func (p idleCapable) DeregisterIdleRunner(ctx context.Context, scope provider.RegistrationScope, targetURL, runnerName string) error {
	return p.DeregisterRunner(ctx, scope, targetURL, runnerName)
}

// drainShutdown runs GracefulShutdown in the background with a short poll and
// returns a channel that is closed once it returns.
func drainShutdown(t *testing.T, ctrl *orchestrator.PoolController) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := ctrl.GracefulShutdown(context.Background()); err != nil {
			t.Errorf("GracefulShutdown: %v", err)
		}
	}()
	return done
}

func (h *restartHarness) drainLifetime(timeout time.Duration) *orchestrator.PoolController {
	h.t.Helper()
	ctrl := orchestrator.NewPoolController(orchestrator.ControllerOptions{
		DB:                   h.repo,
		ContainerEngine:      h.engine,
		ProviderResolver:     &mockGitProviderResolver{providers: map[int64]provider.GitProvider{1: h.provider()}},
		Reconciler:           orchestrator.NewReconciler(h.engine),
		GlobalMaxRunners:     10,
		Interval:             time.Hour,
		ShutdownTimeout:      timeout,
		ShutdownPollInterval: 10 * time.Millisecond,
	})
	if err := ctrl.Boot(context.Background()); err != nil {
		h.t.Fatalf("Boot failed: %v", err)
	}
	return ctrl
}

// hasJob makes the engine look into containers: true for those named, false for
// the other ones.
func (h *restartHarness) hasJob(busy ...string) {
	h.engine.RunnerHasJobFn = func(_ context.Context, id string) (bool, error) {
		return slices.Contains(busy, id), nil
	}
}

func (h *restartHarness) deletePool() {
	h.repo.pools = nil
	h.repo.targets = nil
}

func TestAdopted_DrainShutdownWaitsForUnknownRunners(t *testing.T) {
	h := newRestartHarness(t)
	h.prov.listErr = errors.New("503")
	ctrl := h.drainLifetime(time.Second)

	done := drainShutdown(t, ctrl)
	time.Sleep(300 * time.Millisecond)
	if got := h.terminatedIDs(); len(got) != 0 {
		t.Errorf("runners in an unknown state were stopped before the drain timeout: %v", got)
	}
	<-done
	// The timeout stays the last word.
	if got := h.terminatedIDs(); len(got) != 3 {
		t.Errorf("terminated after the timeout = %v, want all 3", got)
	}
}

func TestAdopted_DrainShutdownLooksIntoTheContainer(t *testing.T) {
	h := newRestartHarness(t)
	h.prov.listErr = errors.New("503")
	h.hasJob(adoptedBusy)
	ctrl := h.drainLifetime(time.Second)

	done := drainShutdown(t, ctrl)
	time.Sleep(300 * time.Millisecond)
	got := h.terminatedIDs()
	slices.Sort(got)
	if want := []string{adoptedIdle1, adoptedIdle2}; !slices.Equal(got, want) {
		t.Errorf("stopped before the drain timeout = %v, want %v", got, want)
	}
	<-done
}

// The provider may know of a job the container does not show yet.
func TestAdopted_DrainShutdownHonoursBusyVetoForUnknownRunner(t *testing.T) {
	h := newRestartHarness(t)
	h.prov.listErr = errors.New("503")
	h.prov.deregErrByName = map[string]error{"runnero-restart-pool-busy": provider.ErrRunnerBusy}
	h.hasJob()
	h.gitProv = idleCapable{h.prov}
	ctrl := h.drainLifetime(time.Second)

	done := drainShutdown(t, ctrl)
	time.Sleep(300 * time.Millisecond)
	if slices.Contains(h.terminatedIDs(), adoptedBusy) {
		t.Error("runner the provider calls busy was stopped before the drain timeout")
	}
	<-done
}

func TestAdopted_DeletedPoolKeepsBusyRunner(t *testing.T) {
	h := newRestartHarness(t)
	h.prov.listErr = errors.New("503")
	ctrl, _ := h.lifetime(nil)

	h.deletePool()
	ctrl.DrainPool(context.Background(), h.pool.ID, h.pool.Name, 0, true)
	if err := ctrl.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if got := h.terminatedIDs(); len(got) != 0 {
		t.Errorf("drain stopped runners whose state nothing shows: %v", got)
	}
}

// The provider listing answers, but a deleted pool is not asked about again:
// the removed-pool drain after a restart (RUN-351).
func TestAdopted_PoolGoneAtRestartKeepsBusyRunner(t *testing.T) {
	h := newRestartHarness(t)
	h.deletePool()
	h.repo.tombstones = map[int64]bool{h.pool.ID: true}
	h.hasJob(adoptedBusy)
	ctrl, reconciler := h.lifetime(nil)
	if err := ctrl.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	got := h.terminatedIDs()
	slices.Sort(got)
	if want := []string{adoptedIdle1, adoptedIdle2}; !slices.Equal(got, want) {
		t.Errorf("terminated = %v, want the idle runners %v", got, want)
	}
	if !busyOf(reconciler, h.pool.ID, "runnero-restart-pool-busy") {
		t.Error("runner with a job must be tracked as busy")
	}
	if limit := ctrl.DrainLimitForTest(h.pool.ID); limit == 0 {
		t.Error("the busy runner of a deleted pool has no lifetime backstop")
	}
}

// Without its pool there is nothing to ask the provider with, so the credential
// being gone changes nothing: the container decides.
func TestAdopted_DeletedPoolCredentialGone(t *testing.T) {
	h := newRestartHarness(t)
	h.deletePool()
	h.repo.tombstones = map[int64]bool{h.pool.ID: true}
	var answers bool
	h.engine.RunnerHasJobFn = func(_ context.Context, id string) (bool, error) {
		if !answers {
			return false, errors.New("no runner agent in the container")
		}
		return id == adoptedBusy, nil
	}
	reconciler := orchestrator.NewReconciler(h.engine)
	ctrl := orchestrator.NewPoolController(orchestrator.ControllerOptions{
		DB:               h.repo,
		ContainerEngine:  h.engine,
		ProviderResolver: &mockGitProviderResolver{},
		Reconciler:       reconciler,
		Interval:         time.Hour,
	})
	ctx := context.Background()
	if err := ctrl.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	for range 2 {
		if err := ctrl.Reconcile(ctx); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
	}
	if got := h.terminatedIDs(); len(got) != 0 {
		t.Fatalf("stopped runners nothing could say anything about: %v", got)
	}

	answers = true
	if err := ctrl.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	got := h.terminatedIDs()
	slices.Sort(got)
	if want := []string{adoptedIdle1, adoptedIdle2}; !slices.Equal(got, want) {
		t.Errorf("terminated once the containers answered = %v, want %v", got, want)
	}
}

// A standby can wait for hours before its job, so the spawn time says nothing
// about how long that job has run. The deleted pool's lifetime limit counts
// from when the job was seen, not from the spawn, which would end it at once.
func TestAdopted_DeletedPoolKeepsOldRunnersJob(t *testing.T) {
	h := newRestartHarness(t)
	for id, r := range h.live {
		r.SpawnedAt = time.Now().Add(-orchestrator.DefaultDrainBackstop - time.Hour)
		h.live[id] = r
	}
	h.prov.listErr = errors.New("503")
	h.hasJob(adoptedBusy)
	ctrl, _ := h.lifetime(nil)

	h.deletePool()
	ctrl.DrainPool(context.Background(), h.pool.ID, h.pool.Name, 0, true)
	if err := ctrl.CheckHungRunners(context.Background()); err != nil {
		t.Fatalf("CheckHungRunners: %v", err)
	}
	if slices.Contains(h.terminatedIDs(), adoptedBusy) {
		t.Error("job was ended by a lifetime limit counted from the spawn")
	}
}

// A job can reach a runner while its drain is under way.
func TestAdopted_DeletedPoolLooksAgainBeforeTheStop(t *testing.T) {
	h := newRestartHarness(t)
	h.prov.listErr = errors.New("503")
	ctrl, _ := h.lifetime(nil)
	var looks int
	h.engine.RunnerHasJobFn = func(_ context.Context, id string) (bool, error) {
		if id != adoptedBusy {
			return false, nil
		}
		looks++
		return looks > 1, nil
	}

	h.deletePool()
	ctrl.DrainPool(context.Background(), h.pool.ID, h.pool.Name, 0, true)
	if slices.Contains(h.terminatedIDs(), adoptedBusy) {
		t.Error("runner that got a job before its stop was stopped")
	}
}

func TestAdopted_UnknownRunnerConfirmedIdleIsDrained(t *testing.T) {
	h := newRestartHarness(t)
	h.pool.MinIdleRunners = 0
	h.repo.pools = []db.RunnerPool{h.pool}
	h.prov.listErr = errors.New("503")
	ctrl, _ := h.lifetime(nil)
	ctx := context.Background()
	if err := ctrl.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if got := h.terminatedIDs(); len(got) != 0 {
		t.Fatalf("scale-down stopped runners in an unknown state: %v", got)
	}

	h.prov.listErr = nil
	if err := ctrl.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	got := h.terminatedIDs()
	slices.Sort(got)
	if want := []string{adoptedIdle1, adoptedIdle2}; !slices.Equal(got, want) {
		t.Errorf("terminated = %v, want %v", got, want)
	}
}

// Runners in an unknown state count as standbys for min_idle, so a restart
// while the provider cannot be listed starts no second set of them, and they
// are not reported as idle.
func TestAdopted_UnknownRunnersKeepPoolSize(t *testing.T) {
	h := newRestartHarness(t)
	h.prov.listErr = errors.New("503")
	ctrl, _ := h.lifetime(nil)
	for range 2 {
		if err := ctrl.Reconcile(context.Background()); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
	}
	if n := len(h.engine.SpawnedRunners); n != 0 {
		t.Errorf("spawned %d runners beside the adopted ones", n)
	}
	if busy, idle := ctrl.PoolStats(h.pool.ID); busy != 0 || idle != 0 {
		t.Errorf("PoolStats = busy %d idle %d, want neither claimed", busy, idle)
	}
	for _, r := range ctrl.PoolRunners(h.pool.ID) {
		if !r.StateUnknown {
			t.Errorf("runner %s not reported as unknown", r.Name)
		}
	}
	if busy, idle := ctrl.SystemRunnerStats(); busy != 0 || idle != 0 {
		t.Errorf("SystemRunnerStats = busy %d idle %d, want neither claimed", busy, idle)
	}
}

// A runner whose stop fails after its registration was removed is still known
// to be idle when the next audit lists it again, so the stop is retried.
func TestAdopted_FailedStopIsRetried(t *testing.T) {
	h := newRestartHarness(t)
	h.pool.MinIdleRunners = 0
	h.repo.pools = []db.RunnerPool{h.pool}
	stop := h.engine.TerminateRunnerFn
	failed := false
	h.engine.TerminateRunnerFn = func(ctx context.Context, id string) error {
		if id == adoptedIdle1 && !failed {
			failed = true
			return errors.New("engine unavailable")
		}
		return stop(ctx, id)
	}
	ctrl, _ := h.lifetime(nil)
	for range 2 {
		if err := ctrl.Reconcile(context.Background()); err != nil {
			t.Logf("Reconcile: %v", err)
		}
	}
	if !failed {
		t.Fatal("the failing stop was never attempted")
	}
	if !slices.Contains(h.terminatedIDs(), adoptedIdle1) {
		t.Errorf("stop was not retried, terminated = %v", h.terminatedIDs())
	}
}

// TestAdopted_PoolEditKeepsRunnerTheProviderCannotShowIdle covers a UI edit
// right after a restart, with a real GitHub client.
func TestAdopted_PoolEditKeepsRunnerTheProviderCannotShowIdle(t *testing.T) {
	cases := map[string]func(*replaceFixture){
		"listing answers 404": func(f *replaceFixture) { f.forge.status["repos/o/r"] = http.StatusNotFound },
		"not registered":      func(f *replaceFixture) { f.forge.registrations = map[int]fakeRegistration{} },
		"persistent errors":   func(f *replaceFixture) { f.forge.status["repos/o/r"] = http.StatusBadGateway },
		"timeouts":            func(f *replaceFixture) { f.forge.hang["repos/o/r"] = true },
	}
	for name, forge := range cases {
		t.Run(name, func(t *testing.T) {
			f := newReplaceFixture(t, 3)
			f.forge.setBusy("runnero-p-old")
			forge(f)
			f.start()

			f.newImage()
			if err := f.controller.RecycleIdleRunners(context.Background(), replacePoolID); err != nil {
				t.Fatalf("RecycleIdleRunners: %v", err)
			}
			f.reconcile()

			if !f.running("old") {
				t.Fatal("runner in an unknown state was stopped by a pool edit")
			}
		})
	}
}

func TestAdopted_PoolEditReplacesRunnerTheProviderRemoves(t *testing.T) {
	f := newReplaceFixture(t, 3)
	f.forge.status["repos/o/r"] = http.StatusBadGateway
	f.start()
	f.newImage()
	if err := f.controller.RecycleIdleRunners(context.Background(), replacePoolID); err != nil {
		t.Fatalf("RecycleIdleRunners: %v", err)
	}
	f.reconcile()
	if !f.running("old") {
		t.Fatal("runner stopped while the provider could not answer")
	}

	delete(f.forge.status, "repos/o/r")
	f.reconcile()
	if f.running("old") {
		t.Error("idle runner not replaced once the provider answered")
	}
}

var _ orchestrator.JobProbe = (*orchestrator.MockContainerProvider)(nil)
