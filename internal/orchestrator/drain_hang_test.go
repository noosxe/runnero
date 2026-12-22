package orchestrator_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/noosxe/runnero/internal/orchestrator"
)

// hungStops is an engine whose stop of one container hangs, honouring its
// context as the Docker client does.
type hungStops struct {
	hung chan struct{} // closed when the first attempt hangs

	mu       sync.Mutex
	id       string // the container to hang on, the first one stopped if empty
	attempts int    // attempts left to hang
	calls    map[string]int
}

// hangStops makes the next attempts stops of the container hang until their
// context ends. It must be called while no stop is running.
func (f *scheduleFixture) hangStops(id string, attempts int) *hungStops {
	h := &hungStops{hung: make(chan struct{}), id: id, attempts: attempts, calls: map[string]int{}}
	var first sync.Once
	stop := f.engine.TerminateRunnerFn
	f.engine.TerminateRunnerFn = func(ctx context.Context, id string) error {
		h.mu.Lock()
		h.calls[id]++
		if h.id == "" {
			h.id = id
		}
		hang := id == h.id && h.attempts > 0
		if hang {
			h.attempts--
		}
		h.mu.Unlock()
		if hang {
			first.Do(func() { close(h.hung) })
			<-ctx.Done()
			return ctx.Err()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return stop(ctx, id)
	}
	return h
}

func (h *hungStops) await(t *testing.T) {
	t.Helper()
	select {
	case <-h.hung:
	case <-time.After(5 * time.Second):
		t.Fatal("no runner stop hung")
	}
}

func (h *hungStops) attemptsOn() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls[h.id]
}

func (f *scheduleFixture) waitForBackground(t *testing.T) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.ctrl.WaitForBackgroundForTest()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("background work never finished")
	}
}

// deletedAndOtherPool boots a pool to delete, with two idle runners and a busy
// one, and another pool with an idle and a busy runner.
func deletedAndOtherPool(t *testing.T, timeout time.Duration) (f *scheduleFixture, doomedBusy string) {
	t.Helper()
	f = newScheduleFixture(t, drainTimeout(timeout))
	other := schedPool(2, 2)
	other.Name = "other-pool"
	f.repo.set(schedPool(1, 3), other)
	f.converge()
	doomedBusy = f.markBusy(1, 1)[0]
	f.markBusy(2, 1)
	return f, doomedBusy
}

func (f *scheduleFixture) idleRunner(poolID int64) string {
	for _, r := range f.reconciler.TrackedPoolRunners(poolID) {
		if !r.IsBusy {
			return r.ID
		}
	}
	return ""
}

func (f *scheduleFixture) deletePool(id int64, graceful bool) {
	f.repo.remove(id)
	f.ctrl.SchedulePoolDrain(id, "sched-pool", 0, graceful)
}

// A hung stop in a deleted pool's drain must not use up a drain shutdown: the
// drain is cancelled, everything else is stopped, and its runner gets another try.
func TestDrainShutdownOutlastsHungDrainStop(t *testing.T) {
	f, _ := deletedAndOtherPool(t, 50*time.Millisecond)
	_, signal := f.start(t)
	stops := f.hangStops(f.idleRunner(1), 1)
	f.deletePool(1, false)
	stops.await(t)
	signal()

	ctx, cancel := context.WithTimeout(context.Background(), orchestrator.RunnerStopTimeout+time.Minute)
	defer cancel()
	started := time.Now()
	if err := f.ctrl.GracefulShutdown(ctx); err != nil {
		t.Fatalf("GracefulShutdown failed: %v", err)
	}
	if took := time.Since(started); took > 10*time.Second {
		t.Errorf("want the drain cancelled after the drain timeout, shutdown took %s", took)
	}
	f.assertLeftRunning(t, 0)
	if got := stops.attemptsOn(); got != 2 {
		t.Errorf("want the hung runner tried again, got %d stops", got)
	}
}

// With a stop that never returns, only that runner is left.
func TestDrainShutdownWithStopThatNeverReturns(t *testing.T) {
	f, _ := deletedAndOtherPool(t, 50*time.Millisecond)
	_, signal := f.start(t)
	stops := f.hangStops(f.idleRunner(1), 100)
	f.deletePool(1, false)
	stops.await(t)
	signal()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := f.ctrl.GracefulShutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("GracefulShutdown = %v, want context.DeadlineExceeded", err)
	}
	f.waitForBackground(t) // out of time, the shutdown may not have
	f.assertLeftRunning(t, 1)
}

