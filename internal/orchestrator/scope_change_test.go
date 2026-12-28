package orchestrator_test

// A pool edit can move a pool to another scope while runners registered in the
// old one still run. They must be deregistered where they are registered, and
// an answer from anywhere else must not count as proof that one is idle
// (docs/19 §2.7). These tests use the real GitHub client against a fake API.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/noosxe/runnero/internal/db"
	"github.com/noosxe/runnero/internal/keys"
	"github.com/noosxe/runnero/internal/orchestrator"
	supervisorv1 "github.com/noosxe/runnero/internal/pb/supervisor/v1"
	"github.com/noosxe/runnero/internal/provider"
	"github.com/noosxe/runnero/internal/provider/github"
	"github.com/noosxe/runnero/internal/server"
)

type registration struct {
	ID   int64
	Name string
	Busy bool
}

// fakeForge keeps runner registrations per runners endpoint, as GitHub does: a
// repository's and an organization's are separate collections.
type fakeForge struct {
	mu     sync.Mutex
	nextID int64
	regs   map[string][]registration // by endpoint path
	// forbidden fails every listing and deletion with a 403.
	forbidden bool
}

func (f *fakeForge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := r.URL.Path
	switch {
	case f.forbidden && r.Method != http.MethodPost && strings.Contains(path, "/actions/runners"):
		w.WriteHeader(http.StatusForbidden)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/registration-token"):
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"token": "registration-token"})
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/actions/runners"):
		type runner struct {
			ID     int64  `json:"id"`
			Name   string `json:"name"`
			Busy   bool   `json:"busy"`
			Status string `json:"status"`
		}
		runners := []runner{}
		for _, reg := range f.regs[path] {
			runners = append(runners, runner{reg.ID, reg.Name, reg.Busy, "online"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(runners), "runners": runners})
	case r.Method == http.MethodDelete:
		endpoint, rawID, _ := strings.Cut(path, "/actions/runners/")
		endpoint += "/actions/runners"
		id, _ := strconv.ParseInt(rawID, 10, 64)
		i := slices.IndexFunc(f.regs[endpoint], func(reg registration) bool { return reg.ID == id })
		switch {
		case i < 0:
			w.WriteHeader(http.StatusNotFound)
		case f.regs[endpoint][i].Busy:
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"message":"Runner is currently running a job and cannot be deleted."}`))
		default:
			f.regs[endpoint] = slices.Delete(f.regs[endpoint], i, i+1)
			w.WriteHeader(http.StatusNoContent)
		}
	case r.Method == http.MethodGet: // credential and target checks
		_, _ = w.Write([]byte(`{}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func runnersPath(scope, target string) string {
	path := strings.TrimPrefix(target, "https://github.com/")
	switch scope {
	case "org":
		return "/orgs/" + path + "/actions/runners"
	case "global":
		return "/enterprises/" + path + "/actions/runners"
	}
	return "/repos/" + path + "/actions/runners"
}

func (f *fakeForge) register(scope, target, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	path := runnersPath(scope, target)
	f.regs[path] = append(f.regs[path], registration{ID: f.nextID, Name: name})
}

// takeJob gives the runner a job without telling the supervisor.
func (f *fakeForge) takeJob(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, regs := range f.regs {
		for i := range regs {
			if regs[i].Name == name {
				regs[i].Busy = true
			}
		}
	}
}

type scopeChange struct {
	from, fromTarget, to, toTarget string
}

var scopeChanges = map[string]scopeChange{
	"repository to organization": {"repo", "https://github.com/owner/repo", "org", "https://github.com/owner"},
	"organization to repository": {"org", "https://github.com/owner", "repo", "https://github.com/owner/repo"},
}

type scopeHarness struct {
	change   scopeChange
	database *db.DB
	forge    *fakeForge
	engine   *orchestrator.MockContainerProvider
	ctrl     *orchestrator.PoolController
	rec      *orchestrator.Reconciler
	service  *server.PoolService
	pool     *supervisorv1.Pool

	mu         sync.Mutex
	fleet      []orchestrator.RunnerStatus
	terminated []string
}

// newScopeHarness boots a pool of two standbys in the scope the change starts
// from. labelled says that their containers record their scope and pool
// definition, as containers started before those labels do not.
func newScopeHarness(t *testing.T, change scopeChange, labelled bool) *scopeHarness {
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
	// The stored drain timeout wins over the controller's.
	if _, err := database.SetAppSetting(ctx, db.SetAppSettingParams{Key: "shutdown_timeout_seconds", Value: "1"}); err != nil {
		t.Fatalf("SetAppSetting: %v", err)
	}
	created, err := database.CreatePool(ctx, db.PoolCreate{
		Pool: db.CreateRunnerPoolParams{
			Name: "scope-pool", Provider: "github", Scope: change.from, AuthProfileID: profile.ID,
			MinIdleRunners: 2, MaxConcurrency: 5,
			Labels: "self-hosted,linux", RunnerImage: "ghcr.io/noosxe/runnero:latest",
		},
		Targets: []string{change.fromTarget},
	})
	if err != nil {
		t.Fatalf("CreatePool: %v", err)
	}

	h := &scopeHarness{change: change, database: database, forge: &fakeForge{regs: map[string][]registration{}}}
	api := httptest.NewServer(h.forge)
	t.Cleanup(api.Close)
	client, err := github.NewPATProvider("token", github.WithBaseURL(api.URL), github.WithHTTPClient(api.Client()))
	if err != nil {
		t.Fatalf("NewPATProvider: %v", err)
	}
	engine := &orchestrator.MockContainerProvider{
		AuditRunnersFn: func(context.Context) ([]orchestrator.RunnerStatus, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			return slices.Clone(h.fleet), nil
		},
		SpawnRunnerFn: func(_ context.Context, config orchestrator.RunnerConfig) (string, error) {
			h.forge.register(config.Scope, config.RepoURL, config.Name)
			scope, definition := config.Scope, config.Definition
			if !labelled {
				scope, definition = "", ""
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			h.fleet = append(h.fleet, orchestrator.RunnerStatus{
				PoolID: config.PoolID, ID: config.Name, Name: config.Name, PoolName: config.PoolName,
				State: "running", TargetURL: config.RepoURL, Scope: scope, Definition: definition,
			})
			return config.Name, nil
		},
		TerminateRunnerFn: func(_ context.Context, id string) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.terminated = append(h.terminated, id)
			h.fleet = slices.DeleteFunc(h.fleet, func(r orchestrator.RunnerStatus) bool { return r.ID == id })
			return nil
		},
	}
	h.engine = engine
	h.rec = orchestrator.NewReconciler(engine)
	h.ctrl = h.controller(t, database, engine, h.rec, map[int64]provider.GitProvider{profile.ID: client})
	h.service = server.NewPoolService(database, h.ctrl, h.ctrl)
	h.pool = &supervisorv1.Pool{
		Id: created.ID, Name: "scope-pool", Provider: "github", Scope: change.from, AuthProfileId: profile.ID,
		TargetUrls: []string{change.fromTarget}, Labels: []string{"self-hosted", "linux"},
		MinIdleRunners: 2, MaxConcurrency: 5, RunnerImage: "ghcr.io/noosxe/runnero:latest",
	}
	if err := h.ctrl.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	if !labelled {
		// The containers were started before the label existed, by an earlier
		// lifetime: restart, so the supervisor knows only what they say.
		h.rec = orchestrator.NewReconciler(engine)
		h.ctrl = h.controller(t, database, engine, h.rec, map[int64]provider.GitProvider{profile.ID: client})
		h.service = server.NewPoolService(database, h.ctrl, h.ctrl)
		if err := h.ctrl.Boot(ctx); err != nil {
			t.Fatalf("Boot after restart: %v", err)
		}
	}
	if got := h.running(); len(got) != 2 {
		t.Fatalf("want 2 standbys, got %v", got)
	}
	return h
}

func (h *scopeHarness) controller(t *testing.T, database *db.DB, engine orchestrator.ContainerProvider,
	rec *orchestrator.Reconciler, providers map[int64]provider.GitProvider) *orchestrator.PoolController {
	t.Helper()
	return orchestrator.NewPoolController(orchestrator.ControllerOptions{
		DB: database, ContainerEngine: engine, Reconciler: rec, Interval: time.Hour,
		ProviderResolver:     &mockGitProviderResolver{providers: providers},
		ShutdownPollInterval: 10 * time.Millisecond,
	})
}

func (h *scopeHarness) running() (names []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range h.fleet {
		names = append(names, r.Name)
	}
	return names
}

func (h *scopeHarness) stopped() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.terminated)
}

