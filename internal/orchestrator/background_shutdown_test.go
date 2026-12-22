package orchestrator_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/noosxe/runnero/internal/logging"
	"github.com/noosxe/runnero/internal/orchestrator"
)

func drainTimeout(d time.Duration) func(*orchestrator.ControllerOptions) {
	return func(o *orchestrator.ControllerOptions) {
		o.ShutdownTimeout = d
		o.ShutdownPollInterval = 5 * time.Millisecond
	}
}

// heldStops is an engine whose stops wait to be released and, like the Docker
// client, stop nothing once their context is cancelled.
type heldStops struct {
	started  chan struct{} // closed by the first stop
	calls    atomic.Int32
	inFlight atomic.Int32
	release  func()
}

// holdStops must be called while no stop is running.
func (f *scheduleFixture) holdStops() *heldStops {
	h := &heldStops{started: make(chan struct{})}
	released := make(chan struct{})
	h.release = sync.OnceFunc(func() { close(released) })
	var first sync.Once
	stop := f.engine.TerminateRunnerFn
	f.engine.TerminateRunnerFn = func(ctx context.Context, id string) error {
		h.calls.Add(1)
		h.inFlight.Add(1)
		defer h.inFlight.Add(-1)
		first.Do(func() { close(h.started) })
		select {
		case <-released:
		case <-ctx.Done():
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return stop(ctx, id)
	}
	return h
}

func (h *heldStops) await(t *testing.T) {
	t.Helper()
	select {
	case <-h.started:
	case <-time.After(5 * time.Second):
		t.Fatal("no runner stop started")
	}
}

// start runs the control loop. signal ends it the way SIGTERM ends the
// daemon's: once the loop has returned, background work is cancelled.
func (f *scheduleFixture) start(t *testing.T) (ctx context.Context, signal func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = f.ctrl.Start(ctx)
	}()
	return ctx, func() {
		cancel()
		<-done
		select {
		case <-f.ctrl.BackgroundDoneForTest():
		default:
			t.Error("the control loop returned with background work still running on")
		}
	}
}

func (f *scheduleFixture) liveCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.live)
}

// finishJobs makes the containers of the runners exit.
func (f *scheduleFixture) finishJobs(ids ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.live {
		for _, id := range ids {
			if f.live[i].ID == id {
				f.live[i].State = "exited"
			}
		}
	}
}

// markBusy marks the first n runners of the pool busy and returns their ids.
func (f *scheduleFixture) markBusy(poolID int64, n int) []string {
	var ids []string
	for _, r := range f.reconciler.TrackedPoolRunners(poolID)[:n] {
		f.reconciler.MarkRunnerBusy(r.ID, true)
		ids = append(ids, r.ID)
	}
	return ids
}

// addHungRunner tracks a runner whose job is an hour old.
func (f *scheduleFixture) addHungRunner(poolID int64) {
	hourAgo := time.Now().Add(-time.Hour)
	f.addRunner(orchestrator.RunnerStatus{
		ID: "hung", Name: "hung", PoolID: poolID, PoolName: "sched-pool",
		State: "running", IsBusy: true, SpawnedAt: hourAgo, BusySince: hourAgo,
	})
}

// addRunner puts a runner on the engine and tracks it.
func (f *scheduleFixture) addRunner(r orchestrator.RunnerStatus) {
	f.mu.Lock()
	f.live = append(f.live, r)
	f.mu.Unlock()
	f.reconciler.TrackRunner(r)
}

func shutdownContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	return ctx
}

func (f *scheduleFixture) assertLeftRunning(t *testing.T, want int) {
	t.Helper()
	if got := f.liveCount(); got != want {
		t.Errorf("want %d containers left running, got %d", want, got)
	}
	tracked := 0
	for id := int64(1); id <= 3; id++ {
		tracked += f.running(id)
	}
	if tracked != want {
		t.Errorf("want %d runners tracked, got %d", want, tracked)
	}
}

