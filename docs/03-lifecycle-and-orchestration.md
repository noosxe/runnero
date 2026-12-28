# Lifecycle & Orchestration

This document details the dynamic control loops, state management, and orchestration strategies for the AIO Supervisor.

## 1. Dynamic Ephemeral Lifecycle Control

The supervisor operates a continuous control loop to maintain its ephemeral runner pools:

1. **Boot**: Initializes database connections. If the database is empty and a seed file is mounted at a seed path (docs/02 §4; never the `--config` settings file), imports it as seed data. Loads active runner pool configurations from the database, verifies connection to the host container engine, and validates credentials.
2. **Provisioning**: For each defined pool:
   - Spawns the required number of `min_idle_runners` using the configured runner image.
   - Injects the registration token, repository URL, name, and labels as environment variables.
   - Configures the containers to execute exactly one job and self-terminate.
3. **Monitoring**: Periodically checks the health of running containers.
4. **Replacement (Reaping)**:
   - When an ephemeral runner executes a job, it self-terminates, transitioning the container state to `exited`.
   - The supervisor control loop detects the exited container, removes the dead container, and immediately provisions a fresh idle runner container to restore the target pool count.
5. **Deregistration**: Upon receiving a termination signal, the supervisor executes a Graceful Shutdown.

## 2. Container State Sync & Labeling Strategy

To reconcile the running container state on host restarts or daemon crashes without losing pool references, the supervisor tags every container it provisions with metadata labels:

```ini
com.runnero.managed=true
com.runnero.pool-name=<pool-name>
com.runnero.pool-id=<pool-database-id>
com.runnero.id=<unique-runner-id>
com.runnero.spawned-at=<timestamp>
com.runnero.target-url=<repository-url>   -- when known at spawn
com.runnero.owner=<instance-uuid>        -- spawning supervisor (RUN-240, docs/33 §3.4)
com.runnero.definition=<hash>            -- what the runner was started with (docs/22 §6.2)
com.runnero.scope=<repo|org|global>      -- where the runner is registered and deregistered (docs/19 §2.7)
```

The `com.runnero.owner` label carries the supervisor's persistent instance id
(UUID v4, `app_settings.instance_id`) generated on first boot. It is
**informational forensics metadata only** - never an authorization check
(docs/33 §3.4, §5): labels are copyable and a copied database copies the id.
The tombstone rule (docs/33 §3.1-3.2) carries the ownership weight.

Upon boot, the supervisor queries the host engine filtering for `com.runnero.managed=true` to dynamically rebuild its in-memory tracking state. The listing cannot show whether an adopted runner has a job, so its state is unknown, not idle, until the provider, a webhook or the container shows it (docs/19 §2.6).

Tracking keys on the **pool database id** (`com.runnero.pool-id`), which is
stable across renames (RUN-126); the name label is carried for readability
only. Containers spawned before the id label existed are promoted at audit
time by resolving their spawn-time name label against the database, so boot
adoption of in-flight runners survives the upgrade; containers whose pool can
no longer be resolved fall into orphan handling.

## 3. Real-time Container Audit Engine

While a background polling auditor runs periodically (e.g., every 10 seconds), the Docker provider also listens directly to the Docker Event Stream for real-time reaping:

```go
// Listen for container termination events
messages, errs := cli.Events(ctx, types.EventsOptions{})
```

Upon receiving a `"die"` or `"destroy"` event for a container matching the supervisor labels, the supervisor immediately triggers the provisioning of a replacement runner, keeping pool latency low.

Both reaping paths race on the same container: the event stream and the audit cycle frequently reap a dead runner within seconds of each other. The losing path observes the daemon's "already removed" (404) or "removal already in progress" (409) responses on log capture and termination; these are treated as benign success — the winner has already captured the exit logs and removed the container — so a duplicate reap is silent (debug-level at most) and idempotent.

**Runner busy-state sync (docs/19):** every audit cycle reconciles `IsBusy` for tracked runners against the forge's registered-runner API (optional `RunnerLister` provider interface; GitHub implemented), so busy/idle state converges each cycle. `workflow_job` webhooks remain the sub-second fast path; the poll heals missed or lost webhook events and prevents scale-down from draining runners that are actually mid-job. Offline runners and names absent from the listing keep their last-known state (unknown, for an adopted runner nothing has shown yet); listing failures fail open.

**Job lifecycle recording (docs/21):** the same busy-state transitions double as the primary job-history recording signal (webhookless-safe); `workflow_job` webhooks enrich rows with authoritative timestamps, job ids, and conclusions. Feeds the dashboard job KPIs and the History page.

## 3b. Dual-Mode Scaling Engine

The supervisor supports two scaling modes, determined by each pool's `GitProvider.ScalingMode()`:

### Webhook-Driven Scaling (GitHub, Gitea)

For providers that emit `workflow_job` webhook events, the supervisor exposes an internal HTTP endpoint (`POST /hooks/{provider}`) to receive these events. When a `workflow_job` event with `action: "queued"` is received:

1. The supervisor identifies the target pool by matching the repository URL
   (+ label compatibility) and a specific pool target.
