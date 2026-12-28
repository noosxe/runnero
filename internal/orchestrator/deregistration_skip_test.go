package orchestrator_test

// Deregistration skips (docs/03 §3b): every skip is logged, discretionary
// idle drains keep a runner whose deregistration could not be attempted, and
// removals that must complete go ahead regardless.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/noosxe/runnero/internal/db"
	"github.com/noosxe/runnero/internal/logging"
	"github.com/noosxe/runnero/internal/orchestrator"
	"github.com/noosxe/runnero/internal/provider"
	"github.com/noosxe/runnero/internal/webhook"
)

// listHookProvider runs onList during the reconcile's runner listing, which
// comes after the pool load and provider resolution and before any drain.
type listHookProvider struct {
	*mockGitProvider
	onList  func()
	deregFn func(ctx context.Context) error
}

// deregFn, when set, replaces the mock's deregistration.
func (p *listHookProvider) DeregisterRunner(ctx context.Context, scope provider.RegistrationScope, targetURL, runnerName string) error {
	if p.deregFn != nil {
		return p.deregFn(ctx)
	}
	return p.mockGitProvider.DeregisterRunner(ctx, scope, targetURL, runnerName)
}

func (p *listHookProvider) ListRunners(ctx context.Context, scope provider.RegistrationScope, targetURL string) ([]provider.RemoteRunnerStatus, error) {
	if p.onList != nil {
		p.onList()
	}
	return p.mockGitProvider.ListRunners(ctx, scope, targetURL)
}

// noDeregProvider hides the mock's RunnerDeregistrar implementation.
type noDeregProvider struct{ provider.GitProvider }

type skipHarness struct {
	ctrl     *orchestrator.PoolController
	engine   *orchestrator.MockContainerProvider
	rec      *orchestrator.Reconciler
	repo     *mockPoolRepo
	resolver *mockGitProviderResolver
	gitProv  *listHookProvider
	logs     *bytes.Buffer
	fleet    []orchestrator.RunnerStatus // what the engine audit lists
	fleetMu  sync.Mutex                  // shutdown passes stop runners at once
	now      time.Time                   // the controller's clock
	dataDir  string
}

func (h *skipHarness) advance(d time.Duration) { h.now = h.now.Add(d) }

const skipPoolID = 323

func newSkipHarness(t *testing.T, minIdle int64) *skipHarness {
	t.Helper()
	logs := &bytes.Buffer{}
	if err := logging.Setup(logging.Options{Level: "info", Writer: logs}); err != nil {
		t.Fatalf("logging.Setup: %v", err)
	}
	t.Cleanup(func() { _ = logging.Setup(logging.Options{Level: "info"}) })

	pool := db.RunnerPool{
		ID: skipPoolID, Name: "skip-pool", Provider: "github", Scope: "repo",
		AuthProfileID: 30, MinIdleRunners: minIdle, MaxConcurrency: 5,
		RunnerImage: "ghcr.io/noosxe/runnero:latest",
	}
	h := &skipHarness{logs: logs, gitProv: &listHookProvider{mockGitProvider: &mockGitProvider{}}}
	h.repo = &mockPoolRepo{pools: []db.RunnerPool{pool}, targets: map[int64][]string{pool.ID: {"https://github.com/owner/repo"}}}
	h.resolver = &mockGitProviderResolver{providers: map[int64]provider.GitProvider{30: h.gitProv}}
	for _, name := range []string{"a", "b"} {
		h.fleet = append(h.fleet, orchestrator.RunnerStatus{
			PoolID: skipPoolID, ID: "r-" + name, Name: "runnero-skip-" + name, PoolName: "skip-pool", State: "running",
			TargetURL: "https://github.com/owner/repo", Scope: "repo",
		})
	}
	h.now = time.Now()
	h.dataDir = t.TempDir()
	h.engine = &orchestrator.MockContainerProvider{
		AuditRunnersFn: func(ctx context.Context) ([]orchestrator.RunnerStatus, error) {
			h.fleetMu.Lock()
			defer h.fleetMu.Unlock()
			return slices.Clone(h.fleet), nil
		},
		SpawnRunnerFn: func(ctx context.Context, config orchestrator.RunnerConfig) (string, error) {
			h.fleetMu.Lock()
			defer h.fleetMu.Unlock()
			h.fleet = append(h.fleet, orchestrator.RunnerStatus{
				PoolID: skipPoolID, ID: config.Name, Name: config.Name, PoolName: config.PoolName,
				State: "running", TargetURL: config.RepoURL,
			})
			return config.Name, nil
		},
		TerminateRunnerFn: func(ctx context.Context, id string) error {
			h.fleetMu.Lock()
			defer h.fleetMu.Unlock()
			h.fleet = slices.DeleteFunc(h.fleet, func(r orchestrator.RunnerStatus) bool { return r.ID == id })
			return nil
		},
	}
	h.rec = orchestrator.NewReconciler(h.engine)
	h.ctrl = orchestrator.NewPoolController(orchestrator.ControllerOptions{
		DB: h.repo, ContainerEngine: h.engine, ProviderResolver: h.resolver, Reconciler: h.rec,
		DataDir: h.dataDir, RemovalLog: orchestrator.NewRemovalLogger(h.dataDir, "boot"),
	})
	h.ctrl.SetClockForTest(func() time.Time { return h.now })
	showAdopted(t, h.rec)
	return h
}

