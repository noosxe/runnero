package orchestrator_test

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/noosxe/runnero/internal/db"
	"github.com/noosxe/runnero/internal/keys"
	"github.com/noosxe/runnero/internal/orchestrator"
	"github.com/noosxe/runnero/internal/provider"
)

// What happens to a runner of unknown state whose time is up (docs/19 §2.6):
// the container is looked into first, then the provider is asked.

var errBadCredentials = errors.New("401 Bad credentials")

// probe is what the container shows, changeable while the test runs.
type probe struct {
	busy bool
	err  error
}

func (h *restartHarness) show(v *atomic.Value) {
	h.engine.RunnerHasJobFn = func(context.Context, string) (bool, error) {
		p := v.Load().(probe)
		return p.busy, p.err
	}
}

// deadlineFixture is a restarted supervisor that cannot list runners, with one
// adopted runner past its deadline.
type deadlineFixture struct {
	h     *restartHarness
	ctrl  *orchestrator.PoolController
	rec   *orchestrator.Reconciler
	jobs  *mockJobRecorder
	shown *atomic.Value
}

func newDeadlineFixture(t *testing.T, limited bool, shown probe, deregErr error, setup ...func(*restartHarness)) *deadlineFixture {
	t.Helper()
	h := newRestartHarness(t)
	for _, s := range setup {
		s(h)
	}
	age0 := orchestrator.DefaultDrainBackstop + time.Minute
	if limited {
		h.pool.MaxRunnerLifetimeSeconds = 3600
		h.repo.pools = []db.RunnerPool{h.pool}
		age0 = 61 * time.Minute
	}
	h.prov.listErr = errors.New("503")
	h.prov.deregErr = deregErr
	h.gitProv = idleCapable{h.prov}
	f := &deadlineFixture{h: h, jobs: &mockJobRecorder{}, shown: &atomic.Value{}}
	f.shown.Store(shown)
	h.show(f.shown)
	f.ctrl, f.rec = h.lifetime(f.jobs)
	age(t, f.rec, h.pool.ID, adoptedBusy, age0)
	return f
}

func (f *deadlineFixture) check(t *testing.T) {
	t.Helper()
	if err := f.ctrl.CheckHungRunners(context.Background()); err != nil {
		t.Fatalf("CheckHungRunners: %v", err)
	}
}

func TestDeadline_UnknownRunner(t *testing.T) {
	noAgent := probe{err: orchestrator.ErrNoRunnerAgent}
	unreadable := probe{err: errors.New("engine unavailable")}
	type outcome int
	const (
		stopped outcome = iota
		busy
		idle
		kept // still unknown
	)
	cases := map[string]struct {
		shown    probe
		deregErr error
		limited  outcome // in a pool with a lifetime limit
		open     outcome // in one without
	}{
		"job": {shown: probe{busy: true}, limited: busy, open: busy},
		// A process that only looks like a waiting agent proves too little.
		"waiting, no answer":       {shown: probe{}, deregErr: errBadCredentials, limited: idle, open: idle},
		"waiting, impossible":      {shown: probe{}, deregErr: provider.ErrDeregistrationImpossible, limited: idle, open: idle},
		"waiting, deleted":         {shown: probe{}, limited: stopped, open: stopped},
		"waiting, not registered":  {shown: probe{}, deregErr: provider.ErrRunnerNotRegistered, limited: stopped, open: stopped},
		"waiting, busy refusal":    {shown: probe{}, deregErr: provider.ErrRunnerBusy, limited: busy, open: busy},
		"no agent, busy refusal":   {shown: noAgent, deregErr: provider.ErrRunnerBusy, limited: busy, open: busy},
		"no agent, deleted":        {shown: noAgent, limited: stopped, open: stopped},
		"no agent, not registered": {shown: noAgent, deregErr: provider.ErrRunnerNotRegistered, limited: stopped, open: stopped},
		"no agent, no answer":      {shown: noAgent, deregErr: errBadCredentials, limited: stopped, open: kept},
		"no agent, impossible":     {shown: noAgent, deregErr: provider.ErrDeregistrationImpossible, limited: stopped, open: kept},
		"unreadable, no answer":    {shown: unreadable, deregErr: errBadCredentials, limited: stopped, open: kept},
		"unreadable, busy refusal": {shown: unreadable, deregErr: provider.ErrRunnerBusy, limited: busy, open: busy},
	}
	for name, tc := range cases {
		for _, limited := range []bool{true, false} {
			want, pool := tc.open, "no limit"
			if limited {
				want, pool = tc.limited, "limit"
			}
			t.Run(pool+"/"+name, func(t *testing.T) {
				f := newDeadlineFixture(t, limited, tc.shown, tc.deregErr)
				f.check(t)

				gone := slices.Contains(f.h.terminatedIDs(), adoptedBusy)
				if gone != (want == stopped) {
					t.Fatalf("stopped = %v, want %v", gone, want == stopped)
				}
				if want == stopped {
					return
				}
				r, ok := trackedByID(f.rec, f.h.pool.ID, adoptedBusy)
				if !ok {
					t.Fatal("runner not tracked")
				}
				if r.IsBusy != (want == busy) || r.StateUnknown != (want == kept) {
					t.Errorf("busy = %v, unknown = %v", r.IsBusy, r.StateUnknown)
				}
			})
		}
	}
}