// assertDrained checks that the pool drain itself removed n runners.
func assertDrained(t *testing.T, dataDir string, n int) {
	t.Helper()
	got := 0
	for _, r := range readRemovalRecords(t, dataDir) {
		if r.Reason == orchestrator.RemovalReasonPoolDrain {
			got++
		}
	}
	if got != n {
		t.Errorf("want %d runners removed by the pool drain, got %d", n, got)
	}
}

// assertNoRemovalRecords checks that nothing was ever written to the removal
// log, which the first record creates.
func assertNoRemovalRecords(t *testing.T, dataDir string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dataDir, "logs", "removals.jsonl")); !os.IsNotExist(err) {
		t.Errorf("nothing was removed, got records %+v", readRemovalRecords(t, dataDir))
	}
}

// A shutdown that arrives while a deleted pool is being drained: a drain
// shutdown finishes the drain, a detach shutdown leaves what it had not
// stopped to the next start.
func TestShutdownWithDrainInFlight(t *testing.T) {
	for _, graceful := range []bool{false, true} {
		kind := map[bool]string{false: "hard", true: "graceful"}[graceful]
		setup := func(t *testing.T) (*scheduleFixture, []string, *heldStops, func()) {
			// Longer than the shutdown context: a busy runner the shutdown
			// waits for fails the test unless its job finishes.
			f := newScheduleFixture(t, drainTimeout(time.Hour))
			f.repo.set(schedPool(1, 4))
			f.converge()
			busy := f.markBusy(1, 2)
			_, signal := f.start(t)
			stops := f.holdStops()
			t.Cleanup(stops.release)
			f.repo.remove(1)
			f.ctrl.SchedulePoolDrain(1, "sched-pool", 0, graceful)
			stops.await(t)
			return f, busy, stops, signal
		}

		t.Run("drain shutdown, "+kind, func(t *testing.T) {
			f, busy, stops, signal := setup(t)
			signal()
			if graceful {
				f.finishJobs(busy...)
			}
			ctx := shutdownContext(t)
			done := make(chan error, 1)
			go func() { done <- f.ctrl.GracefulShutdown(ctx) }()
			stops.release()
			if err := <-done; err != nil {
				t.Fatalf("GracefulShutdown failed: %v", err)
			}
			f.assertLeftRunning(t, 0)
			drained := map[bool]int{false: 4, true: 2}[graceful]
			assertDrained(t, f.dataDir, drained)
		})

		t.Run("detach shutdown, "+kind, func(t *testing.T) {
			f, _, stops, signal := setup(t)
			signal()
			if err := f.ctrl.DetachShutdown(shutdownContext(t)); err != nil {
				t.Fatalf("DetachShutdown failed: %v", err)
			}
			if got := stops.inFlight.Load(); got != 0 {
				t.Errorf("shutdown returned with %d stops in flight", got)
			}
			f.assertLeftRunning(t, 4)
			busy := 0
			for _, r := range f.reconciler.TrackedPoolRunners(1) {
				if r.IsBusy {
					busy++
				}
			}
			if busy != 2 {
				t.Errorf("want 2 busy runners detached, got %d", busy)
			}
			assertNoRemovalRecords(t, f.dataDir)

			// A delete answered this late is left to the next start.
			stopped := stops.calls.Load()
			f.ctrl.SchedulePoolDrain(1, "sched-pool", 0, false)
			f.ctrl.WaitForBackgroundForTest()
			if got := stops.calls.Load(); got != stopped {
				t.Errorf("a drain after shutdown must stop nothing, got %d more stops", got-stopped)
			}
		})
	}
}