// bootSettled boots with both runners within target, so nothing drains yet.
func (h *skipHarness) bootSettled(t *testing.T) {
	t.Helper()
	if err := h.ctrl.Boot(context.Background()); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	if len(h.engine.TerminatedIDs) != 0 {
		t.Fatalf("boot must not terminate anything, got %v", h.engine.TerminatedIDs)
	}
}

func (h *skipHarness) assertWarn(t *testing.T, msg string) {
	t.Helper()
	for _, line := range strings.Split(h.logs.String(), "\n") {
		if strings.Contains(line, `"level":"WARN"`) && strings.Contains(line, msg) &&
			strings.Contains(line, `"name":"runnero-skip-a"`) && strings.Contains(line, `"pool":"skip-pool"`) {
			return
		}
	}
	t.Errorf("no WARN %q naming the runner and pool in logs:\n%s", msg, h.logs.String())
}

func TestIdleDrain_DeregistrationSkips(t *testing.T) {
	cases := []struct {
		name    string
		break_  func(h *skipHarness)
		warn    string
		drained bool
	}{
		{
			name:   "loading pools fails",
			break_: func(h *skipHarness) { h.repo.err = context.Canceled },
			warn:   "loading pools failed",
		},
		{
			name:   "resolving provider fails",
			break_: func(h *skipHarness) { h.resolver.err = errors.New("loading auth profile: context canceled") },
			warn:   "resolving provider failed",
		},
		{
			name:    "pool gone",
			break_:  func(h *skipHarness) { h.repo.pools = nil },
			warn:    "pool not found",
			drained: true,
		},
		{
			name: "provider cannot deregister",
			break_: func(h *skipHarness) {
				h.resolver.providers[30] = noDeregProvider{h.gitProv.mockGitProvider}
			},
			warn:    "provider does not support it",
			drained: true,
		},
	}
	// minIdle 0 drives the scale-to-zero drain, 1 the excess-idle drain.
	for _, minIdle := range []int64{0, 1} {
		for _, tc := range cases {
			t.Run(tc.name+map[int64]string{0: "/scale to zero", 1: "/excess idle"}[minIdle], func(t *testing.T) {
				h := newSkipHarness(t, minIdle)
				// Break the lookup only once the reconcile is past its own
				// pool load and provider resolution.
				h.gitProv.onList = func() { tc.break_(h) }

				if err := h.ctrl.Boot(context.Background()); err != nil {
					t.Fatalf("Boot: %v", err)
				}

				h.assertWarn(t, tc.warn)
				want := 0
				if tc.drained {
					want = 2 - int(minIdle)
				}
				if got := len(h.engine.TerminatedIDs); got != want {
					t.Fatalf("terminated %v, want %d runner(s)", h.engine.TerminatedIDs, want)
				}
				if got := len(h.rec.TrackedPoolRunners(skipPoolID)); got != 2-want {
					t.Fatalf("tracked runners = %d, want %d", got, 2-want)
				}
			})
		}
	}
}

