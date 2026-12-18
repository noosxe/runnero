package orchestrator_test

import (
	"context"
	"testing"
	"time"

	"github.com/noosxe/runnero/internal/db"
	"github.com/noosxe/runnero/internal/orchestrator"
	"github.com/noosxe/runnero/internal/webhook"
)

const (
	recheckTargetA = "https://github.com/acme/repo-a"
	recheckTargetB = "https://github.com/acme/repo-b"
)

// webhook-only scale-to-zero pool: no polling, so only the re-check can recover.
func recheckPool(id int64, maxConc int64) db.RunnerPool {
	p := spawnPipelinePool(id)
	p.MinIdleRunners = 0
	p.PollFallback = false
	p.MaxConcurrency = maxConc
	return p
}

func recheckBoot(t *testing.T, h *spawnPipelineHarness) {
	t.Helper()
	if err := h.ctrl.Boot(context.Background()); err != nil {
		t.Fatalf("Boot: %v", err)
	}
}

func recheckTrack(h *spawnPipelineHarness, pool db.RunnerPool, id, target string, busy bool) {
	h.reconciler.TrackRunner(orchestrator.RunnerStatus{
		ID: id, Name: "name-" + id, TargetURL: target, IsBusy: busy,
		PoolID: pool.ID, PoolName: pool.Name, State: "running", SpawnedAt: time.Now().UTC(),
	})
}

func recheckQueue(t *testing.T, h *spawnPipelineHarness, jobID int64, target string) {
	t.Helper()
	repo := target[len("https://github.com/"):]
	evt := &webhook.WorkflowJobEvent{
		Action:      "queued",
		Repository:  webhook.RepositoryPayload{FullName: repo, HTMLURL: target},
		WorkflowJob: webhook.WorkflowJobPayload{ID: jobID, Labels: []string{"self-hosted", "linux"}},
	}
	if err := h.ctrl.HandleWorkflowJob(context.Background(), "github", evt); err != nil {
		t.Fatalf("HandleWorkflowJob(%d): %v", jobID, err)
	}
}

func recheckReconcile(t *testing.T, h *spawnPipelineHarness) {
	t.Helper()
	if err := h.ctrl.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
}

func TestRecheckBookedDemand_CoveringRunnerGoneSpawnsOnNextReconcile(t *testing.T) {
	pool := recheckPool(501, 5)
	h := setupSpawnPipelineHarness(t, pool, []string{recheckTargetA}, nil, 5*time.Minute)
	recheckBoot(t, h)
	recheckTrack(h, pool, "cov", recheckTargetA, false)
	recheckQueue(t, h, 1, recheckTargetA)
	if h.spawnCount() != 0 {
		t.Fatalf("warm-first must not spawn, got %d", h.spawnCount())
	}
	h.ctrl.AgeBookedDemandForTest(time.Minute)

	// Covering runner still idle: no spawn.
	recheckReconcile(t, h)
	if h.spawnCount() != 0 {
		t.Fatalf("covered booking must not spawn, got %d", h.spawnCount())
	}

	// Runner crashes / is removed.
	h.reconciler.UntrackRunner(pool.ID, "cov")
	recheckReconcile(t, h)
	if got := h.spawnTargets()[recheckTargetA]; got != 1 {
		t.Fatalf("expected 1 recovery spawn on target A, got %v", h.spawnTargets())
	}

	// The in-flight spawn covers the booking: later cycles do not spawn again.
	recheckReconcile(t, h)
	recheckReconcile(t, h)
	if h.spawnCount() != 1 {
		t.Fatalf("repeated cycles over-spawned: %d", h.spawnCount())
	}
}

func TestRecheckBookedDemand_FreshBookingWaitsForSettleWindow(t *testing.T) {
	pool := recheckPool(502, 5)
	h := setupSpawnPipelineHarness(t, pool, []string{recheckTargetA}, nil, 5*time.Minute)
	recheckBoot(t, h)
	recheckTrack(h, pool, "cov", recheckTargetA, false)
	recheckQueue(t, h, 1, recheckTargetA)
	h.reconciler.UntrackRunner(pool.ID, "cov")
	recheckReconcile(t, h)
	if h.spawnCount() != 0 {
		t.Fatalf("fresh booking must not be re-checked yet, got %d spawns", h.spawnCount())
	}
}

func TestRecheckBookedDemand_BusyRunnerDoesNotCover(t *testing.T) {
	pool := recheckPool(503, 5)
	h := setupSpawnPipelineHarness(t, pool, []string{recheckTargetA}, nil, 5*time.Minute)
	recheckBoot(t, h)
	recheckTrack(h, pool, "cov", recheckTargetA, false)
	recheckQueue(t, h, 1, recheckTargetA)
	h.ctrl.AgeBookedDemandForTest(time.Minute)
	h.reconciler.MarkRunnerBusy("name-cov", true) // took another job, long ago
	for _, r := range h.reconciler.TrackedPoolRunners(pool.ID) {
		r.BusySince = time.Now().UTC().Add(-time.Hour)
		h.reconciler.TrackRunner(r)
	}
	recheckReconcile(t, h)
	if h.spawnTargets()[recheckTargetA] != 1 {
		t.Fatalf("busy runner must not cover the booking: %v", h.spawnTargets())
	}
}

