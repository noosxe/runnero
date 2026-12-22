package orchestrator_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/noosxe/runnero/internal/logging"
	"github.com/noosxe/runnero/internal/orchestrator"
	"github.com/noosxe/runnero/internal/webhook"
)

// onePool boots one pool of idle+busy runners, busy of them with a job.
func onePool(t *testing.T, idle, busy int, options ...func(*orchestrator.ControllerOptions)) (f *scheduleFixture, busyIDs map[string]bool) {
	t.Helper()
	f = newScheduleFixture(t, options...)
	p := schedPool(1, int64(idle+busy))
	p.MaxConcurrency = int64(idle + busy)
	f.repo.set(p)
	f.converge()
	busyIDs = map[string]bool{}
	for _, id := range f.markBusy(1, busy) {
		busyIDs[id] = true
	}
	if got := f.running(1); got != idle+busy {
		t.Fatalf("want %d runners, got %d", idle+busy, got)
	}
	return f, busyIDs
}

// stops replaces the engine's stop. Each call of hang gets the runner and how
// often it has been stopped so far; if it reports true, the stop hangs until its
// context ends. Like the Docker client, it stops nothing once that has ended.
func (f *scheduleFixture) stops(hang func(ctx context.Context, id string, attempt int) bool) (attempts func(id string) int) {
	var mu sync.Mutex
	calls := map[string]int{}
	stop := f.engine.TerminateRunnerFn
	f.engine.TerminateRunnerFn = func(ctx context.Context, id string) error {
		mu.Lock()
		calls[id]++
		n := calls[id]
		mu.Unlock()
		if hang(ctx, id, n) {
			<-ctx.Done()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return stop(ctx, id)
	}
	return func(id string) int {
		mu.Lock()
		defer mu.Unlock()
		return calls[id]
	}
}

func receive(t *testing.T, ch <-chan string, what string) string {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("never happened: " + what)
		return ""
	}
}

// A drain shutdown stops all busy runners a hard delete left at once.
func TestDrainShutdownStopsBusyRunnersOfHardDeleteAtOnce(t *testing.T) {
	const busy = 12
	f, _ := onePool(t, 0, busy, drainTimeout(50*time.Millisecond))
	_, signal := f.start(t)
	first := make(chan string, busy)
	all := make(chan struct{})
	var mu sync.Mutex
	together := 0
	f.stops(func(ctx context.Context, id string, attempt int) bool {
		if attempt == 1 { // the drain's, which the wait limit cuts off
			first <- id
			return true
		}
		mu.Lock()
		if together++; together == busy {
			close(all)
		}
		mu.Unlock()
		select { // a stop takes as long as it takes to have started them all
		case <-all:
		case <-ctx.Done():
		}
		return false
	})
	f.deletePool(1, false)
	for range busy {
		receive(t, first, "the drain stopping every busy runner")
	}
	signal()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := f.ctrl.GracefulShutdown(ctx); err != nil {
		t.Errorf("GracefulShutdown failed: %v", err)
	}
	f.assertLeftRunning(t, 0)
}

// Hung stops of idle runners do not keep a busy one from being stopped.
func TestDrainShutdownStopsBusyRunnerDespiteHungIdleStops(t *testing.T) {
	const idle = 30
	f, busy := onePool(t, idle, 1, drainTimeout(50*time.Millisecond),
		func(o *orchestrator.ControllerOptions) { o.GlobalMaxRunners = idle + 1 })
	_, signal := f.start(t)
	f.stops(func(_ context.Context, id string, attempt int) bool { return !busy[id] || attempt == 1 })
	f.deletePool(1, false)
	signal()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := f.ctrl.GracefulShutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("GracefulShutdown = %v, want context.DeadlineExceeded", err)
	}
	f.waitForBackground(t)
	f.assertLeftRunning(t, idle)
}

