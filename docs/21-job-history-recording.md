# Job History Recording (docs/21)

> **Status: Phase 1 shipped** (transition recorder, schema, stats semantics).
> Phases 2–3 (webhook enrichment, conclusion enrichment) remain planned.

## 1. Problem Statement

The dashboard overview KPIs (jobs executed, success rate, average runtime, average
queue wait, queue-latency trend) and the History page read the `job_history` table.
Investigation (2026-09) found that the table has **exactly one writer**:
`RecordJobTimeout` (internal/db), invoked only from the hung-runner kill switch
(`checkHungRunners`, RUN-71). Normal job executions are **never recorded**, so every
DB-derived indicator is permanently zero while only the live-state indicators
(active / warm idle runners, fed by `SystemRunnerStats()`) work.

Meanwhile the supervisor receives complete job-lifecycle data and discards it:

- `workflow_job` webhooks (`queued` / `in_progress` / `completed`, M11 receiver at
  `POST /hooks/{provider}`) carry job id, run id, workflow name, branch, SHA,
  conclusion, and runner name — the handler consumes them for scaling decisions
  and throws the rest away.
- The busy-state sync (docs/19) observes every idle→busy and busy→idle transition
  of tracked runners on each audit cycle — an implicit job-start / job-end stream
  that works **without webhooks**.

## 2. Deployment Reality: Two Modes

This design is explicitly shaped around the fact that many deployments — including
typical local/test machines behind NAT — **never receive webhooks**:

| | Webhookless (default) | Webhook-enabled |
|---|---|---|
| Reachability | Supervisor not reachable from forge | Public URL (reverse proxy) or tunnel (`gh webhook forward`) |
| Job dispatch | Forge's native scheduler assigns queued jobs to registered idle runners | same |
| Scaling signals | Audit-cycle polling only (queued-job poll where the provider implements it; busy-state sync per docs/19) | Sub-second `workflow_job` events |
| Busy-state latency | ≤ 1 reconcile cycle (~10 s) | Sub-second |
| Availability | **Primary assumption for this design** | Optional enhancement |

Consequences:

1. The **primary recorder must be provider-agnostic and webhook-independent** —
   derived from busy-state transitions the supervisor already observes.
2. Webhooks are an **enrichment and fast path**: authoritative timestamps, external
   job ids, and conclusions. Without them the dashboard still works, with slightly
   reduced fidelity (no queue wait, conclusion resolution deferred to §5.3).

## 3. Goals

- G1: Every observed job execution produces exactly one `job_history` row in every
  deployment mode (webhookless included).
- G2: Dashboard KPIs, queue-latency trend, success/failure widget, and History page
  display truthful data; unavailable metrics degrade to an explicit "—" instead of
  fabricated zeros or misleading 100%.
- G3: Recording never blocks or breaks provisioning, reconciliation, or shutdown
  paths; all recording work is fail-open.
- G4: No new secrets, no new public endpoints, no webhook requirement.
- G5: Existing rows (the rare `timeout` rows) survive migration.

## 4. Non-Goals

- Replacing the forge's own job history/analytics; we record what the supervisor
  observes.
- Workflow log capture or artifact storage beyond the existing `log_retention_path`
  mechanism.
- Retroactive backfill of jobs that ran before this feature ships.

## 5. Design

### 5.1 Status vocabulary

`job_history.status` is extended:

```
queued | running | success | failure | cancelled | timeout | completed | interrupted
```

- `running` — row is open (job observed started, not yet ended). At most one open
  row per runner at any time (partial unique index).
- `completed` — ended; outcome unknown (enrichment unavailable or disabled).
- `interrupted` — supervisor restarted or runner died with a stale open row
  (crash recovery, §5.4); outcome unknown.
- `success` / `failure` / `cancelled` / `timeout` — known outcomes; the set of rows
  eligible for the success-rate denominator.

### 5.2 Primary recorder: busy-state transitions (webhookless-safe)

Lives next to the existing busy-state reconciliation (docs/19 machinery, single
per-cycle remote listing — no extra API calls):