// A delete that is still being answered when the signal arrives is drained by
// a drain shutdown too.
func TestPoolDeletedAfterSignalIsDrained(t *testing.T) {
	f := newScheduleFixture(t, drainTimeout(time.Hour))
	f.repo.set(schedPool(1, 2))
	f.converge()
	f.markBusy(1, 1)
	_, signal := f.start(t)
	signal()

	f.repo.remove(1)
	f.ctrl.SchedulePoolDrain(1, "sched-pool", 0, false)
	if err := f.ctrl.GracefulShutdown(shutdownContext(t)); err != nil {
		t.Fatalf("GracefulShutdown failed: %v", err)
	}
	f.assertLeftRunning(t, 0)
}

// The signal also cuts off the stops of the control loop and the idle recycle:
// their runners stay tracked, for the drain shutdown to stop.
func TestDrainShutdownStopsRunnersTheSignalCutOff(t *testing.T) {
	cases := []struct {
		name    string
		runners int
		begin   func(f *scheduleFixture, ctx context.Context)
	}{
		{"scale-down", 2, func(f *scheduleFixture, ctx context.Context) {
			f.repo.set(schedPool(1, 0))
			go func() { _ = f.ctrl.Reconcile(ctx) }()
		}},
		{"lifetime stop", 1, func(f *scheduleFixture, ctx context.Context) {
			p := schedPool(1, 0)
			p.MaxRunnerLifetimeSeconds = 60
			f.repo.set(p)
			f.addHungRunner(1)
			go func() { _ = f.ctrl.CheckHungRunners(ctx) }()
		}},
		{"idle recycle", 2, func(f *scheduleFixture, _ context.Context) {
			f.ctrl.ScheduleIdleRecycle(1)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newScheduleFixture(t, drainTimeout(10*time.Millisecond))
			if tc.name != "lifetime stop" {
				f.repo.set(schedPool(1, int64(tc.runners)))
				f.converge()
			}
			ctx, signal := f.start(t)
			stops := f.holdStops()
			t.Cleanup(stops.release)
			tc.begin(f, ctx)
			stops.await(t)
			signal()

			shutdown := shutdownContext(t)
			done := make(chan error, 1)
			go func() { done <- f.ctrl.GracefulShutdown(shutdown) }()
			stops.release()
			if err := <-done; err != nil {
				t.Fatalf("GracefulShutdown failed: %v", err)
			}
			f.assertLeftRunning(t, 0)
			records := readRemovalRecords(t, f.dataDir)
			if len(records) != tc.runners {
				t.Fatalf("want one record per runner, got %+v", records)
			}
			for _, r := range records {
				if r.Reason != orchestrator.RemovalReasonShutdown {
					t.Errorf("a cut off stop must not be recorded, got %+v", r)
				}
			}
		})
	}
}

// With its budget gone a drain shutdown can stop nothing, and must not claim to
// have removed anything.
func TestDrainShutdownOutOfTimeKeepsRunnersTracked(t *testing.T) {
	f := newScheduleFixture(t, drainTimeout(time.Hour))
	f.repo.set(schedPool(1, 4))
	f.converge()
	f.markBusy(1, 2)
	f.holdStops()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := f.ctrl.GracefulShutdown(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("GracefulShutdown = %v, want context.Canceled", err)
	}
	f.assertLeftRunning(t, 4)
	assertNoRemovalRecords(t, f.dataDir)
}

// Only a cut off stop keeps the runner: any other failure untracks and records
// it, as the audit sweeps up what is left.
func TestFailedStopIsStillRecorded(t *testing.T) {
	f := newScheduleFixture(t)
	f.repo.set(schedPool(1, 1))
	f.converge()
	f.engine.TerminateRunnerFn = func(context.Context, string) error { return errors.New("engine error") }

	id := f.reconciler.TrackedPoolRunners(1)[0].ID
	if err := f.ctrl.TerminateRunner(context.Background(), 1, id); err == nil {
		t.Fatal("want the engine error")
	}
	if got := f.running(1); got != 0 {
		t.Errorf("want the runner untracked, got %d", got)
	}
	if records := readRemovalRecords(t, f.dataDir); len(records) != 1 {
		t.Errorf("want one record, got %+v", records)
	}
}

