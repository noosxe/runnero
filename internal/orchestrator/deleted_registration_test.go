package orchestrator_test

// A runner whose registration the supervisor deleted takes no job any more.
// Where its stop then fails, the reconciles stop it, and until they have it is
// no standby (docs/19 §2.7).

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/noosxe/runnero/internal/orchestrator"
	"github.com/noosxe/runnero/internal/provider"
)

// stuckStop is a restarted supervisor whose engine fails the first failures
// stops of adoptedIdle1, after the runners were recycled for a pool edit.
type stuckStop struct {
	*restartHarness
	ctrl       *orchestrator.PoolController
	reconciler *orchestrator.Reconciler
	dataDir    string

	// stopIdle1 answers the given try at stopping adoptedIdle1; nil lets the
	// stop go through. Set before the tries it is to answer.
	stopIdle1 func(ctx context.Context, attempt int) error

	mu       sync.Mutex
	attempts int
	captures int
	spawned  int
}

func newStuckStop(t *testing.T, failures int) *stuckStop {
	t.Helper()
	s := &stuckStop{restartHarness: newRestartHarness(t), dataDir: t.TempDir()}
	s.stopIdle1 = func(_ context.Context, attempt int) error {
		if attempt <= failures {
			return errors.New("engine: cannot stop container")
		}
		return nil
	}
	h := s.restartHarness
	stop := h.engine.TerminateRunnerFn
	h.engine.TerminateRunnerFn = func(ctx context.Context, id string) error {
		if id == adoptedIdle1 {
			s.mu.Lock()
			s.attempts++
			attempt := s.attempts
			s.mu.Unlock()
			if err := s.stopIdle1(ctx, attempt); err != nil {
				return err
			}
		}
		return stop(ctx, id)
	}
	h.engine.SpawnRunnerFn = func(_ context.Context, cfg orchestrator.RunnerConfig) (string, error) {
		s.mu.Lock()
		s.spawned++
		id := "cnt-new-" + strconv.Itoa(s.spawned)
		s.mu.Unlock()
		h.mu.Lock()
		defer h.mu.Unlock()
		h.live[id] = orchestrator.RunnerStatus{
			ID: id, Name: cfg.Name, PoolID: cfg.PoolID, PoolName: cfg.PoolName,
			State: "running", SpawnedAt: time.Now(), TargetURL: cfg.RepoURL, Scope: cfg.Scope,
		}
		return id, nil
	}
	h.gitProv = idleCapable{h.prov}
	h.engine.CaptureLogsFn = func(_ context.Context, id, dataDir string) (string, error) {
		if id == adoptedIdle1 {
			s.mu.Lock()
			s.captures++
			s.mu.Unlock()
		}
		return orchestrator.LogPath(dataDir, id), nil
	}
	s.reconciler = orchestrator.NewReconciler(h.engine)
	s.ctrl = orchestrator.NewPoolController(orchestrator.ControllerOptions{
		DB:               h.repo,
		ContainerEngine:  h.engine,
		ProviderResolver: &mockGitProviderResolver{providers: map[int64]provider.GitProvider{1: h.provider()}},
		Reconciler:       s.reconciler,
		GlobalMaxRunners: 10,
		Interval:         time.Hour,
		DataDir:          s.dataDir,
		RemovalLog:       orchestrator.NewRemovalLogger(s.dataDir, "bootid42"),
	})
	if err := s.ctrl.Boot(context.Background()); err != nil {
		t.Fatalf("Boot failed: %v", err)
	}
	return s
}

func (s *stuckStop) recycle(t *testing.T) {
	t.Helper()
	if err := s.ctrl.RecycleIdleRunners(context.Background(), s.pool.ID); err != nil {
		t.Fatalf("RecycleIdleRunners: %v", err)
	}
	if slices.Contains(s.terminatedIDs(), adoptedIdle1) {
		t.Fatal("the failing stop succeeded")
	}
}

func (s *stuckStop) counts() (attempts, spawned int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attempts, s.spawned
}

// reconcile runs a cycle and waits for the retries it started.
func reconcile(t *testing.T, ctrl *orchestrator.PoolController) {
	t.Helper()
	if err := ctrl.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	ctrl.WaitForBackgroundForTest()
}

