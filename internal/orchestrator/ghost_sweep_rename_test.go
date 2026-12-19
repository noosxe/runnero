package orchestrator_test

import (
	"context"
	"errors"
	"sort"
	"testing"

	"github.com/noosxe/runnero/internal/db"
	"github.com/noosxe/runnero/internal/provider"
)

// historyPoolRepo adds the pool-name history capability (RUN-333) to the
// shared mock repository.
type historyPoolRepo struct {
	*mockPoolRepo
	history []db.ListPoolNameHistoryRow
	err     error
}

func (r *historyPoolRepo) ListPoolNameHistory(ctx context.Context) ([]db.ListPoolNameHistoryRow, error) {
	return r.history, r.err
}

// renameHarness boots a harness over the given pools (all scale-to-zero, all
// on the same mock forge listing) with the given rename history.
func renameHarness(t *testing.T, pools []db.RunnerPool, history []db.ListPoolNameHistoryRow) *busySyncHarness {
	t.Helper()
	targets := map[int64][]string{}
	for _, p := range pools {
		targets[p.ID] = []string{busySyncTargetURL}
	}
	repo := &historyPoolRepo{
		mockPoolRepo: &mockPoolRepo{pools: pools, targets: targets},
		history:      history,
	}
	h := newBusySyncHarnessWithDB(t, pools[0], repo)
	if err := h.ctrl.Boot(context.Background()); err != nil {
		t.Fatalf("boot failed: %v", err)
	}
	return h
}

func offlineRunners(names ...string) []provider.RemoteRunnerStatus {
	out := make([]provider.RemoteRunnerStatus, 0, len(names))
	for _, n := range names {
		out = append(out, provider.RemoteRunnerStatus{Name: n})
	}
	return out
}

func sweptNames(h *busySyncHarness) []string {
	// The mock listing is static, so a swept name is listed (and swept) again
	// after its counter resets; compare the distinct set.
	set := map[string]struct{}{}
	for _, n := range h.mockProv.deregistered {
		set[n] = struct{}{}
	}
	got := make([]string, 0, len(set))
	for n := range set {
		got = append(got, n)
	}
	sort.Strings(got)
	return got
}

func assertSwept(t *testing.T, h *busySyncHarness, want ...string) {
	t.Helper()
	sort.Strings(want)
	got := sweptNames(h)
	if len(got) != len(want) {
		t.Fatalf("swept = %v, want %v", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("swept = %v, want %v", got, want)
		}
	}
}

// TestGhostSweep_SweepsRunnersRegisteredUnderPreRenamePoolName is the RUN-333
// regression: a pool renamed old-name -> new-name keeps its id, but the
// registrations of runners spawned before the rename carry the old slug.
func TestGhostSweep_SweepsRunnersRegisteredUnderPreRenamePoolName(t *testing.T) {
	pool := busySyncPool("new-name", 0, 5)
	h := renameHarness(t, []db.RunnerPool{pool}, []db.ListPoolNameHistoryRow{
		{PoolID: pool.ID, PoolName: "Old Name"},
	})

	oldGhost := ghostName("old-name", "a1b2c3")
	newGhost := ghostName("new-name", "d4e5f6")
	h.mockProv.remoteRunners = offlineRunners(oldGhost, newGhost)

	sweepCycles(h, 2)
	assertSwept(t, h)
	sweepCycles(h, 1)
	assertSwept(t, h, oldGhost, newGhost)
}

// TestGhostSweep_RenameNeverWidensTheSweep covers every runner the sweep must
// still leave alone on a pool that has rename history.
func TestGhostSweep_RenameNeverWidensTheSweep(t *testing.T) {
	pool := busySyncPool("new-name", 0, 5)
	h := renameHarness(t, []db.RunnerPool{pool}, []db.ListPoolNameHistoryRow{
		{PoolID: pool.ID, PoolName: "old-name"},
	})

	tracked := ghostName("old-name", "7a7a7a")
	h.injectRunner(pool, tracked, true) // busy locally: only the tracked exemption protects it

	remote := offlineRunners(
		tracked,                               // tracked locally -> exempt
		ghostName("someone-else", "aaaaaa"),   // another pool / instance's slug
		ghostName("old-name-extra", "bbbbbb"), // a longer slug sharing the prefix
		ghostName("new-name-extra", "cccccc"), // same, for the current slug
		"old-name-dddddd",                     // not runnero-prefixed
		"manual-runner",                       // non-runnero
		"runnero-old-name",                    // no suffix
		"runnero-old-name-",                   // empty suffix
	)
	remote = append(remote,
		provider.RemoteRunnerStatus{Name: ghostName("old-name", "0nline"), Online: true},
		provider.RemoteRunnerStatus{Name: ghostName("old-name", "bu5y01"), Busy: true},
	)
	h.mockProv.remoteRunners = remote

	sweepCycles(h, 6)
	assertSwept(t, h)
}

