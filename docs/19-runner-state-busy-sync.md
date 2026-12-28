# Runner State Busy Sync (docs/19)

| | |
| :--- | :--- |
| **Status** | Shipped — implemented on `feature/runner-state-busy-sync` (design approved via PR #176) |
| **Milestone** | Runner State Busy Sync (RUN-111 → RUN-113) |
| **Related** | `docs/03` §3 (Audit Engine), `docs/02` §3 (Abstractions) |
| **Bug** | Runners executing jobs are shown as `idle` in the supervisor UI/API |

## 1. Problem Statement

The supervisor's `RunnerStatus.IsBusy` flag — the only source of the `busy`
vs `idle` instance status exposed via `ListPoolRunners` and the web UI — is
set by exactly one code path today: GitHub `workflow_job` **webhooks**
(`internal/orchestrator/webhook_scaling.go`, `in_progress` → busy,
`completed` → idle).

Everything else in the state pipeline is blind to job activity:

1. **The audit engine only inspects Docker container state** (`running` /
   `exited`). A container remains `running` whether the runner process inside
   is idle or mid-job, so the periodic audit can never *set* busy. The
   auditor's preserve rule (keep `existing.IsBusy` when the fresh live status
   is not busy) only retains a flag someone else set.
2. **The provider layer never queries runner state.** The `GitProvider`
   interface has no runner-listing capability, so GitHub's
   `GET .../actions/runners` API — which returns `busy: true/false` and
   `status: online|offline` per registered runner — is never called.

Consequences:

- **Without webhook delivery** (webhook not configured, secret mismatch,
  unreachable supervisor URL, proxy/DNS issues), every runner shows `idle`
  forever, regardless of activity.
- **With webhooks**, a single missed `completed` event leaves a runner stuck
  `busy` (sticky-wrong), and a missed `in_progress` shows idle — there is no
  convergence mechanism.
- **Scaling correctness is degraded by the same blind spot:** the per-pool
  reconcile loop classifies tracked `running` containers into busy/idle and
  may drain "idle" runners (scale-down, `max_concurrency` enforcement). A
  runner whose busy flag was missed is treated as idle and can be
  **terminated mid-job**.

## 2. Proposed Design

Make the provider API the **authoritative, periodically-polled source** of
busy state; webhooks remain the sub-second **fast path**. Both write through
the same `Reconciler.MarkRunnerBusy`, and every audit cycle converges state,
healing both stuck-idle and stuck-busy conditions.

### 2.1 Provider surface (optional interface)

```go
// provider package

// RemoteRunnerStatus is the provider-reported state of one registered runner.
type RemoteRunnerStatus struct {
    Name   string // runner name as registered at the forge
    Busy   bool   // currently executing a job
    Online bool   // reachable / recently contacted by the forge
}

// RunnerLister is optionally implemented by GitProviders whose API exposes
// registered-runner state (docs/19 §2). Callers must type-assert.
type RunnerLister interface {
    ListRunners(ctx context.Context, scope RegistrationScope, targetURL string) ([]RemoteRunnerStatus, error)
}
```

Optional-interface pattern, mirroring `RunnerDeregistrar` (docs/03 §7):
providers that cannot answer are simply never asked; nothing breaks.

### 2.2 Provider implementations

- **GitHub** (initial scope): `ListRunners` on the existing `Client` —
  endpoint by scope: `GET /repos/{o}/{r}/actions/runners`,
  `GET /orgs/{org}/actions/runners`,
  `GET /enterprises/{e}/actions/runners`; paginated at `per_page=100`
  (bounded page cap as loop-guard); maps `busy` and `status == "online"`.
  Authentication reuses the existing token resolution
  (`getAuthBearerToken`: GitHub App installation token or PAT) — the
  endpoint requires the **same Administration (write) permission the
  registration-token flow already requires**, so **no new permission
  surface** is introduced.
- **Gitea / Forgejo** (same PR if straightforward, else fast-follow): their
  `/actions/runners` list endpoints (repo / org / admin scopes) expose a
  runner `status` string; mapping `busy` → `Busy`, `offline` →
  `Online=false`. Exact field names verified at implementation time; if an
  API turns out not to expose state, the provider simply does not implement
  `RunnerLister`.

### 2.3 Orchestration integration (audit loop)

In `PoolController.reconcilePool`, **before** the busy/idle classification
feeds scaling decisions, a new step runs per pool:

```go
c.syncRunnerBusyStates(ctx, gitProv, p, targets)
```