2. **Warm-first provisioning:** the job is booked as pending demand for the
   pool — in-memory, keyed by workflow job id; the booking clears on the
   job's `in_progress`/`completed` delivery, or expires after 1h if those
   deliveries never arrive. If idle warm runners registered against the
   matched target cover the target's pending demand (`pending_on_target ≤
   idle_on_target`; bookings are counted per target, never pool-wide),
   **no runner is provisioned**: the forge assigns the job to the warm
   runner directly. This applies the polling path's deficit principle
   (RUN-151) to the webhook path — previously every queued event spawned a
   fresh runner, so warm capacity never absorbed demand and idle runners
   sat unused whenever webhooks worked. Runners record their spawn-time
   target, so idle attribution is per target and idle runners on one repo
   never mask demand on another (multi-target pools); runners without a
   known target (legacy adoptions) are never counted.
3. Only the uncovered shortfall provisions a runner, subject to
   `max_concurrency`. If the global `Total Allowed Runners` limit is
   saturated, the request is queued internally until capacity is available.
   The queue is first-in-first-out. Draining it never loses a request: one
   enqueued while a drain is spawning (the webhook path does not wait for the
   reconcile cycle) lands behind the requests the drain left queued, and a
   request whose spawn failed stays queued for the next drain (RUN-330). A
   request removed from the queue while a drain is running (its pool was
   deleted) is not spawned: the drain re-checks each request against the live
   queue just before spawning it (RUN-331).

Each booking also records the (normalized) target its job matched. The
excess-idle drain (§3, fixed-idle pools) reads these per-target bookings and
**spares idle runners that booked demand depends on**: a runner on a target
is drained only while idle runners on that target outnumber its unexpired
bookings, and runners on targets with no booked demand drain first. A
booking only ever stops a *new* queued event from spawning, and the job is
otherwise recovered by polling, so draining the covering runner would strand
the job until the booking expires (1h). Expired bookings no longer protect
anything. When every excess candidate is protected the drain is skipped for
that cycle and idle stays above the target until the jobs start. The same
protection applies to the scale-to-zero drain (`min_idle = 0`): a stale
standby or on-demand runner past the startup grace period is spared while
idle runners on its target are no more than the target's unexpired bookings,
so a runner a queued job was counted against is only drained once the job's
`in_progress`/`completed` delivery releases the booking or the 1h TTL lapses.

**Booked-demand re-check (RUN-322):** a booking only says a warm runner
*was* covering the job. Every reconcile cycle (after the drains) therefore
re-verifies each pool's bookings per target, independent of polling, so
webhook-only pools recover too. For each target:

`shortfall = settled unexpired bookings − idle runners − booked queued requests`

- *settled* bookings are at least 30s old (the queued event's own spawn gets
  its chance first); expired bookings (1h TTL) are ignored; bookings release
  on `in_progress` / `completed`;
- *idle runners* are tracked runners in state `running`, registered against
  the target, that are not busy — a runner spawned for a booking is tracked
  from spawn, so one still starting or registering already covers. A busy
  runner never covers;
- *booked queued requests* are provisioning requests queued internally for
  booked demand (the webhook path's and the re-check's own
  quota-saturation requests); other queued requests do not cover.

The shortfall is spawned on that target through the same `max_concurrency` /
global-quota gates and spawn path as the queued webhook (a saturated global
quota queues the request internally). Invariants:

- Repeated cycles never spawn twice for the same shortfall: the spawned
  runner (or booked queued request) covers it.
- At `max_concurrency` nothing spawns; the booking is retried every cycle
  until a slot frees, and the condition is logged at most once per 10
  minutes per pool.
- At most one recovery round per target per 60s: after a round that
  attempted at least one spawn (or queued request), successful or failed,
  that target is skipped until 60s have passed, so a recovery runner that
  keeps dying at registration is respawned at most once a minute per target,
  also when the `max_concurrency` cap cut the round short. A round the cap
  blocked before any attempt starts no interval, so a freed slot is used at
  once.
- A failed recovery spawn is reported through the pool error like any other
  spawn failure, does not stop the other targets or min-idle replenishment in
  that cycle, and is retried after the interval. The error stays visible
  until a later round for that target succeeds, the booking is covered
  again, its bookings clear, or the target leaves the pool; it keeps its
  original timestamp while unchanged.
- Bookings with no target are not re-checked (polling remains their
  recovery). Pool deletion purges the pool's bookings and re-check state.

Known limitations: a busy runner never counts as cover, so if the
`in_progress` delivery for a job is lost or late while its runner is already
busy, the settled booking can cause one extra idle runner, which drains after
its startup grace period (the booking itself expires after the 1h TTL). There
is no exponential back-off: a crash loop is bounded by the 60s interval only.

Bursts converge correctly: the first queued event consumes a warm runner, the
second books demand beyond it and provisions one runner, and so on — total
capacity tracks total pending demand instead of the old spawn-per-event
overprovisioning. Bookings are in-memory only, so a supervisor restart
merely reverts new events to spawn-per-event until warm capacity and forge
assignment re-converge.

This provides near-instant job pickup with no polling overhead.

**Standby backfill on pickup (idle replenishment):** `min_idle` counts idle
standbys ready for dispatch, so the moment a runner goes busy its standby
slot is free — and it is refilled immediately, within the pool's capacity
constraints (`max_concurrency`, global quota). The `in_progress` webhook
provisions the replacement synchronously on the target the busy runner was
serving (no reconcile latency); the reconcile loop enforces the same
invariant as a fallback, since its effective target is busy-inclusive
(`min_idle + busy`): pools that scale without webhooks, missed deliveries,
and failed backfill spawns all self-heal on the next tick. The point is
latency hiding: while job N runs, job N+1 arrives to a warm runner instead
of waiting a full runner boot. When jobs complete and idle exceeds the
target again, the excess-idle drain (below) prunes back down, so bursts
settle instead of ratcheting. Scale-to-zero pools (`min_idle = 0`) never
backfill.

**Production wiring (RUN-153):** the endpoint is mounted only when at least one provider webhook secret is configured — `SUPERVISOR_WEBHOOK_GITHUB_SECRET`, `SUPERVISOR_WEBHOOK_GITEA_SECRET`, or `SUPERVISOR_WEBHOOK_FORGEJO_SECRET` (see the supervisor environment contract in the README). Every delivery is HMAC-verified against the configured secret; the provider `ping` handshake is acknowledged with `200`, missing or invalid signatures are rejected with `401`, bodies over 1 MiB are rejected with `413` before verification, and a provider without its own secret or an unsupported provider answers `404`, indistinguishable from an unknown route (docs/26 §5). Accepted events are acknowledged (`202`, flushed) before they are dispatched to the pool controller, on a context detached from the request (bounded at 2 minutes, cancelled at daemon shutdown), so a provider that disconnects right after the ack cannot cancel provisioning (docs/26 §5). Rejections log at DEBUG with a rate-limited WARN summary per minute, so a wrong provider-side secret stays visible without letting unauthenticated traffic flood the logs. Deployments without any secret keep the route unmounted (a `POST` answers `405`) and demand detection stays polling-only (docs/24). Secrets come from the environment, so rotation requires a supervisor restart.

Alternatively — or additionally — the webhook URL may be the supervisor's embedded-Tailscale funnel URL (`https://<hostname>.<tailnet>.ts.net/hooks/{provider}`, RUN-155, docs/26): the supervisor's public Funnel listener serves exactly this route group with the same semantics over ts.net TLS, plus per-connection timeouts, so webhook delivery works behind NAT with no inbound port publishing; the management UI is reachable tailnet-only on the management port (default `:8443`, `SUPERVISOR_TAILSCALE_UI_PORT`).

