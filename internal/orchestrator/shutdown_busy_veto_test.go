package orchestrator_test

// A runner believed idle can pick up a job just before a drain shutdown. The
// provider's busy refusal then says so, and the runner is waited for like any
// busy one (docs/03 §7).

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/noosxe/runnero/internal/provider"
)

// refusedShutdown is a restart harness whose runners are all confirmed idle,
// one of which the provider refuses to deregister.
func refusedShutdown(t *testing.T, refusal error) *restartHarness {
	t.Helper()
	h := newRestartHarness(t)
	h.prov.remoteRunners[0].Busy = false
	h.prov.deregErrByName = map[string]error{"runnero-restart-pool-idle1": refusal}
	// The container need not show the job yet.
	h.hasJob()
	return h
}

func TestDrainShutdown_WaitsForIdleRunnerThatGotAJob(t *testing.T) {
	for name, otherBusy := range map[string]bool{"nothing else to wait for": false, "with a busy runner": true} {
		t.Run(name, func(t *testing.T) {
			h := refusedShutdown(t, provider.ErrRunnerBusy)
			h.prov.remoteRunners[0].Busy = otherBusy
			ctrl := h.drainLifetime(time.Second)

			done := drainShutdown(t, ctrl)
			time.Sleep(300 * time.Millisecond)
			if slices.Contains(h.terminatedIDs(), adoptedIdle1) {
				t.Error("runner the provider calls busy was stopped before the drain timeout")
			}
			if !slices.Contains(h.terminatedIDs(), adoptedIdle2) {
				t.Error("the other idle runner was not stopped at once")
			}
			select {
			case <-done:
				t.Error("shutdown did not wait for the runner")
			default:
			}
			<-done
			if !slices.Contains(h.terminatedIDs(), adoptedIdle1) {
				t.Errorf("runner outlived the drain timeout, terminated = %v", h.terminatedIDs())
			}
		})
	}
}

// slowRefusal answers for one runner only after a delay, with a busy refusal.
type slowRefusal struct {
	*mockGitProvider
	delay time.Duration
}

func (p slowRefusal) DeregisterRunner(ctx context.Context, scope provider.RegistrationScope, targetURL, runnerName string) error {
	if runnerName != "runnero-restart-pool-idle1" {
		return p.mockGitProvider.DeregisterRunner(ctx, scope, targetURL, runnerName)
	}
	time.Sleep(p.delay)
	return provider.ErrRunnerBusy
}

// The drain timeout can expire while the refusal is still on its way: during the
// wait for it, or, with nothing else to wait for, before the wait begins.
func TestDrainShutdown_TimeoutDuringTheRefusal(t *testing.T) {
	for name, otherBusy := range map[string]bool{"nothing else to wait for": false, "with a busy runner": true} {
		t.Run(name, func(t *testing.T) {
			h := refusedShutdown(t, nil)
			h.prov.remoteRunners[0].Busy = otherBusy
			h.gitProv = slowRefusal{h.prov, 400 * time.Millisecond}
			ctrl := h.drainLifetime(100 * time.Millisecond)

			<-drainShutdown(t, ctrl)
			if !slices.Contains(h.terminatedIDs(), adoptedIdle1) {
				t.Errorf("runner outlived the drain timeout, terminated = %v", h.terminatedIDs())
			}
		})
	}
}

func TestDrainShutdown_CanceledContextStopsRefusedRunner(t *testing.T) {
	h := refusedShutdown(t, provider.ErrRunnerBusy)
	ctrl := h.drainLifetime(time.Minute)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := ctrl.GracefulShutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("GracefulShutdown = %v, want the context's error", err)
	}
	if !slices.Contains(h.terminatedIDs(), adoptedIdle1) {
		t.Errorf("runner survived a canceled shutdown, terminated = %v", h.terminatedIDs())
	}
}

// Any other error says nothing new about a runner confirmed idle.
func TestDrainShutdown_StopsIdleRunnerOnOtherDeregistrationErrors(t *testing.T) {
	h := refusedShutdown(t, errors.New("502"))
	ctrl := h.drainLifetime(time.Minute)

	select {
	case <-drainShutdown(t, ctrl):
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown waited for an idle runner")
	}
	if !slices.Contains(h.terminatedIDs(), adoptedIdle1) {
		t.Errorf("idle runner was not stopped, terminated = %v", h.terminatedIDs())
	}
}

// A runner a hard delete could not stop is stopped without waiting for its job.
func TestDrainShutdown_DoesNotWaitForWhatAHardDeleteCouldNotStop(t *testing.T) {
	h := refusedShutdown(t, provider.ErrRunnerBusy)
	var hung atomic.Bool
	stop := h.engine.TerminateRunnerFn
	h.engine.TerminateRunnerFn = func(ctx context.Context, id string) error {
		if id == adoptedIdle1 && hung.CompareAndSwap(false, true) {
			<-ctx.Done()
			return ctx.Err()
		}
		return stop(ctx, id)
	}
	ctrl := h.drainLifetime(time.Minute)
	ctrl.SetRemovalTimeoutForTest(50 * time.Millisecond)
	h.deletePool()
	ctrl.DrainPool(context.Background(), h.pool.ID, h.pool.Name, 0, false)

	select {
	case <-drainShutdown(t, ctrl):
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown waited for a runner of a hard-deleted pool")
	}
	if !slices.Contains(h.terminatedIDs(), adoptedIdle1) {
		t.Errorf("runner of a hard-deleted pool survived, terminated = %v", h.terminatedIDs())
	}
}