// The wait for drains ends early enough before the shutdown deadline to leave
// room for the last runner stop, however long the drain timeout.
func TestDrainShutdownWaitLeavesRoomForLastStop(t *testing.T) {
	f, _ := deletedAndOtherPool(t, time.Hour)
	_, signal := f.start(t)
	stops := f.hangStops(f.idleRunner(1), 1)
	f.deletePool(1, false)
	stops.await(t)
	signal()
	// The other pool's busy job ends, so nothing is waited for afterwards.
	for _, r := range f.reconciler.TrackedPoolRunners(2) {
		if r.IsBusy {
			f.finishJobs(r.ID)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), orchestrator.RunnerStopTimeout+200*time.Millisecond)
	defer cancel()
	if err := f.ctrl.GracefulShutdown(ctx); err != nil {
		t.Fatalf("GracefulShutdown failed: %v", err)
	}
	f.assertLeftRunning(t, 0)
}

// Idle runners of other pools do not wait for the drains.
func TestDrainShutdownStopsIdleRunnersDuringDrain(t *testing.T) {
	f, _ := deletedAndOtherPool(t, time.Hour)
	doomed, other := f.idleRunner(1), f.idleRunner(2)
	_, signal := f.start(t)

	entered, stopped := make(chan struct{}), make(chan struct{})
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish)
	stop := f.engine.TerminateRunnerFn
	f.engine.TerminateRunnerFn = func(ctx context.Context, id string) error {
		switch id {
		case doomed: // holds up the drain
			close(entered)
			<-release
		case other:
			defer close(stopped)
		}
		return stop(ctx, id)
	}
	f.deletePool(1, false)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the drain never stopped its runner")
	}
	signal()
	for _, r := range f.reconciler.TrackedPoolRunners(2) {
		if r.IsBusy {
			f.finishJobs(r.ID)
		}
	}

	ctx := shutdownContext(t)
	done := make(chan error, 1)
	go func() { done <- f.ctrl.GracefulShutdown(ctx) }()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Error("the other pool's idle runner waits for the drain")
	}
	finish()
	if err := <-done; err != nil {
		t.Fatalf("GracefulShutdown failed: %v", err)
	}
	f.assertLeftRunning(t, 0)
}

// The poll for finished jobs leaves a runner the shutdown is stopping alone.
func TestDrainShutdownDoesNotReapRunnerBeingStopped(t *testing.T) {
	f := newScheduleFixture(t, drainTimeout(time.Hour))
	f.repo.set(schedPool(1, 2))
	f.converge()
	busy := f.markBusy(1, 1)[0]
	idle := f.idleRunner(1)

	var mu sync.Mutex
	calls := 0
	release := make(chan struct{})
	stop := f.engine.TerminateRunnerFn
	f.engine.TerminateRunnerFn = func(ctx context.Context, id string) error {
		if id == idle {
			mu.Lock()
			calls++
			first := calls == 1
			mu.Unlock()
			if first {
				f.finishJobs(idle) // its container has exited, not yet removed
				<-release
			}
		}
		return stop(ctx, id)
	}
	audits := make(chan struct{}, 100)
	audit := f.engine.AuditRunnersFn
	f.engine.AuditRunnersFn = func(ctx context.Context) ([]orchestrator.RunnerStatus, error) {
		select {
		case audits <- struct{}{}:
		default:
		}
		return audit(ctx)
	}

	ctx := shutdownContext(t)
	done := make(chan error, 1)
	go func() { done <- f.ctrl.GracefulShutdown(ctx) }()
	for range 3 { // two whole polls with the stop in flight
		select {
		case <-audits:
		case <-time.After(5 * time.Second):
			t.Fatal("no poll for finished jobs")
		}
	}
	f.finishJobs(busy)
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("GracefulShutdown failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Errorf("want one stop of the idle runner, got %d", calls)
	}
}

// Outside shutdown a hung stop must not block the rest of the drain, and the
// runner is tried again: as the delete asked, so a busy one of a hard delete is
// still stopped.
func TestHungDrainStopIsSkippedAndRetried(t *testing.T) {
	for _, which := range []string{"idle", "busy"} {
		t.Run(which, func(t *testing.T) {
			f, busy := deletedAndOtherPool(t, time.Hour)
			f.ctrl.SetRemovalTimeoutForTest(50 * time.Millisecond)
			hung := busy
			if which == "idle" {
				hung = "" // whichever is stopped first: the drain must move on
			}
			stops := f.hangStops(hung, 1)
			f.deletePool(1, false)
			f.waitForBackground(t)

			if got := f.running(1); got != 0 {
				t.Errorf("want every runner of the deleted pool gone, got %d", got)
			}
			if got := stops.attemptsOn(); got != 2 {
				t.Errorf("want the hung runner tried again, got %d stops", got)
			}
		})
	}
}