// A deferred runner is drained once the lookup recovers.
func TestIdleDrain_DeferredRunnerDrainedAfterRecovery(t *testing.T) {
	h := newSkipHarness(t, 0)
	h.gitProv.onList = func() { h.resolver.err = errors.New("loading auth profile: context canceled") }
	ctx := context.Background()
	h.bootSettled(t)

	h.gitProv.onList = nil
	h.resolver.err = nil
	h.advance(3 * time.Minute)
	if err := h.ctrl.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if got := terminatedIDSet(h.engine); !got["r-a"] || !got["r-b"] {
		t.Fatalf("recovered cycle must drain the deferred runners, got %v", got)
	}
}

func TestIdleRecycle_DeferredAndRetried(t *testing.T) {
	cases := []struct {
		name   string
		break_ func(h *skipHarness)
		fix    func(h *skipHarness)
		warn   string
		// untargeted runners record no target, so the pool's is looked up.
		untargeted bool
	}{
		{
			name:   "loading pools",
			break_: func(h *skipHarness) { h.repo.err = context.Canceled },
			fix:    func(h *skipHarness) { h.repo.err = nil },
			warn:   "loading pools failed",
		},
		{
			name:   "resolving provider",
			break_: func(h *skipHarness) { h.resolver.err = context.Canceled },
			fix:    func(h *skipHarness) { h.resolver.err = nil },
			warn:   "resolving provider failed",
		},
		{
			name:   "listing pool targets",
			break_: func(h *skipHarness) { h.repo.terrs = map[int64]error{skipPoolID: context.Canceled} },
			fix:    func(h *skipHarness) { h.repo.terrs = nil },
			warn:   "listing pool targets failed",

			untargeted: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newSkipHarness(t, 2)
			if tc.untargeted {
				for i := range h.fleet {
					h.fleet[i].TargetURL = ""
				}
			}
			ctx := context.Background()
			h.bootSettled(t)

			tc.break_(h)
			if err := h.ctrl.RecycleIdleRunners(ctx, skipPoolID); err != nil {
				t.Fatalf("RecycleIdleRunners: %v", err)
			}
			h.assertWarn(t, tc.warn)
			if len(h.engine.TerminatedIDs) != 0 {
				t.Fatalf("recycle must keep the runners, terminated %v", h.engine.TerminatedIDs)
			}

			tc.fix(h)
			h.advance(3 * time.Minute)
			if err := h.ctrl.Reconcile(ctx); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if got := terminatedIDSet(h.engine); !got["r-a"] || !got["r-b"] {
				t.Fatalf("reconcile must retry the deferred recycle, got %v", got)
			}
		})
	}
}

func TestIdleRecycle_NoResolverLogsAndProceeds(t *testing.T) {
	h := newSkipHarness(t, 2)
	ctrl := orchestrator.NewPoolController(orchestrator.ControllerOptions{
		DB: h.repo, ContainerEngine: h.engine, Reconciler: h.rec,
	})
	ctx := context.Background()
	if _, err := h.rec.RebuildState(ctx); err != nil {
		t.Fatalf("RebuildState: %v", err)
	}
	if err := ctrl.RecycleIdleRunners(ctx, skipPoolID); err != nil {
		t.Fatalf("RecycleIdleRunners: %v", err)
	}
	h.assertWarn(t, "no provider resolver configured")
	if len(h.engine.TerminatedIDs) != 2 {
		t.Fatalf("deregistration can never apply, want both terminated, got %v", h.engine.TerminatedIDs)
	}
}

