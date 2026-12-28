-- name: CreateJobHistory :one
INSERT INTO job_history (
    pool_id,
    runner_name,
    status,
    queued_at,
    started_at,
    completed_at,
    log_retention_path,
    source
) VALUES (
    ?, ?, ?, ?, ?, ?, ?, ?
) RETURNING *;

-- name: GetJobHistoryById :one
SELECT * FROM job_history
WHERE id = ? LIMIT 1;

-- name: GetLatestJobRetentionPathByRunnerName :one
-- Resolves a runner's most recent historical log capture path by container
-- name (RUN-252): captures are filed on disk under the Docker container ID,
-- while the UI and job history key runners by name. Ordered newest-first so
-- reused names resolve to the latest capture; open rows (no completed_at,
-- no retention path) never match.
SELECT log_retention_path
FROM job_history
WHERE runner_name = ?
  AND log_retention_path IS NOT NULL
  AND log_retention_path != ''
ORDER BY completed_at DESC, id DESC
LIMIT 1;

-- name: ListJobHistory :many
SELECT * FROM job_history
ORDER BY id DESC
LIMIT ? OFFSET ?;

-- name: ListJobHistoryByPoolId :many
SELECT * FROM job_history
WHERE pool_id = ?
ORDER BY id DESC
LIMIT ? OFFSET ?;

-- name: UpdateJobHistoryStatus :one
UPDATE job_history
SET status = ?,
    completed_at = ?,
    log_retention_path = ?
WHERE id = ?
RETURNING *;

-- name: DeleteJobHistoryOlderThan :exec
DELETE FROM job_history
WHERE completed_at < ?;

-- name: CountJobHistory :one
SELECT COUNT(*) FROM job_history;

-- name: CountJobHistoryByPoolId :one
SELECT COUNT(*) FROM job_history
WHERE pool_id = ?;

-- name: SearchJobHistory :many
SELECT * FROM job_history
WHERE (sqlc.arg('pool_id') = 0 OR pool_id = sqlc.arg('pool_id'))
  AND (sqlc.arg('search') = '' OR runner_name LIKE '%' || sqlc.arg('search') || '%')
  AND (sqlc.arg('status') = '' OR status = sqlc.arg('status'))
ORDER BY id DESC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: CountSearchJobHistory :one
SELECT COUNT(*) FROM job_history
WHERE (sqlc.arg('pool_id') = 0 OR pool_id = sqlc.arg('pool_id'))
  AND (sqlc.arg('search') = '' OR runner_name LIKE '%' || sqlc.arg('search') || '%')
  AND (sqlc.arg('status') = '' OR status = sqlc.arg('status'));

-- name: PruneJobHistoryOlderThan :many
DELETE FROM job_history
WHERE (completed_at IS NOT NULL AND completed_at < ?)
   OR (completed_at IS NULL AND created_at < ?)
RETURNING id, log_retention_path;

-- name: GetJobStatsSince :one
SELECT
    COUNT(*) as total_jobs,
    COALESCE(SUM(CASE WHEN status = 'success' THEN 1 ELSE 0 END), 0) as successful_jobs,
    COALESCE(SUM(CASE WHEN status = 'failure' OR status = 'failed' THEN 1 ELSE 0 END), 0) as failed_jobs,
    COALESCE(SUM(CASE WHEN status IN ('success', 'failure', 'cancelled', 'timeout') THEN 1 ELSE 0 END), 0) as known_outcome_jobs,
    COALESCE(SUM(CASE WHEN queued_at IS NOT NULL THEN 1 ELSE 0 END), 0) as queue_timed_jobs,
    COALESCE(AVG(CASE WHEN started_at IS NOT NULL AND queued_at IS NOT NULL THEN (CAST(strftime('%s', replace(substr(started_at, 1, 19), 'T', ' ')) AS REAL) - CAST(strftime('%s', replace(substr(queued_at, 1, 19), 'T', ' ')) AS REAL)) END), 0.0) as avg_queue_seconds,
    COALESCE(AVG(CASE WHEN completed_at IS NOT NULL AND started_at IS NOT NULL THEN (CAST(strftime('%s', replace(substr(completed_at, 1, 19), 'T', ' ')) AS REAL) - CAST(strftime('%s', replace(substr(started_at, 1, 19), 'T', ' ')) AS REAL)) END), 0.0) as avg_runtime_seconds