func TestDeletedRegistration_FailedStopIsRetried(t *testing.T) {
	s := newStuckStop(t, 1)
	s.recycle(t)

	reconcile(t, s.ctrl)
	reconcile(t, s.ctrl)
	if !slices.Contains(s.terminatedIDs(), adoptedIdle1) {
		t.Error("the runner without a registration was not stopped by a reconcile")
	}
	if _, spawned := s.counts(); spawned != 2 {
		t.Errorf("spawned %d runners, want 2 replacements", spawned)
	}
}

// For as long as the stop fails it is tried once a cycle, and the runner is no
// standby: min_idle is met without it.
func TestDeletedRegistration_IsNoStandby(t *testing.T) {
	s := newStuckStop(t, 4)
	s.recycle(t)

	for range 3 {
		reconcile(t, s.ctrl)
	}
	attempts, spawned := s.counts()
	if attempts != 4 {
		t.Errorf("%d stop attempts after the recycle and 3 reconciles, want 4", attempts)
	}
	if spawned != 2 {
		t.Errorf("spawned %d runners, want 2 replacements", spawned)
	}
}

// The retry needs nothing from the provider.
func TestDeletedRegistration_StoppedWithoutItsProvider(t *testing.T) {
	for name, broken := range map[string]func(s *stuckStop){
		"auth profile": func(s *stuckStop) { s.repo.pools[0].AuthProfileID = 99 },
		"pool targets": func(s *stuckStop) { s.repo.targets = nil },
	} {
		t.Run(name, func(t *testing.T) {
			s := newStuckStop(t, 1)
			s.recycle(t)
			broken(s)

			reconcile(t, s.ctrl)
			if !slices.Contains(s.terminatedIDs(), adoptedIdle1) {
				t.Error("the runner without a registration was not stopped")
			}
		})
	}
}

// Finding no registration deletes none: a runner that has only just started may
// still register, so it stays a standby and is not stopped for it.
func TestDeletedRegistration_NothingFoundIsNoDeletion(t *testing.T) {
	s := newStuckStop(t, 1)
	s.prov.deregErrByName = map[string]error{"runnero-restart-pool-idle1": provider.ErrRunnerNotRegistered}
	s.recycle(t)

	reconcile(t, s.ctrl)
	reconcile(t, s.ctrl)
	if attempts, _ := s.counts(); attempts != 1 {
		t.Errorf("%d stop attempts, want only the recycle's", attempts)
	}
}

// hang makes every later try hang until the test ends or the try is given up.
func (s *stuckStop) hang(t *testing.T) {
	t.Helper()
	release := make(chan struct{})
	s.stopIdle1 = func(ctx context.Context, _ int) error {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return errors.New("engine: stop hung")
	}
	t.Cleanup(func() {
		close(release)
		s.ctrl.WaitForBackgroundForTest()
	})
}

// returns fails the test if f does not come back while a stop hangs.
func returns(t *testing.T, what string, f func() error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("%s waited for the hung stop", what)
	}
}

// An engine that hangs on the stop holds up neither the reconciles nor the
// container events, and no second try starts beside the first.
func TestDeletedRegistration_HungRetryBlocksNothing(t *testing.T) {
	s := newStuckStop(t, 1)
	s.recycle(t)
	s.hang(t)
	ctx := context.Background()

	returns(t, "Reconcile", func() error { return s.ctrl.Reconcile(ctx) })
	returns(t, "a second Reconcile", func() error { return s.ctrl.Reconcile(ctx) })
	returns(t, "a container event", func() error {
		return s.ctrl.HandleContainerEvent(ctx, orchestrator.ContainerEvent{Action: "die", ContainerID: adoptedIdle2})
	})
	returns(t, "a recycle", func() error { return s.ctrl.RecycleIdleRunners(ctx, s.pool.ID) })

	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if attempts, _ := s.counts(); attempts >= 2 || time.Now().After(deadline) {
			break
		}
	}
	if attempts, _ := s.counts(); attempts != 2 {
		t.Errorf("%d stop attempts, want the recycle's and one retry", attempts)
	}
}