### Polling-Based Scaling (Forgejo native, GitHub opt-in per docs/24)

Forgejo does not support `workflow_job` webhooks. For Forgejo pools, the existing periodic audit loop (Section 3) doubles as the scaling trigger:

1. Every ~10 seconds, the audit loop calls `PollQueuedJobs()` on the Forgejo provider for each configured Forgejo pool.
2. If `queued_jobs > idle_runners`, the replenisher provisions additional runners up to `max_concurrency`.
3. This introduces an artificial latency of ~10–15 seconds before a queued job is picked up.

**Demand Polling Fallback (docs/24, RUN-145):** GitHub pools can scale without inbound webhooks by opting in per pool via `poll_fallback` (DB column; wizard checkbox "Scale without webhooks"). The controller polls each repo-scope target with the pool's label contract — `PollTarget{URL, Scope, Labels}` — counting only queued jobs whose `runs-on` labels the pool satisfies. Org- and global-scope GitHub targets are skipped with a diagnostic (the API exposes no org-level runs listing by status); Gitea has no repo-scoped queued-jobs API at all and cannot enable the fallback. GitHub polling counts queued jobs across **two** run listings (RUN-146) — `actions/runs?status=queued` and `?status=in_progress`, since a multi-job run flips to `in_progress` as soon as any of its jobs starts and its surviving queued jobs are otherwise invisible to the poll — with an `ETag`/`If-None-Match` short-circuit on the queued listing only (the in-progress listing is recounted every poll; jobs inside an in-progress run change without the run set changing). The per-pool `poll_interval_seconds` column (default 30, DB-level knob in v1) throttles the cadence with ±20% jitter, and consecutive fully-failed polls add backoff (capped at 5× the interval). Deficit runners on fallback pools are provisioned as on-demand. The `PollQueuedJobs` error surface is `provider.ErrPollingUnsupported` (Gitea) / `provider.ErrPollingScopeUnsupported` (GitHub non-repo scope).

**Demand-directed placement & startup grace (RUN-151, RUN-156):** polling computes the deficit **per target** — `max(0, queued_target − idle_target)` — instead of pool-wide, so queued demand on one repo is neither masked by idle runners registered elsewhere nor served by round-robin misplacement: deficit spawns are directed at the target holding the queued jobs (falls back to round-robin only for plain min-idle replenishment with no demand signal). On the drain side, fixed-idle pools (`min_idle > 0`) now spare on-demand runners during the same startup grace period the scale-to-zero branch uses (RUN-71): a reconcile tick landing between a demand spawn and the runner's first job pickup no longer deregisters it as "excess idle". Stale on-demand runners past the grace period, and all standby runners, drain as before.