// A graceful drain's retry stops only what it could not: not the busy runners.
func TestRetriedGracefulDrainLeavesBusyRunner(t *testing.T) {
	f, busy := deletedAndOtherPool(t, time.Hour)
	f.ctrl.SetRemovalTimeoutForTest(50 * time.Millisecond)
	stops := f.hangStops("", 1)
	f.deletePool(1, true)
	f.waitForBackground(t)

	left := f.reconciler.TrackedPoolRunners(1)
	if len(left) != 1 || left[0].ID != busy {
		t.Errorf("want only the busy runner left, got %+v", left)
	}
	if got := stops.attemptsOn(); got != 2 {
		t.Errorf("want the hung runner tried again, got %d stops", got)
	}
}

// A stuck stop keeps being retried, one attempt per reconcile, without holding
// the provisioning lock.
func TestStuckStopIsRetriedOutsideTheLock(t *testing.T) {
	f, _ := deletedAndOtherPool(t, time.Hour)
	f.ctrl.SetRemovalTimeoutForTest(50 * time.Millisecond)
	stops := f.hangStops("", 2)
	f.deletePool(1, false)
	f.waitForBackground(t) // the drain, and the retry by the reconcile ending it
	if got, left := stops.attemptsOn(), f.running(1); got != 2 || left != 1 {
		t.Fatalf("want 2 attempts and the runner left, got %d and %d", got, left)
	}

	f.ctrl.SetRemovalTimeoutForTest(time.Hour)
	release := f.holdStops()
	t.Cleanup(release.release)
	if err := f.ctrl.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile failed: %v", err) // returns although the retry is held
	}
	release.await(t)
	if err := f.ctrl.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	release.release()
	f.waitForBackground(t)
	if got := f.running(1); got != 0 {
		t.Errorf("want the runner gone, got %d", got)
	}
	if got := release.calls.Load(); got != 1 {
		t.Errorf("want one retry at a time, got %d", got)
	}
}

// A drain shutdown stops a runner a hard delete could not, without waiting for
// its job.
func TestDrainShutdownStopsBusyRunnerLeftByHardDelete(t *testing.T) {
	f, busy := deletedAndOtherPool(t, time.Hour)
	f.ctrl.SetRemovalTimeoutForTest(50 * time.Millisecond)
	_, signal := f.start(t)
	f.hangStops(busy, 1)
	signal()
	f.deletePool(1, false)
	f.waitForBackground(t)
	for _, r := range f.reconciler.TrackedPoolRunners(2) {
		if r.IsBusy {
			f.finishJobs(r.ID)
		}
	}

	if err := f.ctrl.GracefulShutdown(shutdownContext(t)); err != nil {
		t.Fatalf("GracefulShutdown failed: %v", err)
	}
	f.assertLeftRunning(t, 0)
}

// A stop the engine confirms is recorded even if its context ended meanwhile.
func TestStopThatSucceedsAsContextEndsIsRecorded(t *testing.T) {
	f := newScheduleFixture(t)
	p := schedPool(1, 0)
	p.MaxRunnerLifetimeSeconds = 60
	f.repo.set(p)
	f.addHungRunner(1)
	ctx, cancel := context.WithCancel(context.Background())
	stop := f.engine.TerminateRunnerFn
	f.engine.TerminateRunnerFn = func(stopCtx context.Context, id string) error {
		cancel()
		return stop(stopCtx, id)
	}

	if err := f.ctrl.CheckHungRunners(ctx); err != nil {
		t.Fatalf("CheckHungRunners failed: %v", err)
	}
	f.assertLeftRunning(t, 0)
	if records := readRemovalRecords(t, f.dataDir); len(records) != 1 {
		t.Errorf("want the removal recorded, got %+v", records)
	}
}

// A drain shutdown that could not stop an idle runner does not report success.
func TestDrainShutdownOutOfTimeWithIdleRunnersOnly(t *testing.T) {
	f := newScheduleFixture(t)
	f.repo.set(schedPool(1, 2))
	f.converge()
	f.holdStops()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := f.ctrl.GracefulShutdown(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("GracefulShutdown = %v, want context.Canceled", err)
	}
	f.assertLeftRunning(t, 2)
	for _, r := range f.reconciler.TrackedPoolRunners(1) {
		if f.ctrl.IsStoppingForTest(r.ID) {
			t.Errorf("runner %s is still marked as being stopped", r.ID)
		}
	}
}