// A provider that cannot delete a registration conditionally cannot answer.
func TestDeadline_ProviderWithoutConditionalDeletion(t *testing.T) {
	for name, limited := range map[string]bool{"limit": true, "no limit": false} {
		t.Run(name, func(t *testing.T) {
			f := newDeadlineFixture(t, limited, probe{err: orchestrator.ErrNoRunnerAgent}, nil)
			f.h.gitProv = nil
			f.ctrl, f.rec = f.h.lifetime(f.jobs)
			age(t, f.rec, f.h.pool.ID, adoptedBusy, orchestrator.DefaultDrainBackstop+time.Minute)
			f.check(t)
			if gone := slices.Contains(f.h.terminatedIDs(), adoptedBusy); gone != limited {
				t.Errorf("stopped = %v, want %v", gone, limited)
			}
		})
	}
}

// With nothing to revoke its credential for, a restart during a provider outage
// must leave the pool its idle runners, however long it lasts.
func TestDeadline_IdlePoolSurvivesBrokenCredential(t *testing.T) {
	for name, limited := range map[string]bool{"limit": true, "no limit": false} {
		t.Run(name, func(t *testing.T) {
			f := newDeadlineFixture(t, limited, probe{}, errBadCredentials)
			long := orchestrator.DefaultDrainBackstop + time.Minute
			age(t, f.rec, f.h.pool.ID, adoptedIdle1, long)
			age(t, f.rec, f.h.pool.ID, adoptedIdle2, long)
			f.check(t)
			f.check(t)
			if got := f.h.terminatedIDs(); len(got) != 0 {
				t.Fatalf("stopped idle runners nothing could replace: %v", got)
			}
		})
	}
}

// A runner the provider could not be asked about is asked again, but not on
// every cycle.
func TestDeadline_KeptRunnerIsAskedAgainLater(t *testing.T) {
	f := newDeadlineFixture(t, false, probe{err: orchestrator.ErrNoRunnerAgent}, errBadCredentials)
	f.check(t)
	calls := f.h.prov.deregCalls
	if got := f.h.terminatedIDs(); len(got) != 0 {
		t.Fatalf("stopped without an answer from the provider: %v", got)
	}
	if calls == 0 {
		t.Fatal("provider not asked")
	}
	f.check(t)
	if f.h.prov.deregCalls != calls {
		t.Errorf("asked again at once: %d calls, then %d", calls, f.h.prov.deregCalls)
	}

	r, _ := trackedByID(f.rec, f.h.pool.ID, adoptedBusy)
	r.DeadlineRetryAt = time.Now().Add(-time.Second)
	f.rec.TrackRunner(r)
	f.h.prov.deregErr = nil
	f.check(t)
	if !slices.Contains(f.h.terminatedIDs(), adoptedBusy) {
		t.Error("not stopped once the provider removed its registration")
	}
}