func TestForcedRemovals_ProceedWhenDeregistrationCannotBeAttempted(t *testing.T) {
	failure := errors.New("loading auth profile: context canceled")

	t.Run("hard pool drain", func(t *testing.T) {
		h := newSkipHarness(t, 2)
		h.bootSettled(t)
		h.resolver.err = failure
		h.ctrl.DrainPool(context.Background(), skipPoolID, "skip-pool", 0, false)
		if len(h.engine.TerminatedIDs) != 2 {
			t.Fatalf("want both terminated, got %v", h.engine.TerminatedIDs)
		}
		h.assertWarn(t, "resolving provider failed")
	})

	t.Run("shutdown idle and force passes", func(t *testing.T) {
		h := newSkipHarness(t, 2)
		h.bootSettled(t)
		h.rec.MarkRunnerBusy("runnero-skip-b", true)
		h.resolver.err = failure
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := h.ctrl.GracefulShutdown(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("GracefulShutdown = %v, want context.Canceled", err)
		}
		if got := terminatedIDSet(h.engine); !got["r-a"] || !got["r-b"] {
			t.Fatalf("shutdown must terminate every runner, got %v", got)
		}
		h.assertWarn(t, "resolving provider failed")
	})
}

// apiFailures are failures of the deregistration call itself. Only one that can
// never succeed lets a discretionary removal go ahead.
var apiFailures = []struct {
	name    string
	err     error
	removed bool
}{
	{name: "5xx", err: errors.New("failed to list registered runners (status 502): bad gateway")},
	{name: "timeout", err: fmt.Errorf("deleting registered runner: %w", context.DeadlineExceeded)},
	{name: "rate limit", err: errors.New("failed to delete registered runner (status 429): secondary rate limit")},
	{name: "forbidden", err: errors.New("failed to list registered runners (status 403): forbidden")},
	{name: "permanent", err: fmt.Errorf("%w: status 404", provider.ErrDeregistrationImpossible), removed: true},
}

func TestIdleDrain_DeregistrationCallFails(t *testing.T) {
	for _, minIdle := range []int64{0, 1} {
		for _, tc := range apiFailures {
			t.Run(tc.name+map[int64]string{0: "/scale to zero", 1: "/excess idle"}[minIdle], func(t *testing.T) {
				h := newSkipHarness(t, minIdle)
				h.gitProv.deregErr = tc.err
				if err := h.ctrl.Boot(context.Background()); err != nil {
					t.Fatalf("Boot: %v", err)
				}
				h.assertWarn(t, "failed to deregister runner")
				want := 0
				if tc.removed {
					want = 2 - int(minIdle)
				}
				if got := len(h.engine.TerminatedIDs); got != want {
					t.Fatalf("terminated %v, want %d runner(s)", h.engine.TerminatedIDs, want)
				}
			})
		}
	}
}

func TestIdleRecycle_DeregistrationCallFails(t *testing.T) {
	for _, tc := range apiFailures {
		t.Run(tc.name, func(t *testing.T) {
			h := newSkipHarness(t, 2)
			ctx := context.Background()
			h.bootSettled(t)
			h.gitProv.deregErr = tc.err
			if err := h.ctrl.RecycleIdleRunners(ctx, skipPoolID); err != nil {
				t.Fatalf("RecycleIdleRunners: %v", err)
			}
			if tc.removed {
				if len(h.engine.TerminatedIDs) != 2 {
					t.Fatalf("want both recycled, got %v", h.engine.TerminatedIDs)
				}
				return
			}
			if len(h.engine.TerminatedIDs) != 0 {
				t.Fatalf("recycle must keep the runners, terminated %v", h.engine.TerminatedIDs)
			}

			h.gitProv.deregErr = nil
			h.advance(3 * time.Minute)
			if err := h.ctrl.Reconcile(ctx); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if got := terminatedIDSet(h.engine); !got["r-a"] || !got["r-b"] {
				t.Fatalf("reconcile must retry the deferred recycle, got %v", got)
			}
		})
	}
}