// A hung stop of an idle runner holds up no other stop of the drain.
func TestHungIdleStopHoldsUpNoOtherDrainStop(t *testing.T) {
	f, busy := onePool(t, 2, 1)
	stopped := make(chan string, 3)
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish)
	var once sync.Once
	f.stops(func(_ context.Context, id string, _ int) bool {
		held := false
		if !busy[id] {
			once.Do(func() { held = true })
		}
		if held {
			<-release
		} else {
			stopped <- id
		}
		return false
	})
	f.deletePool(1, false)
	receive(t, stopped, "a second stop while the first hangs")
	receive(t, stopped, "a third stop while the first hangs")
	finish()
	f.waitForBackground(t)
	if got := f.running(1); got != 0 {
		t.Errorf("want every runner gone, got %d", got)
	}
}

// A drain stops eight idle runners at a time, and busy ones besides.
func TestDrainBoundsIdleStopsOnly(t *testing.T) {
	const idle = 12
	f, busy := onePool(t, idle, 1)
	started := make(chan string, idle+1)
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish)
	var mu sync.Mutex
	inFlight, most := 0, 0
	f.stops(func(_ context.Context, id string, _ int) bool {
		if busy[id] {
			started <- "busy"
			return false
		}
		mu.Lock()
		inFlight++
		most = max(most, inFlight)
		mu.Unlock()
		started <- "idle"
		<-release
		mu.Lock()
		inFlight--
		mu.Unlock()
		return false
	})
	f.deletePool(1, false)
	seen := map[string]int{}
	for range 9 {
		seen[receive(t, started, "eight idle stops and the busy one")]++
	}
	if seen["busy"] != 1 {
		t.Errorf("want the busy runner stopped besides the idle ones, got %v", seen)
	}
	finish()
	f.waitForBackground(t)
	mu.Lock()
	defer mu.Unlock()
	if most != 8 {
		t.Errorf("want eight idle stops at once, got %d", most)
	}
}

// A force-pass stop that never returns is reported.
func TestDrainShutdownReportsHungForceStop(t *testing.T) {
	f, _ := onePool(t, 0, 1, drainTimeout(50*time.Millisecond))
	f.stops(func(context.Context, string, int) bool { return true })

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := f.ctrl.GracefulShutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("GracefulShutdown = %v, want context.DeadlineExceeded", err)
	}
	f.assertLeftRunning(t, 1)
}

// captureLogs collects the messages logged by controllers made from here on.
func captureLogs(t *testing.T) (logged func(part string) bool) {
	t.Helper()
	var mu sync.Mutex
	var messages []string
	if err := logging.Setup(logging.Options{Level: "info", Handler: logHook{func(msg string) {
		mu.Lock()
		defer mu.Unlock()
		messages = append(messages, msg)
	}}}); err != nil {
		t.Fatalf("logging setup: %v", err)
	}
	t.Cleanup(func() { _ = logging.Setup(logging.Options{Level: "info"}) })
	return func(part string) bool {
		mu.Lock()
		defer mu.Unlock()
		for _, m := range messages {
			if strings.Contains(m, part) {
				return true
			}
		}
		return false
	}
}