Semantics:

1. For **every** pool target, call `ListRunners` once per cycle (RUN-260):
   each target is listed independently and per-target failures are warn-only,
   so one unreachable repo cannot blind the cycle to the rest of the pool.
   (Earlier drafts listed only the first successful target; that left runners
   registered against secondary targets permanently un-converged — a runner
   mid-job showed `idle` in the UI, and ghost sweep never covered its scope.)
2. Merge the per-target listings into one `name → RemoteRunnerStatus` map
   (first target in stable pool-target order wins the astronomically
   unlikely cross-target name collision) and apply to every tracked runner
   in the pool: `MarkRunnerBusy(name, busy)`.
3. **Offline guard:** if the provider reports `Online=false`, skip applying
   (leave current state). This protects against clobbering a webhook-set
   `busy=true` during registration/contact races, and against an
   `offline + busy=false` snapshot tearing down a healthy state.
4. **Names absent from the map** are left untouched — deregistration/removal
   is owned by the existing lifecycle flow, not by list absence.
5. **Errors are warn-only** and never block the reconcile; the loop
   fails open to the last known state (webhook, idle for a runner this
   supervisor spawned, unknown for an adopted one, §2.6). A pool error counter
   entry is *not* raised for lister failures (they are
   transient by nature).
6. **Lifetime anchor stamping (docs/23 §4.2)**: the idle→busy transition
   applied by this sync (or the webhook fast path) also stamps the runner's
   busy anchor (`BusySince`), set-once. A missed webhook therefore delays the
   anchor — and the kill deadline — by at most one audit cycle.

### 2.4 Consistency semantics

| Scenario | Behaviour |
| :--- | :--- |
| Webhook `in_progress` then poll says busy | Agree — no-op |
| Webhook missed; poll sees busy | Idle → busy within ≤1 audit cycle (10s default) |
| Webhook `completed` missed; poll sees idle | Stuck busy → healed within ≤1 cycle |
| Poll races a just-delivered webhook (stale snapshot) | Transient flap, self-corrects next cycle (≤10s) |
| Provider unreachable | Last known state stands; webhook still updates it |
| Runner reported offline | State preserved (offline guard) |

The worst-case flap window equals the audit interval; no ordering or
generation counters are introduced — not worth the complexity at a 10s
convergence bound.

### 2.5 Non-goals

- **No proto/UI changes**: `RunnerInstance.status` already renders
  `"busy"`; `PoolState.idle_runners` counts immediately become more accurate
  with no schema change.
- **No container-internal probing** (e.g. `docker exec` into the runner,
  log scraping) for busy sync: fragile, crosses the container trust boundary
  for observation, and provider APIs answer the question directly. Where the
  provider cannot answer about an adopted runner, the supervisor reads the
  container's process list from the engine before a stop (§2.6).
- **No job-level tracking** (which job, run ID, duration): the webhook
  recorder already captures job events when delivered; this design is
  strictly about runner busy state.

### 2.6 Adopted runners start in an unknown state

Boot adoption rebuilds tracking from the container labels (docs/03 §2), and
the container listing cannot show whether a runner has a job. An adopted
runner is therefore neither idle nor busy until something shows which
(`RunnerStatus.StateUnknown`). Nothing stops it as idle before that.

**What shows the state:**

| Evidence | Result |
| :--- | :--- |
| The provider's runner listing reports the runner online | Busy or idle, as listed |
| A `workflow_job` webhook names the runner | Busy (`in_progress`) or idle (`completed`) |
| The provider deletes the registration on request (`IdleRunnerDeregistrar`; GitHub refuses while a job runs) | Idle, and it takes no further job |
| The provider refuses the deletion because a job runs | Busy |
| The container's processes (`JobProbe`, below) | A job: busy. An agent waiting for one: that one stop may go ahead; at the runner's deadline it counts as idle where the provider cannot answer (below) |
| The container exits | Reaped as usual |

**What does not:** a failed or timed-out provider call, a runner listed as
offline or not listed at all, and elapsed time. A `404` proves nothing either.
For an ephemeral runner a missing registration can mean that its job finished
and GitHub removed it, that it has not registered yet, that someone else or
GitHub's stale-runner cleanup removed it, or that the repository or
organization is hidden from the credential. The deadline below ends some
runners whose state nothing shows; it says nothing about what they were doing.

A one-off task container (Renovate, docs/03 §5) is not a runner. It is never
registered, so it has no state to learn.