// A job first seen at the deadline gets the whole limit from then.
func TestDeadline_JobSeenAtTheDeadlineRunsItsLimit(t *testing.T) {
	f := newDeadlineFixture(t, true, probe{busy: true}, nil)
	f.check(t)
	f.check(t)
	if got := f.h.terminatedIDs(); len(got) != 0 {
		t.Fatalf("stopped a job that was just seen: %v", got)
	}
	r, ok := trackedByID(f.rec, f.h.pool.ID, adoptedBusy)
	if !ok {
		t.Fatal("runner not tracked")
	}
	r.BusySince = r.BusySince.Add(-61 * time.Minute)
	f.rec.TrackRunner(r)
	f.check(t)
	if !slices.Contains(f.h.terminatedIDs(), adoptedBusy) {
		t.Error("job ran past its limit")
	}
}

// drainedFixture is a drain-shutdown controller whose adopted runner the
// container showed idle at its deadline, with the provider unreachable.
func drainedFixture(t *testing.T) (*deadlineFixture, *orchestrator.PoolController) {
	t.Helper()
	h := newRestartHarness(t)
	h.prov.listErr = errors.New("503")
	h.prov.deregErr = errBadCredentials
	h.gitProv = idleCapable{h.prov}
	f := &deadlineFixture{h: h, shown: &atomic.Value{}, rec: orchestrator.NewReconciler(h.engine)}
	f.shown.Store(probe{})
	h.show(f.shown)
	f.ctrl = orchestrator.NewPoolController(orchestrator.ControllerOptions{
		DB:                   h.repo,
		ContainerEngine:      h.engine,
		ProviderResolver:     &mockGitProviderResolver{providers: map[int64]provider.GitProvider{1: h.provider()}},
		Reconciler:           f.rec,
		GlobalMaxRunners:     10,
		Interval:             time.Hour,
		ShutdownTimeout:      time.Second,
		ShutdownPollInterval: 10 * time.Millisecond,
	})
	if err := f.ctrl.Boot(context.Background()); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	age(t, f.rec, h.pool.ID, adoptedBusy, orchestrator.DefaultDrainBackstop+time.Minute)
	f.check(t)
	if r, ok := trackedByID(f.rec, h.pool.ID, adoptedBusy); !ok || r.StateUnknown || r.IsBusy {
		t.Fatalf("runner not marked idle: %+v", r)
	}
	return f, f.ctrl
}

