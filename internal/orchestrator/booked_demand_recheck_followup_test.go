package orchestrator_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/noosxe/runnero/internal/db"
	"github.com/noosxe/runnero/internal/orchestrator"
)

// A booking blocked by max_concurrency is recovered as soon as a slot frees.
func TestRecheckBookedDemand_CappedBookingRecoveredWhenSlotFrees(t *testing.T) {
	pool := recheckPool(510, 1)
	h := setupSpawnPipelineHarness(t, pool, []string{recheckTargetA}, nil, 5*time.Minute)
	recheckBoot(t, h)
	// The only slot is held by a runner that has been busy for a long while.
	h.reconciler.TrackRunner(orchestrator.RunnerStatus{
		ID: "old", Name: "name-old", TargetURL: recheckTargetA, IsBusy: true,
		BusySince: time.Now().UTC().Add(-time.Hour),
		PoolID:    pool.ID, PoolName: pool.Name, State: "running", SpawnedAt: time.Now().UTC().Add(-time.Hour),
	})
	recheckQueue(t, h, 1, recheckTargetA)
	h.ctrl.AgeBookedDemandForTest(time.Minute)
	recheckReconcile(t, h)
	recheckReconcile(t, h)
	if h.spawnCount() != 0 {
		t.Fatalf("at cap: expected no spawn, got %d", h.spawnCount())
	}
	h.reconciler.UntrackRunner(pool.ID, "old")
	recheckReconcile(t, h)
	if h.spawnCount() != 1 {
		t.Fatalf("slot freed: expected 1 recovery spawn, got %d", h.spawnCount())
	}
}

// A failed recovery spawn surfaces through the pool error like any other
// spawn failure, and is retried no sooner than the per-target interval.
func TestRecheckBookedDemand_FailedSpawnSurfacesAndRetriesAfterInterval(t *testing.T) {
	pool := recheckPool(513, 5)
	h := setupSpawnPipelineHarness(t, pool, []string{recheckTargetA}, nil, 5*time.Minute)
	recheckBoot(t, h)
	recheckTrack(h, pool, "cov", recheckTargetA, false)
	recheckQueue(t, h, 1, recheckTargetA)
	h.ctrl.AgeBookedDemandForTest(time.Minute)
	h.reconciler.UntrackRunner(pool.ID, "cov")

	h.prov.tokenErr = errors.New("registration token request failed")
	recheckReconcile(t, h)
	if h.spawnCount() != 0 {
		t.Fatalf("spawn must have failed, got %d", h.spawnCount())
	}
	if d := h.ctrl.PoolDiagnostics(pool.ID); d.LastError == "" {
		t.Fatal("failed recovery spawn must surface a pool error")
	}
	h.prov.tokenErr = nil
	recheckReconcile(t, h)
	if h.spawnCount() != 0 {
		t.Fatalf("interval must hold the retry, got %d spawns", h.spawnCount())
	}
	if d := h.ctrl.PoolDiagnostics(pool.ID); d.LastError == "" {
		t.Fatal("the error must stay visible while the interval skips the retry")
	}
	h.ctrl.ExpireRecoverySpawnIntervalForTest()
	recheckReconcile(t, h)
	if h.spawnCount() != 1 {
		t.Fatalf("retry after the interval expected, got %d spawns", h.spawnCount())
	}
	if d := h.ctrl.PoolDiagnostics(pool.ID); d.LastError != "" {
		t.Fatalf("pool must recover once the spawn works, got %q", d.LastError)
	}
}

// A recovery runner that keeps dying before it can take the job is respawned
// at most once per interval per target.
func TestRecheckBookedDemand_CrashLoopRespawnsOncePerInterval(t *testing.T) {
	pool := recheckPool(512, 5)
	h := setupSpawnPipelineHarness(t, pool, []string{recheckTargetA}, nil, 5*time.Minute)
	recheckBoot(t, h)
	recheckTrack(h, pool, "cov", recheckTargetA, false)
	recheckQueue(t, h, 1, recheckTargetA)
	h.ctrl.AgeBookedDemandForTest(time.Minute)
	h.reconciler.UntrackRunner(pool.ID, "cov")

	recheckReconcile(t, h) // spawn cnt-1
	for i := 1; i <= 3; i++ {
		h.reconciler.UntrackRunner(pool.ID, fmt.Sprintf("cnt-%d", i))
		recheckReconcile(t, h)
		recheckReconcile(t, h)
		if h.spawnCount() != i {
			t.Fatalf("round %d: respawn inside the interval, got %d spawns", i, h.spawnCount())
		}
		h.ctrl.ExpireRecoverySpawnIntervalForTest()
		recheckReconcile(t, h)
		if h.spawnCount() != i+1 {
			t.Fatalf("round %d: expected a respawn after the interval, got %d spawns", i, h.spawnCount())
		}
	}
}