**The container check.** The GitHub agent listens for jobs in a
`Runner.Listener` process and runs each job in a `Runner.Worker` process, which
the runner image's entrypoint also uses to tell the two apart (docs/18 §3.9).
The Docker provider reads the names of the container's processes (the engine's
`top` endpoint with `ps -eo pid,comm`, no `exec`). It never asks for command
lines: they have no size limit, and a job's may hold secrets. A worker means a
job. A listener without a worker means none. Neither, as while the agent starts,
or with a Gitea or Forgejo agent or another image, says nothing.

A job can reach a runner between a check and the stop. The check therefore
runs again right before the stop, after the log capture, unless the provider
has just deleted the registration. What remains is the time between that
check and `SIGTERM`, plus the moment the agent has accepted a job and not yet
started its worker. A job caught there is cancelled and reported as failed, as
by any stop (docs/18 §3.9).

**What an unknown runner does:**

| Path | Behaviour |
| :--- | :--- |
| Drain shutdown (docs/03 §7) | Waited for like a busy one, under the same timeout. Stopped early once its container shows no job; a provider refusal keeps it waiting |
| Graceful pool deletion, removed-pool drain (docs/25) | Stopped only if its container shows no job. A job: kept like a busy one. No answer: kept, logged once, tried again every reconcile |
| Hard pool deletion | Terminated, as asked |
| Config-change recycle (docs/22 §6.2) | Stopped only once the provider has deleted its registration. No deferral limit applies |
| Scale-down (excess idle, scale-to-zero, `max_concurrency`) | Never a candidate |
| `max_runner_lifetime_seconds` (6h without one) | The deadline: looked into first, see **When it lasts** |
| Deleted-pool backstop (docs/25 §4.4) | Stops whatever is still running in the pool |
| Manual termination | Terminated, as asked |

**Pool sizing.** An unknown runner takes a `max_concurrency` slot like any
running one. It counts as a standby towards `min_idle_runners`, so a restart
during a provider outage does not start a second warm pool beside the adopted
one. It covers no queued job: demand starts new runners as far as
`max_concurrency` allows. A pool whose adopted runners are all busy, while the
provider cannot be listed, therefore has no warm standby until evidence
arrives, but still serves queued jobs.

**What is shown.** The instance status of an unknown runner is `running`, the
container's state, not `idle`. It is counted neither as idle nor as busy, the
pool's intent says how many runners' state is not known yet, and the
delete-pool dialog counts them and preselects a graceful drain.

**When it lasts.** A job can kill the agent and leave its container running, and
a runner can be one that the provider never lists again. An unknown runner in a
live pool therefore has a deadline: the pool's `max_runner_lifetime_seconds`
after its adoption, or 6 hours (`DefaultDrainBackstop`) in a pool without a
limit. At the deadline its container is looked into. A worker: it is busy, and
the limit runs from then, or from the start of its open job-history row
(docs/23 §4.4.1). Otherwise the provider is asked to delete the registration
(`IdleRunnerDeregistrar`), also for a runner that shows a waiting agent (a
listener without a worker): a job can kill the agent and leave a process of that
name behind.