// The container showing a runner idle once says nothing about later: every stop
// of it looks again, or has the provider delete its registration.
func TestDeadline_RunnerIdleByContainerIsLookedIntoAgain(t *testing.T) {
	later := map[string]probe{
		"job":        {busy: true},
		"unreadable": {err: errors.New("engine unavailable")},
		"no agent":   {err: orchestrator.ErrNoRunnerAgent},
	}
	for name, shown := range later {
		t.Run("drain shutdown/"+name, func(t *testing.T) {
			f, ctrl := drainedFixture(t)
			f.shown.Store(shown)
			done := drainShutdown(t, ctrl)
			time.Sleep(300 * time.Millisecond)
			if slices.Contains(f.h.terminatedIDs(), adoptedBusy) {
				t.Error("stopped without the wait a possible job gets")
			}
			<-done
			if !slices.Contains(f.h.terminatedIDs(), adoptedBusy) {
				t.Error("left running after the drain timeout")
			}
		})
		t.Run("pool delete/"+name, func(t *testing.T) {
			f, ctrl := drainedFixture(t)
			f.shown.Store(shown)
			f.h.deletePool()
			ctrl.DrainPool(context.Background(), f.h.pool.ID, f.h.pool.Name, 0, true)
			if slices.Contains(f.h.terminatedIDs(), adoptedBusy) {
				t.Error("stopped by the drain")
			}
		})
		t.Run("recycle/"+name, func(t *testing.T) {
			f, ctrl := drainedFixture(t)
			f.shown.Store(shown)
			f.h.prov.deregErr = provider.ErrDeregistrationImpossible
			if err := ctrl.RecycleIdleRunners(context.Background(), f.h.pool.ID); err != nil {
				t.Fatalf("RecycleIdleRunners: %v", err)
			}
			if slices.Contains(f.h.terminatedIDs(), adoptedBusy) {
				t.Error("stopped by the recycle")
			}
		})
	}

	t.Run("recycle/idle", func(t *testing.T) {
		f, ctrl := drainedFixture(t)
		f.h.prov.deregErr = provider.ErrDeregistrationImpossible
		if err := ctrl.RecycleIdleRunners(context.Background(), f.h.pool.ID); err != nil {
			t.Fatalf("RecycleIdleRunners: %v", err)
		}
		if !slices.Contains(f.h.terminatedIDs(), adoptedBusy) {
			t.Error("kept although the look before the stop showed no job")
		}
	})
}

// A webhook can turn a runner of a deleted pool into an idle one that nothing
// retries. The backstop ends it all the same.
func TestDeadline_DeletedPoolBackstopCoversEveryRunner(t *testing.T) {
	t.Run("after a restart", func(t *testing.T) {
		h := newRestartHarness(t)
		h.prov.listErr = errors.New("503")
		ctrl, rec := h.lifetime(nil)
		h.deletePool()
		ctrl.DrainPool(context.Background(), h.pool.ID, h.pool.Name, 0, true)
		rec.MarkRunnerBusy(adoptedBusy, false) // a "completed" webhook

		age(t, rec, h.pool.ID, adoptedBusy, orchestrator.DefaultDrainBackstop+time.Minute)
		if err := ctrl.CheckHungRunners(context.Background()); err != nil {
			t.Fatalf("CheckHungRunners: %v", err)
		}
		if got := h.terminatedIDs(); !slices.Equal(got, []string{adoptedBusy}) {
			t.Errorf("terminated = %v, want only %s", got, adoptedBusy)
		}
	})
	t.Run("without one", func(t *testing.T) {
		h := newRestartHarness(t)
		ctrl, rec := h.lifetime(nil)
		showAdopted(t, rec)
		rec.MarkRunnerBusy(adoptedBusy, true)
		h.deletePool()
		ctrl.DrainPool(context.Background(), h.pool.ID, h.pool.Name, 0, true)
		rec.MarkRunnerBusy(adoptedBusy, false)

		r, ok := trackedByID(rec, h.pool.ID, adoptedBusy)
		if !ok {
			t.Fatal("runner not tracked")
		}
		r.AdoptedAt = time.Time{} // as one spawned by this supervisor
		r.BusySince = time.Now().Add(-orchestrator.DefaultDrainBackstop - time.Minute)
		rec.TrackRunner(r)
		if err := ctrl.CheckHungRunners(context.Background()); err != nil {
			t.Fatalf("CheckHungRunners: %v", err)
		}
		if !slices.Contains(h.terminatedIDs(), adoptedBusy) {
			t.Error("runner of a deleted pool outlived its backstop")
		}
	})
}