FROM job_history
WHERE created_at >= ?;
-- name: GetHourlyJobStatsSince :many
SELECT
    strftime('%Y-%m-%dT%H:00:00Z', created_at) as bucket_hour,
    COUNT(*) as total_jobs,
    COALESCE(SUM(CASE WHEN status = 'success' THEN 1 ELSE 0 END), 0) as successful_jobs,
    COALESCE(SUM(CASE WHEN status = 'failure' OR status = 'failed' THEN 1 ELSE 0 END), 0) as failed_jobs,
    COALESCE(SUM(CASE WHEN status IN ('success', 'failure', 'cancelled', 'timeout') THEN 1 ELSE 0 END), 0) as known_outcome_jobs,
    COALESCE(SUM(CASE WHEN queued_at IS NOT NULL THEN 1 ELSE 0 END), 0) as queue_timed_jobs,
    COALESCE(AVG(CASE WHEN started_at IS NOT NULL AND queued_at IS NOT NULL THEN (CAST(strftime('%s', replace(substr(started_at, 1, 19), 'T', ' ')) AS REAL) - CAST(strftime('%s', replace(substr(queued_at, 1, 19), 'T', ' ')) AS REAL)) END), 0.0) as avg_queue_seconds,
    COALESCE(AVG(CASE WHEN completed_at IS NOT NULL AND started_at IS NOT NULL THEN (CAST(strftime('%s', replace(substr(completed_at, 1, 19), 'T', ' ')) AS REAL) - CAST(strftime('%s', replace(substr(started_at, 1, 19), 'T', ' ')) AS REAL)) END), 0.0) as avg_runtime_seconds
FROM job_history
WHERE created_at >= ?
GROUP BY bucket_hour
ORDER BY bucket_hour ASC;

-- name: GetOpenJobRow :one
SELECT id FROM job_history
WHERE pool_id = ? AND runner_name = ? AND completed_at IS NULL
LIMIT 1;

-- name: GetOpenJobStart :one
SELECT started_at FROM job_history
WHERE pool_id = ? AND runner_name = ? AND completed_at IS NULL
LIMIT 1;

-- name: OpenJobLifecycleRow :one
INSERT INTO job_history (
    pool_id,
    runner_name,
    status,
    started_at,
    source
) VALUES (
    ?, ?, 'running', ?, 'transition'
) RETURNING *;

-- name: CloseOpenJobRow :execrows
UPDATE job_history
SET completed_at = ?,
    status = ?,
    log_retention_path = ?,
    job_id = COALESCE(?, job_id)
WHERE pool_id = ?
  AND runner_name = ?
  AND completed_at IS NULL;

-- name: ListOpenJobRows :many
SELECT id, pool_id, runner_name FROM job_history
WHERE completed_at IS NULL;

-- name: CloseJobRowInterrupted :execrows
UPDATE job_history
SET completed_at = ?,
    status = 'interrupted'
WHERE id = ?
  AND completed_at IS NULL;

-- name: ListStaleOpenJobRows :many
SELECT id, runner_name FROM job_history
WHERE completed_at IS NULL
  AND started_at IS NOT NULL
  AND started_at < ?
  AND pool_id = ?;

-- name: UpsertWebhookQueuedJob :one
-- Webhook 'queued' upsert keyed by the external job id (docs/21 section 5.5).
-- Conflicts only fill in missing metadata, on open and closed rows alike (a
-- 'queued' delivery can land after 'completed'): status, runner assignment,
-- completion and the original queued_at are never rewritten by a (re)delivery.
INSERT INTO job_history (
    pool_id,
    job_id,
    run_id,
    workflow_name,
    head_branch,
    head_sha,
    status,
    queued_at,
    source,
    runner_name
) VALUES (
    ?, ?, ?, ?, ?, ?, 'queued', ?, 'webhook', ''
)
ON CONFLICT(job_id) DO UPDATE SET
    queued_at = COALESCE(job_history.queued_at, excluded.queued_at),
    run_id = COALESCE(job_history.run_id, excluded.run_id),
    workflow_name = COALESCE(job_history.workflow_name, excluded.workflow_name),
    head_branch = COALESCE(job_history.head_branch, excluded.head_branch),
    head_sha = COALESCE(job_history.head_sha, excluded.head_sha)
RETURNING id;

-- name: GetOpenWebhookJobByID :one
SELECT id, runner_name, queued_at FROM job_history
WHERE job_id = ? AND completed_at IS NULL
LIMIT 1;

-- name: GetWebhookJobByID :one
-- Row carrying the external job id in any state (open or closed). Lets
-- 'in_progress' fill in a row a 'completed' event or the death path already
-- closed instead of inserting a duplicate.
SELECT id, runner_name, queued_at, started_at, completed_at,
       run_id, workflow_name, head_branch, head_sha
FROM job_history
WHERE job_id = ?
LIMIT 1;

-- name: FillWebhookJobDetails :execrows
-- Fill-only merge of a late 'in_progress' event into the job's row: status and
-- completed_at are never touched, and set columns are never overwritten.
UPDATE job_history
SET runner_name = CASE WHEN COALESCE(runner_name, '') = '' THEN ? ELSE runner_name END,
    queued_at = COALESCE(queued_at, ?),
    started_at = COALESCE(started_at, ?),
    run_id = COALESCE(run_id, ?),
    workflow_name = COALESCE(workflow_name, ?),
    head_branch = COALESCE(head_branch, ?),
    head_sha = COALESCE(head_sha, ?)
WHERE id = ?;