**Provider busy-veto on idle drains (RUN-182):** idle drain decisions are only as good as the local busy classification, which can be stale: a job can start between two syncs, and a webhook can be missed. (Runners adopted after a restart are not assumed idle at all; scale-down leaves them alone until their state is known, docs/19 §2.6.) So the provider gets the final word: every idle-drain deregistration is checked, and a `422 "currently running a job"` refusal — surfaced by the GitHub provider as `provider.ErrRunnerBusy` — **vetoes the termination**. The vetoed runner is kept alive and locally re-marked busy (with a job-history transition row, docs/21), so classification converges on the next sync and the runner finishes its job; remaining excess is drained from other, non-vetoed candidates. Pool-deletion, manual-termination and hung-runner paths are exempt — those are destructive by contract and terminate whatever deregistration does. A drain shutdown waits for a vetoed runner like for any busy one, up to its timeout (§7).

**Failed or skipped deregistration (RUN-323):** the veto only works if the provider answers, so a discretionary idle removal (excess idle, scale-to-zero, max-concurrency prune, idle recycle) goes ahead only when the registration is confirmed gone or deregistration can never succeed. Every skip and failure is logged at WARN with the reason, the runner and the pool:

| Outcome | Discretionary idle removal | Removal that must complete (drain shutdown, pool deletion) |
|---|---|---|
| Registration deleted, or already absent | Terminated | Terminated |
| Busy veto | **Kept** and re-marked busy | Pool deletion: terminated. Drain shutdown: **waited for** like a busy runner, terminated at the timeout (§7) |
| Never asked: loading pools, resolving the provider (auth profile) or listing pool targets failed | **Kept**, retried later | Terminated, `dereg_error` recorded |
| Call failed and may work later: 5xx, timeout, cancellation, rate limit, `401`, `403`, any other status | **Kept**, retried later | Terminated, `dereg_error` recorded |
| Call can never succeed (`provider.ErrDeregistrationImpossible`) | Terminated, `dereg_error` recorded | Terminated, `dereg_error` recorded |
| Does not apply: no provider resolver, pool gone, provider without `RunnerDeregistrar` | Terminated | Terminated |

The GitHub provider treats as never able to succeed: a target URL or scope that cannot name a runners endpoint, an App that is not installed for the target (every installation lookup returns `404`), and a `404` on the runners listing (the repository or organization is gone, or hidden from the credential). `401` and `403` are not in the set: credentials, permissions, suspensions and rate limits can all be fixed later.

The table is about runners known to be idle. Each is asked about in the scope
and target it was registered with, whatever its pool says now. Where that
place is only a guess, as it can be for a container that does not record the
scope, only a deletion and a busy veto count: discretionary removals keep the
runner otherwise, and a drain shutdown looks into the container first
(docs/19 §2.7). A runner in an unknown state (docs/19 §2.6) is removed only if the provider has just deleted its registration; every other outcome keeps it, without the deferral limit below. One that its container alone showed to be idle follows the table, but is looked into again before the removal unless the provider has just deleted its registration. Removals that must complete treat both by their own rules.

A runner whose registration was deleted and whose container stop then failed is not one of these: it takes no job, is no standby, and every reconcile cycle tries the stop again without asking the provider (docs/19 §2.7).

A kept runner stays tracked, holds its capacity slot and can still take a job. What else it counts for depends on why it was to be removed:

- **Idle drain** (excess idle, scale-to-zero, max-concurrency prune): the runner has the current configuration, so it keeps counting as a standby and as cover for queued jobs, and it is retried without limit.
- **Config-change recycle** (docs/22 §6.2): the runner is marked as pending recycle. It covers no queued job and is no standby, so replacements spawn as far as `max_concurrency` allows, and after 10 minutes it is terminated even if deregistration still fails. A busy veto keeps it, at the limit too. While the pool's provider (auth profile) cannot be resolved, the periodic reconcile stops before the recycle, so it does not apply the limit; no replacement could spawn then either. A recycle pass started by a further pool edit does not resolve the provider first and still applies it: the overdue runner is terminated although the provider could not be asked, so no busy veto is possible.

So that an outage costs neither a request per runner per cycle nor a long stay under the provisioning lock:

- after a failure, the target is left alone for 1 minute and the failed runner for 2;
- candidates are tried never-failed first, then oldest failure first, so runners that keep failing cannot keep the others from being tried;
- runners left alone are not attempted and produce no log lines;
- all discretionary deregistrations of one reconcile cycle, container die event or recycle pass share a budget of 30 seconds, rate-limit backoffs included. Once it is spent, the remaining runners wait for a later cycle. A call that is cut off although it was not the first and had less than half the budget does not start a hold: the time was used by others.

Both scaling paths converge into the same Target Pool Replenisher and Quota Saturation logic described in Section 4.