// bookThenLoseCoverUnderQuota books a job on A while quota is free (covered
// warm-first, so the webhook path queues nothing), then swaps the covering
// runner for a long-busy quota holder on B, leaving the re-check itself to
// react to a saturated global quota.
func bookThenLoseCoverUnderQuota(t *testing.T, id int64) (*spawnPipelineHarness, db.RunnerPool) {
	t.Helper()
	pool := recheckPool(id, 5)
	h := setupSpawnPipelineHarnessGlobal(t, pool, []string{recheckTargetA, recheckTargetB}, nil, 5*time.Minute, 1)
	recheckBoot(t, h)
	recheckTrack(h, pool, "cov", recheckTargetA, false)
	recheckQueue(t, h, 1, recheckTargetA)
	if h.ctrl.QueueLength() != 0 || h.spawnCount() != 0 {
		t.Fatalf("warm-first booking must queue and spawn nothing, queue=%d spawns=%d", h.ctrl.QueueLength(), h.spawnCount())
	}
	h.ctrl.AgeBookedDemandForTest(time.Minute)
	h.reconciler.UntrackRunner(pool.ID, "cov")
	h.reconciler.TrackRunner(orchestrator.RunnerStatus{
		ID: "hold", Name: "name-hold", TargetURL: recheckTargetB, IsBusy: true,
		BusySince: time.Now().UTC().Add(-time.Hour),
		PoolID:    pool.ID, PoolName: pool.Name, State: "running", SpawnedAt: time.Now().UTC().Add(-time.Hour),
	})
	return h, pool
}

// With the global quota saturated the re-check queues a booked request once,
// that request covers on later cycles (no duplicates), and the queue drains
// into a single spawn on the booked target once quota frees.
func TestRecheckBookedDemand_GlobalQuotaQueuesOnceAndDrains(t *testing.T) {
	h, pool := bookThenLoseCoverUnderQuota(t, 514)
	for i := 0; i < 3; i++ {
		h.ctrl.ExpireRecoverySpawnIntervalForTest() // isolate cover from the interval
		recheckReconcile(t, h)
	}
	q := h.ctrl.QueueForTest()
	if len(q) != 1 || !q[0].Booked || q[0].PoolID != pool.ID || q[0].TargetURL != recheckTargetA || h.spawnCount() != 0 {
		t.Fatalf("expected exactly one booked request for target A and no spawn, got queue=%+v spawns=%d", q, h.spawnCount())
	}
	h.reconciler.UntrackRunner(pool.ID, "hold")
	recheckReconcile(t, h)
	if h.spawnTargets()[recheckTargetA] != 1 || h.spawnCount() != 1 || h.ctrl.QueueLength() != 0 {
		t.Fatalf("queue must drain into one spawn on A, got %v queue=%d", h.spawnTargets(), h.ctrl.QueueLength())
	}
}

// Only requests queued for booked demand count as cover: a plain request
// (e.g. min-idle replenishment) for the same target does not mask the shortfall.
func TestRecheckBookedDemand_PlainQueuedRequestDoesNotCover(t *testing.T) {
	h, pool := bookThenLoseCoverUnderQuota(t, 515)
	h.ctrl.EnqueuePlainRequestForTest(pool.ID, pool.Name, recheckTargetA)
	recheckReconcile(t, h)
	q := h.ctrl.QueueForTest()
	if len(q) != 2 || q[0].Booked || q[0].TargetURL != recheckTargetA || !q[1].Booked || q[1].TargetURL != recheckTargetA {
		t.Fatalf("expected the plain request followed by the re-check's own booked request, got %+v", q)
	}
}

// A failed recovery spawn on one target neither blocks other targets nor
// hides behind the interval; the error clears once a later round succeeds.
func TestRecheckBookedDemand_SpawnErrorDoesNotBlockOtherTargets(t *testing.T) {
	pool := recheckPool(516, 5)
	h := setupSpawnPipelineHarness(t, pool, []string{recheckTargetA, recheckTargetB}, nil, 5*time.Minute)
	recheckBoot(t, h)
	recheckTrack(h, pool, "a", recheckTargetA, false)
	recheckTrack(h, pool, "b", recheckTargetB, false)
	recheckQueue(t, h, 1, recheckTargetA)
	recheckQueue(t, h, 2, recheckTargetB)
	h.ctrl.AgeBookedDemandForTest(time.Minute)
	h.reconciler.UntrackRunner(pool.ID, "a")
	h.reconciler.UntrackRunner(pool.ID, "b")

	h.prov.tokenErrByTarget = map[string]error{recheckTargetA: errors.New("registration token request failed")}
	recheckReconcile(t, h)
	if got := h.spawnTargets(); got[recheckTargetB] != 1 || got[recheckTargetA] != 0 {
		t.Fatalf("target B must still recover while A fails, got %v", got)
	}
	if d := h.ctrl.PoolDiagnostics(pool.ID); d.LastError == "" {
		t.Fatal("A's spawn failure must surface")
	}
	recheckReconcile(t, h) // A is inside its interval
	if d := h.ctrl.PoolDiagnostics(pool.ID); d.LastError == "" {
		t.Fatal("the error must stay visible during the interval")
	}
	h.prov.tokenErrByTarget = nil
	h.ctrl.ExpireRecoverySpawnIntervalForTest()
	recheckReconcile(t, h)
	if h.spawnTargets()[recheckTargetA] != 1 {
		t.Fatalf("A must recover after the interval, got %v", h.spawnTargets())
	}
	if d := h.ctrl.PoolDiagnostics(pool.ID); d.LastError != "" {
		t.Fatalf("a successful round must clear the error, got %q", d.LastError)
	}
}