// During an outage a target is tried once per retry interval, not once per
// runner per cycle, and nothing is logged for the runners left alone.
func TestIdleRemovals_NoRetryStorm(t *testing.T) {
	for _, minIdle := range []int64{0, 1} {
		h := newSkipHarness(t, minIdle)
		ctx := context.Background()
		h.gitProv.deregErr = errors.New("status 502")
		if err := h.ctrl.Boot(ctx); err != nil {
			t.Fatalf("Boot: %v", err)
		}
		h.logs.Reset()
		for range 3 {
			if err := h.ctrl.Reconcile(ctx); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
		}
		if h.gitProv.deregCalls != 1 {
			t.Errorf("min_idle %d: deregistration calls = %d, want 1", minIdle, h.gitProv.deregCalls)
		}
		for _, noise := range []string{"deregister", "draining"} {
			if strings.Contains(h.logs.String(), noise) {
				t.Errorf("min_idle %d: held runners must not be logged each cycle:\n%s", minIdle, h.logs.String())
			}
		}

		// Once the interval passes, the runner that has not failed yet is next.
		h.advance(3 * time.Minute)
		h.gitProv.deregErr = nil
		if err := h.ctrl.Reconcile(ctx); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if got, want := len(h.engine.TerminatedIDs), 2-int(minIdle); got != want {
			t.Errorf("min_idle %d: terminated %v after recovery, want %d", minIdle, h.engine.TerminatedIDs, want)
		}
	}
}

// A runner the provider reports busy on retry is busy for the rest of that
// cycle: no drain asks again, and its standby slot is backfilled.
func TestIdleRecycle_VetoOnRetryCountsAsBusy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		minIdle int64
		spawned int
	}{
		{name: "scale to zero", minIdle: 0, spawned: 0},
		{name: "standby backfill", minIdle: 2, spawned: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newSkipHarness(t, tc.minIdle)
			ctx := context.Background()
			h.gitProv.deregErr = errors.New("status 502")
			h.bootSettled(t)
			if err := h.ctrl.RecycleIdleRunners(ctx, skipPoolID); err != nil {
				t.Fatalf("RecycleIdleRunners: %v", err)
			}

			h.gitProv.deregErr = nil
			h.gitProv.deregErrByName = map[string]error{"runnero-skip-a": busyDeregErr("runnero-skip-a")}
			h.gitProv.deregCalls = 0
			h.advance(3 * time.Minute)
			if err := h.ctrl.Reconcile(ctx); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}

			if h.gitProv.deregCalls != 2 {
				t.Errorf("deregistration calls = %d, want one per runner", h.gitProv.deregCalls)
			}
			if got := terminatedIDSet(h.engine); got["r-a"] || !got["r-b"] {
				t.Errorf("want only r-b recycled, got %v", got)
			}
			if got := len(h.engine.SpawnedRunners); got != tc.spawned {
				t.Errorf("spawned %d runner(s), want %d", got, tc.spawned)
			}
		})
	}
}

func TestForcedRemovals_ProceedWhenDeregistrationCallFails(t *testing.T) {
	t.Run("hard pool drain", func(t *testing.T) {
		h := newSkipHarness(t, 2)
		h.bootSettled(t)
		h.gitProv.deregErr = errors.New("status 502")
		h.ctrl.DrainPool(context.Background(), skipPoolID, "skip-pool", 0, false)
		if len(h.engine.TerminatedIDs) != 2 {
			t.Fatalf("want both terminated, got %v", h.engine.TerminatedIDs)
		}
	})

	t.Run("shutdown idle and force passes", func(t *testing.T) {
		h := newSkipHarness(t, 2)
		h.bootSettled(t)
		h.rec.MarkRunnerBusy("runnero-skip-b", true)
		h.gitProv.deregErr = errors.New("status 502")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := h.ctrl.GracefulShutdown(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("GracefulShutdown = %v, want context.Canceled", err)
		}
		if got := terminatedIDSet(h.engine); !got["r-a"] || !got["r-b"] {
			t.Fatalf("shutdown must terminate every runner, got %v", got)
		}
	})
}

// queueJob delivers a queued workflow_job webhook for the repository.
func (h *skipHarness) queueJob(t *testing.T, repo string, id int64, labels ...string) {
	t.Helper()
	err := h.ctrl.HandleWorkflowJob(context.Background(), "github", &webhook.WorkflowJobEvent{
		Action:      "queued",
		Repository:  webhook.RepositoryPayload{FullName: "owner/" + repo, HTMLURL: "https://github.com/owner/" + repo},
		WorkflowJob: webhook.WorkflowJobPayload{ID: id, Labels: labels},
	})
	if err != nil {
		t.Fatalf("HandleWorkflowJob: %v", err)
	}
}