// The time a drain shutdown waits for background work is part of the drain
// timeout, not added to it.
func TestDrainShutdownWaitCountsAgainstDrainTimeout(t *testing.T) {
	f := newScheduleFixture(t, drainTimeout(time.Hour))
	other := schedPool(2, 1)
	other.Name = "other-pool"
	f.repo.set(schedPool(1, 1), other)
	f.converge()
	f.markBusy(2, 1)
	_, signal := f.start(t)
	stops := f.holdStops()
	t.Cleanup(stops.release)
	f.repo.set(other)
	f.repo.remove(1)
	f.ctrl.SchedulePoolDrain(1, "sched-pool", 0, false)
	stops.await(t)
	signal()

	// Two hours pass between the start of the shutdown and the end of the drain.
	var reads atomic.Int32
	base := time.Now()
	f.ctrl.SetClockForTest(func() time.Time {
		if reads.Add(1) == 1 {
			return base
		}
		return base.Add(2 * time.Hour)
	})
	ctx := shutdownContext(t)
	done := make(chan error, 1)
	go func() { done <- f.ctrl.GracefulShutdown(ctx) }()
	stops.release()
	if err := <-done; err != nil {
		t.Fatalf("GracefulShutdown failed: %v", err)
	}
	f.assertLeftRunning(t, 0)
}

// A drain that shutdown cuts short does not wait for the provisioning lock.
func TestCancelledDrainSkipsProvisioningLock(t *testing.T) {
	f := newScheduleFixture(t)
	doomed := schedPool(2, 2)
	doomed.Name = "doomed-pool"
	f.repo.set(doomed)
	f.converge()

	// A reconcile holds the lock.
	f.repo.set(schedPool(1, 1), doomed)
	f.spawn.armed.Store(true)
	held := make(chan error, 1)
	go func() { held <- f.ctrl.Reconcile(context.Background()) }()
	f.spawn.await(t)

	stops := f.holdStops()
	t.Cleanup(stops.release)
	f.repo.remove(2)
	f.ctrl.SchedulePoolDrain(2, "doomed-pool", 0, false)
	stops.await(t)

	ctx := shutdownContext(t)
	done := make(chan error, 1)
	go func() { done <- f.ctrl.DetachShutdown(ctx) }()

	drained := make(chan struct{})
	go func() {
		defer close(drained)
		<-f.ctrl.BackgroundDoneForTest()
		f.ctrl.WaitForBackgroundForTest()
	}()
	select {
	case <-drained:
	case <-time.After(5 * time.Second):
		t.Error("the cancelled drain waits for the provisioning lock")
	}
	close(f.spawn.release)
	if err := <-done; err != nil {
		t.Fatalf("DetachShutdown failed: %v", err)
	}
	if err := <-held; err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
}

// A lifetime stop takes up to RunnerStopTimeout: a reconcile scheduled
// meanwhile runs, whichever reconcile picked the runner.
func TestScheduledReconcileIsNotHeldByLifetimeStop(t *testing.T) {
	for _, source := range []string{"scheduled reconcile", "control loop"} {
		t.Run(source, func(t *testing.T) {
			f := newScheduleFixture(t)
			first := schedPool(1, 0)
			first.MaxRunnerLifetimeSeconds = 60
			second := schedPool(2, 1)
			second.Name = "second-pool"
			f.repo.set(first)
			f.addHungRunner(1)

			provisioned := make(chan struct{})
			spawn := f.engine.SpawnRunnerFn
			f.engine.SpawnRunnerFn = func(ctx context.Context, cfg orchestrator.RunnerConfig) (string, error) {
				defer close(provisioned)
				return spawn(ctx, cfg)
			}
			stops := f.holdStops()
			t.Cleanup(stops.release)

			loop := make(chan error, 1)
			if source == "control loop" {
				go func() { loop <- f.ctrl.Reconcile(context.Background()) }()
			} else {
				f.ctrl.ScheduleReconcile()
				close(loop)
			}
			stops.await(t)

			f.repo.set(first, second)
			f.ctrl.ScheduleReconcile()
			select {
			case <-provisioned:
			case <-time.After(5 * time.Second):
				t.Fatal("the lifetime stop holds up the scheduled reconcile")
			}

			stops.release()
			if err := <-loop; err != nil {
				t.Fatalf("Reconcile failed: %v", err)
			}
			f.ctrl.WaitForBackgroundForTest()
			if got := stops.calls.Load(); got != 1 {
				t.Errorf("want the hung runner stopped once, got %d stops", got)
			}
			if got := f.running(1); got != 0 {
				t.Errorf("want the hung runner gone, got %d", got)
			}
		})
	}
}