// A round the cap blocked before any attempt is not marked, so a freed slot
// is used at once; a round that attempted at least one spawn starts the
// interval even if the cap then cut it short, so a recovery runner dying at
// the cap is respawned at most once per interval.
func TestRecheckBookedDemand_PartialCappedRoundStartsInterval(t *testing.T) {
	pool := recheckPool(517, 1)
	h := setupSpawnPipelineHarness(t, pool, []string{recheckTargetA}, nil, 5*time.Minute)
	recheckBoot(t, h)
	recheckTrack(h, pool, "c1", recheckTargetA, false)
	recheckQueue(t, h, 1, recheckTargetA)
	recheckQueue(t, h, 2, recheckTargetA) // 2 bookings, cap 1
	h.ctrl.AgeBookedDemandForTest(time.Minute)
	h.reconciler.UntrackRunner(pool.ID, "c1")
	recheckReconcile(t, h) // spawns cnt-1, then the cap cuts the round short
	if h.spawnCount() != 1 {
		t.Fatalf("expected 1 spawn before the cap, got %d", h.spawnCount())
	}
	for i := 1; i <= 2; i++ {
		h.reconciler.UntrackRunner(pool.ID, fmt.Sprintf("cnt-%d", i)) // recovery runner dies
		recheckReconcile(t, h)
		recheckReconcile(t, h)
		if h.spawnCount() != i {
			t.Fatalf("round %d: respawn inside the interval, got %d spawns", i, h.spawnCount())
		}
		h.ctrl.ExpireRecoverySpawnIntervalForTest()
		recheckReconcile(t, h)
		if h.spawnCount() != i+1 {
			t.Fatalf("round %d: expected one respawn after the interval, got %d spawns", i, h.spawnCount())
		}
	}
}

// A stored spawn error is cleared when another runner covers the booking
// again, instead of degrading the pool until the booking expires.
func TestRecheckBookedDemand_SpawnErrorClearsWhenCoveredAgain(t *testing.T) {
	pool := recheckPool(518, 5)
	h := setupSpawnPipelineHarness(t, pool, []string{recheckTargetA}, nil, 5*time.Minute)
	recheckBoot(t, h)
	recheckTrack(h, pool, "cov", recheckTargetA, false)
	recheckQueue(t, h, 1, recheckTargetA)
	h.ctrl.AgeBookedDemandForTest(time.Minute)
	h.reconciler.UntrackRunner(pool.ID, "cov")
	h.prov.tokenErr = errors.New("registration token request failed")
	recheckReconcile(t, h)
	if d := h.ctrl.PoolDiagnostics(pool.ID); d.LastError == "" {
		t.Fatal("expected the spawn error to surface")
	}
	recheckTrack(h, pool, "new", recheckTargetA, false) // an idle runner appears
	recheckReconcile(t, h)
	if d := h.ctrl.PoolDiagnostics(pool.ID); d.LastError != "" {
		t.Fatalf("covered booking must clear the stale error, got %q", d.LastError)
	}
}

// Deleting a pool purges its booking and recovery state.
func TestRecheckBookedDemand_PoolDeletionPurgesState(t *testing.T) {
	pool := recheckPool(526, 10)
	h := setupSpawnPipelineHarness(t, pool, []string{recheckTargetA}, nil, 5*time.Minute)
	recheckBoot(t, h)
	recheckTrack(h, pool, "cov", recheckTargetA, false)
	recheckQueue(t, h, 1, recheckTargetA)
	h.ctrl.AgeBookedDemandForTest(time.Minute)
	h.reconciler.UntrackRunner(pool.ID, "cov")
	recheckReconcile(t, h)
	if h.ctrl.BookingStateForTest(pool.ID) == 0 {
		t.Fatal("expected booking/recovery state before deletion")
	}
	h.ctrl.DrainPool(context.Background(), pool.ID, pool.Name, 0, false)
	if n := h.ctrl.BookingStateForTest(pool.ID); n != 0 {
		t.Fatalf("pool deletion must purge booking state, %d entries left", n)
	}
}
