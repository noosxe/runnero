package server_test

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/noosxe/runnero/internal/db"
	"github.com/noosxe/runnero/internal/orchestrator"
	supervisorv1 "github.com/noosxe/runnero/internal/pb/supervisor/v1"
	"github.com/noosxe/runnero/internal/pb/supervisor/v1/supervisorv1connect"
	"github.com/noosxe/runnero/internal/provider"
	"github.com/noosxe/runnero/internal/server"
)

// reconcileWait bounds every wait of these tests: it only matters when
// something hangs.
const reconcileWait = 5 * time.Second

type stubGitProvider struct{}

func (stubGitProvider) GetRegistrationToken(context.Context, provider.RegistrationScope, string) (string, error) {
	return "reg-token", nil
}
func (stubGitProvider) ValidateCredentials(context.Context) error { return nil }
func (stubGitProvider) ScalingMode() provider.ScalingMode         { return provider.ScalingMode("") }
func (stubGitProvider) PollQueuedJobs(context.Context, provider.PollTarget) (int, error) {
	return 0, nil
}
func (stubGitProvider) DiscoverOrganizations(context.Context) ([]provider.DiscoveredTarget, error) {
	return nil, nil
}
func (stubGitProvider) DiscoverRepositories(context.Context) ([]provider.DiscoveredTarget, error) {
	return nil, nil
}

type stubResolver struct{}

func (stubResolver) ResolveProvider(context.Context, int64) (provider.GitProvider, error) {
	return stubGitProvider{}, nil
}

// gatedEngine is a container engine whose audits and removals can be held, so
// a test can keep a reconcile (and with it the provisioning lock) or a removal
// in flight for as long as it needs.
type gatedEngine struct {
	*orchestrator.MockContainerProvider

	mu   sync.Mutex
	live []orchestrator.RunnerStatus

	holdAudit  atomic.Bool
	auditHeld  chan struct{}
	release    chan struct{}
	holdRemove atomic.Bool
	spawned    chan orchestrator.RunnerConfig
	removed    chan string
}