func (h *skipHarness) reconcile(t *testing.T) {
	t.Helper()
	if err := h.ctrl.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
}

func (h *skipHarness) recycle(t *testing.T) {
	t.Helper()
	if err := h.ctrl.RecycleIdleRunners(context.Background(), skipPoolID); err != nil {
		t.Fatalf("RecycleIdleRunners: %v", err)
	}
}

// oneRunner trims the fleet to r-a, registered on owner/repo.
func (h *skipHarness) oneRunner() {
	h.fleet = h.fleet[:1]
	h.fleet[0].TargetURL = "https://github.com/owner/repo"
}

var errForbidden = errors.New("failed to list registered runners (status 403): forbidden")

// A target edit must not leave the new target unserved for as long as the old
// one keeps refusing deregistration.
func TestIdleRecycle_TerminatedAfterTheLimit(t *testing.T) {
	h := newSkipHarness(t, 1)
	h.repo.pools[0].MaxConcurrency = 1
	h.oneRunner()
	h.bootSettled(t)

	h.repo.targets[skipPoolID] = []string{"https://github.com/owner/new"}
	h.gitProv.deregErr = errForbidden
	h.recycle(t)
	h.queueJob(t, "new", 1)
	h.advance(9 * time.Minute)
	h.reconcile(t)
	if len(h.engine.TerminatedIDs) != 0 || len(h.engine.SpawnedRunners) != 0 {
		t.Fatalf("before the limit: terminated %v, spawned %d", h.engine.TerminatedIDs, len(h.engine.SpawnedRunners))
	}

	h.advance(2 * time.Minute)
	h.reconcile(t)
	if got := terminatedIDSet(h.engine); !got["r-a"] {
		t.Fatalf("past the limit the runner must be terminated, got %v", got)
	}
	if n := len(h.engine.SpawnedRunners); n != 1 || h.engine.SpawnedRunners[0].RepoURL != "https://github.com/owner/new" {
		t.Fatalf("want one runner for the new target, got %+v", h.engine.SpawnedRunners)
	}
	h.assertWarn(t, "recycle deferral limit reached")
	removals, err := os.ReadFile(filepath.Join(h.dataDir, "logs", "removals.jsonl"))
	if err != nil {
		t.Fatalf("reading removals: %v", err)
	}
	if !strings.Contains(string(removals), `"dereg_error":"failed to list registered runners (status 403)`) {
		t.Errorf("removal record must carry dereg_error:\n%s", removals)
	}
}

func TestIdleRecycle_BusyAtTheLimitIsKept(t *testing.T) {
	h := newSkipHarness(t, 1)
	h.oneRunner()
	h.bootSettled(t)
	h.gitProv.deregErr = errForbidden
	h.recycle(t)

	h.gitProv.deregErr = busyDeregErr("runnero-skip-a")
	h.advance(11 * time.Minute)
	h.reconcile(t)
	if got := terminatedIDSet(h.engine); got["r-a"] {
		t.Fatalf("a busy veto holds at the limit too, terminated %v", got)
	}
	if r := h.rec.TrackedPoolRunners(skipPoolID); !r[slices.IndexFunc(r, func(s orchestrator.RunnerStatus) bool { return s.ID == "r-a" })].IsBusy {
		t.Error("vetoed runner must be marked busy")
	}
}

// Idle drains of current-configuration runners have no limit.
func TestIdleDrain_NoDeferralLimit(t *testing.T) {
	h := newSkipHarness(t, 0)
	h.gitProv.deregErr = errForbidden
	h.bootSettled(t)
	for range 3 {
		h.advance(11 * time.Minute)
		h.reconcile(t)
	}
	if len(h.engine.TerminatedIDs) != 0 {
		t.Fatalf("terminated %v", h.engine.TerminatedIDs)
	}
}