- **idle→busy** on tracked runner `R` (pool `P`): open one row —
  `pool_id=P`, `runner_name=R`, `status='running'`, `started_at=now`.
  `queued_at` stays NULL (the supervisor cannot observe queue entry in this mode;
  queue wait is reported as unavailable rather than fabricated).
- **busy→idle** on `R`, or **container death while `R` has an open row**
  (ephemeral runners exit after their job; die-event and reap paths both already
  run): close the open row — `completed_at=now`, runtime = completed − started,
- The hung-runner path closes the runner's open job_history row as `timeout` —
  and only when one is open. Since the lifetime switch is busy-only
  (docs/23), every force-terminated runner was mid-job and anchors its
  `timeout` row's `started_at` at the same busy clock that fired the kill; an
  idle standby can never be lifetime-terminated, so kill-switch churn cannot
  fabricate `timeout` rows.
- Merge rule: when a `workflow_job` event names the same runner (§5.5), it attaches
  to the open transition row instead of creating a second one.

### 5.3 Conclusion enrichment (optional provider capability)

Closing a job without a webhook leaves the outcome unknown. To recover `success` /
`failure` without user-visible loss, add an optional provider capability:

```
RunnerLatestJobs(ctx, scope, targetURL, runnerID int64) ([]RunnerJob{ID, Conclusion, CompletedAt}, error)
```

- The capability is keyed by the **scope-specific forge runner id** (the refined
  signature from implementation: resolving a name to an id per call would double
  the API cost, so the id from the `RunnerLister` listing is persisted onto
  tracked runner state instead).