// A graceful pool delete counts a runner whose stop hangs as busy, as it may
// take a job. One without a registration takes none and is retried.
func TestDeletedRegistration_HungStopInGracefulDeleteIsRetried(t *testing.T) {
	s := newStuckStop(t, 0)
	s.stopIdle1 = func(ctx context.Context, attempt int) error {
		switch attempt {
		case 1, 2: // the recycle's and the first retry's
			return errors.New("engine: cannot stop container")
		case 3:
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	s.recycle(t)
	reconcile(t, s.ctrl) // adopts it again
	pool := s.pool
	s.deletePool()
	s.ctrl.SetRemovalTimeoutForTest(50 * time.Millisecond)

	s.ctrl.DrainPool(context.Background(), pool.ID, pool.Name, 0, true)
	if attempts, _ := s.counts(); attempts != 3 {
		t.Fatalf("%d stop attempts after the drain, want 3", attempts)
	}
	reconcile(t, s.ctrl)
	if !slices.Contains(s.terminatedIDs(), adoptedIdle1) {
		t.Error("the runner without a registration was not stopped after the drain")
	}
}

// stuckBusy is a supervisor tracking one runner without a registration, whose
// stops are counted. busyInCapture finds it busy between the choice to stop it
// and the stop.
func stuckBusy(t *testing.T, busyInCapture bool) (ctrl *orchestrator.PoolController, stops func() []string, markBusy func()) {
	t.Helper()
	h := newRemovalHarness(t)
	if err := h.ctrl.Boot(context.Background()); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	r := orchestrator.RunnerStatus{ID: "cnt-1", Name: "runner-1", PoolID: 3, PoolName: "pool-a", State: "running", RegistrationDeleted: true}
	h.engine.AuditRunnersFn = func(context.Context) ([]orchestrator.RunnerStatus, error) {
		return []orchestrator.RunnerStatus{r}, nil
	}
	h.reconciler.TrackRunner(r)
	markBusy = func() { h.reconciler.MarkRunnerBusy(r.ID, true) }
	if busyInCapture {
		h.engine.CaptureLogsFn = func(context.Context, string, string) (string, error) {
			markBusy()
			return h.capturePath, nil
		}
	}
	stops = func() []string {
		h.mu.Lock()
		defer h.mu.Unlock()
		return slices.Clone(h.terminated)
	}
	return h.ctrl, stops, markBusy
}

func TestDeletedRegistration_BusyRunnerIsLeftAlone(t *testing.T) {
	for name, early := range map[string]bool{"busy before the cycle": true, "busy before the stop": false} {
		t.Run(name, func(t *testing.T) {
			ctrl, stops, markBusy := stuckBusy(t, !early)
			if early {
				markBusy()
			}
			reconcile(t, ctrl)
			if got := stops(); len(got) != 0 {
				t.Errorf("stopped a busy runner: %v", got)
			}
		})
	}
}

// However many tries it takes, the logs are captured and the removal recorded
// once.
func TestDeletedRegistration_RemovalIsRecordedOnce(t *testing.T) {
	s := newStuckStop(t, 3)
	s.recycle(t)
	for range 3 {
		reconcile(t, s.ctrl)
	}
	if !slices.Contains(s.terminatedIDs(), adoptedIdle1) {
		t.Fatal("the runner was not stopped")
	}
	records := 0
	for _, r := range readRemovalRecords(t, s.dataDir) {
		if r.RunnerID == adoptedIdle1 {
			records++
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if records != 1 || s.captures != 1 {
		t.Errorf("%d removal records and %d log captures, want 1 of each", records, s.captures)
	}
}

// attempted waits until adoptedIdle1's stop has been tried n times.
func (s *stuckStop) attempted(t *testing.T, n int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		attempts, _ := s.counts()
		if attempts == n {
			return
		}
		if attempts > n || time.Now().After(deadline) {
			t.Fatalf("%d stop attempts, want %d", attempts, n)
		}
	}
}

func (s *stuckStop) records(t *testing.T) (reasons []string) {
	t.Helper()
	for _, r := range readRemovalRecords(t, s.dataDir) {
		if r.RunnerID == adoptedIdle1 {
			reasons = append(reasons, r.Reason)
		}
	}
	return reasons
}

// The drain backstop leaves a runner without a registration to the retries,
// however long it has been there.
func TestDeletedRegistration_DrainBackstopLeavesItToTheRetries(t *testing.T) {
	s := newStuckStop(t, 0)
	s.stopIdle1 = func(ctx context.Context, attempt int) error {
		switch attempt {
		case 1, 2: // the recycle's and the first retry's
			return errors.New("engine: cannot stop container")
		case 3: // the drain's
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	s.recycle(t)
	reconcile(t, s.ctrl) // adopts it again
	pool := s.pool
	for _, r := range s.reconciler.TrackedPoolRunners(pool.ID) {
		if r.ID == adoptedIdle1 {
			r.AdoptedAt = time.Time{} // anchored at its spawn, past the limit
			s.reconciler.TrackRunner(r)
		}
	}
	s.deletePool()
	s.ctrl.SetRemovalTimeoutForTest(50 * time.Millisecond)
	s.ctrl.DrainPool(context.Background(), pool.ID, pool.Name, 5*time.Minute, true)
	s.attempted(t, 3)

	reconcile(t, s.ctrl)
	if !slices.Contains(s.terminatedIDs(), adoptedIdle1) {
		t.Error("the runner was not stopped")
	}
	if got := s.records(t); !slices.Equal(got, []string{orchestrator.RemovalReasonRecycle}) {
		t.Errorf("removal records = %v, want the recycle's only", got)
	}
}

// A pool drain starts no second stop beside a retry, and the runner is still
// stopped when that retry fails.
func TestDeletedRegistration_DrainLeavesARetryInFlight(t *testing.T) {
	for name, graceful := range map[string]bool{"graceful": true, "hard": false} {
		t.Run(name, func(t *testing.T) {
			s := newStuckStop(t, 0)
			release := make(chan struct{})
			s.stopIdle1 = func(ctx context.Context, attempt int) error {
				switch attempt {
				case 1:
					return errors.New("engine: cannot stop container")
				case 2:
					<-release
					return errors.New("engine: cannot stop container")
				}
				return nil
			}
			s.recycle(t)
			if err := s.ctrl.Reconcile(context.Background()); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			s.attempted(t, 2)
			pool := s.pool
			s.deletePool()
			if !graceful {
				// The retry leaves a busy runner alone; a hard delete stops it.
				s.reconciler.MarkRunnerBusy(adoptedIdle1, true)
			}

			s.ctrl.DrainPool(context.Background(), pool.ID, pool.Name, 0, graceful)
			attempts, _ := s.counts()
			close(release)
			s.ctrl.WaitForBackgroundForTest()
			if attempts != 2 {
				t.Errorf("%d stop attempts with a retry in flight, want no more than its 2", attempts)
			}

			reconcile(t, s.ctrl)
			if !slices.Contains(s.terminatedIDs(), adoptedIdle1) {
				t.Error("the runner was not stopped after the retry failed")
			}
		})
	}
}

// The deadline of a runner of unknown state does not take one over either: here
// its container alone had shown it idle when its registration was deleted.
func TestDeletedRegistration_DeadlineLeavesItToTheRetries(t *testing.T) {
	s := newStuckStop(t, 2)
	s.recycle(t)
	reconcile(t, s.ctrl) // adopts it again
	for _, r := range s.reconciler.TrackedPoolRunners(s.pool.ID) {
		if r.ID == adoptedIdle1 {
			r.IdleByContainer = true
			r.AdoptedAt = time.Now().Add(-2 * orchestrator.DefaultDrainBackstop)
			s.reconciler.TrackRunner(r)
		}
	}

	reconcile(t, s.ctrl)
	if !slices.Contains(s.terminatedIDs(), adoptedIdle1) {
		t.Error("the runner was not stopped")
	}
	if got := s.records(t); !slices.Equal(got, []string{orchestrator.RemovalReasonRecycle}) {
		t.Errorf("removal records = %v, want the recycle's only", got)
	}
}
