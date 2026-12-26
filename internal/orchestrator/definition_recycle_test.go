package orchestrator_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/noosxe/runnero/internal/db"
	"github.com/noosxe/runnero/internal/orchestrator"
	"github.com/noosxe/runnero/internal/provider"
	"github.com/noosxe/runnero/internal/provider/github"
	"github.com/noosxe/runnero/internal/webhook"
)

// fakeRunners is the runner API of GitHub: registrations live where they were
// made, and a busy one cannot be deleted.
type fakeRunners struct {
	mu            sync.Mutex
	registrations map[int]fakeRegistration
	next          int
	// status answers every request about a path with that status, and hang
	// lets them time out.
	status map[string]int
	hang   map[string]bool
}

type fakeRegistration struct {
	path, name string
	busy       bool
}

func (f *fakeRunners) register(path, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	f.registrations[f.next] = fakeRegistration{path: path, name: name}
}

func (f *fakeRunners) setBusy(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, r := range f.registrations {
		if r.name == name {
			r.busy = true
			f.registrations[id] = r
		}
	}
}

func (f *fakeRunners) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/user" {
		_, _ = w.Write([]byte(`{"login":"test"}`))
		return
	}
	path, rest, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/actions/runners")
	if !ok {
		http.NotFound(w, r)
		return
	}
	f.mu.Lock()
	status, hang := f.status[path], f.hang[path]
	f.mu.Unlock()
	switch {
	// A new runner can still be registered while asking about the old one fails.
	case rest == "/registration-token":
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "fake-registration", "expires_at": time.Now().Add(time.Hour)})
		return
	case hang:
		<-r.Context().Done()
		return
	case status != 0:
		w.WriteHeader(status)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method == http.MethodDelete {
		id, _ := strconv.Atoi(strings.TrimPrefix(rest, "/"))
		switch registration, found := f.registrations[id]; {
		case !found || registration.path != path:
			w.WriteHeader(http.StatusNotFound)
		case registration.busy:
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"message":"Runner is currently running a job and cannot be deleted."}`))
		default:
			delete(f.registrations, id)
			w.WriteHeader(http.StatusNoContent)
		}
		return
	}
	runners := []map[string]any{}
	for id, registration := range f.registrations {
		if registration.path == path {
			runners = append(runners, map[string]any{"id": id, "name": registration.name, "busy": registration.busy, "status": "online"})
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"total_count": len(runners), "runners": runners})
}

const replacePoolID = 601

// replaceFixture is a pool with one standby started under its first
// definition, registered in repository o/r.
type replaceFixture struct {
	t          *testing.T
	forge      *fakeRunners
	providers  map[int64]provider.GitProvider
	repo       *mockPoolRepo
	engine     *orchestrator.MockContainerProvider
	reconciler *orchestrator.Reconciler
	controller *orchestrator.PoolController
	clock      time.Time

	mu      sync.Mutex
	live    []orchestrator.RunnerStatus
	spawned int
}

func newReplaceFixture(t *testing.T, maxConcurrency int64) *replaceFixture {
	t.Helper()
	forge := &fakeRunners{registrations: map[int]fakeRegistration{}, status: map[string]int{}, hang: map[string]bool{}}
	server := httptest.NewServer(forge)
	t.Cleanup(server.Close)
	client, err := github.NewPATProvider("fake-token", github.WithBaseURL(server.URL),
		github.WithHTTPClient(&http.Client{Timeout: 100 * time.Millisecond}))
	if err != nil {
		t.Fatalf("NewPATProvider: %v", err)
	}

	pool := db.RunnerPool{
		ID: replacePoolID, Name: "p", Provider: "github", Scope: "repo", AuthProfileID: 1,
		MinIdleRunners: 1, MaxConcurrency: maxConcurrency, Labels: "self-hosted,linux", RunnerImage: "example.com/runner:1",
	}
	targets := []string{"https://github.com/o/r"}
	f := &replaceFixture{
		t: t, forge: forge, clock: time.Now(),
		providers: map[int64]provider.GitProvider{1: client, 2: client},
		repo:      &mockPoolRepo{pools: []db.RunnerPool{pool}, targets: map[int64][]string{replacePoolID: targets}},
		live: []orchestrator.RunnerStatus{{
			PoolID: replacePoolID, PoolName: "p", ID: "old", Name: "runnero-p-old", State: "running",
			TargetURL: targets[0], Scope: "repo", Definition: pool.Definition(targets), SpawnedAt: time.Now(),
		}},
	}
	forge.register("repos/o/r", "runnero-p-old")

	f.engine = &orchestrator.MockContainerProvider{}
	f.engine.AuditRunnersFn = func(context.Context) ([]orchestrator.RunnerStatus, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		return slices.Clone(f.live), nil
	}
	f.engine.SpawnRunnerFn = func(_ context.Context, config orchestrator.RunnerConfig) (string, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.spawned++
		id := fmt.Sprintf("new-%d", f.spawned)
		f.live = append(f.live, orchestrator.RunnerStatus{
			PoolID: replacePoolID, PoolName: "p", ID: id, Name: config.Name, State: "running",
			TargetURL: config.RepoURL, Scope: config.Scope, Definition: config.Definition, SpawnedAt: time.Now(),
		})
		return id, nil
	}
	f.engine.TerminateRunnerFn = func(_ context.Context, id string) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.live = slices.DeleteFunc(f.live, func(r orchestrator.RunnerStatus) bool { return r.ID == id })
		return nil
	}
	f.start()
	return f
}

// start boots a supervisor over the runners that are there, as after a restart.
func (f *replaceFixture) start() {
	f.t.Helper()
	f.reconciler = orchestrator.NewReconciler(f.engine)
	f.controller = orchestrator.NewPoolController(orchestrator.ControllerOptions{
		DB:               f.repo,
		ContainerEngine:  f.engine,
		Reconciler:       f.reconciler,
		ProviderResolver: &mockGitProviderResolver{providers: f.providers},
	})
	f.controller.SetClockForTest(func() time.Time { return f.clock })
	f.controller.SetDeregisterBudgetForTest(50 * time.Millisecond)
	if err := f.controller.Boot(context.Background()); err != nil {
		f.t.Fatalf("Boot: %v", err)
	}
}

// reconcile runs cycles far enough apart that nothing is still held back, past
// the limit after which a UI edit stops a runner whatever the provider says.
func (f *replaceFixture) reconcile() {
	f.t.Helper()
	for range 3 {
		if err := f.controller.Reconcile(context.Background()); err != nil {
			f.t.Logf("Reconcile: %v", err)
		}
		f.clock = f.clock.Add(11 * time.Minute)
	}
}

func (f *replaceFixture) running(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.ContainsFunc(f.live, func(r orchestrator.RunnerStatus) bool { return r.ID == id })
}

func (f *replaceFixture) spawnCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.spawned
}

func (f *replaceFixture) newImage() { f.repo.pools[0].RunnerImage = "example.com/runner:2" }

func (f *replaceFixture) orgScope() {
	f.repo.pools[0].Scope = "org"
	f.repo.targets[replacePoolID] = []string{"https://github.com/o"}
}

func (f *replaceFixture) otherTargetAndProfile() {
	f.repo.pools[0].AuthProfileID = 2
	f.repo.targets[replacePoolID] = []string{"https://github.com/o/new"}
}

// cannotShowIdle is a provider like Gitea and Forgejo: it has no way to ask for
// a runner to be removed only if it is idle.
type cannotShowIdle struct{ *provider.MockProvider }

// TestOutdatedRunnerThatMayBeBusyIsKept: a change made while the supervisor was
// not told, as by an import, never stops a runner unless the provider shows it
// to be idle, however long that takes. A new standby starts beside it.
func TestOutdatedRunnerThatMayBeBusyIsKept(t *testing.T) {
	busy := func(f *replaceFixture) { f.forge.setBusy("runnero-p-old") }
	cases := map[string]struct {
		change func(*replaceFixture)
		// forge sets up what the provider answers, after the change.
		forge func(*replaceFixture)
	}{
		"busy, image changed":            {(*replaceFixture).newImage, busy},
		"busy, scope repo to org":        {(*replaceFixture).orgScope, busy},
		"busy, target and profile moved": {(*replaceFixture).otherTargetAndProfile, busy},
		"old repository answers 404": {(*replaceFixture).otherTargetAndProfile, func(f *replaceFixture) {
			busy(f)
			f.forge.status["repos/o/r"] = http.StatusNotFound
		}},
		"403": {(*replaceFixture).newImage, func(f *replaceFixture) {
			busy(f)
			f.forge.status["repos/o/r"] = http.StatusForbidden
		}},
		"timeout": {(*replaceFixture).newImage, func(f *replaceFixture) { f.forge.hang["repos/o/r"] = true }},
		"not registered": {(*replaceFixture).newImage, func(f *replaceFixture) {
			f.forge.registrations = map[int]fakeRegistration{}
		}},
		"provider cannot show it": {(*replaceFixture).newImage, func(f *replaceFixture) {
			f.providers[1] = cannotShowIdle{&provider.MockProvider{}}
		}},
	}
	for name, tc := range cases {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, restart=%v", name, restart), func(t *testing.T) {
				f := newReplaceFixture(t, 3)
				tc.change(f)
				tc.forge(f)
				if restart {
					f.start()
				}
				f.reconcile()
				if !f.running("old") {
					t.Fatalf("the runner was stopped")
				}
				if f.spawnCount() == 0 {
					t.Errorf("no standby of the new definition was started")
				}
			})
		}
	}
}

// TestOutdatedRunnerShownIdleIsReplaced: deleting the registration proves the
// runner idle, also where it was registered before the scope changed.
func TestOutdatedRunnerShownIdleIsReplaced(t *testing.T) {
	cases := map[string]func(*replaceFixture){
		"image changed":             (*replaceFixture).newImage,
		"scope repo to org":         (*replaceFixture).orgScope,
		"target and profile moved":  (*replaceFixture).otherTargetAndProfile,
		"docker access was granted": func(f *replaceFixture) { f.repo.pools[0].AllowDocker = true },
	}
	for name, change := range cases {
		for _, restart := range []bool{false, true} {
			// Without room for a second runner, the old one has to go first.
			t.Run(fmt.Sprintf("%s, restart=%v", name, restart), func(t *testing.T) {
				f := newReplaceFixture(t, 1)
				change(f)
				if restart {
					f.start()
				}
				f.reconcile()
				if f.running("old") || f.spawnCount() != 1 {
					t.Fatalf("old runner running = %v, spawned %d", f.running("old"), f.spawnCount())
				}
			})
		}
	}
}

// TestOutdatedRunnerStaysWithinMaxConcurrency: the kept runner holds its slot.
func TestOutdatedRunnerStaysWithinMaxConcurrency(t *testing.T) {
	f := newReplaceFixture(t, 1)
	f.newImage()
	f.forge.setBusy("runnero-p-old")
	f.start()
	f.reconcile()
	if !f.running("old") || f.spawnCount() != 0 {
		t.Fatalf("old runner running = %v, spawned %d", f.running("old"), f.spawnCount())
	}
}

// TestOutdatedRunnerCoversNoQueuedJob: a job queued before the next reconcile
// has seen the change gets a runner of the new definition.
func TestOutdatedRunnerCoversNoQueuedJob(t *testing.T) {
	queued := func(f *replaceFixture, id int64) {
		t.Helper()
		if err := f.controller.HandleWorkflowJob(context.Background(), "github", &webhook.WorkflowJobEvent{
			Action:      "queued",
			Repository:  webhook.RepositoryPayload{FullName: "o/r", HTMLURL: "https://github.com/o/r"},
			WorkflowJob: webhook.WorkflowJobPayload{ID: id, Labels: []string{"self-hosted"}},
		}); err != nil {
			t.Fatalf("HandleWorkflowJob: %v", err)
		}
	}

	f := newReplaceFixture(t, 3)
	queued(f, 1)
	if f.spawnCount() != 0 {
		t.Fatalf("the warm runner did not cover the job")
	}
	f = newReplaceFixture(t, 3)
	f.newImage()
	queued(f, 1)
	if f.spawnCount() != 1 {
		t.Errorf("spawned %d runners, want one for the job", f.spawnCount())
	}
}

// TestRevertedDefinitionMakesTheRunnerAStandbyAgain.
func TestRevertedDefinitionMakesTheRunnerAStandbyAgain(t *testing.T) {
	f := newReplaceFixture(t, 1)
	f.newImage()
	f.forge.status["repos/o/r"] = http.StatusForbidden
	f.reconcile()
	f.repo.pools[0].RunnerImage = "example.com/runner:1"
	delete(f.forge.status, "repos/o/r")
	f.reconcile()
	if !f.running("old") || f.spawnCount() != 0 {
		t.Fatalf("old runner running = %v, spawned %d", f.running("old"), f.spawnCount())
	}
}