- GitHub implementation: the GitHub API has **no recent-jobs-per-runner endpoint**,
  so the runner's jobs are found by scanning the newest workflow runs and
  matching each run's jobs on `runner_id`: `GET /repos/{owner}/{repo}/actions/runs`
  then `GET /repos/{owner}/{repo}/actions/runs/{run_id}/jobs` for repo scope,
  `/orgs/{org}/actions/runs` and `/orgs/{org}/actions/runs/{run_id}/jobs` for org
  scope. The scan is bounded (5 runs, stop at 3 of the runner's jobs).
  Enterprise (global) scope has no public endpoint and reports unsupported.
- Invoked **once per job completion** (not per cycle) with a bounded timeout; the
  newest forge job with a non-empty `completed_at` sets status + external `job_id`
  on the closing row. Unconcluded entries are skipped (busy-flag lag races the
  forge's own job state).
- Failure, unimplemented provider, missing forge id, or no concluded job → row
  closes as `completed` with no job id (fail-open, G3). Container-death closes
  participate in the same enrichment: a **clean exit (code 0)** resolves the
  conclusion exactly like the busy→idle path — poll-fallback pools receive no
  webhooks, so death is often the only chance to record the real outcome.
  Unclean exits keep the §5.4 mapping (`interrupted`): the job outcome is
  unknowable when the runner died mid-job.
- Globally toggleable via `SUPERVISOR_ENRICH_JOB_CONCLUSIONS` (default: on).

### 5.4 Crash recovery

Open rows must not survive forever:

- At boot, right after the engine state rebuild (docs/03 §2): any open row
  whose runner has no container on the engine (in any state) is closed as
  `interrupted` with `completed_at=now`. Rows of adopted runners stay open. A
  default shutdown detaches from runners instead of killing them (docs/03
  §7), so their jobs survive the restart. The busy→idle transition or the reap
  of the exited container closes those rows with the real outcome, and a job
  spanning a restart stays one row. Recovery is skipped on a boot attempt
  whose engine listing failed: without the listing every surviving job would
  be misrecorded, and the next boot attempt runs it.
- Belt-and-braces: a row open longer than `2 × max_runner_lifetime_seconds`
  (pool-configured, when set) is force-closed as `interrupted` by the audit loop,
  unless its runner is still tracked: a job that survived a restart can be that
  old, and the runner's stop or reap closes its row. A row whose runner was
  removed without closing it is swept once the runner is gone.

### 5.5 Webhook enrichment (fast path, optional)

`WorkflowJobPayload` gains the forge-provided timestamp fields
(`created_at`, `started_at`, `completed_at`). Handler changes:

- `queued`: upsert by external `job_id` — `queued_at`, `status='queued'`, workflow
  metadata (`workflow_name`, `head_branch`, `head_sha`, `run_id`), pool resolved
  via the existing `MatchPoolForEventWithTargets`.
- `in_progress`: set `started_at`, `runner_name`, `job_id`. If the runner already
  has an open transition row (webhook arrived after the poll noticed, or vice
  versa), the event attaches to that row instead of creating a new one.
- `completed`: set `completed_at` + map `conclusion` → status
  (`success`/`failure`/`cancelled`, others → `completed`), close the row, and close
  the runner's open slot.
- **Death-before-webhook race**: an ephemeral runner's container exits seconds
  after the job finishes, so the death handler (§5.2) usually closes the row
  as `completed` before the forge's `completed` event lands — and a closed
  row no longer matches the open-row-only close paths. When no open row
  matches, the event therefore **upgrades the already-closed row** instead of
  no-oping: by external `job_id` first (queued-path rows), otherwise the
  runner's newest closed `completed` row (poll-path rows, which carry no job
  id) with the job id stamped on. Rows closed as `interrupted`/`timeout` are
  never upgraded — the forge conclusion then describes a requeued job, not
  the death-closed row.
- **Idempotent recording (RUN-326).** `job_id` is unique, so every writer is an
  upsert or a fill-only merge and any event order or redelivery is safe. Merges
  only fill empty columns (existing values always win) and never change a
  closed row's `status` or `completed_at`:
  - `queued` conflicts (open or closed row) fill missing `queued_at` and
    metadata only.
  - A redelivered `in_progress` whose row is already the runner's open row
    fills it in place.
  - An `in_progress` that finds the job's row already closed (`completed` or
    the death path won the race, `interrupted` included) fills `runner_name`,
    `started_at`, `queued_at` and metadata where empty, and drops a duplicate
    poll-opened transition row of the same runner.
  - A poll close carrying a job id absorbs a still-open runner-less queued stub
    (`queued_at` and metadata move to the runner's row); a closed stub is left
    alone, and the enrichment is skipped when another row already owns the id.
  - The `completed` fallbacks that stamp a job id onto a poll row skip rows
    when another row already owns that id.
- Deduplication invariant (all writers): **at most one open row per runner**
  (partial unique index `WHERE completed_at IS NULL`). Webhook rows created before
  a transition row for the same job are merged by job id; transition rows never
  carry a fabricated `queued_at`.

### 5.6 Stats queries and UI semantics

- `GetJobStatsSince` / `GetHourlyJobStatsSince` redefined:
  - **Jobs executed** = all closed rows in the window (any terminal status).
  - **Success rate** = `success / (success + failure + cancelled + timeout)` —
    known-outcome rows only.
  - **Avg runtime** = rows with both timestamps.
  - **Avg queue wait** = rows with `queued_at` (webhook mode only; "—" otherwise).
- Frontend: success-rate and average cards render `—` (not `100`/`0`) when their
  denominators are empty; sub-labels say "no concluded jobs in window" /
  "queue timing requires webhooks".

### 5.7 Schema migration

Single SQLite migration (recreate-table pattern):

- New columns: `job_id BIGINT` (nullable, indexed), `run_id BIGINT`, `workflow_name TEXT`,
  `head_branch TEXT`, `head_sha TEXT`, `source TEXT CHECK IN ('transition','webhook','timeout')`.
- Extended `status` CHECK per §5.1.
- Partial unique index: one open row per `(pool_id, runner_name)`.
- Existing data preserved; legacy rows without `source` backfilled as `'timeout'`
  (they only ever came from the hung-runner path).
- sqlc queries regenerated; `docs/07-database-schema.md` updated.

## 6. Security Review

- No new secrets or credentials; enrichment reuses the provider client already
  authenticated for listing (Administration(read) scope already held for
  registration-token fetching).
- No new inbound endpoints; webhook receiver unchanged (HMAC verification, M11).
- Stored data is job metadata (ids, names, branches, SHAs, timings, conclusion) —
  the same information visible to the user in the forge UI. No job logs, secrets,
  or environment data are persisted; `log_retention_path` semantics unchanged.
- Enrichment API cost is bounded (one call per job completion) and executed under
  the existing single-writer semantics with a timeout budget; a forge outage can
  only degrade rows to `completed`, never stall provisioning (fail-open).
- Trust boundary note: webhook payloads were already trusted post-HMAC for scaling;
  they now additionally write metadata rows. Only fields from the verified payload
  are stored; no free-form fields are executed or rendered as HTML by the SPA
  (React-escaped).

## 7. Alternatives Considered

- **Webhook-only recorder** — rejected as primary: dead on webhookless deployments
  (the most common local/test topology, and the one that surfaced this bug).
- **Poll the forge's jobs list per cycle** — rejected: continuous API cost per pool
  per cycle for data we already observe via busy transitions; also misses runner
  identity → job mapping for pooled ephemeral runners.
- **Container exit-code inference for success/failure** — rejected: the runner
  listener's exit code reflects deregistration, not job conclusion.

## 8. Resolved Decisions (Design Review)

- **Primary recorder is the busy-state transition, not webhooks** — confirmed
  during review: typical local/NAT deployments never receive webhooks, yet jobs
  still run (the forge's native scheduler dispatches to registered idle runners).
  Webhook-only recording would have left the dashboard dead on exactly those
  deployments.
- **Boot recovery is unconditional**: at startup every open row is closed as
  `interrupted` before the initial convergence pass; currently-busy runners get a
  fresh row opened from their next listing observation. This keeps recovery
  stateless (no "was it really mid-job?" heuristics).
- **Container-death status mapping**: exit code 0 closes a row as `completed`
  (the ephemeral runner exits 0 after a clean job+deregistration), any other code
  or an unknown code as `interrupted`. Refining this per job via the forge API is
  Phase 3's job, not the reap path's.
- **Partial unique index exempts empty runner names** (`runner_name != ''`), so
  Phase 2 webhook `queued` rows (pre-runner-assignment) are not constrained by
  the runner-slot invariant.
- **Stats truthfulness is server-driven**: the API returns the denominators
  (`known_outcome_jobs`, `queue_timed_jobs`) and the frontend renders "—" only
  when they are empty — no sentinel values on the wire.

## 9. Implementation Plan

- **Phase 1 — transition recorder** *(shipped)*: schema migration (004), transition
  open/close hooked into the busy-state sync and reap paths, boot + belt-and-braces
  crash recovery, redefined stats queries with new API denominators, truthful UI
  degradation (§5.6), db/orchestrator/frontend tests.
- **Phase 2 — webhook enrichment** *(shipped)*: payload timestamp fields
  (`created_at`/`started_at`/`completed_at`), unique index on the external job id
  (migration 005), transactional upsert/merge rules covering all four start
  branches (promote stub, attach to transition row, absorb stub into transition
  row, insert fresh) and both close branches (by external id with duplicate
  cleanup, fallback by runner with job-id enrichment), queued-event upsert
  before capacity gating, and db/orchestrator dedup invariant tests.
- **Phase 3 — conclusion enrichment** *(shipped)*: optional `RunnerJobsLister`
  provider capability (`RunnerLatestJobs`) implemented for GitHub repo/org
  scopes, keyed by the listing-carried forge runner id persisted onto tracked
  state, invoked once per job completion under a bounded timeout to set the
  forge conclusion and external job id on the closing row, `SUPERVISOR_ENRICH_JOB_CONCLUSIONS`
  toggle (default on), and fail-open tests at every degradation point.
- Phases are independently shippable; Phase 1 alone makes every dashboard indicator
  live in webhookless mode (except queue wait, which honestly reports unavailable).
