package orchestrator_test

import (
	"context"
	"testing"
	"time"

	"github.com/noosxe/runnero/internal/orchestrator"
	"github.com/noosxe/runnero/internal/webhook"
)

// A queued webhook booked against a target's warm idle runner must keep that
// runner alive: the booking stays for webhookDemandTTL and nothing else
// re-provisions the job, so the excess-idle drain must prefer an idle runner
// on a target with no booked demand. Without target/demand awareness the drain
// takes the first idle runner by name, which here is the one the job was just
// promised to.
func TestExcessIdleDrain_SparesRunnerCoveringBookedWebhookDemand(t *testing.T) {
	ctx := context.Background()
	targetA := "https://github.com/acme/repo-a"
	targetB := "https://github.com/acme/repo-b"
	pool := spawnPipelinePool(410)
	pool.PollFallback = false
	h := setupSpawnPipelineHarness(t, pool, []string{targetA, targetB}, nil, 5*time.Minute)

	old := time.Now().UTC().Add(-time.Hour)
	track := func(r orchestrator.RunnerStatus) {
		r.PoolID, r.PoolName, r.State, r.SpawnedAt = pool.ID, pool.Name, "running", old
		h.reconciler.TrackRunner(r)
	}
	// One idle runner on repo-a satisfies min_idle=1: Boot neither spawns nor drains.
	track(orchestrator.RunnerStatus{ID: "cnt-a", Name: "runner-a-on-repo-a", TargetURL: targetA})
	if err := h.ctrl.Boot(ctx); err != nil {
		t.Fatalf("Boot failed: %v", err)
	}
	if h.spawnCount() != 0 || len(h.terminatedIDs()) != 0 {
		t.Fatalf("boot must be a no-op, spawns=%d terminated=%v", h.spawnCount(), h.terminatedIDs())
	}

	// Job queued on repo-a: covered warm-first by runner-a, no spawn.
	evt := &webhook.WorkflowJobEvent{
		Action: "queued",
		Repository: webhook.RepositoryPayload{
			FullName: "acme/repo-a",
			HTMLURL:  targetA,
		},
		WorkflowJob: webhook.WorkflowJobPayload{ID: 9100, Labels: []string{"self-hosted", "linux"}},
	}
	if err := h.ctrl.HandleWorkflowJob(ctx, "github", evt); err != nil {
		t.Fatalf("HandleWorkflowJob failed: %v", err)
	}
	if h.spawnCount() != 0 {
		t.Fatalf("job must be covered by the warm runner, got %d spawns", h.spawnCount())
	}

	// A second idle runner appears on repo-b: 2 idle vs min_idle 1.
	track(orchestrator.RunnerStatus{ID: "cnt-b", Name: "runner-b-on-repo-b", TargetURL: targetB})
	if err := h.ctrl.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}

	for _, id := range h.terminatedIDs() {
		if id == "cnt-a" {
			t.Fatalf("drain killed the runner covering booked demand on %s (terminated=%v)", targetA, h.terminatedIDs())
		}
	}
	if len(h.terminatedIDs()) != 1 {
		t.Fatalf("expected exactly the idle runner on the demand-free target to drain, got %v", h.terminatedIDs())
	}
}

// Demand booked on a target only protects as many idle runners as it has
// bookings: with two idle runners on the target and one booked job, the other
// one is still excess and drains.
func TestExcessIdleDrain_DrainsSurplusOnTargetWithBookedDemand(t *testing.T) {
	ctx := context.Background()
	targetA := "https://github.com/acme/repo-a"
	pool := spawnPipelinePool(411)
	pool.PollFallback = false
	h := setupSpawnPipelineHarness(t, pool, []string{targetA}, nil, 5*time.Minute)

	old := time.Now().UTC().Add(-time.Hour)
	track := func(id, name string) {
		h.reconciler.TrackRunner(orchestrator.RunnerStatus{
			ID: id, Name: name, TargetURL: targetA,
			PoolID: pool.ID, PoolName: pool.Name, State: "running", SpawnedAt: old,
		})
	}
	track("cnt-1", "runner-1")
	if err := h.ctrl.Boot(ctx); err != nil {
		t.Fatalf("Boot failed: %v", err)
	}
	evt := &webhook.WorkflowJobEvent{
		Action:      "queued",
		Repository:  webhook.RepositoryPayload{FullName: "acme/repo-a", HTMLURL: targetA},
		WorkflowJob: webhook.WorkflowJobPayload{ID: 9200, Labels: []string{"self-hosted", "linux"}},
	}
	if err := h.ctrl.HandleWorkflowJob(ctx, "github", evt); err != nil {
		t.Fatalf("HandleWorkflowJob failed: %v", err)
	}
	track("cnt-2", "runner-2")

	if err := h.ctrl.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	if got := h.terminatedIDs(); len(got) != 1 {
		t.Fatalf("one of two idle runners on the booked target is surplus and must drain, got %v", got)
	}
	if h.ctrl.TotalActiveRunners() != 1 {
		t.Fatalf("expected the covering runner to remain, got %d active", h.ctrl.TotalActiveRunners())
	}
}