// Cancelling the shutdown ends the wait for drains, however long it may be.
func TestDrainShutdownCancelledWhileWaitingForDrain(t *testing.T) {
	f, _ := deletedAndOtherPool(t, time.Hour)
	_, signal := f.start(t)
	stops := f.hangStops(f.idleRunner(1), 1)
	f.deletePool(1, false)
	stops.await(t)
	signal()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.ctrl.GracefulShutdown(ctx) }()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("GracefulShutdown = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown still waits for the drain")
	}
	f.waitForBackground(t) // out of time, the shutdown may not have
}

// A runner that appeared while a hard delete was draining is retried like the
// others, although it has picked up a job.
func TestHardDrainRetriesLateRunnerThatTurnedBusy(t *testing.T) {
	f := newScheduleFixture(t)
	f.repo.set(schedPool(1, 2))
	f.converge()
	f.markBusy(1, 1)
	known := map[string]bool{}
	for _, r := range f.reconciler.TrackedPoolRunners(1) {
		known[r.ID] = true
	}

	// The next cycle replaces the busy runner's standby.
	f.spawn.armed.Store(true)
	f.ctrl.ScheduleReconcile()
	f.spawn.await(t)

	f.ctrl.SetRemovalTimeoutForTest(50 * time.Millisecond)
	var mu sync.Mutex
	calls := 0
	stop := f.engine.TerminateRunnerFn
	f.engine.TerminateRunnerFn = func(ctx context.Context, id string) error {
		if !known[id] {
			mu.Lock()
			calls++
			first := calls == 1
			mu.Unlock()
			if first {
				f.reconciler.MarkRunnerBusy(id, true)
				<-ctx.Done()
				return ctx.Err()
			}
		}
		return stop(ctx, id)
	}
	f.repo.remove(1)
	f.removal.armed.Store(true)
	f.ctrl.SchedulePoolDrain(1, "sched-pool", 0, false)
	f.removal.await(t) // the drain has looked at the runners
	close(f.removal.release)
	close(f.spawn.release)
	f.waitForBackground(t)

	if got := f.running(1); got != 0 {
		t.Errorf("want every runner of the deleted pool gone, got %d", got)
	}
}

// A graceful drain's retry leaves a runner that has picked up a job meanwhile.
func TestGracefulDrainRetryLeavesRunnerThatTurnedBusy(t *testing.T) {
	f, busy := deletedAndOtherPool(t, time.Hour)
	f.ctrl.SetRemovalTimeoutForTest(50 * time.Millisecond)

	var mu sync.Mutex
	hung, calls := "", 0
	stop := f.engine.TerminateRunnerFn
	f.engine.TerminateRunnerFn = func(ctx context.Context, id string) error {
		mu.Lock()
		if hung == "" {
			hung = id
		}
		hang := id == hung
		if hang {
			calls++
		}
		mu.Unlock()
		if hang {
			f.reconciler.MarkRunnerBusy(id, true)
			<-ctx.Done()
			return ctx.Err()
		}
		return stop(ctx, id)
	}
	f.deletePool(1, true)
	f.waitForBackground(t)

	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Errorf("want no second stop of a busy runner, got %d", calls)
	}
	if got := f.running(1); got != 2 {
		t.Errorf("want %s and %s left, got %d", busy, hung, got)
	}
}

// A cycle that was running when the shutdown began starts no retry.
func TestNoDrainRetryOnceShutdownBegan(t *testing.T) {
	f, _ := deletedAndOtherPool(t, time.Hour)
	f.ctrl.SetRemovalTimeoutForTest(50 * time.Millisecond)
	stops := f.hangStops("", 2)
	f.deletePool(1, false)
	f.waitForBackground(t)

	auditing, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	audit := f.engine.AuditRunnersFn
	f.engine.AuditRunnersFn = func(ctx context.Context) ([]orchestrator.RunnerStatus, error) {
		once.Do(func() {
			close(auditing)
			<-resume
		})
		return audit(ctx)
	}
	cycle := make(chan error, 1)
	go func() { cycle <- f.ctrl.Reconcile(context.Background()) }()
	<-auditing
	detached := make(chan error, 1)
	go func() { detached <- f.ctrl.DetachShutdown(shutdownContext(t)) }()
	<-f.ctrl.BackgroundDoneForTest()
	close(resume)

	if err := <-cycle; err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	if err := <-detached; err != nil {
		t.Fatalf("DetachShutdown failed: %v", err)
	}
	f.waitForBackground(t)
	if got := stops.attemptsOn(); got != 2 {
		t.Errorf("want no retry once the shutdown began, got %d stops", got)
	}
}

