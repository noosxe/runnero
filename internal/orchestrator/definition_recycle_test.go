package orchestrator_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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

	logs lockedBuffer
}

// lockedBuffer takes the log, which background work writes to as well.
type lockedBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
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
	f.controller.SetLoggerForTest(slog.New(slog.NewTextHandler(&f.logs, nil)))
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

// keptLines is the log of runners kept, at the default level.
func (f *replaceFixture) keptLines() []string {
	var out []string
	for line := range strings.SplitSeq(f.logs.String(), "\n") {
		if strings.Contains(line, "keeping a runner started with an older pool definition") {
			out = append(out, line)
		}
	}
	return out
}

func (f *replaceFixture) tracked(id string) orchestrator.RunnerStatus {
	f.t.Helper()
	for _, r := range f.reconciler.TrackedPoolRunners(replacePoolID) {
		if r.ID == id {
			return r
		}
	}
	f.t.Fatalf("runner %s is not tracked", id)
	return orchestrator.RunnerStatus{}
}

// TestKeptRunnerIsLoggedOncePerReason: the log names the runner, the pool and
// why, without what the provider answered.
func TestKeptRunnerIsLoggedOncePerReason(t *testing.T) {
	f := newReplaceFixture(t, 3)
	f.newImage()
	f.forge.status["repos/o/r"] = http.StatusForbidden
	f.reconcile()
	lines := f.keptLines()
	if len(lines) != 1 {
		t.Fatalf("lines = %q, want one", lines)
	}
	for _, want := range []string{"level=INFO", "name=runnero-p-old", "pool=p", `reason="asking the provider failed"`} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("line %q lacks %s", lines[0], want)
		}
	}

	delete(f.forge.status, "repos/o/r")
	f.forge.setBusy("runnero-p-old")
	f.reconcile()
	lines = f.keptLines()
	if len(lines) != 2 || !strings.Contains(lines[1], `reason="it is running a job"`) {
		t.Fatalf("lines = %q, want a second one for the new reason", lines)
	}
}

// TestOutdatedRunnerIsMarkedWithoutAProvider: at boot and on each cycle, also
// when the pool's provider cannot be used.
func TestOutdatedRunnerIsMarkedWithoutAProvider(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) {
			f := newReplaceFixture(t, 3)
			f.newImage()
			delete(f.providers, 1)
			if restart {
				f.start()
			} else {
				f.reconcile()
			}
			if !f.tracked("old").Outdated {
				t.Errorf("the runner is not marked outdated")
			}
			if lines := f.keptLines(); len(lines) != 1 || !strings.Contains(lines[0], "auth profile cannot be used") {
				t.Errorf("lines = %q, want one naming the auth profile", lines)
			}
		})
	}
}

// TestReplenishDoesNotCountAnOutdatedRunner: when another runner takes a job
// before a cycle has seen the change, a new standby is started.
func TestReplenishDoesNotCountAnOutdatedRunner(t *testing.T) {
	f := newReplaceFixture(t, 3)
	other := f.live[0]
	other.ID, other.Name = "other", "runnero-p-other"
	f.live = append(f.live, other)
	f.forge.register("repos/o/r", other.Name)
	// Busy, so that the boot does not drain it as a second standby.
	f.forge.setBusy(other.Name)
	f.start()
	if !f.running("old") || !f.running("other") || f.spawnCount() != 0 {
		t.Fatalf("after boot: spawned %d, runners %v", f.spawnCount(), f.live)
	}
	f.newImage()

	if err := f.controller.HandleWorkflowJob(context.Background(), "github", &webhook.WorkflowJobEvent{
		Action:      "in_progress",
		Repository:  webhook.RepositoryPayload{FullName: "o/r", HTMLURL: "https://github.com/o/r"},
		WorkflowJob: webhook.WorkflowJobPayload{ID: 1, RunnerName: other.Name, Labels: []string{"self-hosted"}},
	}); err != nil {
		t.Fatalf("HandleWorkflowJob: %v", err)
	}
	f.controller.WaitForBackgroundForTest()
	if f.spawnCount() != 1 {
		t.Errorf("spawned %d runners, want a standby", f.spawnCount())
	}
}

// TestAuditKeepsWhatIsKnownOfAnOutdatedRunner: the container does not say it.
func TestAuditKeepsWhatIsKnownOfAnOutdatedRunner(t *testing.T) {
	f := newReplaceFixture(t, 3)
	f.newImage()
	f.forge.status["repos/o/r"] = http.StatusForbidden
	f.reconcile()
	before := f.tracked("old")
	if !before.Outdated || before.ReplaceTriedAt.IsZero() || before.KeptReason == "" {
		t.Fatalf("before the audit: %+v", before)
	}
	if _, err := f.reconciler.Audit(context.Background()); err != nil {
		t.Fatalf("Audit: %v", err)
	}
	after := f.tracked("old")
	if after.Outdated != before.Outdated || !after.ReplaceTriedAt.Equal(before.ReplaceTriedAt) || after.KeptReason != before.KeptReason {
		t.Errorf("after the audit: %+v", after)
	}
}

// countingIdle counts how often it is asked to remove an idle runner, and never
// shows one to be idle.
type countingIdle struct {
	*github.Client
	asked int
}

func (c *countingIdle) DeregisterIdleRunner(context.Context, provider.RegistrationScope, string, string) error {
	c.asked++
	return errors.New("not now")
}

// TestReplacingIsRetriedAfterAMinute, not on every cycle.
func TestReplacingIsRetriedAfterAMinute(t *testing.T) {
	f := newReplaceFixture(t, 3)
	counting := &countingIdle{Client: f.providers[1].(*github.Client)}
	f.providers[1] = counting
	f.newImage()
	for _, step := range []struct {
		after time.Duration
		asked int
	}{{0, 1}, {59 * time.Second, 1}, {time.Second, 2}, {time.Second, 2}} {
		f.clock = f.clock.Add(step.after)
		if err := f.controller.Reconcile(context.Background()); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if counting.asked != step.asked {
			t.Fatalf("asked %d times, want %d", counting.asked, step.asked)
		}
	}
}