// TestGhostSweep_NoHistoryKeepsCurrentNameBehaviour: runners of pools renamed
// before the history existed (or without it) are swept by the current name
// only, exactly as before RUN-333.
func TestGhostSweep_NoHistoryKeepsCurrentNameBehaviour(t *testing.T) {
	pool := busySyncPool("new-name", 0, 5)
	h := renameHarness(t, []db.RunnerPool{pool}, nil)

	cur := ghostName("new-name", "d4e5f6")
	h.mockProv.remoteRunners = offlineRunners(cur, ghostName("old-name", "a1b2c3"))

	sweepCycles(h, 3)
	assertSwept(t, h, cur)
}

// TestGhostSweep_HistoryErrorFallsBackToCurrentName: a failing history lookup
// must never widen the match.
func TestGhostSweep_HistoryErrorFallsBackToCurrentName(t *testing.T) {
	pool := busySyncPool("new-name", 0, 5)
	repo := &historyPoolRepo{
		mockPoolRepo: &mockPoolRepo{pools: []db.RunnerPool{pool}, targets: map[int64][]string{pool.ID: {busySyncTargetURL}}},
		err:          errors.New("history unavailable"),
	}
	h := newBusySyncHarnessWithDB(t, pool, repo)
	if err := h.ctrl.Boot(context.Background()); err != nil {
		t.Fatalf("boot failed: %v", err)
	}
	cur := ghostName("new-name", "d4e5f6")
	h.mockProv.remoteRunners = offlineRunners(cur, ghostName("old-name", "a1b2c3"))

	sweepCycles(h, 3)
	assertSwept(t, h, cur)
}

// TestGhostSweep_SharedSlugSweepsOnlyUntrackedRunners: pool A was "x-name"
// and is now "a-new"; pool B was "b-old" and is now "x-name". Runner names
// carry no pool id, so runnero-x-name-* may belong to either pool. Untracked
// ghosts under the shared slug are still swept (as B's current slug was
// before RUN-333); a runner that any pool tracks is never touched.
func TestGhostSweep_SharedSlugSweepsOnlyUntrackedRunners(t *testing.T) {
	a := busySyncPool("a-new", 0, 5)
	b := busySyncPool("x-name", 0, 5)
	b.ID = 2
	h := renameHarness(t, []db.RunnerPool{a, b}, []db.ListPoolNameHistoryRow{
		{PoolID: a.ID, PoolName: "x-name"},
		{PoolID: b.ID, PoolName: "b-old"},
	})

	sharedGhost := ghostName("x-name", "111111")
	aGhost := ghostName("a-new", "222222")
	bGhost := ghostName("b-old", "333333")
	trackedByB := ghostName("x-name", "444444")
	h.injectRunner(b, trackedByB, true) // busy locally: only tracking protects it
	h.mockProv.remoteRunners = offlineRunners(sharedGhost, aGhost, bGhost, trackedByB)

	sweepCycles(h, 6)
	assertSwept(t, h, sharedGhost, aGhost, bGhost)
}

// TestGhostSweep_NewPoolReusingOldNameSweepsItsOwnGhosts: pool "ci" was
// renamed "ci2" and a new pool "ci" was created. The new pool keeps sweeping
// untracked runnero-ci-* ghosts, but not a runner the renamed pool tracks.
func TestGhostSweep_NewPoolReusingOldNameSweepsItsOwnGhosts(t *testing.T) {
	renamed := busySyncPool("ci2", 0, 5)
	reused := busySyncPool("ci", 0, 5)
	reused.ID = 2
	h := renameHarness(t, []db.RunnerPool{renamed, reused}, []db.ListPoolNameHistoryRow{
		{PoolID: renamed.ID, PoolName: "ci"},
	})

	ghost := ghostName("ci", "555555")
	trackedByRenamed := ghostName("ci", "666666")
	h.injectRunner(renamed, trackedByRenamed, true)
	h.mockProv.remoteRunners = offlineRunners(ghost, trackedByRenamed)

	sweepCycles(h, 6)
	assertSwept(t, h, ghost)
}

// TestGhostSweep_CollidingCurrentSlugsWithoutHistory is the RUN-334
// regression: pools "Foo" and "foo!" both slugify to "foo". With no history
// rows at all, pool A must still never deregister a runner pool B tracks
// (offline at the forge), while untracked ghosts under the slug are swept.
func TestGhostSweep_CollidingCurrentSlugsWithoutHistory(t *testing.T) {
	a := busySyncPool("Foo", 0, 5)
	b := busySyncPool("foo!", 0, 5)
	b.ID = 2
	h := renameHarness(t, []db.RunnerPool{a, b}, nil)

	ghost := ghostName("foo", "111111")
	trackedByB := ghostName("foo", "222222")
	h.injectRunner(b, trackedByB, true)
	h.mockProv.remoteRunners = offlineRunners(ghost, trackedByB)

	sweepCycles(h, 6)
	assertSwept(t, h, ghost)
}