// changeScope saves the pool in its new scope and waits for the recycle and the
// reconcile it schedules.
func (h *scopeHarness) changeScope(t *testing.T) {
	t.Helper()
	h.pool.Scope, h.pool.TargetUrls = h.change.to, []string{h.change.toTarget}
	if _, err := h.service.UpdatePool(context.Background(), connect.NewRequest(&supervisorv1.UpdatePoolRequest{Pool: h.pool})); err != nil {
		t.Fatalf("UpdatePool: %v", err)
	}
	h.ctrl.WaitForBackgroundForTest()
}

func TestScopeChange_BusyRunnerSurvives(t *testing.T) {
	for name, change := range scopeChanges {
		for label, labelled := range map[string]bool{"scope recorded": true, "scope not recorded": false} {
			t.Run(name+"/"+label, func(t *testing.T) {
				h := newScopeHarness(t, change, labelled)
				old := h.running()
				h.forge.takeJob(old[0])

				h.changeScope(t)
				if err := h.ctrl.Reconcile(context.Background()); err != nil {
					t.Fatalf("Reconcile: %v", err)
				}

				if slices.Contains(h.stopped(), old[0]) {
					t.Error("runner with a job was stopped by the scope change")
				}
				if !slices.Contains(h.stopped(), old[1]) {
					t.Errorf("idle runner of the old scope was not replaced, stopped = %v", h.stopped())
				}
			})
		}
	}
}

