package orchestrator_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/noosxe/runnero/internal/db"
	"github.com/noosxe/runnero/internal/orchestrator"
)

const (
	drainTargetA = "https://github.com/acme/a"
	drainTargetB = "https://github.com/acme/b"
	drainTargetC = "https://github.com/acme/c"
	drainTargetD = "https://github.com/acme/d"
)

func queueTargets(q []orchestrator.ProvisionRequest) []string {
	out := make([]string, len(q))
	for i, r := range q {
		out[i] = r.TargetURL
	}
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// saturatedDrainHarness boots a pool under a global quota of 1 with the quota
// held by a busy runner, so enqueued requests stay queued until it is freed.
func saturatedDrainHarness(t *testing.T, id int64) (*spawnPipelineHarness, int64, string) {
	t.Helper()
	pool := recheckPool(id, 5)
	h := setupSpawnPipelineHarnessGlobal(t, pool, []string{drainTargetA}, nil, 5*time.Minute, 1)
	recheckBoot(t, h)
	recheckTrack(h, pool, "hold", drainTargetA, true)
	return h, pool.ID, pool.Name
}

// RUN-330: a request enqueued by the webhook path while drainQueue is
// spawning must survive the drain, behind the requests the drain left queued.
func TestDrainQueue_KeepsRequestEnqueuedDuringDrain(t *testing.T) {
	h, id, name := saturatedDrainHarness(t, 530)
	h.ctrl.EnqueuePlainRequestForTest(id, name, drainTargetA)
	h.ctrl.EnqueuePlainRequestForTest(id, name, drainTargetB)
	h.reconciler.UntrackRunner(id, "hold")

	var injected atomic.Bool
	h.onSpawn = func(orchestrator.RunnerConfig) error {
		// Quota (1) is consumed by this spawn, so B stays queued. The
		// webhook path enqueues C while the drain is mid-spawn.
		if injected.CompareAndSwap(false, true) {
			h.ctrl.EnqueuePlainRequestForTest(id, name, drainTargetC)
		}
		return nil
	}
	recheckReconcile(t, h)

	if h.spawnCount() != 1 {
		t.Fatalf("expected exactly the first request to spawn, got %d", h.spawnCount())
	}
	got := queueTargets(h.ctrl.QueueForTest())
	if want := []string{drainTargetB, drainTargetC}; !equalStrings(got, want) {
		t.Fatalf("queue after drain = %v, want %v (old leftovers first, then the new request)", got, want)
	}
}

// A request whose spawn fails is requeued, in FIFO order, alongside requests
// enqueued meanwhile, and is not processed twice.
func TestDrainQueue_FailedSpawnRequeuesBeforeNewRequests(t *testing.T) {
	pool := recheckPool(531, 5)
	h := setupSpawnPipelineHarnessGlobal(t, pool, []string{drainTargetA}, nil, 5*time.Minute, 10)
	recheckBoot(t, h)
	h.ctrl.EnqueuePlainRequestForTest(pool.ID, pool.Name, drainTargetA)
	h.ctrl.EnqueuePlainRequestForTest(pool.ID, pool.Name, drainTargetB)

	var calls atomic.Int32
	h.onSpawn = func(cfg orchestrator.RunnerConfig) error {
		if calls.Add(1) == 1 {
			h.ctrl.EnqueuePlainRequestForTest(pool.ID, pool.Name, drainTargetC)
			return errors.New("docker unavailable")
		}
		return nil
	}
	recheckReconcile(t, h)

	if h.spawnCount() != 1 || h.spawnTargets()[drainTargetB] != 1 {
		t.Fatalf("expected only B to spawn, got %v", h.spawnTargets())
	}
	got := queueTargets(h.ctrl.QueueForTest())
	if want := []string{drainTargetA, drainTargetC}; !equalStrings(got, want) {
		t.Fatalf("queue after drain = %v, want %v", got, want)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("each request must be attempted once per drain, got %d spawn attempts", n)
	}
}

// A queued request that is purged (pool removal) while the drain runs must
// not be resurrected by the drain's write-back.
func TestDrainQueue_DoesNotResurrectPurgedRequest(t *testing.T) {
	h, id, name := saturatedDrainHarness(t, 532)
	h.ctrl.EnqueuePlainRequestForTest(id, name, drainTargetA)
	h.ctrl.EnqueuePlainRequestForTest(id, name, drainTargetB)
	h.reconciler.UntrackRunner(id, "hold")
	h.onSpawn = func(orchestrator.RunnerConfig) error {
		h.ctrl.PurgeQueueForPoolForTest(id)
		return nil
	}
	recheckReconcile(t, h)
	if q := h.ctrl.QueueForTest(); len(q) != 0 {
		t.Fatalf("purged requests must stay gone, got %v", queueTargets(q))
	}
}

// Booked requests keep their flag across a drain that leaves them queued, so
// they still count as cover for the booking they serve.
func TestDrainQueue_BookedRequestsStillCoverAfterDrain(t *testing.T) {
	h, pool := bookThenLoseCoverUnderQuota(t, 533)
	for i := 0; i < 3; i++ {
		h.ctrl.ExpireRecoverySpawnIntervalForTest()
		recheckReconcile(t, h) // each cycle drains (quota still saturated) and re-checks
	}
	q := h.ctrl.QueueForTest()
	if len(q) != 1 || !q[0].Booked || q[0].PoolID != pool.ID || q[0].TargetURL != recheckTargetA {
		t.Fatalf("booked request must stay queued exactly once with its flag, got %+v", q)
	}
	if h.spawnCount() != 0 {
		t.Fatalf("no spawn expected while quota is saturated, got %d", h.spawnCount())
	}
}

// RUN-331: a pool deleted while a drain is spawning must not get a runner
// from the drain's snapshot.
func TestDrainQueue_DoesNotSpawnForPoolDeletedMidDrain(t *testing.T) {
	pool := recheckPool(534, 5)
	h := setupSpawnPipelineHarness(t, pool, []string{drainTargetA}, nil, 5*time.Minute)
	recheckBoot(t, h)
	h.ctrl.EnqueuePlainRequestForTest(pool.ID, pool.Name, drainTargetA)
	h.ctrl.EnqueuePlainRequestForTest(pool.ID, pool.Name, drainTargetB)
	h.ctrl.EnqueuePlainRequestForTest(pool.ID, pool.Name, drainTargetC)

	var calls atomic.Int32
	h.onSpawn = func(orchestrator.RunnerConfig) error {
		if calls.Add(1) == 1 {
			h.ctrl.PurgeQueueForPoolForTest(pool.ID) // pool deleted mid-drain
		}
		return nil
	}
	recheckReconcile(t, h)

	if h.spawnCount() != 1 {
		t.Fatalf("only the in-flight spawn may happen after the pool was purged, got %d: %v", h.spawnCount(), h.spawnTargets())
	}
	if q := h.ctrl.QueueForTest(); len(q) != 0 {
		t.Fatalf("queue must stay empty, got %v", queueTargets(q))
	}
}

// Purging one pool mid-drain drops only its requests; other pools' requests
// still spawn, in order, and nothing is lost or duplicated.
func TestDrainQueue_PurgedPoolSkippedOthersStillSpawn(t *testing.T) {
	poolA := recheckPool(535, 5)
	poolB := recheckPool(536, 5)
	h := setupSpawnPipelineHarnessPools(t, poolA, []db.RunnerPool{poolB}, []string{drainTargetA}, nil, 5*time.Minute, 10)
	recheckBoot(t, h)
	h.ctrl.EnqueuePlainRequestForTest(poolA.ID, poolA.Name, drainTargetA)
	h.ctrl.EnqueuePlainRequestForTest(poolB.ID, poolB.Name, drainTargetB)
	h.ctrl.EnqueuePlainRequestForTest(poolA.ID, poolA.Name, drainTargetC)
	h.ctrl.EnqueuePlainRequestForTest(poolB.ID, poolB.Name, drainTargetD)

	var calls atomic.Int32
	h.onSpawn = func(orchestrator.RunnerConfig) error {
		if calls.Add(1) == 1 {
			h.ctrl.PurgeQueueForPoolForTest(poolA.ID)
		}
		return nil
	}
	recheckReconcile(t, h)

	got := h.spawnTargets()
	if h.spawnCount() != 3 || got[drainTargetA] != 1 || got[drainTargetB] != 1 || got[drainTargetD] != 1 || got[drainTargetC] != 0 {
		t.Fatalf("want spawns A (in flight), B, D and no C, got %v", got)
	}
	if q := h.ctrl.QueueForTest(); len(q) != 0 {
		t.Fatalf("queue must be empty, got %v", queueTargets(q))
	}
}

// RUN-331: pool deletion purges the queue before it terminates runners, so a
// drain running meanwhile cannot spawn for the deleted pool.
func TestDrainPool_PurgesQueueBeforeTerminatingRunners(t *testing.T) {
	pool := recheckPool(537, 5)
	h := setupSpawnPipelineHarness(t, pool, []string{drainTargetA}, nil, 5*time.Minute)
	recheckBoot(t, h)
	recheckTrack(h, pool, "idle", drainTargetA, false)
	h.ctrl.EnqueuePlainRequestForTest(pool.ID, pool.Name, drainTargetA)

	var queuedAtTerminate = -1
	h.onTerminate = func(string) { queuedAtTerminate = len(h.ctrl.QueueForTest()) }
	h.ctrl.DrainPool(context.Background(), pool.ID, pool.Name, 0, false)

	if queuedAtTerminate != 0 {
		t.Fatalf("queue must already be purged when runners are terminated, got %d (terminate not reached: %v)", queuedAtTerminate, queuedAtTerminate == -1)
	}
}

// RUN-332: a pool renamed while it has queued requests keeps them; the drain
// resolves the pool by id, not by the name stored at enqueue time.
func TestDrainQueue_RenamedPoolKeepsQueuedRequests(t *testing.T) {
	h, id, name := saturatedDrainHarness(t, 538)
	h.ctrl.EnqueuePlainRequestForTest(id, name, drainTargetA)
	h.ctrl.EnqueuePlainRequestForTest(id, name, drainTargetB)
	h.renamePool(id, name+"-renamed")
	h.reconciler.UntrackRunner(id, "hold")

	recheckReconcile(t, h)

	got := h.spawnTargets()
	// Global quota is 1: the first request spawns and re-saturates it, so the
	// second stays queued (it must not be dropped as "pool gone").
	if h.spawnCount() != 1 || got[drainTargetA] != 1 {
		t.Fatalf("first queued request must spawn for the renamed pool, got %v", got)
	}
	if q := h.ctrl.QueueForTest(); !equalStrings(queueTargets(q), []string{drainTargetB}) {
		t.Fatalf("second request must stay queued, got %v", queueTargets(q))
	}
}

// A rename landing while a drain is spawning must not drop the rest of the
// drain's snapshot.
func TestDrainQueue_RenameMidDrainKeepsRemainingRequests(t *testing.T) {
	pool := recheckPool(539, 5)
	h := setupSpawnPipelineHarness(t, pool, []string{drainTargetA}, nil, 5*time.Minute)
	recheckBoot(t, h)
	h.ctrl.EnqueuePlainRequestForTest(pool.ID, pool.Name, drainTargetA)
	h.ctrl.EnqueuePlainRequestForTest(pool.ID, pool.Name, drainTargetB)
	h.ctrl.EnqueuePlainRequestForTest(pool.ID, pool.Name, drainTargetC)

	var calls atomic.Int32
	h.onSpawn = func(orchestrator.RunnerConfig) error {
		if calls.Add(1) == 1 {
			h.renamePool(pool.ID, pool.Name+"-renamed")
		}
		return nil
	}
	recheckReconcile(t, h)
	recheckReconcile(t, h) // a second cycle reloads the pools under the new name

	got := h.spawnTargets()
	if h.spawnCount() != 3 || got[drainTargetA] != 1 || got[drainTargetB] != 1 || got[drainTargetC] != 1 {
		t.Fatalf("all three requests must spawn across the rename, got %v", got)
	}
	if q := h.ctrl.QueueForTest(); len(q) != 0 {
		t.Fatalf("queue must be empty, got %v", queueTargets(q))
	}
}

// A booked request queued before a rename still counts as cover afterwards:
// the re-check must not queue a second one for the same booking.
func TestDrainQueue_BookedRequestStillCoversAfterRename(t *testing.T) {
	h, pool := bookThenLoseCoverUnderQuota(t, 540)
	h.ctrl.ExpireRecoverySpawnIntervalForTest()
	recheckReconcile(t, h) // quota saturated: queues one booked request
	h.renamePool(pool.ID, pool.Name+"-renamed")
	for i := 0; i < 3; i++ {
		h.ctrl.ExpireRecoverySpawnIntervalForTest()
		recheckReconcile(t, h)
	}
	q := h.ctrl.QueueForTest()
	if len(q) != 1 || !q[0].Booked || q[0].PoolID != pool.ID {
		t.Fatalf("booked request must stay queued exactly once, got %+v", q)
	}
}

// Deleting a renamed pool still purges its queued requests.
func TestDrainPool_RenamedPoolStillPurgesQueue(t *testing.T) {
	h, id, name := saturatedDrainHarness(t, 541)
	h.ctrl.EnqueuePlainRequestForTest(id, name, drainTargetA)
	h.renamePool(id, name+"-renamed")
	h.ctrl.PurgeQueueForPoolForTest(id)
	if q := h.ctrl.QueueForTest(); len(q) != 0 {
		t.Fatalf("purge must drop the renamed pool's requests, got %v", queueTargets(q))
	}
}

// RUN-332: provider deregistration resolves the pool by id, so a runner that
// still carries its spawn-time pool name is deregistered after a rename.
func TestDeregisterRunner_ResolvesRenamedPoolByID(t *testing.T) {
	pool := recheckPool(542, 5)
	h := setupSpawnPipelineHarness(t, pool, []string{drainTargetA}, nil, 5*time.Minute)
	recheckBoot(t, h)
	recheckTrack(h, pool, "idle", drainTargetA, false) // carries the old PoolName
	h.renamePool(pool.ID, pool.Name+"-renamed")

	if err := h.ctrl.GracefulShutdown(context.Background()); err != nil {
		t.Fatalf("GracefulShutdown: %v", err)
	}
	if h.prov.deregCalls != 1 {
		t.Fatalf("idle runner must be deregistered via the provider, got %d calls", h.prov.deregCalls)
	}
}