func newGatedEngine() *gatedEngine {
	e := &gatedEngine{
		MockContainerProvider: &orchestrator.MockContainerProvider{},
		auditHeld:             make(chan struct{}),
		release:               make(chan struct{}),
		spawned:               make(chan orchestrator.RunnerConfig, 32),
		removed:               make(chan string, 32),
	}
	e.AuditRunnersFn = func(ctx context.Context) ([]orchestrator.RunnerStatus, error) {
		e.mu.Lock()
		live := slices.Clone(e.live)
		e.mu.Unlock()
		if e.holdAudit.CompareAndSwap(true, false) {
			close(e.auditHeld)
			<-e.release
		}
		return live, nil
	}
	e.SpawnRunnerFn = func(ctx context.Context, cfg orchestrator.RunnerConfig) (string, error) {
		id := "id-" + cfg.Name
		e.mu.Lock()
		e.live = append(e.live, orchestrator.RunnerStatus{
			ID: id, Name: cfg.Name, PoolID: cfg.PoolID, PoolName: cfg.PoolName,
			State: "running", SpawnedAt: time.Now(),
		})
		e.mu.Unlock()
		e.spawned <- cfg
		return id, nil
	}
	e.TerminateRunnerFn = func(ctx context.Context, id string) error {
		if e.holdRemove.Load() {
			select {
			case <-e.release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		e.mu.Lock()
		e.live = slices.DeleteFunc(e.live, func(r orchestrator.RunnerStatus) bool { return r.ID == id })
		e.mu.Unlock()
		e.removed <- id
		return nil
	}
	return e
}

type reconcileFixture struct {
	database  *db.DB
	engine    *gatedEngine
	ctrl      *orchestrator.PoolController
	client    supervisorv1connect.PoolServiceClient
	cookie    string
	profileID int64
}

// newReconcileFixture serves the pool RPCs over a real, booted controller.
func newReconcileFixture(t *testing.T) *reconcileFixture {
	t.Helper()
	ctx := context.Background()
	f := &reconcileFixture{database: setupTestDB(t), engine: newGatedEngine()}
	f.ctrl = orchestrator.NewPoolController(orchestrator.ControllerOptions{
		DB:               f.database,
		ContainerEngine:  f.engine,
		Reconciler:       orchestrator.NewReconciler(f.engine),
		ProviderResolver: stubResolver{},
	})
	if err := f.ctrl.Boot(ctx); err != nil {
		t.Fatalf("Boot failed: %v", err)
	}

	srv := server.New(server.Options{
		Port:      8080,
		AuthDB:    f.database,
		PoolDB:    f.database,
		PoolStats: f.ctrl,
		RunnerMgr: f.ctrl,
		Session:   testSessionConfig(),
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	authClient := supervisorv1connect.NewAuthServiceClient(ts.Client(), ts.URL)
	if _, err := authClient.SetupAdmin(ctx, connect.NewRequest(&supervisorv1.SetupAdminRequest{
		Username: "admin", Password: "password123456",
	})); err != nil {
		t.Fatalf("SetupAdmin failed: %v", err)
	}
	loginRes, err := authClient.Login(ctx, connect.NewRequest(&supervisorv1.LoginRequest{
		Username: "admin", Password: "password123456",
	}))
	if err != nil {
		t.Fatalf("Login failed: %v", err)
	}
	f.cookie = strings.Split(strings.Split(loginRes.Header().Get("Set-Cookie"), ";")[0], "=")[1]
	f.client = supervisorv1connect.NewPoolServiceClient(ts.Client(), ts.URL)

	profile, err := f.database.CreateAuthProfile(ctx, db.CreateAuthProfileParams{
		Name:           "reconcile-profile",
		AuthMethod:     "pat",
		TokenEncrypted: sql.NullString{String: "encrypted-token", Valid: true},
	})
	if err != nil {
		t.Fatalf("CreateAuthProfile failed: %v", err)
	}
	f.profileID = profile.ID

	// Registered last, so it runs first: nothing stays held once a test ends.
	t.Cleanup(func() {
		select {
		case <-f.engine.release:
		default:
			close(f.engine.release)
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), reconcileWait)
		defer cancel()
		_ = f.ctrl.DetachShutdown(shutdownCtx)
	})
	return f
}

// holdReconcile starts a reconcile that keeps the provisioning lock until the
// engine is released.
func (f *reconcileFixture) holdReconcile(t *testing.T) {
	t.Helper()
	f.engine.holdAudit.Store(true)
	go func() { _ = f.ctrl.Reconcile(context.Background()) }()
	select {
	case <-f.engine.auditHeld:
	case <-time.After(reconcileWait):
		t.Fatal("reconcile never reached the container engine")
	}
}

func (f *reconcileFixture) authorize(header http.Header) {
	header.Set("Cookie", "session_token="+f.cookie)
}

func (f *reconcileFixture) create(ctx context.Context, name string) (*supervisorv1.Pool, error) {
	req := connect.NewRequest(&supervisorv1.CreatePoolRequest{Pool: editPoolPayload(0, f.profileID, name)})
	f.authorize(req.Header())
	res, err := f.client.CreatePool(ctx, req)
	if err != nil {
		return nil, err
	}
	return res.Msg.Pool, nil
}

func (f *reconcileFixture) update(ctx context.Context, pool *supervisorv1.Pool) error {
	req := connect.NewRequest(&supervisorv1.UpdatePoolRequest{Pool: pool})
	f.authorize(req.Header())
	_, err := f.client.UpdatePool(ctx, req)
	return err
}

func (f *reconcileFixture) delete(ctx context.Context, id int64) error {
	req := connect.NewRequest(&supervisorv1.DeletePoolRequest{Id: id})
	f.authorize(req.Header())
	_, err := f.client.DeletePool(ctx, req)
	return err
}

func (f *reconcileFixture) awaitSpawns(t *testing.T, poolID int64, n int) []string {
	t.Helper()
	var ids []string
	for len(ids) < n {
		select {
		case cfg := <-f.engine.spawned:
			if cfg.PoolID == poolID {
				ids = append(ids, "id-"+cfg.Name)
			}
		case <-time.After(reconcileWait):
			t.Fatalf("pool %d: %d of %d runners spawned", poolID, len(ids), n)
		}
	}
	return ids
}

func (f *reconcileFixture) awaitRemovals(t *testing.T, want ...string) {
	t.Helper()
	missing := slices.Clone(want)
	for len(missing) > 0 {
		select {
		case id := <-f.engine.removed:
			missing = slices.DeleteFunc(missing, func(m string) bool { return m == id })
		case <-time.After(reconcileWait):
			t.Fatalf("runners never removed: %v", missing)
		}
	}
}

// rpc runs a pool RPC that must answer although the engine work it causes
// cannot proceed.
func rpc(t *testing.T, name string, call func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), reconcileWait)
	defer cancel()
	if err := call(ctx); err != nil {
		t.Fatalf("%s must not wait for the container work: %v", name, err)
	}
}

// Pool mutations answer once the database change is committed, even while a
// reconcile holds the provisioning lock, and the runners follow afterwards
// (docs/22 §5.5).
func TestPoolMutationsAnswerWhileReconcileHoldsTheLock(t *testing.T) {
	f := newReconcileFixture(t)

	var doomed *supervisorv1.Pool
	rpc(t, "CreatePool", func(ctx context.Context) (err error) {
		doomed, err = f.create(ctx, "doomed")
		return err
	})
	doomedRunners := f.awaitSpawns(t, doomed.Id, 1)
	var replaced *supervisorv1.Pool
	rpc(t, "CreatePool", func(ctx context.Context) (err error) {
		replaced, err = f.create(ctx, "replaced")
		return err
	})
	terminated := f.awaitSpawns(t, replaced.Id, 1)

	f.holdReconcile(t)

	var created *supervisorv1.Pool
	rpc(t, "CreatePool", func(ctx context.Context) (err error) {
		created, err = f.create(ctx, "created")
		return err
	})
	rpc(t, "UpdatePool", func(ctx context.Context) error {
		pool := editPoolPayload(created.Id, f.profileID, "created")
		pool.MinIdleRunners = 2
		return f.update(ctx, pool)
	})
	rpc(t, "DeletePool", func(ctx context.Context) error { return f.delete(ctx, doomed.Id) })
	rpc(t, "TerminateRunner", func(ctx context.Context) error {
		req := connect.NewRequest(&supervisorv1.TerminateRunnerRequest{PoolId: replaced.Id, ContainerId: terminated[0]})
		f.authorize(req.Header())
		_, err := f.client.TerminateRunner(ctx, req)
		return err
	})

	close(f.engine.release)
	// Both the new pool's runners and the terminated runner's replacement.
	want := map[int64]int{created.Id: 2, replaced.Id: 1}
	for len(want) > 0 {
		select {
		case cfg := <-f.engine.spawned:
			if want[cfg.PoolID]--; want[cfg.PoolID] <= 0 {
				delete(want, cfg.PoolID)
			}
		case <-time.After(reconcileWait):
			t.Fatalf("runners still missing per pool id: %v", want)
		}
	}
	f.awaitRemovals(t, append(terminated, doomedRunners...)...)
}

// A runner removal that hangs delays neither the delete that caused it, nor a
// scale-down, nor a manual terminate's replacement.
func TestPoolMutationsAnswerWhileRemovalHangs(t *testing.T) {
	f := newReconcileFixture(t)
	ctx := context.Background()

	doomed, err := f.create(ctx, "doomed")
	if err != nil {
		t.Fatalf("CreatePool failed: %v", err)
	}
	doomedRunners := f.awaitSpawns(t, doomed.Id, 1)
	kept, err := f.create(ctx, "kept")
	if err != nil {
		t.Fatalf("CreatePool failed: %v", err)
	}
	f.awaitSpawns(t, kept.Id, 1)

	f.engine.holdRemove.Store(true)
	rpc(t, "DeletePool", func(ctx context.Context) error { return f.delete(ctx, doomed.Id) })
	rpc(t, "UpdatePool", func(ctx context.Context) error {
		pool := editPoolPayload(kept.Id, f.profileID, "kept")
		pool.MinIdleRunners = 0
		return f.update(ctx, pool)
	})

	close(f.engine.release)
	f.awaitRemovals(t, doomedRunners...)
}

// The UI closes its confirm dialog while the runner is still being stopped, and
// leaving the page cancels the request. The stop asked for still happens, and
// is audited.
func TestTerminateRunnerFinishesWhenTheCallerLeaves(t *testing.T) {
	f := newReconcileFixture(t)
	ctx, cancelTest := context.WithTimeout(context.Background(), reconcileWait)
	defer cancelTest()
	pool, err := f.create(ctx, "left-pool")
	if err != nil {
		t.Fatalf("CreatePool failed: %v", err)
	}
	runner := f.awaitSpawns(t, pool.Id, 1)[0]

	stopping := make(chan struct{})
	entered := sync.OnceFunc(func() { close(stopping) })
	stop := f.engine.TerminateRunnerFn
	f.engine.TerminateRunnerFn = func(ctx context.Context, id string) error {
		entered()
		return stop(ctx, id)
	}
	f.engine.holdRemove.Store(true)

	svc := server.NewPoolService(f.database, f.ctrl, f.ctrl)
	reqCtx, leave := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := svc.TerminateRunner(reqCtx, connect.NewRequest(&supervisorv1.TerminateRunnerRequest{PoolId: pool.Id, ContainerId: runner}))
		done <- err
	}()
	select {
	case <-stopping:
	case <-ctx.Done():
		t.Fatal("the runner stop never started")
	}
	leave()
	close(f.engine.release)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("TerminateRunner failed: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("TerminateRunner never returned")
	}
	f.awaitRemovals(t, runner)

	logs, err := f.database.ListAuditLogs(ctx, db.ListAuditLogsParams{Limit: 20})
	if err != nil {
		t.Fatalf("ListAuditLogs failed: %v", err)
	}
	if !slices.ContainsFunc(logs, func(l db.AuditLog) bool { return l.Action == "runner.terminate" }) {
		t.Errorf("the termination must be audited, got %+v", logs)
	}
}