// A restart must not give a running job a fresh limit: its job row knows when
// it started.
func TestDeadline_JobClockStartsAtItsRow(t *testing.T) {
	const name = "runnero-restart-pool-busy"
	cases := map[string]struct {
		started time.Duration // before now
		stopped bool
	}{
		"row of this runner":        {started: 8 * time.Minute, stopped: true},
		"row older than the runner": {started: time.Hour},
	}
	for label, tc := range cases {
		t.Run(label, func(t *testing.T) {
			h := newRestartHarness(t) // spawned 10 minutes ago
			h.pool.MaxRunnerLifetimeSeconds = 300
			h.repo.pools = []db.RunnerPool{h.pool}
			jobs := &mockJobRecorder{openStarts: map[string]time.Time{name: time.Now().Add(-tc.started)}}
			ctrl, _ := h.lifetime(jobs)
			// The first cycle's listing shows it busy, the second ends it.
			for range 2 {
				if err := ctrl.Reconcile(context.Background()); err != nil {
					t.Fatalf("Reconcile: %v", err)
				}
			}
			if got := slices.Contains(h.terminatedIDs(), adoptedBusy); got != tc.stopped {
				t.Errorf("stopped = %v, want %v", got, tc.stopped)
			}
		})
	}
}

// hangingIdle answers no conditional deregistration until it is released.
type hangingIdle struct {
	*mockGitProvider
	release chan struct{}
}