## 3c. Pool Deletion & Graceful Drain (docs/25, RUN-127)

Deleting a pool removes its row and tears down its runners. `DeletePool` carries an optional `drain_graceful` flag (wire default `false`, preserving the original hard-terminate behavior); the mode is recorded in the `pool.delete` audit metadata. The RPC path passes the flag — plus the deleted pool's `max_runner_lifetime_seconds` — to the controller's `SchedulePoolDrain`, so the choice applies at once rather than waiting for the reconcile tick. The drain runs in the background: the RPC answers as soon as the row is deleted (docs/22 §5.5, docs/25 §4.2).

- **Hard drain (`drain_graceful=false`)**: every running runner is deregistered, terminated, and untracked. Busy runners are stopped in parallel, so the drain takes one job cancellation, not one per runner (RUN-319).
- **Graceful drain (`drain_graceful=true`)**: idle runners are removed immediately; **busy runners are left untouched**. The container is looked into before a removal, and a runner with a job is spared. One known to be idle is removed also if its container shows nothing; one in an unknown state is then kept, logged and tried again until the backstop below (docs/19 §2.6). When the job finishes, the `--ephemeral` runner exits, the container exits, and the generic audit reap path (Section 3) cleans it up — container exit is the completion signal, so no busy-state plumbing is needed for the deleted pool (both webhook matching and busy-sync are pool-row-bound). Job-history rows of a deleted pool are cascade-deleted with the pool row, so post-delete closes are benign no-ops. An idle runner whose stop hangs is not tried again but counted as busy, as it may take a job (docs/25 §4.2).
- **Registration cleanup without pool credentials**: the supervisor makes no provider calls for drained runners; the ephemeral runner self-deregisters at exit, and the ghost sweep (docs/20) backstops anything that died ungracefully.
- **Lifetime backstop (docs/25 §4.4)**: draining pools are tracked in an in-memory draining set and checked every cycle by the hung-runner logic — every container still running in such a pool, whatever state its runner is taken to be in, is force-terminated at the deleted pool's `max_runner_lifetime_seconds`, or at `DefaultDrainBackstop` (6h) when the pool set none, counted from the job's start, else the adoption, else the spawn. The entry retires once the pool's last container is gone.
- **Restart / out-of-band deletes (docs/25 §4.5)**: the reconciler's removed-pool detection always drains **gracefully** — supervisor restarts mid-drain and manual row deletes converge to the safe path (idle terminated now, busy spared under the backstop) without durable drain bookkeeping. An explicit hard drain via the RPC supersedes any in-flight graceful drain.
- **Web (docs/25 §4.7)**: the pool Config tab carries a danger-zone **Delete Pool** action opening a confirmation dialog that shows the idle/busy runner split, with any runners in an unknown state, and a drain-vs-terminate radio; graceful drain is preselected when busy or unknown runners exist, terminate otherwise (docs/25 §8.2).

## 4. Target Pool Replenisher & Quota Saturation

- **Replenisher**: Compares the count of active, idle runners for each pool against desired targets. If the active count drops below the target, it schedules new idle containers.
- **Saturation Handling**: When the `Total Allowed Runners` limit is reached, the supervisor queues provisioning requests internally until active containers terminate, preventing host resource depletion.
- **Complete Runner Cleanup (Reaping)**: The supervisor deletes the container write layers and any temporary volumes of exited containers.
- **Hung Job Auto-Termination**: The supervisor force-terminates any **busy** runner whose job exceeds the pool's `max_runner_lifetime_seconds`, measured from first busy assignment (job pickup) — never from container spawn. Idle standbys are never lifetime-terminated. A runner of unknown state after a restart has a deadline, the limit (6h in a pool without one) after its adoption, at which it is looked into: a job there starts the limit, and otherwise the provider is asked to delete its registration. Where it cannot answer, a runner that shows a waiting agent is kept as idle, and any other is stopped in a pool with a limit and kept in one without (docs/19 §2.6). See **[docs/23](23-runner-lifetime-busy-anchoring.md)**. The stop cancels the job and reports it (docs/18 §3.9), which can take up to 30s, so these runners are stopped in parallel after the reconcile cycle has released the provisioning lock: webhook and container-event spawning goes on. The control loop itself waits for the stops, so its periodic work (demand polling, queue draining, `min_idle_runners` convergence) pauses for up to about 30s. During that wait the readiness heartbeat limit is raised from 30s to 60s, and the heartbeat is refreshed when the stops return. Until a stop returns, the runner stays tracked as busy. The job-history `timeout` row is written before the stop, so the runner's own report cannot overwrite it.

## 5. Managed Renovate Cron Scheduler

For repositories configured with `renovate: enabled: true`, the supervisor extends its lifecycle capabilities beyond listening for runner jobs:
- **Cron Ticking**: The supervisor parses the configured `cron_schedule` and registers it in its internal job ticker.
- **Task Execution**: When the cron fires, the supervisor generates a fresh installation token for the repository (or Gitea/Forgejo instance) and spawns an ephemeral `renovate/renovate` task container instead of a runner container.
- **Self-Termination**: The Renovate container fetches the repo, creates dependency PRs, and exits. The Reaping engine cleans it up identical to runner containers.