// A drain shutdown stops idle runners only once the cycle in flight, which may
// be working on them, has ended.
func TestDrainShutdownWaitsForReconcileBeforeStopping(t *testing.T) {
	f := newScheduleFixture(t, drainTimeout(time.Hour))
	f.repo.set(schedPool(1, 2))
	f.converge()
	stops := f.holdStops()
	stops.release()

	auditing, resume := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(finish)
	var once sync.Once
	audit := f.engine.AuditRunnersFn
	f.engine.AuditRunnersFn = func(ctx context.Context) ([]orchestrator.RunnerStatus, error) {
		once.Do(func() {
			close(auditing)
			<-resume
		})
		return audit(ctx)
	}
	cycle := make(chan error, 1)
	go func() { cycle <- f.ctrl.Reconcile(context.Background()) }()
	<-auditing

	done := make(chan error, 1)
	go func() { done <- f.ctrl.GracefulShutdown(shutdownContext(t)) }()
	<-f.ctrl.BackgroundDoneForTest()
	select {
	case <-stops.started:
		t.Error("a runner was stopped while a cycle was in flight")
	case <-time.After(100 * time.Millisecond):
	}
	finish()
	if err := <-cycle; err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("GracefulShutdown failed: %v", err)
	}
	f.assertLeftRunning(t, 0)
}

// A drain shutdown returns only once its stops have, also the ones started
// before the drains were waited for.
func TestDrainShutdownReturnsAfterItsStops(t *testing.T) {
	f := newScheduleFixture(t, drainTimeout(time.Hour))
	f.repo.set(schedPool(1, 2))
	f.converge()
	f.markBusy(1, 1)
	idle := f.idleRunner(1)

	started := make(chan struct{})
	var stopping atomic.Bool
	stop := f.engine.TerminateRunnerFn
	f.engine.TerminateRunnerFn = func(ctx context.Context, id string) error {
		if id == idle {
			stopping.Store(true)
			defer stopping.Store(false)
			close(started)
			<-ctx.Done()
			time.Sleep(50 * time.Millisecond) // the engine is slow to give up
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return stop(ctx, id)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.ctrl.GracefulShutdown(ctx) }()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("GracefulShutdown = %v, want context.Canceled", err)
	}
	if stopping.Load() {
		t.Error("shutdown returned with a stop still in flight")
	}
}

// A graceful drain leaves a runner that appeared meanwhile and has a job.
func TestGracefulDrainLeavesBusyLateRunner(t *testing.T) {
	f := newScheduleFixture(t)
	f.repo.set(schedPool(1, 2))
	f.converge()
	f.markBusy(1, 1)
	known := map[string]bool{}
	for _, r := range f.reconciler.TrackedPoolRunners(1) {
		known[r.ID] = true
	}

	// The next cycle replaces the busy runner's standby.
	f.spawn.armed.Store(true)
	cycle := make(chan error, 1)
	go func() { cycle <- f.ctrl.Reconcile(context.Background()) }()
	f.spawn.await(t)

	f.repo.remove(1)
	f.removal.armed.Store(true)
	f.ctrl.SchedulePoolDrain(1, "sched-pool", 0, true)
	f.removal.await(t) // the drain has looked at the runners
	close(f.spawn.release)
	if err := <-cycle; err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	for _, r := range f.reconciler.TrackedPoolRunners(1) {
		if !known[r.ID] {
			f.reconciler.MarkRunnerBusy(r.ID, true)
		}
	}
	close(f.removal.release)
	f.waitForBackground(t)

	if got := f.running(1); got != 2 {
		t.Errorf("want both busy runners left, got %d", got)
	}
}

// A cycle whose context has ended, such as a scheduled one that waited for the
// provisioning lock past the signal, does nothing.
func TestCancelledReconcileDoesNothing(t *testing.T) {
	f := newScheduleFixture(t)
	f.repo.set(schedPool(1, 1))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := f.ctrl.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	if got := f.audits.Load(); got != 0 {
		t.Errorf("want no audit, got %d", got)
	}
}

// The signal cancels background work although the control loop is busy.
func TestSignalCancelsBackgroundWorkWhileLoopIsBusy(t *testing.T) {
	f := newScheduleFixture(t, func(o *orchestrator.ControllerOptions) { o.Interval = 5 * time.Millisecond })
	f.audit.armed.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = f.ctrl.Start(ctx)
	}()
	t.Cleanup(func() {
		close(f.audit.release)
		<-done
	})
	f.audit.await(t) // the loop is in a cycle
	cancel()

	select {
	case <-f.ctrl.BackgroundDoneForTest():
	case <-time.After(5 * time.Second):
		t.Error("background work waits for the control loop to be cancelled")
	}
}
