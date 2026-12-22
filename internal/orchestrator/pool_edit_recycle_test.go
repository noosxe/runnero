package orchestrator_test

// A spawn-identity edit made through PoolService.UpdatePool while the old
// runner's deregistration keeps failing (docs/22 §6.2).

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/noosxe/runnero/internal/db"
	"github.com/noosxe/runnero/internal/keys"
	"github.com/noosxe/runnero/internal/orchestrator"
	supervisorv1 "github.com/noosxe/runnero/internal/pb/supervisor/v1"
	"github.com/noosxe/runnero/internal/provider"
	"github.com/noosxe/runnero/internal/server"
	"github.com/noosxe/runnero/internal/webhook"
)

type editHarness struct {
	ctrl    *orchestrator.PoolController
	engine  *orchestrator.MockContainerProvider
	service *server.PoolService
	gitProv *mockGitProvider
	pool    *supervisorv1.Pool
	now     time.Time
}

func newEditHarness(t *testing.T, minIdle, maxConcurrency int32) *editHarness {
	t.Helper()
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
	created, err := database.CreatePool(ctx, db.PoolCreate{
		Pool: db.CreateRunnerPoolParams{
			Name: "edit-pool", Provider: "github", Scope: "repo", AuthProfileID: profile.ID,
			MinIdleRunners: int64(minIdle), MaxConcurrency: int64(maxConcurrency),
			Labels: "self-hosted,linux", RunnerImage: "ghcr.io/noosxe/runnero:latest",
		},
		Targets: []string{"https://github.com/owner/repo"},
	})
	if err != nil {
		t.Fatalf("CreatePool: %v", err)
	}

	h := &editHarness{gitProv: &mockGitProvider{}, now: time.Now()}
	var fleet []orchestrator.RunnerStatus
	h.engine = &orchestrator.MockContainerProvider{
		AuditRunnersFn: func(ctx context.Context) ([]orchestrator.RunnerStatus, error) {
			return slices.Clone(fleet), nil
		},
		SpawnRunnerFn: func(ctx context.Context, config orchestrator.RunnerConfig) (string, error) {
			fleet = append(fleet, orchestrator.RunnerStatus{
				PoolID: config.PoolID, ID: config.Name, Name: config.Name, PoolName: config.PoolName,
				State: "running", TargetURL: config.RepoURL,
			})
			return config.Name, nil
		},
		TerminateRunnerFn: func(ctx context.Context, id string) error {
			fleet = slices.DeleteFunc(fleet, func(r orchestrator.RunnerStatus) bool { return r.ID == id })
			return nil
		},
	}
	h.ctrl = orchestrator.NewPoolController(orchestrator.ControllerOptions{
		DB: database, ContainerEngine: h.engine, Reconciler: orchestrator.NewReconciler(h.engine),
		ProviderResolver: &mockGitProviderResolver{providers: map[int64]provider.GitProvider{profile.ID: h.gitProv}},
	})
	h.ctrl.SetClockForTest(func() time.Time { return h.now })
	h.service = server.NewPoolService(database, h.ctrl, h.ctrl)
	h.pool = &supervisorv1.Pool{
		Id: created.ID, Name: "edit-pool", Provider: "github", Scope: "repo", AuthProfileId: profile.ID,
		TargetUrls: []string{"https://github.com/owner/repo"}, Labels: []string{"self-hosted", "linux"},
		MinIdleRunners: minIdle, MaxConcurrency: maxConcurrency, RunnerImage: "ghcr.io/noosxe/runnero:latest",
	}
	if err := h.ctrl.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	return h
}

// edit saves the pool while deregistration is forbidden and waits for the
// recycle it schedules.
func (h *editHarness) edit(t *testing.T) {
	t.Helper()
	h.gitProv.deregErr = errors.New("failed to list registered runners (status 403): forbidden")
	if _, err := h.service.UpdatePool(context.Background(), connect.NewRequest(&supervisorv1.UpdatePoolRequest{Pool: h.pool})); err != nil {
		t.Fatalf("UpdatePool: %v", err)
	}
	h.ctrl.WaitForBackgroundForTest()
	if len(h.engine.TerminatedIDs) != 0 {
		t.Fatalf("the recycle must be deferred, terminated %v", h.engine.TerminatedIDs)
	}
}

func (h *editHarness) queueJob(t *testing.T, repo string, id int64, labels ...string) {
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

func TestPoolEdit_TargetChangeAtTheCapWithLastingForbidden(t *testing.T) {
	h := newEditHarness(t, 1, 1)
	h.pool.TargetUrls = []string{"https://github.com/owner/new"}
	h.edit(t)
	h.queueJob(t, "new", 1, "self-hosted", "linux")
	if n := len(h.engine.SpawnedRunners); n != 1 {
		t.Fatalf("the cap holds until the limit, spawned %d", n)
	}

	h.now = h.now.Add(11 * time.Minute)
	if err := h.ctrl.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(h.engine.TerminatedIDs) != 1 {
		t.Fatalf("want the old runner terminated, got %v", h.engine.TerminatedIDs)
	}
	if n := len(h.engine.SpawnedRunners); n != 2 || h.engine.SpawnedRunners[1].RepoURL != "https://github.com/owner/new" {
		t.Fatalf("want a runner for the new target, got %+v", h.engine.SpawnedRunners)
	}
}

func TestPoolEdit_LabelChangeWithSpareCapacity(t *testing.T) {
	h := newEditHarness(t, 0, 3)
	h.queueJob(t, "repo", 1, "self-hosted", "linux")
	h.pool.Labels = []string{"self-hosted", "new"}
	h.edit(t)

	before := len(h.engine.SpawnedRunners)
	h.queueJob(t, "repo", 2, "self-hosted", "new")
	if n := len(h.engine.SpawnedRunners); n != before+1 {
		t.Fatalf("the job must be served at once, spawned %d then %d", before, n)
	}
}