// A detach shutdown cutting a drain short says so, and still drops what belonged
// to the deleted pool.
func TestDetachShutdownDuringDrain(t *testing.T) {
	for _, graceful := range []bool{false, true} {
		t.Run(map[bool]string{false: "hard", true: "graceful"}[graceful], func(t *testing.T) {
			logged := captureLogs(t)
			f, _ := onePool(t, 2, 1)
			if err := f.ctrl.HandleWorkflowJob(context.Background(), "github", &webhook.WorkflowJobEvent{
				Action:      "queued",
				WorkflowJob: webhook.WorkflowJobPayload{ID: 7, Labels: []string{"self-hosted"}},
				Repository:  webhook.RepositoryPayload{FullName: "acme/widgets"},
			}); err != nil {
				t.Fatalf("HandleWorkflowJob failed: %v", err)
			}
			if f.ctrl.BookingStateForTest(1) == 0 {
				t.Fatal("want a booking")
			}
			held := f.holdStops()
			t.Cleanup(held.release)
			f.deletePool(1, graceful)
			held.await(t)

			if err := f.ctrl.DetachShutdown(shutdownContext(t)); err != nil {
				t.Fatalf("DetachShutdown failed: %v", err)
			}
			f.waitForBackground(t)

			if !logged("pool drain cut short") {
				t.Error("want the cut short drain logged")
			}
			if logged("pool drained") || logged("trying again") || logged("tried again") {
				t.Error("want no claim that the pool was drained or that stops are retried")
			}
			if got := f.ctrl.PoolDiagnostics(1); got.HealthStatus != string(orchestrator.HealthProvisioning) {
				t.Errorf("want the pool's diagnostics dropped, got %+v", got)
			}
			if got := f.ctrl.BookingStateForTest(1); got != 0 {
				t.Errorf("want the pool's bookings dropped, got %d", got)
			}
			// With runners left to stop, the drain is not recorded as running:
			// that would keep a later one from stopping them.
			if got := f.ctrl.DrainLimitForTest(1); got != 0 {
				t.Errorf("want no drain backstop, got %s", got)
			}
			// Stops cut off by the shutdown, not by a hung engine, leave idle
			// runners idle: a drain shutdown stops them at once.
			idle := 0
			for _, r := range f.reconciler.TrackedPoolRunners(1) {
				if !r.IsBusy {
					idle++
				}
			}
			if idle != 2 {
				t.Errorf("want the 2 idle runners still idle, got %d", idle)
			}
		})
	}
}

// A graceful delete must not kill a job, and nothing tells whether a runner it
// failed to stop has taken one since: it is left alone, under the backstop.
func TestGracefulDeleteDoesNotRetryAFailedStop(t *testing.T) {
	f, _ := onePool(t, 2, 0)
	f.ctrl.SetRemovalTimeoutForTest(50 * time.Millisecond)
	var mu sync.Mutex
	hung := ""
	attempts := f.stops(func(_ context.Context, id string, _ int) bool {
		mu.Lock()
		defer mu.Unlock()
		if hung == "" {
			hung = id
		}
		return id == hung
	})
	f.repo.remove(1)
	f.ctrl.SchedulePoolDrain(1, "sched-pool", 90*time.Minute, true)
	f.waitForBackground(t)
	if err := f.ctrl.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	f.waitForBackground(t)

	mu.Lock()
	id := hung
	mu.Unlock()
	if got := attempts(id); got != 1 {
		t.Errorf("want one stop of the runner, got %d", got)
	}
	if got := f.running(1); got != 1 {
		t.Errorf("want the runner left, got %d", got)
	}
	for _, r := range f.reconciler.TrackedPoolRunners(1) {
		if !r.IsBusy {
			t.Errorf("want %s counted as busy", r.ID)
		}
	}
	if got := f.ctrl.DrainLimitForTest(1); got != 90*time.Minute {
		t.Errorf("want the pool's lifetime as backstop, got %s", got)
	}
}

// adopt puts an idle runner on the engine that started age ago, and has the
// audit adopt it, as after a restart.
func (f *scheduleFixture) adopt(t *testing.T, id string, age time.Duration) {
	t.Helper()
	f.mu.Lock()
	f.live = append(f.live, orchestrator.RunnerStatus{
		ID: id, Name: id, PoolID: 1, PoolName: "sched-pool",
		State: "running", SpawnedAt: time.Now().Add(-age),
	})
	f.mu.Unlock()
	if _, err := f.reconciler.Audit(context.Background()); err != nil {
		t.Fatalf("Audit failed: %v", err)
	}
}

