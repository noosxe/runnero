package db

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// newJobLifecycleDB opens a migrated temporary database with one pool.
func newJobLifecycleDB(t *testing.T) (*DB, int64, func()) {
	t.Helper()
	dir := t.TempDir()
	database, err := Open(Options{Path: filepath.Join(dir, "lifecycle_test.db")})
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	cleanup := func() { _ = database.Close() }

	ctx := context.Background()
	profile, err := database.CreateAuthProfile(ctx, CreateAuthProfileParams{
		Name:                "github-lifecycle",
		AuthMethod:          "github_app",
		AppID:               sql.NullInt64{Int64: 12345, Valid: true},
		PrivateKeyEncrypted: sql.NullString{String: "enc_priv_key", Valid: true},
		TokenEncrypted:      sql.NullString{String: "enc_token", Valid: true},
	})
	if err != nil {
		t.Fatalf("CreateAuthProfile failed: %v", err)
	}
	pool, err := database.CreateRunnerPool(ctx, CreateRunnerPoolParams{
		Name:          "lifecycle-pool",
		Provider:      "github",
		Scope:         "repo",
		AuthProfileID: profile.ID,
		Labels:        `["self-hosted","linux"]`,
		RunnerImage:   "ghcr.io/noosxe/runnero:latest",
	})
	if err != nil {
		t.Fatalf("CreateRunnerPool failed: %v", err)
	}
	return database, pool.ID, cleanup
}