// The drain shutdown deregisters too, and waits for the job.
func TestScopeChange_DrainShutdownWaitsForTheBusyRunner(t *testing.T) {
	for name, change := range scopeChanges {
		for label, labelled := range map[string]bool{"scope recorded": true, "scope not recorded": false} {
			t.Run(name+"/"+label, func(t *testing.T) {
				h := newScopeHarness(t, change, labelled)
				old := h.running()
				h.forge.takeJob(old[0])
				h.changeScope(t)

				done := drainShutdown(t, h.ctrl)
				time.Sleep(300 * time.Millisecond)
				if slices.Contains(h.stopped(), old[0]) {
					t.Error("runner with a job was stopped before the drain timeout")
				}
				<-done
				if !slices.Contains(h.stopped(), old[0]) {
					t.Errorf("runner outlived the drain timeout, stopped = %v", h.stopped())
				}
			})
		}
	}
}

// forget drops the runner's registration, as for one registered somewhere the
// supervisor does not ask.
func (f *fakeForge) forget(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for path := range f.regs {
		f.regs[path] = slices.DeleteFunc(f.regs[path], func(reg registration) bool { return reg.Name == name })
	}
}

// An owner-only URL of a global pool does not show where a runner without the
// label was registered: that place is a guess.
var enterprise = scopeChange{from: "global", fromTarget: "https://github.com/owner"}

// Finding no registration at a guessed place does not show the runner to be
// idle, however long the recycle of its stale configuration has been deferred.
// With the label it does, and so it does where the target URL leaves no doubt.
func TestUnrecordedScope_MissingRegistration(t *testing.T) {
	cases := map[string]struct {
		change   scopeChange
		labelled bool
		stopped  bool
	}{
		"recorded":              {enterprise, true, true},
		"guessed":               {enterprise, false, false},
		"repository by its URL": {scopeChanges["repository to organization"], false, true},
		"organization by URL":   {scopeChanges["organization to repository"], false, true},
	}
	for name, tc := range cases {
		for _, failedStop := range []bool{false, true} {
			t.Run(name+map[bool]string{true: "/after a failed stop"}[failedStop], func(t *testing.T) {
				h := newScopeHarness(t, tc.change, tc.labelled)
				now := time.Now()
				h.ctrl.SetClockForTest(func() time.Time { return now })
				old := h.running()
				h.forge.forget(old[0])
				if failedStop {
					h.failStopOnce(old[0])
				}

				ctx := context.Background()
				for range 3 {
					if err := h.ctrl.RecycleIdleRunners(ctx, h.pool.Id); err != nil {
						t.Fatalf("RecycleIdleRunners: %v", err)
					}
					if err := h.ctrl.Reconcile(ctx); err != nil {
						t.Fatalf("Reconcile: %v", err)
					}
					now = now.Add(11 * time.Minute)
				}

				if got := slices.Contains(h.stopped(), old[0]); got != tc.stopped {
					t.Errorf("stopped = %v, want %v", got, tc.stopped)
				}
				if !slices.Contains(h.stopped(), old[1]) {
					t.Error("the runner with a registration was not recycled")
				}
			})
		}
	}
}