## 6. Graceful Image Updates

To ensure environments are kept up-to-date securely:
- **Manual checks**: an admin asks for a check per pool ("Check for Updates"), which compares the local image digest with the registry's. There are no periodic checks and no automatic pulls.
- **Manual pulls**: "Pull Update" calls `PullImage`, which starts the pull in the background and returns. The pull is capped at 15 minutes. A pool has at most one pull running; a second request while it runs starts nothing. A pool that names no image pulls the default, like the spawn path.
- **Pull status**: `ListImageUpdates` is the source of truth. A pool is `available` (an update was found), `pulling` (until the pull has really ended), `pulled` or `failed`, the last with a reason in `error`. Viewers can read it, so it is never the daemon's own text, which can carry signed URLs, host paths and proxy addresses: the error is sorted into disk space, registry refusal (authentication or rate limit), permission denied on the Docker host, image not found or no access, network or timeout, or else a pointer to the service log. The log keeps the full error with tokens, URL userinfo and URL query strings redacted. The state is in memory only: a supervisor restart forgets it, so no pool stays `pulling` after one, and a new check finds the update again.
- **Web UI feedback**: while a pull runs, the Web UI polls the list every 2 seconds, so the pool page shows "Pulling..." with the button disabled, also after a reload. It polls only then, so an unattended page does not keep its session alive: an open tab picks up a pull started elsewhere when it becomes visible or its window gets focus. Polling does not run while the page is hidden, and stops on an expired session or after a minute of requests failing in a row, counted from the first failure. A pull the page can no longer follow is not shown as running: the pool page and the dashboard say that its state is unknown because the supervisor can't be reached, and offer "Refresh". Refreshing, or returning to the page, asks again; the first successful answer shows the real state. On success the pool page says the image is up to date and the dashboard and Settings notifications drop it; on failure they show the reason and offer the pull again. An error from the request itself is shown too.
- **Notification lifecycle**: a pool holds at most one notification or pull result. A successful pull resolves the notification it started from; a flag recorded while the pull is in flight for a different digest survives completion and stays dismissable (RUN-158). Dismissing during a pull removes the notification, not the pull. The next check replaces the stored result; a check that was still reading digests when a pull of the same image succeeded reads them again, and if another pull succeeds during that second read, it stores nothing and asks to check again.
- **Shared images**: pools naming the same image share it on the host (spellings that name the same reference count as the same image, such as with and without `:latest`), so a successful pull also settles the other pools' notifications and failed results for it, under the same rule. If two pools pull it at once and one succeeds, the other does not report a failure.
- **First pull vs. updates**: an image that was never present on the host is fetched on demand by the spawn path (pull-if-missing, docs/02 §3.1). This flow only handles *updates* to an image that is already present; spawns never re-pull a present tag.
- **Non-Disruptive Handoff**: a pull does not touch running containers. Running jobs finish on the old image, and idle runners keep it too until they are replaced (a pull does not recycle them). Runners provisioned after the pull use the new image.

## 7. Shutdown Protocol

A supervisor restart must never interrupt a job. On `SIGTERM` or `SIGINT`, the
daemon runs the configured **shutdown mode**. The mode is set by
`SUPERVISOR_SHUTDOWN_MODE` (config key `shutdown-mode`, NixOS
`services.runnero.settings.shutdown-mode`) and read at boot:

| Mode | Runner containers on shutdown | Use for |
|---|---|---|
| `detach` (default) | Left running and registered, idle and busy alike | Restarts, upgrades, `nixos-rebuild switch`, Compose recreates |
| `drain` | Idle runners are deregistered and removed; busy runners, and those in an unknown state, get up to `shutdown_timeout_seconds` to finish, then are force-terminated | Decommissioning a host |

**Both signals behave the same.** `SIGTERM` is what systemd, `docker stop`
and orchestrators send. `SIGINT` (`Ctrl+C` on a foreground daemon) follows the
same mode, so an interactive stop cannot kill runners by surprise either.
There is no signal-specific immediate-kill path. To get rid of runners at
once, stop them through the UI/API (`TerminateRunner`, pool delete) or with
`docker rm -f`.

**The web server stops first, in both modes.** The daemon stops listening, on
its own port and on the Tailscale listeners, before the pool controller shuts
down. A drain needs nothing from them: the paused controller ignores webhook
events, and the drain sees a finished job by auditing the containers.

- Every open server stream (`WatchPools`, `WatchRunners`, `WatchDashboard`,
  `StreamRunnerLogs`, a followed `StreamSupervisorLog`) is told to end, and
  ends cleanly. A live view would otherwise hold the HTTP stop open until its
  deadline. The web UI shows it as reconnecting and picks up after the next
  start, except the live supervisor log view: it keeps asking for the previous
  start's log file and stays "Offline".
- A connection that has sent no request yet (a browser's preconnect, a port
  probe) is closed, not waited for.