func (p hangingIdle) DeregisterIdleRunner(ctx context.Context, _ provider.RegistrationScope, _, _ string) error {
	select {
	case <-p.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestDeadline_CheckDoesNotHoldUpReconcile(t *testing.T) {
	h := newRestartHarness(t)
	h.pool.MaxRunnerLifetimeSeconds = 3600
	h.repo.pools = []db.RunnerPool{h.pool}
	h.prov.listErr = errors.New("503")
	release := make(chan struct{})
	h.gitProv = hangingIdle{h.prov, release}
	ctrl, rec := h.lifetime(nil)
	age(t, rec, h.pool.ID, adoptedBusy, 61*time.Minute)

	done := make(chan error, 1)
	go func() { done <- ctrl.Reconcile(context.Background()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("reconcile waited for the provider")
	}
	if err := ctrl.Reconcile(context.Background()); err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}

	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for !slices.Contains(h.terminatedIDs(), adoptedBusy) {
		if time.Now().After(deadline) {
			t.Fatal("runner not stopped once the provider answered")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A row left open for a runner its container shows idle is not the current
// job's: the next job does not inherit its start.
func TestDeadline_IdleRunnersNextJobDoesNotInheritAnOldRow(t *testing.T) {
	h := newRestartHarness(t) // spawned 10 minutes ago
	h.pool.MaxRunnerLifetimeSeconds = 300
	h.repo.pools = []db.RunnerPool{h.pool}
	h.prov.listErr = errors.New("503")
	h.hasJob()
	jobs := &mockJobRecorder{openStarts: map[string]time.Time{"runnero-restart-pool-busy": time.Now().Add(-8 * time.Minute)}}
	ctrl, rec := h.lifetime(jobs)
	age(t, rec, h.pool.ID, adoptedBusy, 6*time.Minute)
	if err := ctrl.CheckHungRunners(context.Background()); err != nil {
		t.Fatalf("CheckHungRunners: %v", err)
	}

	rec.MarkRunnerBusy(adoptedBusy, true)
	if err := ctrl.CheckHungRunners(context.Background()); err != nil {
		t.Fatalf("CheckHungRunners: %v", err)
	}
	if got := h.terminatedIDs(); len(got) != 0 {
		t.Errorf("new job stopped by an old row's clock: %v", got)
	}
}

// A listing that agrees with the container is the provider's own word: the
// runner needs no further look before a stop.
func TestDeadline_ListingConfirmsARunnerIdleByContainer(t *testing.T) {
	f := newDeadlineFixture(t, false, probe{}, errBadCredentials)
	f.check(t)
	if r, _ := trackedByID(f.rec, f.h.pool.ID, adoptedBusy); !r.IdleByContainer {
		t.Fatal("runner not idle by its container")
	}

	r, _ := trackedByID(f.rec, f.h.pool.ID, adoptedBusy)
	f.h.prov.listErr = nil
	f.h.prov.remoteRunners = []provider.RemoteRunnerStatus{{Name: r.Name, Online: true}}
	if err := f.ctrl.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	r, _ = trackedByID(f.rec, f.h.pool.ID, adoptedBusy)
	if r.IdleByContainer || r.StateUnknown || r.IsBusy {
		t.Errorf("idle by container = %v, unknown = %v, busy = %v", r.IdleByContainer, r.StateUnknown, r.IsBusy)
	}
}

// retryNow lets the retry of a runner the provider could not answer for fall due.
func (f *deadlineFixture) retryNow(t *testing.T) {
	t.Helper()
	r, ok := trackedByID(f.rec, f.h.pool.ID, adoptedBusy)
	if !ok {
		t.Fatal("runner not tracked")
	}
	r.DeadlineRetryAt = time.Now().Add(-time.Second)
	f.rec.TrackRunner(r)
}

// A runner its container shows waiting stays while the provider cannot answer,
// and is asked about again until it does.
func TestDeadline_WaitingRunnerIsAskedAboutAgain(t *testing.T) {
	for name, limited := range map[string]bool{"limit": true, "no limit": false} {
		t.Run(name, func(t *testing.T) {
			f := newDeadlineFixture(t, limited, probe{}, errBadCredentials)
			f.check(t)
			calls := f.h.prov.deregCalls
			f.check(t)
			if f.h.prov.deregCalls != calls {
				t.Errorf("asked again at once: %d calls, then %d", calls, f.h.prov.deregCalls)
			}

			// Still no answer, and a container that cannot be read this time.
			f.shown.Store(probe{err: errors.New("engine unavailable")})
			f.retryNow(t)
			f.check(t)
			if f.h.prov.deregCalls == calls {
				t.Error("not asked again")
			}
			if got := f.h.terminatedIDs(); len(got) != 0 {
				t.Fatalf("stopped without an answer from the provider: %v", got)
			}

			f.shown.Store(probe{})
			f.h.prov.deregErr = provider.ErrRunnerNotRegistered
			f.retryNow(t)
			f.check(t)
			if !slices.Contains(f.h.terminatedIDs(), adoptedBusy) {
				t.Error("not stopped once the provider answered")
			}
		})
	}
}

// A runner whose registration is gone takes no job, so a stop that failed is
// tried again and the runner is no standby meanwhile.
func TestDeadline_FailedStopAfterTheDeletionIsRetried(t *testing.T) {
	for name, shown := range map[string]probe{"waiting": {}, "no agent": {err: orchestrator.ErrNoRunnerAgent}} {
		t.Run(name, func(t *testing.T) {
			f := newDeadlineFixture(t, false, shown, nil)
			terminate := f.h.engine.TerminateRunnerFn
			var attempts atomic.Int32
			f.h.engine.TerminateRunnerFn = func(ctx context.Context, id string) error {
				if id == adoptedBusy && attempts.Add(1) == 1 {
					return errors.New("engine unavailable")
				}
				return terminate(ctx, id)
			}
			f.check(t)
			if err := f.ctrl.Reconcile(context.Background()); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if !slices.Contains(f.h.terminatedIDs(), adoptedBusy) {
				t.Errorf("stop not tried again: %d attempts", attempts.Load())
			}
		})
	}
}

// A runner that exits while its deadline check is under way ends as its exit
// says, not as a runner the deadline stopped.
func TestDeadline_ExitDuringTheCheckIsLeftToTheReap(t *testing.T) {
	f := newDeadlineFixture(t, true, probe{}, provider.ErrRunnerNotRegistered)
	ctx := context.Background()
	f.h.engine.RunnerHasJobFn = func(context.Context, string) (bool, error) {
		f.h.mu.Lock()
		r := f.h.live[adoptedBusy]
		r.State, r.ExitCode = "exited", 0
		f.h.live[adoptedBusy] = r
		f.h.mu.Unlock()
		if err := f.ctrl.HandleContainerEvent(ctx, orchestrator.ContainerEvent{
			Action: "die", ContainerID: adoptedBusy, PoolID: f.h.pool.ID, PoolName: f.h.pool.Name,
		}); err != nil {
			t.Errorf("HandleContainerEvent: %v", err)
		}
		return false, errors.New("container is not running")
	}
	f.check(t)
	if got := f.h.terminatedIDs(); len(got) != 0 {
		t.Fatalf("stopped by the check: %v", got)
	}
	if err := f.ctrl.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(f.jobs.records) != 0 {
		t.Errorf("recorded as timed out: %+v", f.jobs.records)
	}
	var statuses []string
	for _, c := range f.jobs.closes {
		if c.runnerName == "runnero-restart-pool-busy" {
			statuses = append(statuses, c.status)
		}
	}
	if !slices.Equal(statuses, []string{"completed"}) {
		t.Errorf("job row closed as %v, want completed", statuses)
	}
}

// The stale-row sweep is for rows nothing else will close: a job older than the
// limit on a runner that survived a restart ends as timed out.
func TestDeadline_StaleRowSweepLeavesTrackedRunners(t *testing.T) {
	h := newRestartHarness(t)
	ctx := context.Background()
	derived, err := keys.Derive("01234567890123456789012345678901")
	if err != nil {
		t.Fatalf("keys.Derive: %v", err)
	}
	database, err := db.Open(db.Options{Path: ":memory:", EncryptionKey: derived.DBEncryptionKey})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	profile, err := database.CreateAuthProfile(ctx, db.CreateAuthProfileParams{
		Name: "auth", AuthMethod: "pat", TokenEncrypted: sql.NullString{String: "token", Valid: true},
	})
	if err != nil {
		t.Fatalf("CreateAuthProfile: %v", err)
	}
	created, err := database.CreateRunnerPool(ctx, db.CreateRunnerPoolParams{
		Name: h.pool.Name, Provider: "github", Scope: "repo", AuthProfileID: profile.ID,
		Labels: "self-hosted", RunnerImage: "ghcr.io/noosxe/runnero:latest",
	})
	if err != nil {
		t.Fatalf("CreateRunnerPool: %v", err)
	}
	h.pool.ID, h.pool.MaxRunnerLifetimeSeconds = created.ID, 3600
	h.repo.pools = []db.RunnerPool{h.pool}
	h.repo.targets = map[int64][]string{created.ID: {restartTarget}}
	for id, r := range h.live {
		r.PoolID, r.SpawnedAt = created.ID, time.Now().Add(-4*time.Hour).UTC()
		h.live[id] = r
	}
	started := time.Now().Add(-3 * time.Hour).UTC()
	for _, name := range []string{"runnero-restart-pool-busy", "runnero-restart-pool-gone"} {
		if err := database.OpenTransitionJob(ctx, created.ID, name, started); err != nil {
			t.Fatalf("OpenTransitionJob: %v", err)
		}
	}

	ctrl := orchestrator.NewPoolController(orchestrator.ControllerOptions{
		DB: h.repo, ContainerEngine: h.engine, Reconciler: orchestrator.NewReconciler(h.engine),
		ProviderResolver: &mockGitProviderResolver{providers: map[int64]provider.GitProvider{1: h.provider()}},
		JobRecorder:      database, GlobalMaxRunners: 10, Interval: time.Hour,
	})
	if err := ctrl.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	if err := ctrl.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	rows, err := database.ListJobHistory(ctx, db.ListJobHistoryParams{Limit: 10})
	if err != nil {
		t.Fatalf("ListJobHistory: %v", err)
	}
	statuses := map[string]string{}
	for _, row := range rows {
		statuses[row.RunnerName] = row.Status
	}
	want := map[string]string{"runnero-restart-pool-busy": "timeout", "runnero-restart-pool-gone": "interrupted"}
	if !maps.Equal(statuses, want) {
		t.Errorf("job rows = %v, want %v", statuses, want)
	}
}