// TestOpenCloseTransitionJobLifecycle verifies the docs/21 §5.2 lifecycle:
// open on idle→busy (idempotent — one open row per runner slot), close on
// busy→idle with a terminal status.
func TestOpenCloseTransitionJobLifecycle(t *testing.T) {
	database, poolID, cleanup := newJobLifecycleDB(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Now().UTC()

	if err := database.OpenTransitionJob(ctx, poolID, "runnero-a-1", now); err != nil {
		t.Fatalf("OpenTransitionJob failed: %v", err)
	}
	openID, err := database.GetOpenJobRow(ctx, GetOpenJobRowParams{PoolID: poolID, RunnerName: "runnero-a-1"})
	if err != nil {
		t.Fatalf("expected an open row after OpenTransitionJob: %v", err)
	}

	// Idempotent reopen: the one-open-row invariant (docs/21 §5.5/§5.7).
	if err := database.OpenTransitionJob(ctx, poolID, "runnero-a-1", now.Add(time.Second)); err != nil {
		t.Fatalf("idempotent OpenTransitionJob failed: %v", err)
	}
	sameID, err := database.GetOpenJobRow(ctx, GetOpenJobRowParams{PoolID: poolID, RunnerName: "runnero-a-1"})
	if err != nil || sameID != openID {
		t.Fatalf("reopen must keep the same open row: id=%d want=%d (err=%v)", sameID, openID, err)
	}

	completed := now.Add(5 * time.Minute)
	if err := database.CloseTransitionJob(ctx, poolID, "runnero-a-1", "completed", 0, "", completed); err != nil {
		t.Fatalf("CloseTransitionJob failed: %v", err)
	}

	if _, err := database.GetOpenJobRow(ctx, GetOpenJobRowParams{PoolID: poolID, RunnerName: "runnero-a-1"}); err == nil {
		t.Fatal("row must no longer be open after CloseTransitionJob")
	}
	row, err := database.GetJobHistoryById(ctx, openID)
	if err != nil {
		t.Fatalf("GetJobHistoryById failed: %v", err)
	}
	if row.Status != "completed" || row.Source != "transition" {
		t.Fatalf("unexpected closed row: status=%q source=%q", row.Status, row.Source)
	}
	if !row.CompletedAt.Valid || !row.StartedAt.Valid {
		t.Fatalf("expected started/completed timestamps, got %+v", row)
	}

	// A new job on the same runner opens a fresh row.
	if err := database.OpenTransitionJob(ctx, poolID, "runnero-a-1", completed.Add(time.Minute)); err != nil {
		t.Fatalf("reopen after close failed: %v", err)
	}
	if _, err := database.GetOpenJobRow(ctx, GetOpenJobRowParams{PoolID: poolID, RunnerName: "runnero-a-1"}); err != nil {
		t.Fatalf("expected a fresh open row: %v", err)
	}
}

// TestRecordJobTimeoutClosesOpenRow verifies the timeout path merges with the
// lifecycle row instead of duplicating it (docs/21 §5.2).
func TestRecordJobTimeoutClosesOpenRow(t *testing.T) {
	database, poolID, cleanup := newJobLifecycleDB(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Now().UTC()

	if err := database.OpenTransitionJob(ctx, poolID, "runnero-b-1", now); err != nil {
		t.Fatalf("OpenTransitionJob failed: %v", err)
	}
	openID, _ := database.GetOpenJobRow(ctx, GetOpenJobRowParams{PoolID: poolID, RunnerName: "runnero-b-1"})

	if err := database.RecordJobTimeout(ctx, poolID, "runnero-b-1", "/logs/hung.log", now, now.Add(time.Hour)); err != nil {
		t.Fatalf("RecordJobTimeout failed: %v", err)
	}

	count, err := database.CountJobHistory(ctx)
	if err != nil || count != 1 {
		t.Fatalf("timeout must close the open row in place, count=%d (err=%v)", count, err)
	}
	row, err := database.GetJobHistoryById(ctx, openID)
	if err != nil {
		t.Fatalf("GetJobHistoryById failed: %v", err)
	}
	if row.Status != "timeout" {
		t.Fatalf("row status = %q, want timeout", row.Status)
	}
	if !row.LogRetentionPath.Valid || row.LogRetentionPath.String != "/logs/hung.log" {
		t.Fatalf("log path not retained: %+v", row.LogRetentionPath)
	}
}

// TestRecordJobTimeoutNoRowWithoutOpen verifies the docs/21 §5.2 guard: a
// lifetime kill of a runner with no open job row (an idle standby, never
// mid-job) records nothing - kill-switch churn must not fabricate job rows.
func TestRecordJobTimeoutNoRowWithoutOpen(t *testing.T) {
	database, poolID, cleanup := newJobLifecycleDB(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Now().UTC()

	if err := database.RecordJobTimeout(ctx, poolID, "runnero-c-1", "", now, now.Add(time.Hour)); err != nil {
		t.Fatalf("RecordJobTimeout failed: %v", err)
	}
	rows, err := database.ListJobHistory(ctx, ListJobHistoryParams{Limit: 10})
	if err != nil {
		t.Fatalf("ListJobHistory failed: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("no row must be recorded without an open job, got %d: %+v", len(rows), rows)
	}
}

// TestCloseInterruptedOpenJobs verifies boot recovery force-closes all open
// rows as 'interrupted' (docs/21 §5.4).
func TestCloseInterruptedOpenJobs(t *testing.T) {
	database, poolID, cleanup := newJobLifecycleDB(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Now().UTC()

	for _, name := range []string{"runnero-d-1", "runnero-d-2", "runnero-d-3"} {
		if err := database.OpenTransitionJob(ctx, poolID, name, now); err != nil {
			t.Fatalf("OpenTransitionJob(%s) failed: %v", name, err)
		}
	}

	closed, err := database.CloseInterruptedOpenJobs(ctx, now, nil)
	if err != nil || closed != 3 {
		t.Fatalf("CloseInterruptedOpenJobs = %d (err=%v), want 3", closed, err)
	}
	rows, err := database.ListJobHistory(ctx, ListJobHistoryParams{Limit: 10})
	if err != nil {
		t.Fatalf("ListJobHistory failed: %v", err)
	}
	for _, r := range rows {
		if r.Status != "interrupted" || !r.CompletedAt.Valid {
			t.Fatalf("row not interrupted: %+v", r)
		}
	}
}

// TestCloseInterruptedOpenJobsKeepsAdopted verifies boot recovery leaves the
// rows of runners that survived the restart open (docs/03 §7 detach,
// docs/21 §5.4): only rows of runners gone from the engine are interrupted.
func TestCloseInterruptedOpenJobsKeepsAdopted(t *testing.T) {
	database, poolID, cleanup := newJobLifecycleDB(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Now().UTC()

	for _, name := range []string{"runnero-k-alive", "runnero-k-gone"} {
		if err := database.OpenTransitionJob(ctx, poolID, name, now); err != nil {
			t.Fatalf("OpenTransitionJob(%s) failed: %v", name, err)
		}
	}

	keep := []JobRunnerKey{
		{PoolID: poolID, RunnerName: "runnero-k-alive"},
		// Same name in another pool must not shield this pool's row.
		{PoolID: poolID + 1, RunnerName: "runnero-k-gone"},
	}
	closed, err := database.CloseInterruptedOpenJobs(ctx, now, keep)
	if err != nil || closed != 1 {
		t.Fatalf("CloseInterruptedOpenJobs = %d (err=%v), want 1", closed, err)
	}
	if _, err := database.GetOpenJobRow(ctx, GetOpenJobRowParams{PoolID: poolID, RunnerName: "runnero-k-alive"}); err != nil {
		t.Fatalf("adopted runner's row must stay open: %v", err)
	}
	if _, err := database.GetOpenJobRow(ctx, GetOpenJobRowParams{PoolID: poolID, RunnerName: "runnero-k-gone"}); err == nil {
		t.Fatal("vanished runner's row must be closed as interrupted")
	}
}

// TestCloseStaleOpenJobs verifies the belt-and-braces sweep is pool-scoped and
// cutoff-scoped (docs/21 §5.4).
func TestCloseStaleOpenJobs(t *testing.T) {
	database, poolID, cleanup := newJobLifecycleDB(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Now().UTC()

	poolProfile, err := database.CreateAuthProfile(ctx, CreateAuthProfileParams{
		Name:                "github-lifecycle-b",
		AuthMethod:          "github_app",
		AppID:               sql.NullInt64{Int64: 12345, Valid: true},
		PrivateKeyEncrypted: sql.NullString{String: "enc_priv_key", Valid: true},
		TokenEncrypted:      sql.NullString{String: "enc_token", Valid: true},
	})
	if err != nil {
		t.Fatalf("CreateAuthProfile(b) failed: %v", err)
	}
	poolB, err := database.CreateRunnerPool(ctx, CreateRunnerPoolParams{
		Name:          "lifecycle-pool-b",
		Provider:      "github",
		Scope:         "repo",
		AuthProfileID: poolProfile.ID,
		Labels:        `["self-hosted","linux"]`,
		RunnerImage:   "ghcr.io/noosxe/runnero:latest",
	})
	if err != nil {
		t.Fatalf("CreateRunnerPool(b) failed: %v", err)
	}

	if err := database.OpenTransitionJob(ctx, poolID, "runnero-stale", now.Add(-3*time.Hour)); err != nil {
		t.Fatalf("open stale failed: %v", err)
	}
	if err := database.OpenTransitionJob(ctx, poolID, "runnero-fresh", now); err != nil {
		t.Fatalf("open fresh failed: %v", err)
	}
	if err := database.OpenTransitionJob(ctx, poolB.ID, "runnero-other-pool", now.Add(-3*time.Hour)); err != nil {
		t.Fatalf("open other-pool failed: %v", err)
	}

	if err := database.OpenTransitionJob(ctx, poolID, "runnero-tracked", now.Add(-3*time.Hour)); err != nil {
		t.Fatalf("open tracked failed: %v", err)
	}

	closed, err := database.CloseStaleOpenJobs(ctx, poolID, now.Add(-2*time.Hour), now, []string{"runnero-tracked"})
	if err != nil || closed != 1 {
		t.Fatalf("CloseStaleOpenJobs = %d (err=%v), want 1", closed, err)
	}

	stale, err := database.GetJobHistoryById(ctx, 1)
	if err == nil && stale.Status != "interrupted" {
		t.Fatalf("stale row status = %q, want interrupted", stale.Status)
	}
	fresh, err := database.GetOpenJobRow(ctx, GetOpenJobRowParams{PoolID: poolID, RunnerName: "runnero-fresh"})
	if err != nil {
		t.Fatalf("fresh row must stay open: %v", err)
	}
	_ = fresh
	if _, err := database.GetOpenJobRow(ctx, GetOpenJobRowParams{PoolID: poolB.ID, RunnerName: "runnero-other-pool"}); err != nil {
		t.Fatalf("other-pool row must stay open: %v", err)
	}
}

// TestJobStatsLifecycleSemantics verifies the docs/21 §5.6 query semantics:
// total counts all rows; the success-rate denominator only counts known
// outcomes; queue timing only counts rows with a queue-entry timestamp.
func TestJobStatsLifecycleSemantics(t *testing.T) {
	database, poolID, cleanup := newJobLifecycleDB(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Now().UTC()

	seed := func(status string, queued, started, completed bool) {
		q := sql.NullTime{Time: now.Add(-30 * time.Minute), Valid: queued}
		s := sql.NullTime{Time: now.Add(-20 * time.Minute), Valid: started}
		c := sql.NullTime{Time: now.Add(-10 * time.Minute), Valid: completed}
		if _, err := database.CreateJobHistory(ctx, CreateJobHistoryParams{
			PoolID:      poolID,
			RunnerName:  "runnero-stats",
			Status:      status,
			QueuedAt:    q,
			StartedAt:   s,
			CompletedAt: c,
			Source:      "webhook",
		}); err != nil {
			t.Fatalf("seed %s failed: %v", status, err)
		}
	}

	seed("success", true, true, true)      // known outcome, queued, timed
	seed("completed", false, true, true)   // unknown outcome (transition-closed)
	seed("interrupted", false, true, true) // crash recovery
	seed("running", false, true, false)    // open row

	stats, err := database.GetJobStatsSince(ctx, now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("GetJobStatsSince failed: %v", err)
	}
	if stats.TotalJobs != 4 {
		t.Errorf("total = %d, want 4", stats.TotalJobs)
	}
	if got := toTestInt(stats.KnownOutcomeJobs); got != 1 {
		t.Errorf("known_outcome_jobs = %v, want 1", stats.KnownOutcomeJobs)
	}
	if got := toTestInt(stats.QueueTimedJobs); got != 1 {
		t.Errorf("queue_timed_jobs = %v, want 1", stats.QueueTimedJobs)
	}
	if got := toTestInt(stats.SuccessfulJobs); got != 1 {
		t.Errorf("successful = %v, want 1", stats.SuccessfulJobs)
	}
	if got := toTestInt(stats.FailedJobs); got != 0 {
		t.Errorf("failed = %v, want 0", stats.FailedJobs)
	}
}

func toTestInt(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	default:
		return -1
	}
}

func TestRecordWebhookQueuedUpsert(t *testing.T) {
	database, poolID, cleanup := newJobLifecycleDB(t)
	defer cleanup()
	ctx := context.Background()

	queuedAt := time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)
	meta := WebhookJobMeta{RunID: 900, WorkflowName: "ci", HeadBranch: "main", HeadSHA: "abc123"}
	if err := database.RecordWebhookQueued(ctx, poolID, 501, meta, queuedAt); err != nil {
		t.Fatalf("RecordWebhookQueued failed: %v", err)
	}

	stub, err := database.GetOpenWebhookJobByID(ctx, sql.NullInt64{Int64: 501, Valid: true})
	if err != nil {
		t.Fatalf("queued row not found: %v", err)
	}
	if stub.RunnerName != "" || !stub.QueuedAt.Valid || !stub.QueuedAt.Time.Equal(queuedAt) {
		t.Fatalf("unexpected stub: runner=%q queued_at=%v", stub.RunnerName, stub.QueuedAt)
	}

	// Redelivery with the same metadata must not duplicate or rewrite.
	if err := database.RecordWebhookQueued(ctx, poolID, 501, meta, queuedAt.Add(time.Minute)); err != nil {
		t.Fatalf("RecordWebhookQueued redelivery failed: %v", err)
	}
	again, err := database.GetOpenWebhookJobByID(ctx, sql.NullInt64{Int64: 501, Valid: true})
	if err != nil {
		t.Fatalf("queued row vanished after redelivery: %v", err)
	}
	if again.ID != stub.ID || !again.QueuedAt.Time.Equal(queuedAt) {
		t.Fatalf("redelivery mutated the row: id=%d queued_at=%v", again.ID, again.QueuedAt)
	}
}

func TestRecordWebhookStartedMergeRules(t *testing.T) {
	ctx := context.Background()
	queuedAt := time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)
	startedAt := queuedAt.Add(30 * time.Second)
	meta := WebhookJobMeta{RunID: 901, WorkflowName: "ci", HeadBranch: "main", HeadSHA: "def456"}

	t.Run("promote queued stub", func(t *testing.T) {
		database, poolID, cleanup := newJobLifecycleDB(t)
		defer cleanup()
		if err := database.RecordWebhookQueued(ctx, poolID, 600, meta, queuedAt); err != nil {
			t.Fatalf("queued upsert failed: %v", err)
		}
		if err := database.RecordWebhookStarted(ctx, poolID, 600, "runnero-a-1", startedAt, queuedAt, meta); err != nil {
			t.Fatalf("RecordWebhookStarted failed: %v", err)
		}
		row, err := database.GetOpenJobRow(ctx, GetOpenJobRowParams{PoolID: poolID, RunnerName: "runnero-a-1"})
		if err != nil {
			t.Fatalf("expected promoted open row: %v", err)
		}
		got, _ := database.GetJobHistoryById(ctx, row)
		if got.Status != "running" || !got.StartedAt.Time.Equal(startedAt) || !got.QueuedAt.Time.Equal(queuedAt) {
			t.Fatalf("unexpected promoted row: %+v", got)
		}
	})

	t.Run("attach to transition row", func(t *testing.T) {
		database, poolID, cleanup := newJobLifecycleDB(t)
		defer cleanup()
		if err := database.OpenTransitionJob(ctx, poolID, "runnero-b-1", startedAt); err != nil {
			t.Fatalf("OpenTransitionJob failed: %v", err)
		}
		if err := database.RecordWebhookStarted(ctx, poolID, 601, "runnero-b-1", startedAt, queuedAt, meta); err != nil {
			t.Fatalf("RecordWebhookStarted failed: %v", err)
		}
		row, _ := database.GetOpenJobRow(ctx, GetOpenJobRowParams{PoolID: poolID, RunnerName: "runnero-b-1"})
		got, _ := database.GetJobHistoryById(ctx, row)
		if !got.JobID.Valid || got.JobID.Int64 != 601 {
			t.Fatalf("transition row not enriched with job id: %+v", got)
		}
		if !got.QueuedAt.Valid || !got.QueuedAt.Time.Equal(queuedAt) {
			t.Fatalf("transition row did not adopt forge queued_at: %+v", got.QueuedAt)
		}
	})

	t.Run("absorb stub into transition row", func(t *testing.T) {
		database, poolID, cleanup := newJobLifecycleDB(t)
		defer cleanup()
		if err := database.RecordWebhookQueued(ctx, poolID, 602, meta, queuedAt); err != nil {
			t.Fatalf("queued upsert failed: %v", err)
		}
		if err := database.OpenTransitionJob(ctx, poolID, "runnero-c-1", startedAt); err != nil {
			t.Fatalf("OpenTransitionJob failed: %v", err)
		}
		if err := database.RecordWebhookStarted(ctx, poolID, 602, "runnero-c-1", startedAt, queuedAt, meta); err != nil {
			t.Fatalf("RecordWebhookStarted failed: %v", err)
		}
		// Exactly one row remains for the job: the stub was deleted and its
		// identity now lives on the runner's open transition row.
		history, err := database.ListJobHistory(ctx, ListJobHistoryParams{Limit: 10})
		if err != nil || len(history) != 1 {
			t.Fatalf("expected exactly one row after absorb, got %d (err=%v)", len(history), err)
		}
		row, _ := database.GetOpenJobRow(ctx, GetOpenJobRowParams{PoolID: poolID, RunnerName: "runnero-c-1"})
		got, _ := database.GetJobHistoryById(ctx, row)
		if !got.JobID.Valid || got.JobID.Int64 != 602 {
			t.Fatalf("transition row missing absorbed job id: %+v", got)
		}
	})

	t.Run("insert fresh running row", func(t *testing.T) {
		database, poolID, cleanup := newJobLifecycleDB(t)
		defer cleanup()
		if err := database.RecordWebhookStarted(ctx, poolID, 603, "runnero-d-1", startedAt, time.Time{}, meta); err != nil {
			t.Fatalf("RecordWebhookStarted failed: %v", err)
		}
		row, err := database.GetOpenJobRow(ctx, GetOpenJobRowParams{PoolID: poolID, RunnerName: "runnero-d-1"})
		if err != nil {
			t.Fatalf("expected fresh open row: %v", err)
		}
		got, _ := database.GetJobHistoryById(ctx, row)
		if got.Status != "running" || got.Source != "webhook" || got.QueuedAt.Valid {
			t.Fatalf("unexpected fresh row: %+v", got)
		}
	})
}

func TestRecordWebhookCompletedCloseRules(t *testing.T) {
	ctx := context.Background()
	queuedAt := time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)
	startedAt := queuedAt.Add(30 * time.Second)
	completedAt := startedAt.Add(2 * time.Minute)
	meta := WebhookJobMeta{RunID: 902, WorkflowName: "ci", HeadBranch: "main", HeadSHA: "ghi789"}

	t.Run("close by external id removes duplicate transition row", func(t *testing.T) {
		database, poolID, cleanup := newJobLifecycleDB(t)
		defer cleanup()
		// Stub + poll-opened transition row for the same job (webhook races poll).
		if err := database.RecordWebhookQueued(ctx, poolID, 700, meta, queuedAt); err != nil {
			t.Fatalf("queued upsert failed: %v", err)
		}
		if err := database.OpenTransitionJob(ctx, poolID, "runnero-e-1", startedAt); err != nil {
			t.Fatalf("OpenTransitionJob failed: %v", err)
		}
		if err := database.RecordWebhookStarted(ctx, poolID, 700, "runnero-e-1", startedAt, queuedAt, meta); err != nil {
			t.Fatalf("RecordWebhookStarted failed: %v", err)
		}
		if err := database.RecordWebhookCompleted(ctx, poolID, 700, "runnero-e-1", "success", completedAt); err != nil {
			t.Fatalf("RecordWebhookCompleted failed: %v", err)
		}
		if _, err := database.GetOpenJobRow(ctx, GetOpenJobRowParams{PoolID: poolID, RunnerName: "runnero-e-1"}); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("expected no open row after completion: %v", err)
		}
	})

	t.Run("fallback closes transition row and enriches job id", func(t *testing.T) {
		database, poolID, cleanup := newJobLifecycleDB(t)
		defer cleanup()
		if err := database.OpenTransitionJob(ctx, poolID, "runnero-f-1", startedAt); err != nil {
			t.Fatalf("OpenTransitionJob failed: %v", err)
		}
		if err := database.RecordWebhookCompleted(ctx, poolID, 701, "runnero-f-1", "failure", completedAt); err != nil {
			t.Fatalf("RecordWebhookCompleted failed: %v", err)
		}
		history, err := database.ListJobHistory(ctx, ListJobHistoryParams{Limit: 10})
		if err != nil || len(history) != 1 {
			t.Fatalf("expected exactly one closed row, got %d (err=%v)", len(history), err)
		}
		got := history[0]
		if got.Status != "failure" || !got.JobID.Valid || got.JobID.Int64 != 701 {
			t.Fatalf("unexpected closed row: %+v", got)
		}
	})

	t.Run("no-op when nothing open", func(t *testing.T) {
		database, poolID, cleanup := newJobLifecycleDB(t)
		defer cleanup()
		if err := database.RecordWebhookCompleted(ctx, poolID, 702, "runnero-g-1", "success", completedAt); err != nil {
			t.Fatalf("RecordWebhookCompleted should be a no-op, got: %v", err)
		}
		history, _ := database.ListJobHistory(ctx, ListJobHistoryParams{Limit: 10})
		if len(history) != 0 {
			t.Fatalf("expected no rows, got %d", len(history))
		}
	})
}

// TestRecordWebhookCompletedUpgradesDeathClosedRows covers the
// death-before-webhook race (docs/21 section 5.5): an ephemeral runner's
// container exits before the forge delivers the completed event, so the
// death handler closes the row as 'completed' (conclusion unknowable). The
// authoritative webhook conclusion must still land on the row.
func TestRecordWebhookCompletedUpgradesDeathClosedRows(t *testing.T) {
	ctx := context.Background()
	queuedAt := time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)
	startedAt := queuedAt.Add(30 * time.Second)
	deathAt := startedAt.Add(2 * time.Minute)
	webhookAt := deathAt.Add(5 * time.Second)
	meta := WebhookJobMeta{RunID: 950, WorkflowName: "ci", HeadBranch: "main", HeadSHA: "jkl012"}

	t.Run("queued row closed by death upgrades by external job id", func(t *testing.T) {
		database, poolID, cleanup := newJobLifecycleDB(t)
		defer cleanup()
		if err := database.RecordWebhookQueued(ctx, poolID, 800, meta, queuedAt); err != nil {
			t.Fatalf("queued upsert failed: %v", err)
		}
		if err := database.RecordWebhookStarted(ctx, poolID, 800, "runnero-e-1", startedAt, queuedAt, meta); err != nil {
			t.Fatalf("RecordWebhookStarted failed: %v", err)
		}
		// Death handler: closes with exit code 0 and no forge knowledge.
		if err := database.CloseTransitionJob(ctx, poolID, "runnero-e-1", "completed", 0, "", deathAt); err != nil {
			t.Fatalf("death-path close failed: %v", err)
		}
		if err := database.RecordWebhookCompleted(ctx, poolID, 800, "runnero-e-1", "success", webhookAt); err != nil {
			t.Fatalf("RecordWebhookCompleted failed: %v", err)
		}
		history, err := database.ListJobHistory(ctx, ListJobHistoryParams{Limit: 10})
		if err != nil || len(history) != 1 {
			t.Fatalf("expected exactly one row, got %d (err=%v)", len(history), err)
		}
		got := history[0]
		if got.Status != "success" || !got.JobID.Valid || got.JobID.Int64 != 800 {
			t.Fatalf("expected upgraded success row for job 800, got: %+v", got)
		}
	})

	t.Run("poll-path row without job id upgrades newest completed row", func(t *testing.T) {
		database, poolID, cleanup := newJobLifecycleDB(t)
		defer cleanup()
		// Poll-opened transition row; death closes it with no job id.
		if err := database.OpenTransitionJob(ctx, poolID, "runnero-p-1", startedAt); err != nil {
			t.Fatalf("OpenTransitionJob failed: %v", err)
		}
		if err := database.CloseTransitionJob(ctx, poolID, "runnero-p-1", "completed", 0, "", deathAt); err != nil {
			t.Fatalf("death-path close failed: %v", err)
		}
		if err := database.RecordWebhookCompleted(ctx, poolID, 801, "runnero-p-1", "failure", webhookAt); err != nil {
			t.Fatalf("RecordWebhookCompleted failed: %v", err)
		}
		history, err := database.ListJobHistory(ctx, ListJobHistoryParams{Limit: 10})
		if err != nil || len(history) != 1 {
			t.Fatalf("expected exactly one row, got %d (err=%v)", len(history), err)
		}
		got := history[0]
		if got.Status != "failure" || !got.JobID.Valid || got.JobID.Int64 != 801 {
			t.Fatalf("expected upgraded failure row with job id 801, got: %+v", got)
		}
	})

	t.Run("interrupted rows are never upgraded", func(t *testing.T) {
		database, poolID, cleanup := newJobLifecycleDB(t)
		defer cleanup()
		if err := database.OpenTransitionJob(ctx, poolID, "runnero-i-1", startedAt); err != nil {
			t.Fatalf("OpenTransitionJob failed: %v", err)
		}
		if err := database.CloseTransitionJob(ctx, poolID, "runnero-i-1", "interrupted", 0, "", deathAt); err != nil {
			t.Fatalf("death-path close failed: %v", err)
		}
		if err := database.RecordWebhookCompleted(ctx, poolID, 802, "runnero-i-1", "success", webhookAt); err != nil {
			t.Fatalf("RecordWebhookCompleted failed: %v", err)
		}
		history, err := database.ListJobHistory(ctx, ListJobHistoryParams{Limit: 10})
		if err != nil || len(history) != 1 {
			t.Fatalf("expected exactly one row, got %d (err=%v)", len(history), err)
		}
		got := history[0]
		if got.Status != "interrupted" {
			t.Fatalf("interrupted row must stay interrupted, got: %+v", got)
		}
	})
}

// TestCloseTransitionJobEnrichesJobID verifies the docs/21 section 5.3 close
// enrichment: a non-zero job id is written onto the closing row, and a zero
// job id leaves any existing value untouched (COALESCE).
func TestCloseTransitionJobEnrichesJobID(t *testing.T) {
	database, poolID, cleanup := newJobLifecycleDB(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Now().UTC()

	if err := database.OpenTransitionJob(ctx, poolID, "runnero-enrich-1", now); err != nil {
		t.Fatalf("OpenTransitionJob failed: %v", err)
	}
	if err := database.CloseTransitionJob(ctx, poolID, "runnero-enrich-1", "success", 9001, "", now.Add(time.Minute)); err != nil {
		t.Fatalf("CloseTransitionJob with job id failed: %v", err)
	}
	history, err := database.ListJobHistory(ctx, ListJobHistoryParams{Limit: 10})
	if err != nil {
		t.Fatalf("ListJobHistory failed: %v", err)
	}
	if len(history) != 1 || !history[0].JobID.Valid || history[0].JobID.Int64 != 9001 {
		t.Fatalf("expected one row enriched with job id 9001, got %+v", history)
	}

	// A zero job id must not clobber a previously stored value.
	if err := database.RecordWebhookQueued(ctx, poolID, 9002, WebhookJobMeta{}, now.Add(2*time.Minute)); err != nil {
		t.Fatalf("RecordWebhookQueued failed: %v", err)
	}
	if err := database.RecordWebhookStarted(ctx, poolID, 9002, "runnero-enrich-1", now.Add(2*time.Minute), now.Add(2*time.Minute), WebhookJobMeta{}); err != nil {
		t.Fatalf("RecordWebhookStarted failed: %v", err)
	}
	if err := database.CloseTransitionJob(ctx, poolID, "runnero-enrich-1", "completed", 0, "", now.Add(3*time.Minute)); err != nil {
		t.Fatalf("CloseTransitionJob without job id failed: %v", err)
	}
	history, err = database.ListJobHistory(ctx, ListJobHistoryParams{Limit: 10})
	if err != nil {
		t.Fatalf("ListJobHistory failed: %v", err)
	}
	if len(history) != 2 {
		t.Fatalf("expected 2 closed rows, got %d: %+v", len(history), history)
	}
	for _, r := range history {
		if !r.JobID.Valid {
			t.Fatalf("every closed row must carry a job id, got %+v", r)
		}
	}
}

// TestRecordWebhookIdempotentAcrossEvents covers RUN-326: the same job
// recorded from several webhook events and polling, in any order, must never
// fail on the unique job_id index and must keep every history column.
func TestRecordWebhookIdempotentAcrossEvents(t *testing.T) {
	ctx := context.Background()
	queuedAt := time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)
	startedAt := queuedAt.Add(30 * time.Second)
	completedAt := startedAt.Add(2 * time.Minute)
	meta := WebhookJobMeta{RunID: 950, WorkflowName: "ci", HeadBranch: "main", HeadSHA: "aaa111"}

	only := func(t *testing.T, database *DB) JobHistory {
		t.Helper()
		history, err := database.ListJobHistory(ctx, ListJobHistoryParams{Limit: 10})
		if err != nil || len(history) != 1 {
			t.Fatalf("expected exactly one row, got %d (err=%v)", len(history), err)
		}
		return history[0]
	}
	complete := func(t *testing.T, got JobHistory, status string) {
		t.Helper()
		if got.Status != status || got.RunnerName != "runnero-r-1" ||
			!got.QueuedAt.Time.Equal(queuedAt) || !got.StartedAt.Time.Equal(startedAt) ||
			!got.CompletedAt.Time.Equal(completedAt) || got.WorkflowName.String != "ci" {
			t.Fatalf("incomplete or wrong row: %+v", got)
		}
	}

	t.Run("queued then in_progress then completed", func(t *testing.T) {
		database, poolID, cleanup := newJobLifecycleDB(t)
		defer cleanup()
		for _, err := range []error{
			database.RecordWebhookQueued(ctx, poolID, 950, meta, queuedAt),
			database.RecordWebhookStarted(ctx, poolID, 950, "runnero-r-1", startedAt, queuedAt, meta),
			database.RecordWebhookCompleted(ctx, poolID, 950, "runnero-r-1", "success", completedAt),
		} {
			if err != nil {
				t.Fatal(err)
			}
		}
		complete(t, only(t, database), "success")
	})

	t.Run("completed before in_progress", func(t *testing.T) {
		database, poolID, cleanup := newJobLifecycleDB(t)
		defer cleanup()
		for _, err := range []error{
			database.RecordWebhookQueued(ctx, poolID, 950, meta, queuedAt),
			database.RecordWebhookCompleted(ctx, poolID, 950, "runnero-r-1", "success", completedAt),
			database.RecordWebhookStarted(ctx, poolID, 950, "runnero-r-1", startedAt, queuedAt, meta),
		} {
			if err != nil {
				t.Fatal(err)
			}
		}
		// The late in_progress fills started_at and must not reopen the row.
		complete(t, only(t, database), "success")
	})

	t.Run("redelivered events", func(t *testing.T) {
		database, poolID, cleanup := newJobLifecycleDB(t)
		defer cleanup()
		for i := 0; i < 2; i++ {
			for _, err := range []error{
				database.RecordWebhookQueued(ctx, poolID, 950, meta, queuedAt.Add(time.Duration(i)*time.Minute)),
				database.RecordWebhookStarted(ctx, poolID, 950, "runnero-r-1", startedAt, queuedAt, meta),
				database.RecordWebhookCompleted(ctx, poolID, 950, "runnero-r-1", "success", completedAt),
			} {
				if err != nil {
					t.Fatalf("round %d: %v", i, err)
				}
			}
		}
		complete(t, only(t, database), "success")
	})

	t.Run("queued delivered after completed", func(t *testing.T) {
		database, poolID, cleanup := newJobLifecycleDB(t)
		defer cleanup()
		for _, err := range []error{
			database.RecordWebhookStarted(ctx, poolID, 950, "runnero-r-1", startedAt, time.Time{}, meta),
			database.RecordWebhookCompleted(ctx, poolID, 950, "runnero-r-1", "success", completedAt),
			database.RecordWebhookQueued(ctx, poolID, 950, meta, queuedAt),
		} {
			if err != nil {
				t.Fatal(err)
			}
		}
		complete(t, only(t, database), "success")
	})

	t.Run("poll closes the row before a late in_progress", func(t *testing.T) {
		database, poolID, cleanup := newJobLifecycleDB(t)
		defer cleanup()
		if err := database.RecordWebhookQueued(ctx, poolID, 950, meta, queuedAt); err != nil {
			t.Fatal(err)
		}
		// Poll path: transition row opened, then closed with the job id
		// before the in_progress webhook lands.
		if err := database.OpenTransitionJob(ctx, poolID, "runnero-r-1", startedAt); err != nil {
			t.Fatal(err)
		}
		if err := database.CloseTransitionJob(ctx, poolID, "runnero-r-1", "completed", 950, "", completedAt); err != nil {
			t.Fatal(err)
		}
		if err := database.RecordWebhookStarted(ctx, poolID, 950, "runnero-r-1", startedAt, queuedAt, meta); err != nil {
			t.Fatalf("late in_progress failed: %v", err)
		}
		got := only(t, database)
		if got.JobID.Int64 != 950 || got.Status != "completed" || got.RunnerName != "runnero-r-1" ||
			!got.QueuedAt.Time.Equal(queuedAt) || !got.StartedAt.Time.Equal(startedAt) || !got.CompletedAt.Time.Equal(completedAt) {
			t.Fatalf("incomplete row: %+v", got)
		}
	})
}

// TestRecordWebhookReviewRegressions covers the RUN-326 review findings.
func TestRecordWebhookReviewRegressions(t *testing.T) {
	ctx := context.Background()
	queuedAt := time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)
	startedAt := queuedAt.Add(30 * time.Second)
	completedAt := startedAt.Add(2 * time.Minute)
	meta := WebhookJobMeta{RunID: 960, WorkflowName: "ci", HeadBranch: "main", HeadSHA: "bbb222"}

	all := func(t *testing.T, database *DB) []JobHistory {
		t.Helper()
		history, err := database.ListJobHistory(ctx, ListJobHistoryParams{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		return history
	}
	must := func(t *testing.T, errs ...error) {
		t.Helper()
		for _, err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
	}

	t.Run("double in_progress while open keeps the row", func(t *testing.T) {
		database, poolID, cleanup := newJobLifecycleDB(t)
		defer cleanup()
		must(t,
			database.RecordWebhookQueued(ctx, poolID, 960, meta, queuedAt),
			database.RecordWebhookStarted(ctx, poolID, 960, "runnero-s-1", startedAt, queuedAt, meta),
			database.RecordWebhookStarted(ctx, poolID, 960, "runnero-s-1", startedAt, queuedAt, meta))
		h := all(t, database)
		if len(h) != 1 || h[0].Status != "running" || h[0].JobID.Int64 != 960 || !h[0].StartedAt.Valid || !h[0].QueuedAt.Valid {
			t.Fatalf("unexpected rows: %+v", h)
		}
	})

	t.Run("double in_progress on a transition row keeps the row", func(t *testing.T) {
		database, poolID, cleanup := newJobLifecycleDB(t)
		defer cleanup()
		must(t,
			database.OpenTransitionJob(ctx, poolID, "runnero-s-2", startedAt),
			database.RecordWebhookStarted(ctx, poolID, 961, "runnero-s-2", startedAt, queuedAt, meta),
			database.RecordWebhookStarted(ctx, poolID, 961, "runnero-s-2", startedAt, queuedAt, meta))
		h := all(t, database)
		if len(h) != 1 || h[0].JobID.Int64 != 961 || h[0].Status != "running" {
			t.Fatalf("unexpected rows: %+v", h)
		}
	})

	t.Run("poll absorb keeps stub metadata", func(t *testing.T) {
		database, poolID, cleanup := newJobLifecycleDB(t)
		defer cleanup()
		must(t,
			database.RecordWebhookQueued(ctx, poolID, 962, meta, queuedAt),
			database.OpenTransitionJob(ctx, poolID, "runnero-s-3", startedAt),
			database.CloseTransitionJob(ctx, poolID, "runnero-s-3", "completed", 962, "", completedAt))
		h := all(t, database)
		if len(h) != 1 {
			t.Fatalf("expected one row, got %+v", h)
		}
		g := h[0]
		if g.JobID.Int64 != 962 || g.RunID.Int64 != 960 || g.WorkflowName.String != "ci" ||
			g.HeadBranch.String != "main" || g.HeadSha.String != "bbb222" || !g.QueuedAt.Time.Equal(queuedAt) {
			t.Fatalf("stub metadata lost: %+v", g)
		}
	})

	t.Run("poll close never absorbs a closed stub", func(t *testing.T) {
		database, poolID, cleanup := newJobLifecycleDB(t)
		defer cleanup()
		// Job cancelled before any runner was assigned: closed, runner-less.
		must(t,
			database.RecordWebhookQueued(ctx, poolID, 963, meta, queuedAt),
			database.RecordWebhookCompleted(ctx, poolID, 963, "", "cancelled", completedAt),
			database.OpenTransitionJob(ctx, poolID, "runnero-s-4", startedAt),
			database.CloseTransitionJob(ctx, poolID, "runnero-s-4", "completed", 963, "", completedAt))
		h := all(t, database)
		if len(h) != 2 {
			t.Fatalf("expected the cancelled row and the poll row, got %+v", h)
		}
		for _, r := range h {
			if r.JobID.Int64 == 963 && r.Status != "cancelled" {
				t.Fatalf("closed row was replaced: %+v", r)
			}
		}
	})

	t.Run("in_progress after death-closed row keeps interrupted", func(t *testing.T) {
		database, poolID, cleanup := newJobLifecycleDB(t)
		defer cleanup()
		must(t,
			database.RecordWebhookQueued(ctx, poolID, 964, meta, queuedAt),
			database.RecordWebhookStarted(ctx, poolID, 964, "runnero-s-5", startedAt, queuedAt, meta))
		if _, err := database.CloseInterruptedOpenJobs(ctx, completedAt, nil); err != nil {
			t.Fatal(err)
		}
		must(t, database.RecordWebhookStarted(ctx, poolID, 964, "runnero-s-5", startedAt, queuedAt, meta))
		h := all(t, database)
		if len(h) != 1 || h[0].Status != "interrupted" || !h[0].CompletedAt.Valid {
			t.Fatalf("interrupted row altered: %+v", h)
		}
	})

	t.Run("closed row plus open transition row counts the job once", func(t *testing.T) {
		database, poolID, cleanup := newJobLifecycleDB(t)
		defer cleanup()
		must(t,
			database.RecordWebhookQueued(ctx, poolID, 965, meta, queuedAt),
			database.RecordWebhookCompleted(ctx, poolID, 965, "runnero-s-6", "success", completedAt),
			database.OpenTransitionJob(ctx, poolID, "runnero-s-6", startedAt),
			database.RecordWebhookStarted(ctx, poolID, 965, "runnero-s-6", startedAt, queuedAt, meta))
		h := all(t, database)
		if len(h) != 1 || h[0].Status != "success" || !h[0].StartedAt.Valid {
			t.Fatalf("expected a single filled row, got %+v", h)
		}
	})

	t.Run("completed before in_progress keeps source and job id", func(t *testing.T) {
		database, poolID, cleanup := newJobLifecycleDB(t)
		defer cleanup()
		must(t,
			database.RecordWebhookQueued(ctx, poolID, 966, meta, queuedAt),
			database.RecordWebhookCompleted(ctx, poolID, 966, "runnero-s-7", "success", completedAt),
			database.RecordWebhookStarted(ctx, poolID, 966, "runnero-s-7", startedAt, queuedAt, meta))
		h := all(t, database)
		if len(h) != 1 || h[0].Source != "webhook" || h[0].JobID.Int64 != 966 {
			t.Fatalf("unexpected row: %+v", h)
		}
	})

	t.Run("redelivered completed for a reused runner name", func(t *testing.T) {
		database, poolID, cleanup := newJobLifecycleDB(t)
		defer cleanup()
		// Poll-closed row without a job id, then a completed event stamps it
		// and is redelivered: the second delivery must not hit the unique id.
		must(t,
			database.OpenTransitionJob(ctx, poolID, "runnero-s-8", startedAt),
			database.CloseTransitionJob(ctx, poolID, "runnero-s-8", "completed", 0, "", completedAt),
			database.RecordWebhookCompleted(ctx, poolID, 967, "runnero-s-8", "success", completedAt),
			database.OpenTransitionJob(ctx, poolID, "runnero-s-8", startedAt),
			database.CloseTransitionJob(ctx, poolID, "runnero-s-8", "completed", 0, "", completedAt),
			database.RecordWebhookCompleted(ctx, poolID, 967, "runnero-s-8", "success", completedAt))
	})

	t.Run("redelivery never overwrites metadata", func(t *testing.T) {
		database, poolID, cleanup := newJobLifecycleDB(t)
		defer cleanup()
		other := WebhookJobMeta{RunID: 1, WorkflowName: "other", HeadBranch: "dev", HeadSHA: "zzz"}
		must(t,
			database.RecordWebhookQueued(ctx, poolID, 968, meta, queuedAt),
			database.RecordWebhookQueued(ctx, poolID, 968, other, queuedAt))
		h := all(t, database)
		if len(h) != 1 || h[0].WorkflowName.String != "ci" || h[0].RunID.Int64 != 960 {
			t.Fatalf("metadata overwritten: %+v", h)
		}
	})
}

// A restarted supervisor reads when a running job started from its open row.
func TestOpenJobStartedAt(t *testing.T) {
	database, poolID, cleanup := newJobLifecycleDB(t)
	defer cleanup()
	ctx := context.Background()
	started := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Second)

	got, err := database.OpenJobStartedAt(ctx, poolID, "runnero-a-1")
	if err != nil || !got.IsZero() {
		t.Fatalf("no row: started = %v, err = %v", got, err)
	}

	if err := database.OpenTransitionJob(ctx, poolID, "runnero-a-1", started); err != nil {
		t.Fatalf("OpenTransitionJob: %v", err)
	}
	got, err = database.OpenJobStartedAt(ctx, poolID, "runnero-a-1")
	if err != nil || !got.Equal(started) {
		t.Fatalf("open row: started = %v, err = %v, want %v", got, err, started)
	}

	if err := database.CloseTransitionJob(ctx, poolID, "runnero-a-1", "completed", 0, "", time.Now()); err != nil {
		t.Fatalf("CloseTransitionJob: %v", err)
	}
	got, err = database.OpenJobStartedAt(ctx, poolID, "runnero-a-1")
	if err != nil || !got.IsZero() {
		t.Fatalf("closed row: started = %v, err = %v", got, err)
	}
}