| Answer | Outcome |
| :--- | :--- |
| Refused, a job runs | Busy; the limit runs as above |
| Deleted, or not registered (where the runner's place of registration is a guess, §2.7: deleted only) | Stopped |
| Any other error, or a provider that cannot delete conditionally, for a waiting agent | Kept in both kinds of pool, counted as idle by its container, and looked into again 10 minutes later |
| The same, with no recognisable agent or a container that cannot be read | With a limit: stopped, as the limit is a hard one. Without: kept as unknown, logged once, and looked into again 10 minutes later |

So a provider that cannot be asked at all, as with a revoked credential, does
not cost a pool its waiting runners. It can still cost a pool with a limit a
runner whose container cannot be read, or shows no recognisable agent, at its
deadline: that one is stopped, even in the middle of a job. A runner once kept
as idle by its container stays so while the provider cannot answer, also if a
later look cannot read the container. A stop that fails after the registration
was deleted is tried again as a pending recycle, and a runner that exits during
the check is left to the reap.

These checks run in the background, so a hung engine or provider does not hold
up reconciliation.

Some runners keep their slot until someone removes them:

- In any pool: one where a job killed the agent and left a process named
  `Runner.Listener`, while the provider cannot answer. It counts as idle.
- In a pool without a limit: also one with a process named `Runner.Worker`,
  faked or left behind, and one with an agent the check does not recognise
  while the provider cannot answer.

Gitea and Forgejo runners have no listing, no conditional deregistration and no
process the check knows. So one that no webhook names stays unknown; in a pool
with a limit it is replaced at the deadline, busy or not. The exception is a
container where a job or the image runs a process with a name the check does
know. With `Runner.Listener` the runner is kept as idle and looked into again,
as the provider cannot delete conditionally. With `Runner.Worker` it is taken
as busy, and the limit runs from then.

**Idle by its container alone.** The agent may take a job right after the look,
and the provider has not backed the state. So until the provider lists the
runner or a webhook names it, a scale-down, recycle, pool drain or drain
shutdown stops it only once the provider has deleted its registration or
another look shows no job. One of these looks that cannot read the container
makes it unknown again. The deleted-pool backstop and the stops that were asked for
(hard pool deletion, manual termination, the force pass of a drain shutdown) do
not look.

A restart adopts the runner anew, so the time until its deadline starts again.

### 2.7 A runner is asked about where it was registered

A pool edit can change the scope and targets while runners registered under the
old ones still run. Asked about in the wrong place, GitHub answers that it has no
such runner, refuses, or the request cannot be made at all. None of that says
anything about the runner. So every deregistration, on each path that makes one
(recycle, replacement of outdated runners, scale-down, drain shutdown, deadline
check), uses the scope and target URL recorded on the container
(`com.runnero.scope`, `com.runnero.target-url`), not the pool's.

A container without the scope label was started by an earlier version. Its
target URL settles the place where the pool's scope is not global: `owner/repo`
means repository scope, a lone owner organization scope. Such a runner is
treated like one with the label.

This takes a runner to be registered at the level its target URL shows. One
registered at another level is not covered: an enterprise runner left by a pool
that was edited away from global scope, whose URL names only an owner, or an
imported pool of organization scope with an `owner/repo` target (the web UI
refuses one). Whether GitHub accepts such a registration has not been verified.

For every other container without the label the place stays a guess: the pool
has global scope, the URL has an `/enterprises/` path or cannot be read as
`owner` or `owner/repo`, or no target URL is recorded (the pool's first target
is used). A deregistration that succeeds there still proves the runner idle. No
other answer but a busy refusal shows anything:

| Path | A missing registration or a failed call, at a guessed place |
| :--- | :--- |
| Recycle, scale-down | Runner kept, at the recycle's deferral limit too |
| Drain shutdown (docs/03 §7) | The container is looked into: a job seen there is waited for, else the runner is stopped |
| Deadline check (§2.6) | A missing registration is not taken as deleted: the rules for no answer apply |

The price is that such a runner whose registration really is gone is not removed
by scale-down or a recycle. It leaves when its container exits, at a drain
shutdown, at its deadline if its state is unknown and that stops it, by the
lifetime limit on a busy runner, or by hand.

That includes an edit to global scope, from repository or organization scope.
An idle runner without the label is then asked about at enterprise level and
never found, so it is not replaced: it stays pending recycle, is no standby and
holds a `max_concurrency` slot until it takes a job or is removed another way.

A registration that the supervisor deleted itself is remembered, whichever path
deleted it. Should the stop then fail, the runner takes no job any more: it is
no standby and covers no queued job, though it holds its capacity slot, and
every reconcile cycle starts another try at stopping it until its container is
gone. That asks the provider nothing, so it goes on while the pool's auth
profile or targets cannot be loaded, and after the pool is deleted, gracefully
too: a drain whose stop of it hangs does not count it as busy (docs/25 §4.2).
The tries run in the background, without the provisioning lock and one at a time
for each runner, so an engine that hangs on one holds nothing else up. A busy
runner is left alone, up to the moment of the stop, and one that a stop or a
pool drain is working on is left to that. A recycle leaves it to these tries as
well, and so do the deadline of an unknown state and the backstop of a drained
pool. A pool drain leaves it to a try that is under way. Finding no registration deletes none, as a runner that has only just
started may still register, so it is not remembered. The memory does not survive
a supervisor restart.

Gitea and Forgejo have no deregistration and are not affected.

The busy-state listing (§2.3) asks only about the pool's current scope and
targets, so it no longer updates a runner registered elsewhere. A webhook, a
refused deregistration and the container still do.

## 3. Security Review

- **Read-only outbound API calls** to the forge the pool already talks to,
  with credentials the supervisor already holds and uses for the same
  targets (registration tokens, `PollQueuedJobs`). No new inbound surface,
  no new credential types, no permission escalation (GitHub:
  Administration-write, already required today).
- **Secrets handling reuses existing, leakage-tested paths** (`leakage_test`
  suite covers the request/token plumbing); runner names and states are
  non-sensitive metadata already present in logs today.
- **Trust boundary unchanged:** the forge remains the authority on runner
  state; the supervisor only *observes* it. A compromised/malicious forge
  response can at worst flip busy flags (availability), not gain execution
  or reach containers.
- **Rate-limit safety:** one list call per target per audit cycle (≤6/min
  per target at the 10s default), paginated with a bounded page cap;
  secondary-rate guidance respected by the existing single-request-per-cycle
  pattern.

## 4. Alternatives Considered

| Alternative | Verdict |
| :--- | :--- |
| Keep webhooks as sole source; require webhook setup | Rejected — lossy, no convergence, silent failure mode is exactly the reported bug |
| Container-internal probing (`docker exec` / log scan) | Rejected — crosses container boundary, brittle across runner versions, no forge authority |
| Infer busy from job-recorder timeout bookkeeping | Rejected — only covers jobs the webhook path already saw; adds inference on inference |
| Query runs/jobs API per repository (`actions/runs`) | Rejected — N calls per repo, heavier, mapping jobs→runners is indirect vs the runners list that names them |

## 5. Test Plan

- **GitHub client** (httptest): endpoint shape per scope (repo/org/
  enterprise), pagination, `busy`/`status` mapping, auth header path.
- **Controller** (existing suite patterns, fake `RunnerLister`):
  - busy sync flips tracked state before scaling classification;
  - a busy-marked runner is **not** drained by scale-down /
    `max_concurrency` enforcement (regression for the mid-job termination);
  - offline guard preserves state; absent names untouched;
  - lister error → warn-only, reconcile proceeds.
- **Full mandated suite** (`make test && make test-scripts &&
  make test-web && make lint && make lint-web && make vet && make build &&
  make clean && shellcheck src/*.sh && shfmt -d src/*.sh && hadolint
  Dockerfile`).

## 6. Rollout & Compatibility

- Zero configuration; zero migration; optional interface so providers
  without support behave exactly as today.
- No proto/DB changes; UI picks up corrected states automatically via
  existing watch/poll channels.

## 7. Resolved Decisions (Design Review)

- **Design approved as proposed** (PR #176 merged without change requests):
  authoritative provider-API poll converged every audit cycle, webhooks as
  fast path, offline/absent-name guards, fail-open error semantics.
- **Implementation order:** RUN-111 (provider surface + GitHub client) →
  RUN-112 (audit-loop integration) → RUN-113 (docs, this change).

## 8. Implementation Notes (as-built)

- **GitHub is the only `RunnerLister` implementation for now.** Gitea and
  Forgejo do not implement the optional interface yet — their runner-list
  APIs' state semantics vary across versions; per the design they are simply
  never asked, so behaviour for those providers is unchanged. Wiring them up
  later is additive and does not touch the orchestrator.
- **Sync placement:** the call sits at the top of
  `reconcilePoolWithProvider`, immediately after the engine/reconciler nil
  guard, and the tracked snapshot is taken *after* the sync so scaling
  classification always reads post-convergence state.
- **No per-cycle dedup needed:** `MarkRunnerBusy` is only called when the
  tracked flag actually differs from the listing, so steady-state cycles
  perform no writes.
- **Rate-limit footprint:** one list call per pool per audit cycle (first
  successful target short-circuits multi-target pools); pagination is
  bounded at 50 pages × 100 runners.
- **Tests:** 5 client tests (scope endpoints, auth header, pagination across
  two pages, busy/online mapping, repo-scope validation, API errors) and 5
  controller tests (pre-classification flip; the scale-to-zero mid-job-drain
  regression in both directions; offline/absent guards; lister-error
  fail-open; provider-without-lister untouched). `mockGitProvider` gained
  `ListRunners` so every existing controller test exercises the sync path
  with an empty listing (a no-op).
- **Drain veto (RUN-182):** idle-drain deregistrations now treat a provider
  `422 "currently running a job"` refusal (`provider.ErrRunnerBusy`, GitHub
  only for now) as a veto — the runner is preserved and re-marked busy
  instead of being terminated on stale local idle state. Adopted runners are
  no longer assumed idle after a restart (§2.6). Specified in docs/03 §3b; pool-deletion and hung-runner
  paths remain best-effort, and a drain shutdown waits for a vetoed runner
  (docs/03 §7).