// The backstop of a runner counted as busy for a hung stop runs from then, also
// for an adopted one, however long it has been up.
func TestHungGracefulStopOfAdoptedRunnerIsNotBackstoppedAtOnce(t *testing.T) {
	cases := []struct {
		name  string
		age   time.Duration // past the backstop the drain records
		drain func(f *scheduleFixture)
	}{
		{"scheduled drain", 2 * time.Hour, func(f *scheduleFixture) {
			f.repo.remove(1)
			f.ctrl.SchedulePoolDrain(1, "sched-pool", time.Hour, true)
		}},
		{"fallback drain", orchestrator.DefaultDrainBackstop + time.Hour, func(f *scheduleFixture) {
			f.repo.remove(1)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newScheduleFixture(t)
			p := schedPool(1, 0)
			p.MaxRunnerLifetimeSeconds = 3600
			f.repo.set(p)
			f.adopt(t, "old", tc.age)
			f.ctrl.SetRemovalTimeoutForTest(50 * time.Millisecond)
			attempts := f.stops(func(_ context.Context, _ string, attempt int) bool { return attempt == 1 })

			tc.drain(f)
			for range 2 {
				f.waitForBackground(t)
				if err := f.ctrl.Reconcile(context.Background()); err != nil {
					t.Fatalf("Reconcile failed: %v", err)
				}
			}

			if got := attempts("old"); got != 1 {
				t.Errorf("want one stop, got %d", got)
			}
			if got := f.running(1); got != 1 {
				t.Errorf("want the runner left, got %d", got)
			}
		})
	}
}

// A runner that appeared while a graceful delete was draining, and whose stop
// hangs, is backstopped at the pool's own lifetime, and the log says why.
func TestHungStopOfLateRunnerKeepsPoolLifetime(t *testing.T) {
	logged := captureLogs(t)
	f := newScheduleFixture(t)
	f.repo.set(schedPool(1, 2))
	f.converge()
	known := map[string]bool{}
	for _, r := range f.reconciler.TrackedPoolRunners(1) {
		known[r.ID] = true
	}

	// The next cycle replaces a runner that has exited.
	f.finishJobs(f.idleRunner(1))
	f.spawn.armed.Store(true)
	f.ctrl.ScheduleReconcile()
	f.spawn.await(t)

	f.ctrl.SetRemovalTimeoutForTest(50 * time.Millisecond)
	attempts := f.stops(func(_ context.Context, id string, attempt int) bool { return !known[id] && attempt == 1 })
	f.repo.remove(1)
	f.removal.armed.Store(true)
	f.ctrl.SchedulePoolDrain(1, "sched-pool", 90*time.Minute, true)
	f.removal.await(t) // the drain has looked at the runners
	close(f.removal.release)
	close(f.spawn.release)
	f.waitForBackground(t)

	left := f.reconciler.TrackedPoolRunners(1)
	if len(left) != 1 || known[left[0].ID] || attempts(left[0].ID) != 1 {
		t.Fatalf("want the late runner left after one stop, got %+v", left)
	}
	if got := f.ctrl.DrainLimitForTest(1); got != 90*time.Minute {
		t.Errorf("want the pool's lifetime as backstop, got %s", got)
	}
	if !logged("counting the runner as busy") {
		t.Error("want it logged that the runner counts as busy")
	}
}

// A drain cut short, here by a deadline of its caller's, leaves the idle runners
// it did not stop to a later one, also with busy runners in the pool.
func TestCutShortGracefulDrainIsTakenUpAgain(t *testing.T) {
	logged := captureLogs(t)
	f, busy := onePool(t, 2, 1)
	f.stops(func(_ context.Context, _ string, attempt int) bool { return attempt == 1 })
	f.repo.remove(1)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	f.ctrl.DrainPool(ctx, 1, "sched-pool", 0, true)
	if got := f.running(1); got != 3 {
		t.Fatalf("want the drain cut short, got %d runners", got)
	}
	if !logged("pool drain cut short") || logged("shutdown") {
		t.Error("want the drain logged as cut short, without blaming a shutdown")
	}

	if err := f.ctrl.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	left := f.reconciler.TrackedPoolRunners(1)
	if len(left) != 1 || !busy[left[0].ID] {
		t.Errorf("want only the busy runner left, got %+v", left)
	}
	if got := f.ctrl.DrainLimitForTest(1); got != orchestrator.DefaultDrainBackstop {
		t.Errorf("want the busy runner backstopped, got %s", got)
	}
}