// Once the supervisor has deleted a registration, a stop that failed is tried
// again, although the provider then finds nothing at the guessed place.
func TestUnrecordedScope_FailedStopAfterTheDeletionIsRetried(t *testing.T) {
	h := newScopeHarness(t, enterprise, false)
	now := time.Now()
	h.ctrl.SetClockForTest(func() time.Time { return now })
	old := h.running()
	h.failStopOnce(old[0])

	ctx := context.Background()
	for range 3 {
		if err := h.ctrl.RecycleIdleRunners(ctx, h.pool.Id); err != nil {
			t.Fatalf("RecycleIdleRunners: %v", err)
		}
		if err := h.ctrl.Reconcile(ctx); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		now = now.Add(3 * time.Minute)
	}

	if !slices.Contains(h.stopped(), old[0]) {
		t.Errorf("runner without a registration was kept, stopped = %v", h.stopped())
	}
}

// A refusal to answer at a guessed place may only mean that it is the wrong one:
// it does not remove the runner at the recycle's limit either.
func TestUnrecordedScope_ForbiddenAtAGuessedPlace(t *testing.T) {
	h := newScopeHarness(t, enterprise, false)
	now := time.Now()
	h.ctrl.SetClockForTest(func() time.Time { return now })
	h.forge.forbidden = true

	ctx := context.Background()
	for range 2 {
		if err := h.ctrl.RecycleIdleRunners(ctx, h.pool.Id); err != nil {
			t.Fatalf("RecycleIdleRunners: %v", err)
		}
		now = now.Add(11 * time.Minute)
	}
	if got := h.stopped(); len(got) != 0 {
		t.Errorf("recycle stopped %v", got)
	}

	// The drain shutdown looks into the containers instead.
	busy := h.running()[0]
	h.engine.RunnerHasJobFn = func(_ context.Context, id string) (bool, error) { return id == busy, nil }
	done := drainShutdown(t, h.ctrl)
	time.Sleep(300 * time.Millisecond)
	if slices.Contains(h.stopped(), busy) {
		t.Error("runner whose container shows a job was stopped before the drain timeout")
	}
	<-done
}

// A drain shutdown looks into the container of a runner it finds no registration
// for at a guessed place: it waits for a job seen there, and stops the runner at
// once without one.
func TestUnrecordedScope_DrainShutdownLooksIntoTheContainer(t *testing.T) {
	h := newScopeHarness(t, enterprise, false)
	old := h.running()
	h.forge.forget(old[0])
	h.forge.forget(old[1])
	h.engine.RunnerHasJobFn = func(_ context.Context, id string) (bool, error) { return id == old[0], nil }

	done := drainShutdown(t, h.ctrl)
	time.Sleep(300 * time.Millisecond)
	if slices.Contains(h.stopped(), old[0]) {
		t.Error("runner whose container shows a job was stopped before the drain timeout")
	}
	if !slices.Contains(h.stopped(), old[1]) {
		t.Error("runner whose container shows no job was not stopped at once")
	}
	<-done
	if !slices.Contains(h.stopped(), old[0]) {
		t.Errorf("runner outlived the drain timeout, stopped = %v", h.stopped())
	}
}

// failStopOnce makes the next stop of the runner fail, as an engine that is
// briefly unavailable does.
func (h *scopeHarness) failStopOnce(id string) {
	stop := h.engine.TerminateRunnerFn
	var failed atomic.Bool
	h.engine.TerminateRunnerFn = func(ctx context.Context, target string) error {
		if target == id && failed.CompareAndSwap(false, true) {
			return errors.New("engine unavailable")
		}
		return stop(ctx, target)
	}
}

// A runner whose registration the supervisor deleted, and whose stop then
// failed, is stopped by ordinary reconciles although its pool definition is
// old and the provider now lists nothing by its name.
func TestOutdatedRunner_FailedStopAfterTheDeletion(t *testing.T) {
	newImage := func(h *scopeHarness) { h.pool.RunnerImage = "ghcr.io/noosxe/runnero:next" }
	cases := map[string]struct {
		edit func(*scopeHarness)
		// unannounced is a change the supervisor is not told about, as an
		// import's: the replacement of outdated runners deletes itself.
		unannounced bool
	}{
		"image changed in the database": {edit: newImage, unannounced: true},
		"image edit":                    {edit: newImage},
		"repository to organization": {edit: func(h *scopeHarness) {
			h.pool.Scope, h.pool.TargetUrls = h.change.to, []string{h.change.toTarget}
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newScopeHarness(t, scopeChanges["repository to organization"], true)
			now := time.Now()
			h.ctrl.SetClockForTest(func() time.Time { return now })
			old := h.running()
			h.failStopOnce(old[0])

			service := h.service
			if tc.unannounced {
				service = server.NewPoolService(h.database, nil, nil)
			}
			tc.edit(h)
			ctx := context.Background()
			if _, err := service.UpdatePool(ctx, connect.NewRequest(&supervisorv1.UpdatePoolRequest{Pool: h.pool})); err != nil {
				t.Fatalf("UpdatePool: %v", err)
			}
			h.ctrl.WaitForBackgroundForTest()

			for range 8 {
				if err := h.ctrl.Reconcile(ctx); err != nil {
					t.Fatalf("Reconcile: %v", err)
				}
				now = now.Add(3 * time.Minute)
			}
			if !slices.Contains(h.stopped(), old[0]) {
				t.Errorf("runner without a registration was kept, stopped = %v", h.stopped())
			}
		})
	}
}