// A runner waiting to be recycled covers no new demand and is no standby.
func TestIdleRecycle_PendingRunnerIsNotCover(t *testing.T) {
	t.Run("webhook after a label edit", func(t *testing.T) {
		h := newSkipHarness(t, 1)
		h.oneRunner()
		h.bootSettled(t)
		h.repo.pools[0].Labels = `["new"]`
		h.gitProv.deregErr = errForbidden
		h.recycle(t)

		h.queueJob(t, "repo", 1, "new")
		if n := len(h.engine.SpawnedRunners); n != 1 {
			t.Fatalf("job must be served at once, spawned %d", n)
		}
	})

	t.Run("standby backfill and health", func(t *testing.T) {
		h := newSkipHarness(t, 1)
		h.oneRunner()
		h.bootSettled(t)
		h.gitProv.deregErr = errForbidden
		h.recycle(t)

		h.reconcile(t)
		if n := len(h.engine.SpawnedRunners); n != 1 {
			t.Fatalf("want one replacement standby, spawned %d", n)
		}
		h.reconcile(t)
		if got := h.ctrl.PoolDiagnostics(skipPoolID).CurrentIntent; !strings.Contains(got, "Waiting to recycle 1 runner(s)") {
			t.Errorf("intent = %q", got)
		}
	})

	t.Run("booked demand recheck", func(t *testing.T) {
		h := newSkipHarness(t, 0)
		h.oneRunner()
		h.repo.pools[0].MaxConcurrency = 1
		h.gitProv.deregErr = errForbidden
		h.bootSettled(t)
		h.recycle(t)
		h.queueJob(t, "repo", 1) // at the cap: booked only

		h.repo.pools[0].MaxConcurrency = 2
		h.ctrl.AgeBookedDemandForTest(time.Minute)
		h.reconcile(t)
		if n := len(h.engine.SpawnedRunners); n != 1 {
			t.Fatalf("recheck must spawn for the booking, spawned %d", n)
		}
	})
}

func TestIdleRecycle_MarkerSurvivesAudits(t *testing.T) {
	h := newSkipHarness(t, 1)
	h.oneRunner()
	h.bootSettled(t)
	h.gitProv.deregErr = errForbidden
	h.recycle(t)
	since := h.now
	for range 3 {
		h.advance(2 * time.Minute)
		h.reconcile(t)
		if _, err := h.rec.Audit(context.Background()); err != nil {
			t.Fatalf("Audit: %v", err)
		}
	}
	for _, r := range h.rec.TrackedPoolRunners(skipPoolID) {
		if r.ID == "r-a" {
			if !r.RecyclePendingSince.Equal(since) {
				t.Fatalf("pending since %v, want %v", r.RecyclePendingSince, since)
			}
			return
		}
	}
	t.Fatal("runner no longer tracked")
}

// Runners that keep failing must not keep a healthy one from being tried.
func TestIdleDrain_FailingRunnersDoNotStarveOthers(t *testing.T) {
	h := newSkipHarness(t, 0)
	third := h.fleet[0]
	third.ID, third.Name = "r-c", "runnero-skip-c"
	h.fleet = append(h.fleet, third)
	showAdopted(t, h.rec)
	h.gitProv.deregErrByName = map[string]error{"runnero-skip-a": errForbidden, "runnero-skip-b": errForbidden}
	h.bootSettled(t)
	for range 2 {
		h.advance(61 * time.Second)
		h.reconcile(t)
	}
	if got := terminatedIDSet(h.engine); !got["r-c"] {
		t.Fatalf("healthy runner was never tried: terminated %v after %d calls", got, h.gitProv.deregCalls)
	}
}

// The cycle's budget is shared by all targets, not granted to each.
func TestIdleDrain_HangingTargetsShareOneBudget(t *testing.T) {
	h := newSkipHarness(t, 0)
	h.fleet[0].TargetURL = "https://github.com/owner/one"
	h.fleet[1].TargetURL = "https://github.com/owner/two"
	calls := 0
	h.gitProv.deregFn = func(ctx context.Context) error {
		calls++
		<-ctx.Done()
		return ctx.Err()
	}
	h.ctrl.SetDeregisterBudgetForTest(20 * time.Millisecond)
	h.bootSettled(t)
	if calls != 1 {
		t.Fatalf("calls in the cycle = %d, want 1", calls)
	}
	h.reconcile(t)
	if calls != 2 {
		t.Fatalf("the other target gets the next cycle's budget, calls = %d", calls)
	}
}