// The reconcile ending an idle recycle must not hold the next edit's recycle.
func TestIdleRecycleIsNotHeldByLifetimeStop(t *testing.T) {
	f := newScheduleFixture(t)
	p := schedPool(1, 0)
	p.MaxRunnerLifetimeSeconds = 60
	f.repo.set(p)
	f.addHungRunner(1)

	hung, recycled := make(chan struct{}), make(chan struct{})
	release := make(chan struct{})
	finish := sync.OnceFunc(func() {
		close(release)
		f.ctrl.WaitForBackgroundForTest()
	})
	t.Cleanup(finish)
	sawRecycle := sync.OnceFunc(func() { close(recycled) })
	stop := f.engine.TerminateRunnerFn
	f.engine.TerminateRunnerFn = func(ctx context.Context, id string) error {
		if id == "hung" {
			close(hung)
			<-release
		} else {
			sawRecycle()
		}
		return stop(ctx, id)
	}

	f.ctrl.ScheduleIdleRecycle(1)
	select {
	case <-hung:
	case <-time.After(5 * time.Second):
		t.Fatal("no lifetime stop started")
	}
	f.addRunner(orchestrator.RunnerStatus{
		ID: "idle", Name: "idle", PoolID: 1, PoolName: p.Name, State: "running", SpawnedAt: time.Now(),
	})
	f.ctrl.ScheduleIdleRecycle(1)
	select {
	case <-recycled:
	case <-time.After(5 * time.Second):
		t.Error("the lifetime stop holds up the next recycle")
	}
	finish()
}

// logHook runs hook as each record is logged, to act in the middle of a check.
type logHook struct{ hook func(msg string) }

func (h logHook) Enabled(context.Context, slog.Level) bool { return true }

func (h logHook) WithGroup(string) slog.Handler { return h }

func (h logHook) Handle(_ context.Context, r slog.Record) error {
	h.hook(r.Message)
	return nil
}

func (h logHook) WithAttrs([]slog.Attr) slog.Handler { return h }

// A stop that ends while a later check is looking at its runner is not repeated.
func TestLifetimeStopThatJustFinishedIsNotRepeated(t *testing.T) {
	var onHung atomic.Pointer[func()]
	if err := logging.Setup(logging.Options{Level: "info", Handler: logHook{func(msg string) {
		if fn := onHung.Load(); fn != nil && msg == "hung runner exceeded max lifetime, force terminating" {
			(*fn)()
		}
	}}}); err != nil {
		t.Fatalf("logging setup: %v", err)
	}
	t.Cleanup(func() { _ = logging.Setup(logging.Options{Level: "info"}) })
	f := newScheduleFixture(t)
	p := schedPool(1, 0)
	p.MaxRunnerLifetimeSeconds = 60
	f.repo.set(p)
	f.addHungRunner(1)
	stops := f.holdStops()
	t.Cleanup(stops.release)

	first := make(chan error, 1)
	go func() { first <- f.ctrl.CheckHungRunners(context.Background()) }()
	stops.await(t)

	finish := func() {
		stops.release()
		for deadline := time.Now().Add(5 * time.Second); f.ctrl.IsStoppingForTest("hung"); runtime.Gosched() {
			if time.Now().After(deadline) {
				t.Error("the first stop never finished")
				return
			}
		}
	}
	onHung.Store(&finish)
	if err := f.ctrl.CheckHungRunners(context.Background()); err != nil {
		t.Fatalf("CheckHungRunners failed: %v", err)
	}
	if err := <-first; err != nil {
		t.Fatalf("CheckHungRunners failed: %v", err)
	}
	if got := stops.calls.Load(); got != 1 {
		t.Errorf("want the runner stopped once, got %d stops", got)
	}
}