- Stopping the listeners gets at most 5s. Requests still being answered then
  are cut off. Closing the Tailscale node is part of it: if that is not done in
  time, the shutdown moves on and leaves it to finish meanwhile.

So the time the HTTP stop takes never comes out of a drain's timeout.

**Why a config setting, not a CLI subcommand.** Shutdown is driven by
whatever signals the process (systemd, Docker, s6), so the behavior has to be
fixed before the signal arrives. A subcommand would need a control channel
into the running daemon, which does not exist. A boot-time setting works the
same under every service manager, and the opt-in is explicit: set it to
`drain`, restart once to load it, then stop.

### Detach shutdown (default)

```mermaid
sequenceDiagram
    participant OS as Operating System
    participant SV as Supervisor Engine
    participant RC as Runner Containers

    OS->>SV: SIGTERM / SIGINT
    SV->>SV: End open streams, stop HTTP server and Tailscale (at most 5s)
    SV->>SV: Pause control loop, wait for in-flight reconcile cycle (bounded)
    Note over SV,RC: No deregistration, no container stop or removal
    SV->>OS: Exit cleanly (code 0), within 10s
    Note over RC: Jobs keep running
    OS->>SV: Start (next lifetime)
    SV->>RC: Boot adoption (§2): rebuild tracking from com.runnero.* labels
```

1. End the open streams and stop the HTTP server and the embedded Tailscale
   node.
2. Pause the control loop, so no new reconcile cycle or container-event reap
   starts. Cancel background work (scheduled reconciles, pool drains, idle
   recycles). Wait, bounded by the 10s budget, for it and for an in-flight
   cycle to finish. A container stop cut off this way leaves its runner
   counted as running, for the next boot to adopt; no removal is recorded
   for it (docs/28 §5.2).
3. Mark the controller stopped and log the busy, idle and unknown counts left
   running.
4. Exit. Nothing is deregistered, stopped or removed.

**Persisted state.** Adoption needs nothing beyond what is always durable:
the container labels (§2), the database (pools, tombstones, open
`job_history` rows), and the forge's registrations. No extra state is written
on the way out.

**What the next boot restores (§2):**

- **Tracking and pool targets.** Adopted containers are tracked from the
  first audit on. Those not busy count toward `min_idle_runners`, so nothing
  is double-spawned.
- **Busy classification.** Adopted runners start in an unknown state. The
  forge listing shows which are idle and which busy before any scaling
  decision (docs/19 §2.3). If that listing is unavailable right after boot,
  they stay unknown: scale-down, pool drains, pool edits and a drain shutdown
  do not treat them as idle (docs/19 §2.6).
- **Job history.** Boot recovery (docs/21 §5.4) leaves the open rows of
  adopted runners open. The busy→idle transition or the reap of the exited
  container closes them with the real outcome, so a job spanning a restart
  stays one row. Only rows whose container is gone are closed as
  `interrupted`.
- **Lifetime limits.** An adopted runner of unknown state is looked into
  `max_runner_lifetime_seconds` after its adoption (6h in a pool without a
  limit), and stopped only as docs/19 §2.6 says. A job seen on an adopted
  runner is timed from the start of its open job row, so one that started before
  the restart is still bounded from then (docs/23 §4.4.1).
- **Ghost sweep.** Adopted runners are tracked, so the sweep never touches
  them (docs/20). Registrations whose containers died during the outage are
  swept as usual.
- **Engine ownership.** Strict mode (docs/33 §3.5) adopts the instance's own
  containers: their pools exist in this database. Containers of foreign pools
  stay untouched, as before.

Runners whose job finished during the outage have exited (one job per
container). The first audit reaps them and records the outcome. If the
supervisor stays down for a long time, idle runners stay registered and keep
taking jobs. That is intended: the runners do not need the supervisor to run
a job.

**Service managers.** Runner containers are children of the Docker engine,
not of the supervisor process. Stopping the supervisor's unit or container
cannot kill them. Under systemd they live in Docker's cgroups, not
`runnero.service`'s, which the NixOS VM test checks (docs/39 §7). Before
detach mode, a Compose stop only left runners alive by accident: s6-overlay
and `docker stop` SIGKILLed the daemon before its drain finished. Under
systemd the drain finished, and every `nixos-rebuild switch` killed the jobs
on the host.

### Drain shutdown (opt-in)

```mermaid
sequenceDiagram
    participant OS as Operating System
    participant SV as Supervisor Engine
    participant GP as Git Provider API
    participant RC as Runner Containers

    OS->>SV: SIGTERM / SIGINT (shutdown-mode: drain)
    SV->>SV: End open streams, stop HTTP server and Tailscale (at most 5s)
    SV->>SV: Pause pool replenishing loop, cancel background work except pool drains
    SV->>GP: Deregister & terminate IDLE runners
    SV->>SV: Meanwhile give the drains of deleted pools time to finish
    SV->>RC: Stop unknown-state runners whose container shows no job
    SV->>RC: Allow ACTIVE runners to complete (up to shutdown_timeout_seconds)
    Note over SV,RC: Default: 300s, configurable via app_settings
    loop Check every 5s
        SV->>RC: Poll active container count
        RC-->>SV: Container exits (job finished)
    end
    alt All runners exited
        SV->>OS: Exit cleanly (code 0)
    else Timeout exceeded
        SV->>RC: Force-terminate remaining containers
        SV->>OS: Exit cleanly (code 0)
    end
```

