# 40. Transparent Local Actions Cache

| | |
| :--- | :--- |
| Related | docs/02 (architecture) · docs/03 (lifecycle, shutdown) · docs/05 (security & isolation) · docs/18 (runner image) · docs/33 (engine ownership) · docs/39 (NixOS module) · docs/backup-and-recovery |
| Touches | new `internal/actionscache` (cache server, interceptor), new `cache-proxy` subcommand, `internal/orchestrator` (cache container and pool network lifecycle, spawn link; `ContainerProvider` and the Docker `APIClient` gain network inspect, connect, disconnect and remove, exec, volume and image-load methods; `EnsureNetwork` takes labels and options), `internal/provider/github` (repository lookup by ID), `internal/db` (one migration), `proto/api.proto`, pool wizard, pool detail (`PoolDetailTab` gains `"cache"`, with its route) and settings pages, `src/entrypoint.sh` (CA trust and probe) |

## 1. Problem

Runner containers are ephemeral, so every job starts with an empty disk.
Workflows make up for that with `actions/cache` and the caching built into the
`setup-*` actions, which store archives in GitHub's cache service. On a
self-hosted runner that means every job downloads and uploads its caches over
the internet connection of the host, although the data was produced on the same
machine minutes earlier. The repository's 10 GB cache allowance is shared with
everything else, too.