// Shutdown waits for a lifetime stop a scheduled reconcile left running.
func TestShutdownWaitsForScheduledLifetimeStop(t *testing.T) {
	f := newScheduleFixture(t)
	p := schedPool(1, 0)
	p.MaxRunnerLifetimeSeconds = 60
	f.repo.set(p)
	f.addHungRunner(1)
	stops := f.holdStops()
	t.Cleanup(stops.release)
	f.ctrl.ScheduleReconcile()
	stops.await(t)

	if err := f.ctrl.DetachShutdown(shutdownContext(t)); err != nil {
		t.Fatalf("DetachShutdown failed: %v", err)
	}
	if got := stops.inFlight.Load(); got != 0 {
		t.Errorf("shutdown returned with %d stops in flight", got)
	}
	f.assertLeftRunning(t, 1)
}

// A runner the graceful drain saw busy is left to finish, even if it turns idle
// before the drain looks for late runners.
func TestGracefulDrainLeavesRunnerThatTurnsIdle(t *testing.T) {
	f := newScheduleFixture(t)
	f.repo.set(schedPool(1, 2))
	f.converge()
	busy := f.markBusy(1, 1)
	stops := f.holdStops()
	t.Cleanup(stops.release)

	f.repo.remove(1)
	f.ctrl.SchedulePoolDrain(1, "sched-pool", 0, true)
	stops.await(t) // stopping the idle runner
	f.reconciler.MarkRunnerBusy(busy[0], false)
	stops.release()
	f.ctrl.WaitForBackgroundForTest()

	f.assertLeftRunning(t, 1)
}

// The removed-pool fallback may run between the delete and its drain: the
// drain's own lifetime backstop replaces the fallback's.
func TestScheduledDrainSupersedesFallbackDrain(t *testing.T) {
	f := newScheduleFixture(t)
	f.repo.set(schedPool(1, 1))
	f.converge()
	f.markBusy(1, 1)

	f.repo.remove(1)
	if err := f.ctrl.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	if got := f.ctrl.DrainLimitForTest(1); got != orchestrator.DefaultDrainBackstop {
		t.Fatalf("want the fallback's backstop, got %v", got)
	}
	f.ctrl.SchedulePoolDrain(1, "sched-pool", time.Hour, true)
	f.ctrl.WaitForBackgroundForTest()

	if got := f.ctrl.DrainLimitForTest(1); got != time.Hour {
		t.Errorf("want the pool's lifetime as backstop, got %v", got)
	}
}

// A pool is not reported ready before a reconcile has reached it, even once the
// reconcile scheduled for it has failed.
func TestPoolDiagnosticsAfterFailedReconcile(t *testing.T) {
	f := newScheduleFixture(t)
	f.repo.set(schedPool(1, 1))
	f.repo.fail(fmt.Errorf("database is locked"))
	f.converge()

	if got := f.ctrl.PoolDiagnostics(1); got.HealthStatus != string(orchestrator.HealthProvisioning) {
		t.Errorf("unreconciled pool must show as provisioning, got %+v", got)
	}
	f.repo.fail(nil)
	f.converge()
	if got := f.ctrl.PoolDiagnostics(1); got.HealthStatus != string(orchestrator.HealthHealthy) {
		t.Errorf("reconciled pool must show as healthy, got %+v", got)
	}
}