// A held runner neither blocks the max_concurrency prune nor is retried by it.
func TestMaxConcurrencyPrune_HeldRunner(t *testing.T) {
	h := newSkipHarness(t, 2)
	h.bootSettled(t)
	h.repo.pools[0].MaxConcurrency = 1
	h.gitProv.deregErrByName = map[string]error{"runnero-skip-a": errForbidden}
	h.reconcile(t)
	h.logs.Reset()
	h.reconcile(t)
	if h.gitProv.deregCalls != 1 || strings.Contains(h.logs.String(), "draining") {
		t.Fatalf("held runners must be left alone, calls = %d, logs:\n%s", h.gitProv.deregCalls, h.logs.String())
	}

	h.advance(61 * time.Second)
	h.reconcile(t)
	if got := terminatedIDSet(h.engine); got["r-a"] || !got["r-b"] {
		t.Fatalf("want only the healthy runner pruned, got %v", got)
	}
}

// A die event reconciles its pool outside a Reconcile cycle; the calls it
// makes still share one budget.
func TestDieEvent_SharesOneBudget(t *testing.T) {
	h := newSkipHarness(t, 4)
	for _, name := range []string{"c", "d"} {
		r := h.fleet[0]
		r.ID, r.Name = "r-"+name, "runnero-skip-"+name
		h.fleet = append(h.fleet, r)
	}
	showAdopted(t, h.rec)
	h.bootSettled(t)
	h.gitProv.deregErr = errForbidden
	h.recycle(t)

	calls := 0
	h.gitProv.deregFn = func(ctx context.Context) error {
		calls++
		<-ctx.Done()
		return ctx.Err()
	}
	h.ctrl.SetDeregisterBudgetForTest(20 * time.Millisecond)
	h.advance(11 * time.Minute)
	err := h.ctrl.HandleContainerEvent(context.Background(), orchestrator.ContainerEvent{
		Action: "die", ContainerID: "gone", PoolID: skipPoolID,
	})
	if err != nil {
		t.Fatalf("HandleContainerEvent: %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls for one die event = %d, want 1", calls)
	}
}

// secondCallHarness runs one cycle in which the first target answers after
// using most or little of the budget (by the controller's clock) and the second
// hangs until cut off.
func secondCallHarness(t *testing.T, firstUses time.Duration) (*skipHarness, *int) {
	t.Helper()
	h := newSkipHarness(t, 0)
	h.fleet[0].TargetURL = "https://github.com/owner/one"
	h.fleet[1].TargetURL = "https://github.com/owner/two"
	calls := new(int)
	h.gitProv.deregFn = func(ctx context.Context) error {
		*calls++
		if *calls == 1 {
			h.advance(firstUses)
			return nil
		}
		<-ctx.Done()
		return ctx.Err()
	}
	h.ctrl.SetDeregisterBudgetForTest(40 * time.Millisecond)
	if err := h.ctrl.Boot(context.Background()); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	if *calls != 2 {
		t.Fatalf("calls in the first cycle = %d, want 2", *calls)
	}
	return h, calls
}

func TestIdleDrain_CutOffBySpentBudgetIsNotHeld(t *testing.T) {
	h, calls := secondCallHarness(t, 30*time.Millisecond)
	h.reconcile(t)
	if *calls != 3 {
		t.Fatalf("a target that got a sliver must be tried next cycle, calls = %d", *calls)
	}
	// That time it was first, with the whole budget, so it is held now.
	h.reconcile(t)
	if *calls != 3 {
		t.Fatalf("a hanging first call must be held, calls = %d", *calls)
	}
}

func TestIdleDrain_HangingSecondCallIsHeld(t *testing.T) {
	h, calls := secondCallHarness(t, 10*time.Millisecond)
	h.reconcile(t)
	if *calls != 2 {
		t.Fatalf("a target that hung on most of the budget must be held, calls = %d", *calls)
	}
}
