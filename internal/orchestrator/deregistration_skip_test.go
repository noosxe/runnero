package orchestrator_test

// Deregistration skips (docs/03 §3b): every skip is logged, discretionary
// idle drains keep a runner whose deregistration could not be attempted, and
// removals that must complete go ahead regardless.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/noosxe/runnero/internal/db"
	"github.com/noosxe/runnero/internal/logging"
	"github.com/noosxe/runnero/internal/orchestrator"
	"github.com/noosxe/runnero/internal/provider"
)

// listHookProvider runs onList during the reconcile's runner listing, which
// comes after the pool load and provider resolution and before any drain.
type listHookProvider struct {
	*mockGitProvider
	onList func()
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
}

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
	h.engine = &orchestrator.MockContainerProvider{
		AuditRunnersFn: func(ctx context.Context) ([]orchestrator.RunnerStatus, error) {
			return []orchestrator.RunnerStatus{
				{PoolID: skipPoolID, ID: "r-a", Name: "runnero-skip-a", PoolName: "skip-pool", State: "running"},
				{PoolID: skipPoolID, ID: "r-b", Name: "runnero-skip-b", PoolName: "skip-pool", State: "running"},
			}, nil
		},
	}
	h.rec = orchestrator.NewReconciler(h.engine)
	h.ctrl = orchestrator.NewPoolController(orchestrator.ControllerOptions{
		DB: h.repo, ContainerEngine: h.engine, ProviderResolver: h.resolver, Reconciler: h.rec,
	})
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
	h.ctrl.ExpireDeregisterHolds()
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
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newSkipHarness(t, 2)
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
			h.ctrl.ExpireDeregisterHolds()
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
			h.ctrl.ExpireDeregisterHolds()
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
		h.ctrl.ExpireDeregisterHolds()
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
			h.ctrl.ExpireDeregisterHolds()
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