**Runners in an unknown state.** A runner adopted after a restart that nothing
has shown to be idle or busy yet (docs/19 §2.6) gets the same wait and timeout
as a busy one. The shutdown looks into its container when the wait starts and
at every poll, and stops it early once that shows no job. The provider refusing
to delete its registration keeps it waiting. When every such runner is shown
idle and nothing else is running, the shutdown ends without waiting.

**Idle runners that just got a job.** A runner believed idle may have picked up
a job since its state was last synced. The provider then refuses to delete its
registration as busy (RUN-182): the runner is marked busy and waited for like
the others, under the same timeout, even if its container does not show the job
yet. Any other deregistration error leaves a runner known to be idle to be
stopped at once. The timeout, a cancelled shutdown and the final
force-terminate pass stop it whatever the provider says, and a runner that a
hard pool deletion could not stop is not waited for.

**Deleted pools.** A pool drain still running (docs/25 §4.2) is given time to
finish, so a hard delete stops its busy runners instead of waiting for their
jobs. The idle runners of other pools are stopped meanwhile. The wait lasts at
most `shutdown_timeout_seconds`, and ends early enough to leave the last 30s of
the daemon's shutdown budget, the time one runner stop may take, for what
follows. A drain still running then is cancelled, and the shutdown stops what
is left itself: idle runners, and after a hard delete the busy ones too, all at
once. No runner stop is waited for before the next step, so one the engine hangs
on delays no busy runner's stop. Its runner stays tracked for the next start,
and the shutdown reports that it ran out of time. Idle stops run eight at a
time, so eight hanging at once hold back the other idle ones. The time spent
waiting counts against `shutdown_timeout_seconds`, so it does not extend the
budget.

The signal cancels the other background work. A stop it cuts off leaves its
runner tracked, and the drain shutdown stops it like any other.

The daemon's shutdown budget in drain mode is `shutdown_timeout_seconds` plus
30s for the final force-terminate pass (one runner stop) plus 10s for the HTTP
stop (at most 5s of it) and the idle runners: 340s by default. A timeout of 0
or less means the default. The Settings page and onboarding accept 30 to
3600s. The service
manager's stop timeout must cover it: the NixOS module raises
`TimeoutStopSec` to 6 minutes in drain mode (docs/39 §3.4). Compose needs a
`stop_grace_period` at least that long, or `docker stop` SIGKILLs the drain
partway. The reference `docker-compose.yml` sets `stop_grace_period` from
`SUPERVISOR_STOP_GRACE_PERIOD` (default `30s`, enough for `detach` mode);
with `SUPERVISOR_SHUTDOWN_MODE=drain` set it to `6m` or more.

Idle runners are deregistered and stopped **in parallel** (at most 8 at a
time), so draining idle runners costs about one stop, not one per runner. An
idle runner exits within 1–2s of `SIGTERM` (docs/04 §3, RUN-306). A runner
with a job takes longer: it cancels the job and reports it before exiting
(docs/18 §3.9), so every container stop waits up to 30s before SIGKILL
(RUN-319). The final force-terminate pass for runners still busy at the
deadline stops **all** of them concurrently (unbounded, RUN-335): it runs in the
post-drain headroom, and batches would overrun it. The idle pass stays bounded at 8.

> **Note**: The per-pool `max_runner_lifetime_seconds` continues to apply independently during normal operation — a busy runner's job exceeding its lifetime is force-killed regardless of shutdown state (busy-anchored per docs/23). The `shutdown_timeout_seconds` setting only governs the maximum wait during a drain shutdown.

> **Ghost registrations**: no shutdown path can deregister runners whose containers died ungracefully (OOM kills, `docker kill`, host power loss bypass the agent's trap and `--ephemeral` cleanup). The audit loop sweeps such orphaned registrations via the provider's deregistration API — see **[docs/20-ghost-runner-sweep.md](20-ghost-runner-sweep.md)**.

## 8. Pool Operational Diagnostics & Intent Tracking

To provide full observability into the background reconciliation engine, `orchestrator.PoolController` tracks operational intent, health state, and reconciliation failure diagnostics per pool:
- **Operational Intent**: What the control loop is currently attempting (e.g. *"Maintaining 1 warm idle runner"*, *"Spawning warm standby runner..."*, *"Retrying credential validation..."*).
- **Health State Machine**: `Healthy` (targets fulfilled), `Provisioning` (actively spawning/warming), `Degraded` (reconciliation/auth/engine error), `Paused`.
- **Diagnostic Error Capturing**: Captures and categorizes error messages (e.g. credential decryption failure, Git provider 401, Docker engine out-of-memory) and pushes updates to the web UI in real-time.

For the complete technical specification, state machine diagrams, and UI components, see **[docs/16-pool-operational-state-and-diagnostics.md](16-pool-operational-state-and-diagnostics.md)**.