// Finding no registration deletes none: a runner that had only just started
// registers later, so it is asked about again and kept while it has a job.
func TestOutdatedRunner_RegisteredAfterAFailedStop(t *testing.T) {
	h := newScopeHarness(t, scopeChanges["repository to organization"], true)
	now := time.Now()
	h.ctrl.SetClockForTest(func() time.Time { return now })
	old := h.running()
	h.forge.forget(old[0])
	h.failStopOnce(old[0])

	ctx := context.Background()
	h.pool.RunnerImage = "ghcr.io/noosxe/runnero:next"
	if _, err := h.service.UpdatePool(ctx, connect.NewRequest(&supervisorv1.UpdatePoolRequest{Pool: h.pool})); err != nil {
		t.Fatalf("UpdatePool: %v", err)
	}
	h.ctrl.WaitForBackgroundForTest()

	h.forge.register(h.change.from, h.change.fromTarget, old[0])
	h.forge.takeJob(old[0])
	for range 3 {
		now = now.Add(3 * time.Minute)
		if err := h.ctrl.Reconcile(ctx); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
	}
	if slices.Contains(h.stopped(), old[0]) {
		t.Error("runner that registered after the first look was stopped with a job")
	}
}

// At its deadline a carried-over runner with no registration is stopped where
// its target URL leaves no doubt, and kept where the place is a guess. A stop
// that fails after a deletion is tried again.
func TestUnrecordedScope_Deadline(t *testing.T) {
	carriedOver := func(scope, target string) func(*restartHarness) {
		return func(h *restartHarness) {
			h.pool.Scope = scope
			h.repo.pools = []db.RunnerPool{h.pool}
			h.repo.targets = map[int64][]string{h.pool.ID: {target}}
			for id, r := range h.live {
				r.Scope, r.TargetURL = "", target
				h.live[id] = r
			}
		}
	}
	places := map[string]struct {
		scope, target string
		certain       bool
	}{
		"repository":   {"repo", restartTarget, true},
		"organization": {"org", "https://github.com/owner", true},
		"global pool":  {"global", "https://github.com/owner", false},
	}
	for name, place := range places {
		for _, limited := range []bool{true, false} {
			pool := map[bool]string{true: "limit", false: "no limit"}[limited]
			t.Run(name+"/"+pool+"/not registered", func(t *testing.T) {
				f := newDeadlineFixture(t, limited, probe{}, provider.ErrRunnerNotRegistered, carriedOver(place.scope, place.target))
				f.check(t)
				if got := slices.Contains(f.h.terminatedIDs(), adoptedBusy); got != place.certain {
					t.Errorf("stopped = %v, want %v", got, place.certain)
				}
			})
			t.Run(name+"/"+pool+"/deleted, then a failed stop", func(t *testing.T) {
				var failed atomic.Bool
				failOnce := func(h *restartHarness) {
					stop := h.engine.TerminateRunnerFn
					h.engine.TerminateRunnerFn = func(ctx context.Context, id string) error {
						if id == adoptedBusy && failed.CompareAndSwap(false, true) {
							return errors.New("engine unavailable")
						}
						return stop(ctx, id)
					}
				}
				f := newDeadlineFixture(t, limited, probe{}, nil, carriedOver(place.scope, place.target), failOnce)
				f.check(t)
				// Deleted, so from now on the provider knows no such runner.
				f.h.prov.deregErr = provider.ErrRunnerNotRegistered
				if err := f.ctrl.Reconcile(context.Background()); err != nil {
					t.Fatalf("Reconcile: %v", err)
				}
				if !slices.Contains(f.h.terminatedIDs(), adoptedBusy) {
					t.Error("the failed stop was not tried again")
				}
			})
		}
	}
}