-- name: AdoptStubDetailsOnOpenRunnerRow :execrows
-- Poll close with an external job id while a webhook stub for the same job is
-- still open: the stub is deleted and its queued_at and metadata move to the
-- runner's row, filling only empty columns.
UPDATE job_history
SET queued_at = COALESCE(queued_at, ?),
    run_id = COALESCE(run_id, ?),
    workflow_name = COALESCE(workflow_name, ?),
    head_branch = COALESCE(head_branch, ?),
    head_sha = COALESCE(head_sha, ?)
WHERE pool_id = ? AND runner_name = ? AND completed_at IS NULL;

-- name: PromoteWebhookStubToRunning :execrows
-- Webhook 'in_progress' with a queued stub but no transition row: promote the
-- stub in place (docs/21 section 5.5 merge rule 2).
UPDATE job_history
SET runner_name = ?,
    status = 'running',
    started_at = COALESCE(started_at, ?)
WHERE id = ? AND completed_at IS NULL;

-- name: AttachWebhookToTransition :execrows
-- Webhook 'in_progress' arriving after (or before) the busy-sync transition
-- row: attach the external identity and timestamps to the runner's open row
-- (docs/21 section 5.5 merge rule 3). queued_at is adopted from the forge event -
-- real data, never fabricated.
UPDATE job_history
SET job_id = ?,
    status = 'running',
    queued_at = COALESCE(queued_at, ?),
    started_at = COALESCE(started_at, ?),
    run_id = COALESCE(run_id, ?),
    workflow_name = COALESCE(workflow_name, ?),
    head_branch = COALESCE(head_branch, ?),
    head_sha = COALESCE(head_sha, ?)
WHERE pool_id = ? AND runner_name = ? AND completed_at IS NULL;

-- name: InsertWebhookRunningJob :exec
-- Webhook 'in_progress' with no pre-existing row at all (docs/21 section 5.5 merge rule 4).
INSERT INTO job_history (
    pool_id,
    runner_name,
    job_id,
    run_id,
    workflow_name,
    head_branch,
    head_sha,
    status,
    started_at,
    queued_at,
    source
) VALUES (
    ?, ?, ?, ?, ?, ?, ?, 'running', ?, ?, 'webhook'
);

-- name: CloseOpenWebhookJobByID :execrows
-- Webhook 'completed' close keyed by the external job id; adopts the runner
-- name when the closed row predates assignment (docs/21 section 5.5).
UPDATE job_history
SET completed_at = ?,
    status = ?,
    runner_name = CASE WHEN COALESCE(runner_name, '') = '' THEN ? ELSE runner_name END
WHERE job_id = ? AND completed_at IS NULL;

-- name: UpgradeClosedJobRowConclusion :execrows
-- Webhook completed event arriving after the death path already closed the
-- row: an ephemeral runner exits before the forge event lands, so the row
-- was closed as completed (exit 0, conclusion unknowable). The webhook
-- conclusion is authoritative, so upgrade the closed row (docs/21 section 5.5).
-- Rows closed as interrupted or timeout stay: the runner died or was killed
-- mid-job, so any forge conclusion describes a requeued job, not this row.
UPDATE job_history
SET completed_at = ?,
    status = ?
WHERE completed_at IS NOT NULL AND status = ? AND job_id = ?;


-- name: UpgradeLatestNullJobRowConclusion :execrows
-- Same death-before-webhook race, poll-path variant: the transition row
-- closed without an external job id, so the by-id upgrade above cannot
-- match it. The completed event names the runner, so upgrade its newest
-- closed completed row and stamp the job id onto it.
UPDATE job_history
SET status = ?,
    completed_at = ?,
    job_id = ?
WHERE id = (
    SELECT j.id FROM job_history j
    WHERE j.pool_id = ? AND j.runner_name = ? AND j.status = 'completed'
      AND j.completed_at IS NOT NULL AND (j.job_id IS NULL OR j.job_id = 0)
    ORDER BY j.completed_at DESC LIMIT 1
)
AND NOT EXISTS (SELECT 1 FROM job_history o WHERE o.job_id = ?);
-- name: DeleteOpenTransitionRowsByRunner :execrows
-- Duplicate cleanup after closing by external job id: a poll-opened transition
-- row (empty job id) for the same runner would double-count the job.
DELETE FROM job_history
WHERE pool_id = ? AND runner_name = ? AND completed_at IS NULL
  AND (job_id IS NULL OR job_id = 0);

-- name: CloseOpenRowByRunnerEnrichJobID :execrows
-- Webhook 'completed' fallback: no row carries the external id (poll-opened
-- transition row only) - close it and enrich it with the job id (docs/21 section 5.5).
UPDATE job_history
SET completed_at = ?,
    status = ?,
    job_id = ?
WHERE job_history.pool_id = ? AND job_history.runner_name = ? AND job_history.completed_at IS NULL
  AND (job_history.job_id IS NULL OR job_history.job_id = 0)
  AND NOT EXISTS (SELECT 1 FROM job_history o WHERE o.job_id = ?);

-- name: DeleteJobRowByID :exec
DELETE FROM job_history
WHERE id = ?;