A cache next to the runners fixes both, but the runner gives no way to
configure one. It assigns `ACTIONS_RESULTS_URL`, `ACTIONS_CACHE_URL` and
`ACTIONS_RUNTIME_TOKEN` from the job message for every step, after the step
environment is merged
([`NodeScriptActionHandler.cs`](https://github.com/actions/runner/blob/v2.339.1/src/Runner.Worker/Handlers/NodeScriptActionHandler.cs),
[`ContainerActionHandler.cs`](https://github.com/actions/runner/blob/v2.339.1/src/Runner.Worker/Handlers/ContainerActionHandler.cs)),
so container environment variables cannot override them. Two upstream proposals
to allow it were closed unmerged
([actions/runner#3411](https://github.com/actions/runner/pull/3411),
[actions/runner#3906](https://github.com/actions/runner/pull/3906)).

## 2. Goals and non-goals

### Goals

- `actions/cache`, `setup-*` caching and other actions built on
  `@actions/cache` use local storage with **no workflow change**.
- **A cache problem must not fail a job.** Every failure degrades to a cache
  miss or to GitHub's own service (the one exception is in §7.4).
- **Logs are put at risk as little as possible.** The cache container sits in
  the path of the runner's log uploads, which are best effort. Planned changes
  leave no gap in that path. A crash can cost a running job a piece of its log
  or a step summary (§5.5).
- Only the pool's own repositories are served, and one repository or branch
  cannot read or poison another's entries: the access rules are GitHub's.
- Opt-in per pool, off by default, and it can be turned off at once.
- Works the same in the Compose and the NixOS deployment, with no new
  published port, firewall rule or host dependency.

### Non-goals

- Mounting cache folders or volumes into runners. That assumes what runs
  inside the job.
- Patching or forking the runner binary (§11).
- Artifacts, job logs and everything else on GitHub's results service. They
  pass through unchanged.
- Gitea, Forgejo, GitHub Enterprise Server and GHE.com. The feature is
  GitHub.com only.
- Sharing one cache between hosts, or object storage backends.
- Package registry mirrors or a Docker registry mirror.
- Serving jobs that run on GitHub-hosted runners (§7.4).

## 3. Findings that shape the design

These were checked against `actions/runner` v2.339.1, `@actions/cache` 6.3.0
and falcondev's cache server v10.1.0, and with a throwaway prototype: the
unmodified toolkit and the runner's own connection check, in the published
runner image, on Docker Engine 29.10.

1. **The results host is not only a cache host.** `@actions/cache` v2 calls
   `results-receiver.actions.githubusercontent.com`, but so does the runner
   itself: `Runner.Worker` creates step logs, job logs, step summaries and
   step status updates there
   ([`ResultsHttpClient.cs`](https://github.com/actions/runner/blob/v2.339.1/src/Sdk/WebApi/WebApi/ResultsHttpClient.cs)),
   and may hold a WebSocket for the live log. DNS cannot separate the two, so
   intercepting the cache puts the interceptor on the **log path of every job
   in the pool**. The runner's uploads there are best effort: a piece that
   cannot be delivered is dropped (§5.5). Availability matters far more than for
   a plain cache.
2. **The runner's own process must trust the certificate.**
   `NODE_EXTRA_CA_CERTS` covers the JavaScript actions only. The runner is
   .NET and uses the system store. Without the CA there, its calls to the
   results host fail (`PartialChain`). With the CA in the system store, they
   succeed.
3. **Docker can redirect one container, dynamically, and undo it by itself.** A
   link alias on a user-defined network (`EndpointSettings.Links:
   ["<cache>:results-receiver.actions.githubusercontent.com"]`) is served by
   Docker's embedded DNS to the linking container only. The prototype confirmed
   that the name:
   - resolves to the cache container while it is attached to the network;
   - follows it to a new IP after a recreate;
   - **resolves to GitHub again as soon as the cache container is stopped,
     removed or detached**, and also when it never existed.
4. **Clients tolerate a dead cache but not a hung one.** With an untrusted
   certificate, the toolkit retried five times and reported a miss after about
   28 s. With a frozen cache container, the restore was still waiting after
   100 s. A sick interceptor must therefore be removed from the path.
5. **GitHub puts write permissions into the token.** Since June 2026,
   low-trust triggers get a
   [read-only cache token](https://github.blog/changelog/2026-06-26-read-only-actions-cache-for-untrusted-triggers/)
   for the default branch, and since September a workflow can restrict access
   further with
   [`cache-mode`](https://github.blog/changelog/2026-09-10-control-github-actions-cache-access-with-cache-mode/).
   A local server that honors the scopes in the token gets the first rule too.
   One that scopes by branch name alone would bring the poisoning hole back.
   Whether the token also carries `cache-mode` is not documented (§8.1).
6. **There is no network per pool today.** All runners share one bridge (§5.2).

## 4. Decision

- Each cache-enabled pool gets one **cache container**, created and supervised
  by the supervisor. It runs the supervisor's own binary with a new
  `cache-proxy` subcommand and nothing else.
- Each cache-enabled pool also gets its own **pool network**. Today all runners
  of all pools share the `runnero-supervisor` bridge; pools without the cache
  stay there (§5.2).
- Runners of that pool are spawned with a **link alias** that points the
  results host at the cache container.
- The cache container terminates TLS for that one hostname with a certificate
  from a **per-pool CA that can only sign that hostname**. It answers the three
  cache RPCs and proxies everything else to GitHub.
- Tokens are accepted only for repositories that belong to the pool (§8.1).
- The cache API is **implemented in Go in this repository** (§6).
- If the cache container is unhealthy, it is taken out of DNS and jobs talk to
  GitHub directly.

```mermaid
graph LR
    subgraph Host
        subgraph PN["Pool network (one per cache-enabled pool)"]
            R["Runner container<br/>link: results host → cache"]
            C["Cache container<br/>cache-proxy :443"]
        end
        V[("Volume<br/>index + blobs")]
        S["Supervisor"]
        E["Docker Engine"]
    end
    GH["results-receiver.actions<br/>.githubusercontent.com"]
    O["Other GitHub hosts"]

    R -->|"cache RPCs and blobs"| C
    R -->|"logs, artifacts, step status"| C
    C -->|"everything but cache calls"| GH
    C --- V
    R -->|"never intercepted"| O
    R -.->|"cache container absent: direct"| GH
    S -->|"create, attach, exec"| E
    E -.-> C
```

## 5. Architecture

### 5.1 Where the endpoint runs

| | Inside the supervisor process | Separate cache container (chosen) |
| :--- | :--- | :--- |
| Supervisor restart or upgrade | Interrupts logs and status updates of every running job. This breaks the promise of the `detach` shutdown (docs/03 §7) that a restart never interrupts a job | No effect |
| Exposure to jobs | Untrusted code talks to the process that holds the Docker socket, the database and the GitHub credentials | Untrusted code talks to a non-root process with no socket, no database and no credentials |
| NixOS | The daemon runs on the host: it would need port 443 on a bridge address and a firewall opening for containers | An ordinary container on the pool network. No host port, no firewall rule |
| Compose | The supervisor container must join every pool network | Nothing changes |
| Disabling | Needs a change to every runner | Stop the container; DNS reverts by itself |
| Cost | None | One small extra container per enabled pool |

The single-binary design is kept: the container runs the same CGO-free static
binary.

**Image.** The supervisor builds the image from its own executable: a small
archive (the binary, plus an empty data directory owned by the service UID)
sent to the engine with the image-load API and tagged
`runnero-cache:<binary digest>`. The base is empty, so there is no shell or
package manager in it. CA roots for the connection to GitHub are compiled in
(`golang.org/x/crypto/x509roots/fallback`).

- After the load, the supervisor compares the image ID with the digests of the
  archive it built, and creates containers by that ID, not by the tag.
- The image carries the `com.runnero.role=actions-cache` label. Images with this
  label and another digest are removed when the **last** pool of this supervisor
  has been moved to the new one, and again at every start, which catches
  leftovers of an interrupted upgrade. When the last pool turns the cache off,
  the current image is removed too. The engine refuses to remove an image that
  another supervisor's container still uses, and the removal is never forced.

This was preferred over pulling `runnero-supervisor:<version>` because it needs
no registry, cannot drift from the running supervisor, and works for the NixOS
build and for local development builds, neither of which has a matching
published image. If the engine's architecture differs from the supervisor's
(a remote `docker-host`), the feature reports itself as unsupported on that
engine.

**One per pool, not one per host.** A container then belongs to exactly one
pool: one volume, one CA, one list of repositories, and a pool deletion removes
all of it. A repository served by two pools keeps two separate caches.

### 5.2 Networks

Runnero has one runner network today: every runner of every pool is attached to
the shared `runnero-supervisor` bridge, and runners keep Docker's default
capabilities, `NET_RAW` included. A cache container on that bridge would be
reachable from every pool, by address and by name.

| | A. Own network per cache-enabled pool (chosen) | B. Only allow the cache on a network that one pool uses | C. Keep the shared bridge, rely on the token check |
| :--- | :--- | :--- | :--- |
| Who can reach a cache container | Runners of its own pool | Runners of its own pool | Runners of every pool |
| What separates pools | Docker's isolation between bridges, plus the token check | Same | Only the token check: a flaw in the server is open to every pool, and any pool can overload any cache |
| Spawn | Passes a network name. `RunnerConfig.Network` and `EnsureNetwork` already exist | There is no network setting per pool, so one has to be added and explained | Unchanged |
| Adoption after a restart | Unchanged: runners are found by label, not by network | Unchanged | Unchanged |
| Cost | One Docker network per enabled pool, and its cleanup | Manual setup by the operator | None |

**Decision: A.** It has the isolation of B without asking the operator
for anything. The token check in §8.1 is needed in all three cases and stays as
the second layer.

What A means in practice:

- **Name:** `runnero-pool-<owner prefix>-<pool id>`. Pools without the cache are
  untouched.
- **Labels:** `com.runnero.role=pool-network` (the egress network below:
  `cache-egress`), `com.runnero.owner` and `com.runnero.pool-id`. Today's
  `EnsureNetwork` sets only `com.runnero.managed` and finds networks by name.
  For the new networks it must also check the owner, and refuse a network of the
  same name that it does not own.
- **Switching over:** a runner's network is fixed when it is spawned. Turning
  the cache on or off is therefore a change of the spawn identity (docs/22
  §5.2): idle runners are recycled in the background, so the warm pool uses the
  new setting at once. Busy runners finish where they are.
- **Cleanup:** after the cache is turned off or the pool is deleted, the network
  is removed when its last container is gone. New runners use the shared bridge
  again.
- **Order:** creating, attaching and removing a pool's network, and turning its
  cache on and off, run under one lock per pool. Before a removal, the
  supervisor checks again under the lock that the cache is still off and the
  network is empty. A spawn that has chosen the network holds the lock until its
  container is created.
- **Repair:** `docker network prune` can remove a pool network while no
  container is attached to it. Every reconcile cycle compares the network's ID
  with the known one, creates a missing network again and attaches the cache
  container. Runners cannot be stranded, because a network with attached
  containers is not pruned. A spawn that comes first creates the network itself.
- **Address space:** Docker's default pools hold
  [31 bridge networks](https://docs.docker.com/engine/network/) for the whole
  engine, Compose projects included. If the network cannot be created, enabling
  fails with that reason and the pool keeps working as before. The remedy,
  `default-address-pools` with smaller subnets, goes into the user
  documentation.
- **Firewall rules on the host:** rules that an operator has written for the
  shared bridge, for example to block runners from the local network, **do not
  cover the new networks**. Runners of an enabled pool leave through the pool
  network, and the cache container through the egress network. Such rules have
  to be extended before the cache is turned on, or written for all of Docker's
  address pools. The toggle links to this part of the user documentation.
  Runnero itself has no egress rules, neither today nor with this feature.
- **Behavior change:** runners of an enabled pool can no longer reach runners of
  other pools by address. Nothing in runnero uses that: the supervisor only
  displays a runner's address and never connects to it.

**Within one pool**, a job can still spoof ARP on the bridge and take over the
cache container's address. It has no key for the certificate, so it cannot
impersonate the cache; it can only disturb the connections of other jobs in the
pool. It can do the same today by spoofing the gateway. Dropping `NET_RAW` from
runners would be a separate hardening.

**Egress network.** The container needs a way out before it is attached to the
pool network. It starts on one managed network, `runnero-cache-<owner prefix>`,
which has inter-container communication disabled
(`com.docker.network.bridge.enable_icc=false`), so the cache containers of
different pools cannot reach each other over it. In the prototype, two
containers on such a network could not connect to each other and could both
reach GitHub.

**No routing between the two networks.** The cache container is attached to
both, and Docker enables IP forwarding inside containers by default. It is
turned off explicitly with the sysctl `net.ipv4.ip_forward=0`, and the IPv6
equivalent where IPv6 is on, so a runner cannot use the container as a gateway.
With all capabilities dropped, the process cannot turn it on again.

### 5.3 Container definition

| Aspect | Value |
| :--- | :--- |
| Name | `runnero-cache-<owner prefix>-<pool id>-<random suffix>`. Runners do not link to this name but to a stable network alias (§5.4) |
| Labels | `com.runnero.role=actions-cache`, `com.runnero.owner`, `com.runnero.pool-id`, `com.runnero.config-hash`. **Not** `com.runnero.managed`, which the runner audit and the exited-container prune select on |
| User | Non-root (10000:10000) |
| Hardening | Read-only root filesystem, `cap_drop: ALL`, `no-new-privileges`, IP forwarding off (§5.2), no published ports, no Docker socket |
| Limits | 512 MiB memory (`GOMEMLIMIT` 400 MiB), 256 PIDs, 8,192 open files. File I/O runs on at most 64 threads, so slow disks cannot use up the PID limit |
| Mounts | One named volume, `runnero-cache-<owner prefix>-<pool id>` |
| Networks | The egress network at start; the pool network once healthy (§5.5) |
| Restart policy | **`no`**. A policy that restarts the container would also put it back on the pool network before anything has checked it. Only the supervisor starts cache containers, and a stopped one means GitHub |

The memory limit leaves room above an estimated 150 MiB at 1,024
connections with fixed-size copy buffers. The integration suite (§10.2)
measures it under load before the number is final.

Port 443 needs no capability: Docker sets
`net.ipv4.ip_unprivileged_port_start=0` in container network namespaces.

Ownership follows docs/33: the supervisor only touches cache containers,
networks and volumes whose pool exists, or has a tombstone, in its own
database.

### 5.4 Redirection

At spawn, the runner's endpoint on the pool network gets the link alias if all
of these hold; otherwise the runner is spawned exactly as today:

- the pool has the cache enabled and is a GitHub.com pool;
- the pool network exists;
- the runner image has passed the **CA probe** (§5.6). An image that cannot
  install the CA is never redirected, because its log uploads would fail.

The link points at a network alias,
`runnero-cache-<owner prefix>-<pool id>-<activation id>`, that the cache
container gets when it is connected to the pool network. The alias need not
exist at spawn, so spawning does not depend on the cache container. The
activation ID is random and new each time the cache is turned on for the pool.
Turning it off deletes the CA, so a runner that lived through "off and on again"
would not trust the new container; its old alias has no holder any more and
resolves to GitHub.

Two containers can hold the alias at once. The prototype went through the whole
sequence: with no holder the name resolved to GitHub, then to the first
container, to both, to the second one only, and to GitHub again.

| Alternative | Why not |
| :--- | :--- |
| `ExtraHosts` | Pins an IP for the life of the runner. A recreated cache container breaks the logs of every running job, and there is no way back to GitHub |
| Results host as a network alias on the cache container | Also affects runners that cannot trust the CA, and cannot be decided per runner |
| DNS server on the pool network | Another service in the path of all name resolution |
| `HTTPS_PROXY` | Sends all HTTPS traffic of all tools through the proxy, and changes the environment that workflows see |

Docker has deprecated links on the **default** bridge, with removal scheduled
for Engine 30. Links on user-defined networks
[remain supported](https://docs.docker.com/engine/network/links/) and are the
form used here. If they were ever removed, the alias would stop resolving and
jobs would go to GitHub.

### 5.5 Health, gaps and replacement

The attachment to the pool network is the switch: the name resolves to the cache
container only while it is attached.

**Start.** The supervisor creates the container on the egress network, installs
its certificate (§5.6) and list of repositories (§8.1), and waits until the
liveness and upstream checks below pass. Then it connects the container to the
pool network and tells it to open the volume (§9.1).

**Checks.**

| Check | How | On failure |
| :--- | :--- | :--- |
| Liveness | Every 10 s, `cache-proxy health` over exec: a TLS request over loopback, answered without touching the index, the disk or GitHub, on a reserved connection slot. 5 s timeout | After 3 failures in a row, the container is killed, so that clients see closed connections and not a silent hang. A hung container is out of the path after 30–45 s |
| Cache | Reported with liveness: index readable, volume writable. "Not opened yet" is a normal state and not a failure: a new container has it until the supervisor tells it to open the volume | **No kill.** The container switches to passthrough only: cache calls are forwarded to GitHub, logs keep flowing |
| Upstream | Every 30 s, a request to the results host from inside the container. **Any HTTP response** over a verified TLS connection counts as success, whatever its status, because the check is about the path and not about GitHub's health. It asks for `/health`, which the runner's own connection check uses and which answers 200 today, but does not depend on it | After 3 failures, the container is detached if the supervisor itself can reach the host. If neither can, GitHub or the connection is down and detaching would not help |

A watchdog inside the process runs the liveness check too and exits when it
fails or when the certificate has expired. This covers the time when the
supervisor is down.

**Flap limit.** After 3 kills or crashes within an hour, the pool is bypassed
for one hour, then two, up to 24. A job can use this to turn off the cache of
its own pool. That is the better outcome: without the limit, it could disturb
the logs of the pool's other jobs again and again.

An admin can end a pause early with **Retry now** on the Cache tab (§9.5). It
clears the pause, the backoff and the failure count of that pool, and the next
reconcile, which it triggers, starts a container under the usual checks. If the
container keeps failing, the pool is paused again, beginning with one hour.
Nothing is deleted. Without this action, only a restart of the supervisor would
end a pause, or turning the cache off and on, which deletes it.

**What a gap costs.** The runner treats uploads to the results service as best
effort
([`JobServerQueue.cs`](https://github.com/actions/runner/blob/v2.339.1/src/Runner.Common/JobServerQueue.cs)):

- Each request is tried up to four times, at least 10 s apart, after a 429, 502,
  503 or 504 and after most network errors, such as a reset or an unreachable
  host. "Connection refused" is not among them.
- An upload that still fails is dropped. The queue does not try it again.
- What follows depends on the job type. When the results service is only an
  addition to the older log service, the runner stops using it for the rest of
  the job after more than 3 exceptions, and later step summaries are lost. When
  it is the only log service, the runner keeps trying new uploads, but the
  dropped piece of the log is gone.

A job's result does not depend on any of this. Planned replacements must
therefore leave **no gap**, and unplanned failures as short a one as possible.

**Planned replacement** (new binary, changed limits, weekly renewal (§8.3), CA
rotation):

1. The supervisor waits until the pool has no busy runner. After 24 h it goes
   ahead at the next moment without a running cache transfer.
2. The new container starts on the egress network in **passthrough-only** mode.
   It does not open the volume. It has to pass the liveness and upstream checks.
3. It is connected to the pool network. Both containers now hold the alias, and
   a new connection can reach either. The old one works **unchanged**, cache
   included. The new one passes everything through and has no cache yet.
4. Right after that, the supervisor sends the old container `quiesce`. From this
   moment it starts no new cache work, finishes the transfers that are running,
   and writes the index out completely. After at most 10 s, **whatever the old
   process answers**, the supervisor disconnects it from the pool network, kills
   it, and waits until the engine reports it as stopped.
5. Only then does the supervisor record the new container as the holder of the
   volume and send it `open`. It takes over the content as untrusted input
   (§9.1) and starts to serve.
6. The old container is removed.

The engine, not the old process, is the proof that nobody else has the volume
open. A compromised container can therefore not change files behind the back of
the new one. It also means that the SQLite index only ever has **one process**
using it, so no locking between containers is needed.

**Cache calls during the switch.** The old container serves the cache until
step 4, the new one from the end of step 5:

| Call | Old container, step 3 | Old container, from `quiesce` | New container, until the volume is open |
| :--- | :--- | :--- | :--- |
| Lookup, create | Served | Forwarded to GitHub | Forwarded to GitHub |
| Finalize | Served | Served for an upload that is still running here, otherwise forwarded | Forwarded. If the upload began locally, this fails and the cache is not saved |
| Blob request | Served | Running transfers finish, new ones get a 503 | 503 with `Retry-After` |

Paths under `/_runnero/` are never forwarded. The toolkit tries a download once
more after 5 s. Capabilities are stored in the index, so the new container
honors those that the old one issued.

Step 1 makes such requests rare: there is no transfer in progress when the
replacement starts. In the worst case, one lookup becomes a miss or one cache is
not saved. The switch from step 4 to the end of step 5 takes at most 10 s for
the old container and at most 30 s for opening the volume (§9.1), and normally a
second or two.

New connections find a working container at every point. A request that is still
running on the old container after 10 s is cut, and so is a live-log WebSocket.
The runner reconnects the WebSocket and tries the request again.

**If the supervisor stops in the middle**, jobs are not affected: every
container that is attached passes logs through, and at worst the cache stays
closed until the supervisor is back. The state is then rebuilt from two sources:
the engine's list of containers with this pool's labels, and the **holder**, the
container ID that the supervisor writes to its database *before* it sends
`open`. What a container says about itself is not used. At every start, and in
every reconcile cycle, under the pool's lock:

**The table applies only to pools whose stored cache setting is on and that are
not paused by the flap limit.** A pool with the setting off goes to the deletion
in §9.5, whatever is running. For a paused pool, containers that are left are
removed, the volume stays, and nothing starts until the pause ends. Every start
of a container also waits for the backoff of the last failure, and a failed
check counts as a failure. Both timers are kept in memory, so a restart of the
supervisor clears them. After it, the Cache tab shows no "paused until" time but
the state of the new attempt.

| Found | Action |
| :--- | :--- |
| Only the holder is running, with the current configuration | Adopt it and send `open` again, which does nothing if the volume is open |
| Only the holder is running, with an old configuration | Start a replacement at step 1 |
| The holder and one other container with the current configuration (stopped in step 2, 3 or 4) | Check the new one and continue at step 3. If it does not pass, remove it; the holder stays |
| The holder is stopped or gone, one other container is running (stopped in step 4 or 5) | Remove the old one, check the new one, connect it if step 3 had not done so, and continue at step 5. If it does not pass, remove it and act as in the next row |
| No cache container is running, whether a holder is recorded or not (first start, unplanned failure, host reboot) | Remove stopped ones. Once the backoff has passed, start a new container as in step 2, connect it, and continue at step 5 |
| Anything else: more containers, or a running one while no holder is known, as after a database restore | Kill all of them, then act as in the row above |

**The first start follows the same rule:** the container is recorded as the
holder before it gets `open`. No path opens the volume without that record.

Every action can be repeated. `open` is sent only while the engine reports every
other container of this pool as stopped, so there is never a second process on
the volume.

**Unplanned failure.** When the process dies, its endpoint disappears and the
name resolves to GitHub at once. The supervisor sees the engine's `die` event
and starts a new container as in the table above, with exponential backoff.
Requests that were in flight fail; the toolkit retries for about 28 s and then
reports a miss.

**Shutdown** (docs/03 §7). In `detach` mode the cache container keeps running
with the runners. In `drain` mode it is removed after the last runner. After a
host reboot, the name resolves to GitHub until the supervisor has started a new
container.

### 5.6 TLS and trust

**CA per pool.** Enabling the cache creates an ECDSA P-256 CA for the pool, with
a path length of 0 and a **critical name constraint**:

- permitted DNS name: `results-receiver.actions.githubusercontent.com`;
- excluded IP ranges: `0.0.0.0/0` and `::/0`. A DNS constraint says nothing
  about IP addresses. Without the exclusion, both Go and OpenSSL accepted a leaf
  for an IP address from the prototype CA; with it, both rejected IPv4 and IPv6
  leaves.

Even with the CA key, nobody can impersonate another host to a runner: a leaf
for `api.github.com` was rejected as well. A `*.githubusercontent.com` wildcard
would not work anyway, since it does not match a name with one more label.

| Item | Where it lives | Lifetime |
| :--- | :--- | :--- |
| CA private key | Supervisor database, encrypted at rest like every credential (docs/05 §5). Never in an image, an environment variable, a volume or the cache container | 2 years |
| CA certificate (public) | Database. Passed to each runner of the pool at spawn | 2 years |
| Leaf private key | Generated by the cache process and kept **in memory only**. Every container has its own; nothing is left in the volume | Life of the container, at most 30 days |
| Leaf certificate | Signed by the supervisor (below) | 30 days, renewed after 15 |

**Signing.** The supervisor treats the signing request as untrusted. It checks
the request's own signature, takes **only the public key** (P-256 or it is
refused), and fills a fixed template: one DNS name, server authentication,
30 days, a random serial number. Requested names and extensions are ignored.

**Rotation.** Leaf renewal needs no restart. A new CA is created 60 days before
the old one expires. From then on, runners are given both certificates. The
leaf moves to the new CA once no runner spawned before the change is left. An
operator can force the same procedure from the UI.

**Runner trust.** The supervisor passes the CA certificates in
`RUNNER_EXTRA_CA_CERT` (base64 PEM; a public value). The `RUNNER_` prefix
survives the entrypoint's sudo re-exec (docs/18 §3.7). Before registration,
`entrypoint.sh`:

1. writes the certificates to `/usr/local/share/ca-certificates/` and runs
   `update-ca-certificates`: this covers the .NET runner, curl and most native
   tools;
2. exports `NODE_EXTRA_CA_CERTS`, extending the file if the image already sets
   one. This is the path that works for every Node version;
3. exports `NODE_USE_SYSTEM_CA=1`, for workflows that set their own
   `NODE_EXTRA_CA_CERTS`. The Node 24 that the runner ships supports it. A
   Node 20 that a workflow installs ignores it, so a tool on Node 20 that also
   replaces `NODE_EXTRA_CA_CERTS` does not trust the cache: its cache calls end
   as misses;
4. checks **offline** that the CA validates against the system store. This does
   not depend on the cache container, so it cannot pass only because the cache
   happens to be bypassed;
5. makes one request to the results host. A **certificate error** counts as
   rejected. A connection error or timeout is logged and ignored, because the
   cache may be down and the job can still run.

If step 1 or 4 fails or step 5 finds a rejected certificate, the container exits
with a dedicated code **before** it registers, so no job lands on it. To keep
that from becoming a crash loop, the supervisor spawns the pool's runners
without the link after 3 such exits in a row and shows the reason. It tries
again when the image or the CA changes.

These steps do nothing when the variable is absent.

**CA probe.** An image label would not be a safe signal: a derived image
inherits it, even if it replaces the entrypoint or is based on another
distribution. Instead, the supervisor asks the image. Once per image ID, it runs
a short-lived container with no network, the CA certificate and
`RUNNER_EXTRA_CA_PROBE=<nonce>`. The entrypoint does steps 1–4, prints a fixed
line with the nonce and exits. Any other output, a non-zero exit or 30 s without
an answer means "not supported": runners of that image use GitHub's cache, and
the Cache tab says why. Today's images fail the probe, as they should. An image
without `update-ca-certificates` fails it too; support for other distributions
can be added in the entrypoint later.

The probe container has the labels `com.runnero.role=ca-probe` and
`com.runnero.owner`, but not `com.runnero.managed`, so that it is never counted
or audited as a runner. It gets no registration token, no Docker socket and the
resource limits of the pool. It is removed after the answer, and leftovers are
removed at every start.

### 5.7 Control channel

The supervisor controls the cache container through **Docker exec** and has no
network path to it: `cache-proxy health | stats | purge | repos | csr |
install-cert | quiesce | open`. Each command talks to the running process over a
Unix socket inside the container.

**The answers are untrusted input**, because the process on the other end is
exposed to jobs. Output is read up to 1 MiB with a timeout and decoded against a
strict schema. Counters are range-checked, entry lists are paged (200 per page),
and keys, refs and repository names are limited in length, stripped of control
characters and always rendered as plain text. Nothing in an answer is used as a
path, an image, a command or a container name.

The Docker API is the one channel that exists in every deployment shape: the
NixOS daemon, the Compose container, a remote engine. No admin endpoint is
reachable from a job. The cost is that a Docker API proxy in front of the
engine (README, security notes) must additionally allow exec, volumes, image
load and removal, and network connect, disconnect and remove. These permissions
are needed **only once a pool enables the cache**; without one, the supervisor
makes none of these calls. If a permission is missing, enabling fails with a
message that names it.

### 5.8 Passthrough

Requests that are not handled locally go to the real results host, which the
cache container resolves normally because it has no link. The proxy is
`net/http/httputil.ReverseProxy` with these rules:

- **Fixed destination.** Scheme, host, `Host` header and TLS server name are
  constants. No part of the request selects the destination, proxy variables
  are ignored and redirects are returned, not followed.
- **Exact routing.** A request is handled locally only if its undecoded path is
  byte for byte one of the three RPC paths or starts with `/_runnero/` (§7.2),
  which is never forwarded. Everything else is passed on as received, without
  cleaning or decoding the path, so an odd spelling is GitHub's to answer.
- **Nothing added.** No `X-Forwarded-For`, `Via` or `Forwarded`. Hop-by-hop
  headers are handled as HTTP requires. Everything else, the query and the body
  are unchanged and streamed in both directions, without a size limit.
- **WebSocket upgrades** are supported. An upgrade request through the prototype
  got the same answer from GitHub as a direct one.
- The certificate of the upstream is always verified.
- **Errors.** Responses, error statuses included, are returned as they are. If
  GitHub is unreachable, the client gets a 502 with an empty body, which both
  clients retry. The error handler logs the kind of error and the path without
  the query, never the URL or headers: Go's default message can contain signed
  URLs.

**Connection limits.** 64 connections per client address and 1,024 in total, or
64 for each of the pool's maximum runners if that is more. Headers must arrive
within 10 s, idle connections close after 120 s, and a blob transfer that stands
still for 60 s is ended. Passed-through streams have no such limit.

`api.github.com`, `pipelines.actions.githubusercontent.com`, the job broker,
the blob storage hosts and the legacy cache host are never intercepted.

## 6. Build or reuse

[falcondev-oss/github-actions-cache-server](https://github.com/falcondev-oss/github-actions-cache-server)
is the mature open-source implementation: MIT, the v2 API, JWT verification,
scoping by repository and ref.

| | Implement in Go (chosen) | Run falcondev's server behind the interceptor |
| :--- | :--- | :--- |
| Licence | Own code | MIT, no obstacle |
| Runtime | In the existing binary | Rust since v10; a second image to pull, pin, scan and update for two architectures. It cannot be embedded |
| Still to be built here | Everything in this document | Everything except the cache API and storage: redirection, TLS, PKI, health gate, passthrough, UI. Its own passthrough does not fit, because it drops WebSocket upgrades and buffers each request body in memory |
| NixOS | Covered by the existing package | Another package or a container pull |
| Security review | About three RPCs, a blob endpoint and one storage backend | A larger surface: five storage backends, three database drivers, a management API, and an environment switch that turns off token validation |
| Release cadence | Follows runnero | Independent and fast: five minor or major releases from September to December 2026, one of them a rewrite in another language |
| Protocol changes at GitHub | Have to be followed here | Followed upstream |

**Decision: implement it in Go.** The hard part of this feature is the
interceptor, which is needed in both cases. What a second server would save is
small, and it would add a foreign runtime to the most exposed component. The
last row is the real cost. It is limited by the fallback to GitHub, by a test
against the real toolkit (§10), and by falcondev's code as a public MIT
reference for protocol details.

`github.com/golang-jwt/jwt/v5` is already in the module graph as an indirect
dependency and becomes a direct one. The Twirp messages are three small
protobuf pairs, generated with the existing `buf` setup.

## 7. Protocol

### 7.1 Cache RPCs

Served under `/twirp/github.actions.results.api.v1.CacheService/`, as JSON
(`@actions/cache`) and protobuf (for example sccache):

| Method | Local behavior |
| :--- | :--- |
| `CreateCacheEntry` | Reserves `(repository, scope, key, version)` and returns an upload URL. If the entry exists or an active upload holds it: Twirp `already_exists`, as GitHub does. Without write permission: a message starting with `cache write denied:`, which the toolkit reports as a warning |
| `FinalizeCacheEntryUpload` | Checks the block list and `size_bytes`, then publishes the entry in one transaction. Entries are immutable afterwards. If no local reservation exists, the call is forwarded (§7.3) |
| `GetCacheEntryDownloadURL` | Looks up the key, returns a download URL and the matched key, or `ok: false` |

Any other method on this service is passed through.

**Matching** follows
[GitHub's documented order](https://docs.github.com/en/actions/reference/workflows-and-actions/dependency-caching):
for each readable scope, in the order defined in §8.1: exact `key`,
prefix of `key`, then each restore key as a prefix, newest entry first.
`version` must always be equal.

### 7.2 Blobs

Upload and download URLs point back at the same hostname:

```
https://results-receiver.actions.githubusercontent.com/_runnero/cache/<id>?sig=<capability>
```

The runner already resolves and trusts this name, so no second hostname,
certificate or port is needed. The cache container answers every path under
`/_runnero/` itself. Only if there is no cache container at all does such a
request reach GitHub, which answers 404 (checked for `GET` and `PUT`). That ends
as a miss or an unsaved cache.

- **Upload:** the subset of the Azure Blob API that the clients use: `Put Blob`,
  `Put Block` and `Put Block List`. The toolkit uploads 64 MiB blocks, eight at
  a time. Blocks are streamed to disk and kept as separate files. The block
  list only fixes their order, so finalizing copies nothing.
- **Block IDs are data, never paths.** A block is stored under a number that the
  server assigns; the mapping from ID to number is in the index.
  [Azure's rules](https://learn.microsoft.com/en-us/rest/api/storageservices/put-block)
  apply: valid Base64, at most 64 bytes decoded, the same length within one
  upload, at most 4,000 MiB per block, and a repeated ID replaces the earlier
  block. Stricter than Azure:
  - at most 10,000 blocks per upload (a 10 GiB entry from the toolkit has 160);
  - a block list that names a block **twice**, or one that was not uploaded, is
    refused. Azure allows repeats, which would let a small upload claim a huge
    size; the toolkit does not use them;
  - the block list body is limited to 2 MiB, and XML entities and document types
    are refused.
- **Download:** `GET` and `HEAD`, with `Range` and `x-ms-range`. The toolkit
  uses a single plain `GET` for hosts outside Azure.
- **Capability:** 256 random bits, stored as a hash and valid for one upload or
  one entry and one direction. Upload capabilities end with finalize or after
  one hour without activity, download capabilities after one hour. The
  parameter is called `sig` because the toolkit masks that name in job logs.

### 7.3 Misses and failures

| Situation | Result for the job |
| :--- | :--- |
| No matching entry | Normal miss; the job builds and saves its cache |
| Token not accepted (§8.1): wrong type, repository not in the pool, claims missing, signing keys unreachable | The call is **forwarded to GitHub**, which decides itself. Nothing is served or stored locally |
| Index or volume fails | The container keeps running in passthrough-only mode: cache calls go to GitHub |
| Quota or disk limit reached after eviction | `CreateCacheEntry` answers `ok: false` with a reason. One warning in the job log, no retries, job continues |
| Upload interrupted | The client warns; the reservation expires |
| Entry evicted between lookup and download | An open file stays readable; otherwise 404, a warning and a miss |
| Cache container replaced as planned | No gap for logs. Cache calls go to GitHub and blob requests get a 503, normally for a second or two, and for at most 10 s plus 30 s (§5.5) |
| Cache container crashed or stopped | DNS goes back to GitHub. Cache calls are retried there; an entry that was found locally becomes a miss. A log piece in flight can be lost |
| Cache container hung | Killed after 30–45 s (§5.5). Requests in progress wait at most that long, then as for a crash |
| Supervisor down | No effect |
| CA rejected in the runner | The runner does not register. After 3 in a row, the pool's runners are spawned without the redirection (§5.6) |

`FinalizeCacheEntryUpload` follows its `CreateCacheEntry`: a reservation made at
GitHub is finalized at GitHub.

An interruption can delay or lose parts of the log and step summaries, but does
not change a job's result (§5.5).

### 7.4 What does not use the local cache

- **The legacy v1 cache host**, `artifactcache.actions.githubusercontent.com`,
  is not intercepted. GitHub announced its retirement for February 2025, and
  supported versions of `actions/cache` use v2. Old clients behave as they do
  today.
- **Container jobs, container actions and BuildKit** (`type=gha`) in pools with
  Docker access. Their containers are created on a different network and
  resolve the real host. They use GitHub's cache as today, for both save and
  restore, so they stay consistent.
- **Tools with a built-in list of root certificates** cannot be made to trust
  the CA. If such a tool calls the results service directly from the runner
  container, it gets a TLS error and does not fall back to GitHub. JavaScript
  actions are not affected. The current source of sccache, the best-known
  native client, uses the platform's trust store in addition to its built-in
  list, so it should work; older releases have to be checked (§10.2). The
  remedy is a pool with the cache off.

**Effects of a separate store**, which belong in the user documentation:

- Entries saved here are not visible to jobs on GitHub-hosted runners or in
  other pools, and theirs are not visible here. A workflow that saves in one
  place and restores in another with `fail-on-cache-miss: true` **fails**. This
  is the one case where enabling the cache can change a job's result, and the
  UI names it at the toggle.
- `gh cache list`, the Actions cache page and the REST API do not show or
  delete local entries.
- After enabling, the first run of each workflow misses once. Lookups are not
  sent on to GitHub on a miss: a hit there would make the action skip its save,
  and the local cache would stay empty for as long as GitHub's entry lives.

## 8. Security

### 8.1 Which tokens are accepted

Every cache RPC carries the job's runtime token, a JWT signed by GitHub. The
same issuer and keys also sign the **OIDC ID tokens** that workflows hand to
cloud providers and other third parties. "Signed by GitHub Actions" is therefore
not enough: a third party that receives an ID token must not be able to use it
here. And a runtime token of some unrelated repository, which anybody can get,
must not open a namespace in this pool.

A call is served locally only if **all** of these hold:

| Check | Rule |
| :--- | :--- |
| Signature | RS256 only. The header must name a `kid`, and the key with that ID must be an RSA key of at least 2,048 bits with `use=sig` |
| Issuer and time | `iss` is exactly `https://token.actions.githubusercontent.com`; `exp` is required and `nbf` respected, with 60 s of leeway |
| Token type | `scp` contains an `Actions.Results:<plan>:<job>` entry, which the [artifact client](https://github.com/actions/toolkit/blob/main/packages/artifact/src/internal/shared/util.ts) reads from the same token, and `aud` matches the value that runtime tokens carry. That value is a constant in the code once it is confirmed (§10.2). If it varies, for example by job, the code has an anchored pattern for it. ID tokens have an `aud` that the workflow chooses, and neither `scp` nor `ac` |
| Scopes | `ac` is present and well formed: a **string** that contains a JSON array of `{"Scope": string, "Permission": integer}`, with 1 to 32 entries, scopes of at most 1,024 bytes and permissions from 1 to 3 |
| Repository | `repository_id` is a **string** of digits, and the ID is on the pool's list |

Otherwise the call is forwarded to GitHub, which decides itself. Nothing is
served or stored locally.

**The pool's list.** The supervisor knows what a pool serves and installs the
numeric repository IDs over the control channel. IDs survive renames and cannot
be taken over by a new repository with the same name.

A pool targets either repositories or organizations, never both, but it can have
several of either (docs/14).

- **Repository pools:** the IDs of all targets, resolved when the targets change
  and refreshed as below, so a repository that was deleted and created again
  with the same name is picked up with its new ID. An unknown ID is not looked
  up. It only brings the next refresh of this pool forward, at most once every
  10 minutes.
- **Organization pools:** the list starts empty and grows on demand. When the
  container sees an unknown ID, it forwards the call and reports the ID. The
  supervisor looks up **that one ID** (`GET /repositories/{id}`, which returned
  the expected repository in a test) and accepts it if the owner's numeric ID is
  that of one of the pool's organizations. There is no listing of a whole
  organization, and so no paging. The first cache call of each repository goes
  to GitHub.

**The lookups must not become a weapon.** They use the pool's credential, whose
rate limit the pool also needs to register runners. An attacker can report any
number of IDs, through a compromised container or with tokens of repositories
they own.

- A rejected ID is remembered, and for how long depends on the reason. **Another
  owner**: 24 h. **Not found** (404): 10 minutes, doubled each time up to 2 h,
  because the repository may just not be part of the App installation yet. The
  supervisor keeps the last 1,000 rejections per pool, and the container the
  last 64.
- At most 10 lookups per minute and 60 per hour **for each credential**, shared
  by all pools that use it.
- No lookups while less than half of the credential's rate limit is left, or
  while GitHub is limiting it. An error is not a rejection: the ID may be
  reported again later.
- Accepted IDs are stored in the supervisor's database, so a restart or a new
  container does not repeat the lookups.

**Refresh.** The IDs on the lists of both kinds of pools are checked again, the
one that has waited longest first. The goal is once an hour for each. The checks
have their own limit of 120 per hour and credential, and the same floor of half
the rate limit. They are conditional requests, but in an active organization
most of them count anyway, because a repository's data changes with every push.
When the budget is not enough, **the interval grows and no repository is
skipped**: with 500 repositories, each is checked about every four hours. While
the floor is reached, checks pause and then go on where they stopped.

A repository that was deleted, transferred to another owner or removed from the
pool leaves the list with the check that finds this, and is no longer served. A
target that is removed in runnero leaves at once. Entries are purged 24 h later,
so a short loss of access does not empty the cache. Until the check, a
transferred repository can still use its own namespace in this pool, and nothing
else. At most 500 repositories can be on one pool's list.

**Permission.** The lookup needs only read access to repository metadata, which
every GitHub App has. The credential must be able to see the repository: an App
that is installed for selected repositories gets a 404 for the others, and they
keep using GitHub's cache. The Cache tab shows the number of rejected IDs.

**Signing keys** are cached for 10 minutes. An unknown key ID triggers a
refetch, at most every 30 s. If the endpoint is unreachable, the last good keys
are used for up to 6 h.

**Scopes and search order.** The permission bits are 1 for read and 2 for write.
A job writes only to the first scope in `ac` with the write bit. Lookups go
through the readable scopes in this order:

1. scopes that also have the write bit, in the order of the token. This is the
   job's own ref;
2. the other readable scopes, in the order of the token.

A read-only token has no scope of the first kind, so the order of the token
decides alone. The request itself cannot name a scope. A wrong order could only
change which of several permitted entries is found, never what is permitted.
Whether the token lists base branch before default branch is one of the points
to confirm (§10.2).

Because the grants come from GitHub, GitHub's rules apply without being
implemented a second time: own branch, base branch and default branch are
readable, `refs/pull/N/merge` is isolated, and low-trust triggers are read-only.

**`cache-mode`** is less clear. GitHub says that the cache service enforces it,
but not how the service learns the mode. The runner also passes it to actions as
`ACTIONS_CACHE_MODE`, and the toolkit skips the call by itself. That is a
convention, since a job can change the variable. If the mode turns out not to be
in the token's `ac` claim, the local cache could not enforce it against a job
that ignores the variable. This has to be settled before the feature ships
(§10.2).

There is **no setting to skip verification**. The names of the `ac` and
`repository_id` claims come from falcondev's verifier, which self-hosted users
run against GitHub.com. They are not part of GitHub's documentation. If they
change, calls fall through to GitHub. The first implementation step is to
confirm them with real tokens.

### 8.2 Threats

The attacker is a job with root in its own container.

| Attempt | Outcome |
| :--- | :--- |
| Read or poison another repository's or branch's entries | Not possible without a token for that repository and ref |
| Overwrite an existing entry of its own ref | Refused: entries are immutable |
| Poison entries of its own writable ref | Possible, as on GitHub. A fork PR can write only to its own merge ref |
| Use a token of a repository outside the pool, for example to flush the cache | Forwarded to GitHub, not served |
| Use an OIDC ID token | Fails the token type and scope checks, forwarded |
| Reach another pool's cache container | Different network (§5.2) |
| Guess or replay blob URLs | 256-bit capability, bound to one object and direction, short-lived |
| Escape the storage directory through a block ID | Paths are never built from client input (§7.2) |
| Declare more data than was sent, by listing a block many times | Refused: a block can be referenced once |
| Impersonate the results host to another runner on the bridge | Needs the leaf key, which only the cache process has |
| Get a certificate for another name | The signer ignores requested names; the CA cannot sign other names or addresses |
| Fill the disk or use up inodes | Bounded per upload, repository and pool, plus free-space and free-inode floors (§9.2) |
| Exhaust connections or memory | Limits per client address, bounded buffers, container memory and PID limits |
| Provoke failures so that the container is restarted all the time | Liveness does not depend on load or disk; the flap limit bypasses the pool (§5.5) |
| Use the flap limit to turn off the cache of its own pool | Possible for up to 24 h at a time. Jobs use GitHub's cache; the Cache tab shows the reason, and an admin can end the pause early |
| Use up the rate limit of the pool's credential with unknown repository IDs | One lookup per ID, remembered rejections and a fixed budget (§8.1) |
| Use the cache container as a gateway to other networks | IP forwarding is off (§5.2) |
| Attack the supervisor through statistics or cache keys | Strict decoding, size limits, plain-text rendering (§5.7) |
| Use the proxy to reach internal services | The upstream is a constant |

### 8.3 If the cache container is compromised

The most serious case is a flaw in the server that lets a job take over the
cache process. It would gain no Docker access, no GitHub credentials of the
supervisor and no way to other pools' caches. But the process sits in the path
of every job in the pool, and could:

- **read** the runtime tokens, logs and step summaries that pass through;
- **use those tokens** at the results service while they are valid: write cache
  entries at GitHub in the name of other jobs, and create or read artifacts of
  their runs;
- **swap artifacts**: GitHub answers with signed URLs, and the process could
  replace them, so that a job uploads to or downloads from another place. An
  artifact that a release workflow publishes is included;
- **forge or suppress** logs and step status;
- **serve poisoned caches** to every repository of the pool, and leave them in
  the volume for later.

This is why the component is small, unprivileged and separate, and why the
following belongs to the design:

- **One cache-enabled pool per trust domain.** Repositories that must not affect
  each other, such as public ones with fork PRs and a private release
  repository, belong in different pools, or in pools with the cache off. The
  user documentation says so, and the toggle links to it.
- **Weekly renewal.** The container is replaced at least every 7 days through
  the handover in §5.5, with a new leaf key. This ends a foothold in memory.
- **The volume is untrusted at start.** File names are numbers that the server
  chose, files are opened relative to the data directory without following
  symbolic links (`os.Root`), and anything that does not fit is deleted. The
  index is copied row by row into a fresh database (§9.1). The previous
  container has been stopped by the engine before this begins (§5.5). This
  protects the new process. It cannot recognize a poisoned entry.
- **Reset.** The purge dialog has an option that also replaces the container and
  rotates the CA. It starts over with an empty volume. This is the documented
  answer to a suspected compromise, and **the only thing that clears a poisoned
  volume**, short of turning the cache off. Upgrades and the weekly renewal keep
  the entries.

**Pools with Docker access.** A job in an `allow_docker` pool controls the host
(docs/05 §4). It can read and change every cache volume and the supervisor's
data, so scoping and pool isolation do not hold against it. The access is not
new, but the cache adds a new thing to tamper with that **outlives the job**: a
poisoned entry stays in the volume after the runner is gone. The toggle says
this in such pools.

**Fork pull requests.** The rules are GitHub's: a fork PR can read the base
branch's entries. As on GitHub, caches must not contain secrets.

**Consent.** Enabling the cache means that runtime tokens and job logs pass,
decrypted, through a container on this host. The toggle says so in these words.

### 8.4 Logging

Structured logs on stdout, collected by Docker:

- **Info:** saves, hits, misses, evictions and purges with repository, ref,
  size and duration; certificate changes; health transitions; forwarded cache
  calls with the reason.
- **Debug:** a short hash of the cache key, and method, path and status of
  passed-through requests.
- **Never:** `Authorization` headers, tokens or token claims beyond repository
  and ref, query strings, request or response bodies, key material. The
  leakage tests (docs/05 §5) are extended to the CA key and to this log.

Enabling, disabling, changing limits, purging, rotating the CA and ending a pause
early write entries to `audit_logs`.

## 9. Storage and configuration

### 9.1 Layout

Each pool's volume holds an SQLite index and the blobs:

```
index.db              entries, blocks, uploads, access times
blobs/<id>/<n>        blocks of finished entries
uploads/<id>/<n>      blocks of running uploads
```

A named volume was chosen over a directory in the supervisor's data directory.
The supervisor often runs in a container itself and does not know the host path
of its data directory, so it could not mount it into another container. A volume
also keeps the cache out of the way of the database and its backups. It is
stored under the engine's data root.

All names in the volume are numbers that the server assigns. No key material is
stored there.

The index lives next to the blobs, not in the supervisor's database, so the two
cannot get out of step and the cache works while the supervisor is down.

**Opening the volume.** The files come from a previous process that may have
been compromised (§8.3). That includes the bytes that SQLite itself parses: the
database and its write-ahead log. The old index is therefore never used in
place. Its rows are **copied into a fresh database**:

1. Only regular files with the expected names are considered. An index over
   512 MiB or a write-ahead log over 64 MiB is refused. The `-shm` file is
   deleted; SQLite builds it again.
2. The old index is opened with `_defensive=1` (a setting of the SQLite driver
   that runnero uses), `trusted_schema=OFF`, `cell_size_check=ON` and
   `mmap_size=0`. After a clean `quiesce` there is no write-ahead log. After a
   crash there is one, and SQLite replays it here.
3. **Before any table is read**, the content of `sqlite_schema` has to match the
   expected text exactly. Views, triggers, virtual tables or anything unknown
   mean that the index is refused.
4. Rows are read with fixed queries, checked for type, range and length, and
   written to a new database. The caps from §9.2 apply. A bad row is dropped.
5. The new database replaces the old one, and the cache starts to serve.

**This has a time limit of 30 s.** No blob is touched in it, so the time depends
on the number of rows and not on the size of the cache. In a test with the same
driver, copying 50,000 entries with 500,000 blocks took 0.6 s on a fast disk. If
the limit is reached or the index is refused, the old files are moved aside and
deleted in the background, and the cache **starts empty**. That costs one miss
per key, and the Cache tab says so. Passthrough works all the time.

Everything that depends on the files happens after that:

- **On use:** before a hit is returned, the entry's block files are checked for
  existence, type and size. If one is wrong, the entry is dropped and the lookup
  is a miss.
- **In the background**, at a limited rate: files without a row are deleted.
  Until this pass is complete, the free-space floor protects the disk, because
  the quota does not know these files yet.

What remains is a flaw in SQLite's own parser. The settings above are SQLite's
recommendation for untrusted files. An attacker who has one would gain what they
had before, a cache container without privileges (§8.3).

### 9.2 Quotas and eviction

| Limit | Default | Scope |
| :--- | :--- | :--- |
| Pool size | 50 GiB | Per pool, configurable |
| Repository size | 10 GiB | Per repository in a pool; GitHub's default |
| Unused for | 7 days | Per entry since the last hit; GitHub's rule |
| Entry size | 10 GiB | Fixed; the toolkit's own limit |
| Free floor | 10 % of space and 10 % of inodes | Fixed. The inode part is skipped on filesystems that report no inode count |
| Smallest charge | 64 KiB | Every block counts as at least this much, so many tiny blocks use up the quota and not the inodes |
| Entries | 20,000 per repository, 50,000 per pool | Fixed; the least recently used are evicted |
| Blocks | 500,000 per pool | Fixed; bounds the time to open the volume (§9.1). The least recently used entries are evicted |
| Running uploads | 128 per repository, 512 per pool | Fixed; further saves are refused |
| Keys | 512 characters, 10 per lookup | Fixed; the toolkit's own limits |

Running uploads count toward the limits as they grow. When a limit is reached,
the least recently used entries are removed: first within the repository that
exceeds its share, then in the pool. One busy repository therefore cannot push
out the others beyond its own share. If eviction cannot make room, the save is
refused.

### 9.3 Backup and recovery

- Cache volumes are **not backed up**. Losing one costs one miss per key.
- The database snapshot contains the settings and the encrypted CA key. After a
  restore, a CA that does not match the running cache container is detected at
  the first reconcile, and the container is replaced.
- docs/backup-and-recovery gets a short section that says so.

### 9.4 Settings

| Setting | Where | Default |
| :--- | :--- | :--- |
| `actions_cache_enabled` | Pool | off |
| `actions_cache_max_bytes` | Pool | global default |
| Default pool size, repository size, retention | Global (`app_settings`) | §9.2 |

They are ordinary database settings, edited in the UI and covered by the YAML
export and import. There are no new environment variables. One migration adds
the two pool columns, a `pool_cache_ca` table (pool, activation ID, certificate,
encrypted key, created, expires), a `pool_cache_repositories` table (pool,
repository ID, state, last checked) and the holder of each volume (pool,
container ID, §5.5).

### 9.5 API and UI

New RPCs: `GetPoolCacheStatus` (viewer), `PurgePoolCache`, `RotatePoolCacheCA`
and `RetryPoolCache` (admin). The `Pool` message gains the two fields.
Statistics come from `cache-proxy stats` during the reconcile cycle.

**An omitted field never turns the cache off.** `UpdatePool` replaces the whole
pool (docs/22 §5.1), and a plain proto3 `bool` cannot tell "off" from "not
sent". An older browser tab, a script or an old YAML file would then delete the
cache and its CA by accident. So:

- Both fields are `optional` in the protocol. Not set means unchanged in
  `UpdatePool`, and off with the default size in `CreatePool`. Responses always
  set them.
- In YAML they are pointers, like `pids_limit` today. When an import updates an
  existing pool, a missing key means unchanged. The export always writes them.
  An import in replace mode deletes all pools first, and with them their caches.
- Only an **explicit change of the stored value from on to off** leads to a
  deletion. The supervisor carries it out after the transaction has committed.
  If it is interrupted, or if the change came from the import command, the next
  reconcile finds a pool with the cache stored as off and resources that still
  exist, and finishes the job. A missing row or a failed read deletes nothing.
  The audit log records who made the change and how much was deleted.
- **The UI sends the two fields only if the user changed them in this form.**
  The last write wins in `UpdatePool` (docs/22), so a form opened before another
  admin turned the cache on would otherwise send its old "off" and delete the
  cache. "Changed" means different from the values the form was **opened** with,
  not from data that was refreshed in the background since. Ticking and
  unticking the box is no change. A client that sends an explicit "off" itself
  is taken at its word.

- **Pool wizard, Runner Specs step:** a "Local Actions cache" checkbox with the
  size limit, next to Docker access. When it is ticked, the text says that job
  logs and tokens pass through a container on this host (§8.3), that other
  runners do not see these entries (§7.4), and, for pools with Docker access,
  what that means. It is disabled, with the reason, for pools that are not on
  GitHub.com and when the engine cannot run the cache (architecture, missing API
  permission, no free network). When it is unticked for a pool that has a cache,
  it says how many entries and how much data saving will delete.
- **Pool wizard, Review step:** the cache is listed among the changed fields and
  in the summary. Turning it off shows the same deletion text again as a warning
  above the summary, because this is the last step before saving. The numbers
  are read when the form opens and again when this step opens, not at the moment
  of saving. They can be out of date by about one reconcile cycle or by the time
  the step stays open. That is accepted: saving deletes the whole cache whatever
  its size, and the audit log has the real numbers. If there are none, because
  the container is not running, the text says so and still announces the
  deletion.
- **Pool detail, new "Cache" tab:** state (serving; starting; bypassed, with the
  reason; updating, during a replacement), usage against the limit, hit rate and
  bytes served in the last 24 h, usage per repository, and the entries with ref,
  size and last use. It has loading, starting and empty states. While the cache
  is off, the tab is disabled with a hint, like the Renovate tab. Admins can
  purge the pool, one repository or one entry, and rotate the CA. These actions
  ask for confirmation and name the effect. While the pool is paused by the flap
  limit, the tab shows when the next attempt is due, and admins get a **Retry
  now** button (§5.5). It needs no confirmation because it deletes nothing. The
  audit log records who used it. `RetryPoolCache` is refused when the cache is
  off and changes nothing when there is no pause or backoff. Viewers see the
  same data without any of these actions (docs/35).
- **Settings, Global Constraints:** default pool size, repository size and
  retention, and a list of all pools with their cache state and usage.
- **"No cache traffic" hint:** shown when a healthy cache saw no request to the
  results host although jobs ran. It means that GitHub changed the hostname or
  that the runner image is too old.

Disabling the cache detaches and removes the container at once, for running jobs
too, and **deletes the CA key and the volume**. Nothing is kept for a later
re-enable: it would bring back entries that may be the reason for turning the
cache off, and all it would save is one miss per key. Deleting the pool does the
same.

## 10. Rollout and testing

### 10.1 Deployment

| | Change |
| :--- | :--- |
| Compose | None. The cache container is a sibling created through the mounted Docker socket |
| NixOS module | None in `nix/module.nix`: no port, firewall rule or unit |
| Runner image | CA block and probe in the entrypoint. A derived image has them unless it replaces the entrypoint, and the probe finds out |
| Docker engine | One network per enabled pool and one egress network |

**Enabling** recycles the pool's idle runners (§5.2). Jobs that are already
running keep using GitHub's cache.

**Upgrade order** does not matter. A new supervisor with an old runner image
does not redirect and says so on the Cache tab ("Pull Update" fixes it). A new
runner image with an old supervisor sees no variable and does nothing.

**Rollback** to a supervisor without this feature leaves the cache containers
running, and existing runners keep using them until the certificate expires. New
runners use the shared bridge and GitHub. The release notes give the command
that removes containers, networks, volumes and images by the `com.runnero.role`
label.

**Checking that it works.** Run a workflow with a cache step twice:

- the second run logs `Cache hit for: <key>`, and the save and restore speeds
  in the step log are those of the local disk;
- the Cache tab shows the entry and the hit;
- `gh cache list` does **not** show the entry;
- with step debug logging on, the logged URL contains `/_runnero/cache/`.

### 10.2 Tests

| Level | Covers |
| :--- | :--- |
| Unit | Matching order, scopes and permission bits, token checks with a test key set (wrong issuer or audience, expired, `none` and HS256, missing or unknown `kid`, a key without `use=sig`, missing or malformed `ac`, a repository outside the pool, **an OIDC ID token**), capabilities, quotas and eviction, block IDs with path parts, repeated blocks, crash recovery and hostile content of the volume (changed schema, triggers, oversized files, damaged write-ahead log, wrong block sizes, time limit reached), CA constraints **including IP addresses**, signing requests with extra names, exact routing, no added headers, log redaction. Fuzz tests for the block list, range headers, Twirp bodies and control answers |
| Orchestrator, mocked Docker API | Spawn with and without the link for each condition in §5.4, the pool network's creation, exhaustion, repair and removal, enabling and disabling in quick succession, repository lookups (budget per credential, both kinds of rejection, owner check, several organizations, a recreated repository, a refresh with 500 repositories, purge), the CA probe, attach only when healthy, kill, flap limit, the order of the handover, including an old container that does not answer (the volume is opened only after the engine reports it stopped), a supervisor stop after every single step of it and of a first start, every row of the recovery table, also with the cache off, paused and in backoff (no start), an early retry, and that no run ever has two holders, adoption after a restart, ownership rules, turning the cache off and on with a runner alive, image cleanup, no new API calls while no pool uses the cache |
| Server and import | `UpdatePool` and YAML without the cache fields leave the cache on; only a stored change from on to off deletes |
| Entrypoint, `make test-scripts` | CA installation, the probe, an existing `NODE_EXTRA_CA_CERTS`, no-op without the variable, exit before registration on rejection, no exit on a connection error |
| Integration, real Docker, new `make test-cache` | The real runner image, the `cache-proxy` binary and a fake results host. Runs the unmodified `@actions/cache` for save, restore, miss and restore keys, the runner's connection check for .NET trust, a WebSocket through the proxy, the failure table in §7.3, including a frozen container, a replacement under constant log traffic without a failed request, blob requests during the handover, no route between two pools or through the cache container, and memory and liveness under full load |
| E2E, Playwright | Toggle, deletion text in the Review step, a form opened before the cache was turned on and saved afterwards (the cache stays on), Cache tab, purge, retry and viewer restrictions against the mock Docker engine, which gains the exec, volume, image-load and network calls. It cannot test DNS or TLS, which is why the integration level exists |
| NixOS VM test | Image load from the packaged binary, the container reaching the attached state offline, and the "no route" test again, with the host firewall on and once with nftables, because Docker's isolation depends on the firewall backend |

**Simulating GitHub.** The fake results host implements the passthrough side:
health, log metadata calls, a WebSocket echo and a cache service that records
what reaches it. A small issuer publishes a key set and signs runtime tokens
with chosen claims. The upstream, issuer and root overrides that this needs are
in a test-only build (build tag), so the shipped binary cannot be pointed at
another issuer.

**To confirm first**, with one real job on GitHub.com, before the rest is
built:

1. the claims of a real runtime token for `push`, `pull_request`, a fork PR and
   `pull_request_target`: `ac` and its order, `repository_id`, `aud` (one value,
   or different per job?), `scp`, and how `cache-mode` shows up. Also whether
   the token carries an **owner ID**: organization pools could then check the
   owner directly, and the lookups in §8.1 would not be needed. Only claim names
   and structure are recorded, never a token;
2. an OIDC ID token from the same job, to prove that the checks in §8.1 tell the
   two apart;
3. whether jobs on GitHub.com use the results service as the only log service
   (`resultsServiceOnly` in the runner, set for jobs from the run service). It
   decides what a gap costs (§5.5);
4. the host of the live-log WebSocket, which the job message supplies;
5. sccache with its GitHub Actions backend, in the current and an older release
   (§7.4), including the block sizes it uses.

### 10.3 Implementation split

1. Cache server and interceptor (`internal/actionscache`), with unit tests.
2. Runner image trust and the CA probe.
3. Pool networks, container lifecycle, PKI, spawn link and the integration
   suite.
4. API, UI, E2E and user documentation. The feature becomes visible here.

## 11. Alternatives considered

- **Patching the runner binary**, so that a value for `ACTIONS_RESULTS_URL` set
  from outside survives. Used by falcondev and RunsOn. It has to be redone and
  verified for every runner release, requires self-update to be off, and fails
  silently.
- **A forked runner.** GitHub stops sending jobs to outdated runners, so a fork
  puts a third party's release schedule between GitHub and every pool.
- **A Node preload script** (`NODE_OPTIONS=--require`) that changes the variable
  inside each action. It would leave logs and TLS alone, but it injects code
  into every Node process of every job, including the workflow's own.
- **A shared cache volume in the runners.** Excluded by §2. It would also let
  jobs write to each other's caches without any check.

## 12. Decisions

1. **Network: a Docker network of its own for each cache-enabled pool** (§5.2).
   A cache container is then reachable only from its own pool. On the shared
   bridge, only the token check would separate pools. The cost is one of the
   about 30 networks that an engine has by default.
2. **Pools with Docker access: allowed, with a notice** (§8.3). The cache adds
   no privilege to jobs that already control the host, and the wizard preselects
   Docker access, so refusing it would exclude every pool with that default.
3. **Interception on the log path: accepted**, as opt-in per pool with automatic
   fallback to GitHub (§3, §5.5, §8.3). It is inherent to a solution without
   workflow changes or a runner patch. A crash can cost a running job a piece of
   its log, but not its result.
4. **Defaults: 50 GiB per pool, 10 GiB per repository, removal after 7 days
   unused** (§9.2). The last two are GitHub's own values, so workflows see the
   limits they know. The pool size bounds the use of the host's disk.
5. **Storage location: named volumes only in the first version** (§9.1). They
   need no host path, which a supervisor in a container does not know. The cost
   is that the cache is on the same disk as Docker's data root.
6. **Cold start: one miss per key after enabling**, with no import from GitHub's
   cache. An import would make the server fetch and store data from the internet
   on behalf of a job, to save a single miss.