func TestRecheckBookedDemand_PerTargetAccounting(t *testing.T) {
	pool := recheckPool(504, 10)
	h := setupSpawnPipelineHarness(t, pool, []string{recheckTargetA, recheckTargetB}, nil, 5*time.Minute)
	recheckBoot(t, h)
	recheckTrack(h, pool, "a1", recheckTargetA, false)
	recheckTrack(h, pool, "b1", recheckTargetB, false)
	recheckQueue(t, h, 1, recheckTargetA)
	recheckQueue(t, h, 2, recheckTargetB)
	h.ctrl.AgeBookedDemandForTest(time.Minute)
	// Idle runner on B must not cover A's booking.
	h.reconciler.UntrackRunner(pool.ID, "a1")
	recheckReconcile(t, h)
	got := h.spawnTargets()
	if got[recheckTargetA] != 1 || got[recheckTargetB] != 0 || h.spawnCount() != 1 {
		t.Fatalf("expected exactly one spawn on A, got %v", got)
	}
}

func TestRecheckBookedDemand_MultipleBookingsSpawnFullShortfall(t *testing.T) {
	pool := recheckPool(505, 10)
	h := setupSpawnPipelineHarness(t, pool, []string{recheckTargetA}, nil, 5*time.Minute)
	recheckBoot(t, h)
	recheckTrack(h, pool, "a1", recheckTargetA, false)
	recheckTrack(h, pool, "a2", recheckTargetA, false)
	recheckQueue(t, h, 1, recheckTargetA)
	recheckQueue(t, h, 2, recheckTargetA)
	h.ctrl.AgeBookedDemandForTest(time.Minute)
	h.reconciler.UntrackRunner(pool.ID, "a1")
	h.reconciler.UntrackRunner(pool.ID, "a2")
	recheckReconcile(t, h)
	if h.spawnCount() != 2 {
		t.Fatalf("expected 2 spawns for 2 uncovered bookings, got %d", h.spawnCount())
	}
}

func TestRecheckBookedDemand_RespectsMaxConcurrency(t *testing.T) {
	pool := recheckPool(506, 1)
	h := setupSpawnPipelineHarness(t, pool, []string{recheckTargetA}, nil, 5*time.Minute)
	recheckBoot(t, h)
	recheckTrack(h, pool, "a1", recheckTargetA, false)
	recheckQueue(t, h, 1, recheckTargetA)
	recheckQueue(t, h, 2, recheckTargetA) // second job: cap blocks its spawn
	h.ctrl.AgeBookedDemandForTest(time.Minute)
	recheckReconcile(t, h)
	recheckReconcile(t, h)
	if h.spawnCount() != 0 {
		t.Fatalf("pool at max_concurrency must not spawn, got %d", h.spawnCount())
	}
}

func TestRecheckBookedDemand_ExpiredBookingIgnored(t *testing.T) {
	pool := recheckPool(507, 5)
	h := setupSpawnPipelineHarness(t, pool, []string{recheckTargetA}, nil, 5*time.Minute)
	recheckBoot(t, h)
	recheckTrack(h, pool, "a1", recheckTargetA, false)
	recheckQueue(t, h, 1, recheckTargetA)
	h.ctrl.AgeBookedDemandForTest(2 * time.Hour)
	h.reconciler.UntrackRunner(pool.ID, "a1")
	recheckReconcile(t, h)
	if h.spawnCount() != 0 {
		t.Fatalf("expired booking must be ignored, got %d spawns", h.spawnCount())
	}
}

func TestRecheckBookedDemand_StartedJobReleasesBooking(t *testing.T) {
	pool := recheckPool(508, 5)
	h := setupSpawnPipelineHarness(t, pool, []string{recheckTargetA}, nil, 5*time.Minute)
	recheckBoot(t, h)
	recheckTrack(h, pool, "a1", recheckTargetA, false)
	recheckQueue(t, h, 1, recheckTargetA)
	h.ctrl.AgeBookedDemandForTest(time.Minute)
	evt := &webhook.WorkflowJobEvent{
		Action:      "in_progress",
		Repository:  webhook.RepositoryPayload{FullName: "acme/repo-a", HTMLURL: recheckTargetA},
		WorkflowJob: webhook.WorkflowJobPayload{ID: 1, Labels: []string{"self-hosted", "linux"}, RunnerName: "name-a1"},
	}
	if err := h.ctrl.HandleWorkflowJob(context.Background(), "github", evt); err != nil {
		t.Fatal(err)
	}
	recheckReconcile(t, h)
	if h.spawnCount() != 0 {
		t.Fatalf("started job must not be re-spawned for, got %d", h.spawnCount())
	}
}

// Bookings are compared with idle runners per target: a booking on A must not
// inflate the demand seen by a job on B (pool-wide pending vs per-target idle
// over-spawned before RUN-322).
func TestQueuedWebhook_BookingsCountedPerTarget(t *testing.T) {
	pool := recheckPool(509, 10)
	h := setupSpawnPipelineHarness(t, pool, []string{recheckTargetA, recheckTargetB}, nil, 5*time.Minute)
	recheckBoot(t, h)
	recheckTrack(h, pool, "a1", recheckTargetA, false)
	recheckTrack(h, pool, "b1", recheckTargetB, false)
	recheckQueue(t, h, 1, recheckTargetA)
	recheckQueue(t, h, 2, recheckTargetB)
	if h.spawnCount() != 0 {
		t.Fatalf("each job is covered by an idle runner on its own target, got %v", h.spawnTargets())
	}
}
