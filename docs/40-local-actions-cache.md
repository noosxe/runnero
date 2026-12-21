# 40. Transparent Local Actions Cache

| | |
| :--- | :--- |
| Related | docs/02 (architecture) · docs/03 (lifecycle, shutdown) · docs/05 (security & isolation) · docs/18 (runner image) · docs/33 (engine ownership) · docs/39 (NixOS module) · docs/backup-and-recovery |
| Touches | new `internal/actionscache` (cache server, interceptor), new `cache-proxy` subcommand, `internal/orchestrator` (cache container lifecycle, spawn link), `internal/db` (one migration), `proto/api.proto`, pool wizard, pool detail and settings pages, `Dockerfile` (one label), `src/entrypoint.sh` (CA trust) |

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
- **The cache can never be the reason a job fails or loses its logs.** Every
  failure degrades to a cache miss or to GitHub's own service.
- One repository or branch cannot read or poison another's entries: the access
  rules are GitHub's.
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
   in the pool**. Availability matters far more than for a plain cache.
2. **The runner's own process must trust the certificate.**
   `NODE_EXTRA_CA_CERTS` covers the JavaScript actions only. The runner is
   .NET and uses the system store. Without the CA there, its calls to the
   results host fail (`PartialChain`). With the CA in the system store, they
   succeed.
3. **Docker can redirect one container, dynamically, and undo it by itself.**
   A link alias on a user-defined network
   (`EndpointSettings.Links: ["<cache>:results-receiver.actions.githubusercontent.com"]`)
   is served by Docker's embedded DNS to the linking container only. The
   prototype confirmed that the name:
   - resolves to the cache container while it is attached to the network;
   - follows it to a new IP after a recreate;
   - **resolves to GitHub again as soon as the cache container is stopped,
     removed or detached**, and also when it never existed.
4. **Clients tolerate a dead cache but not a hung one.** With an untrusted
   certificate, the toolkit retried five times and reported a miss after about
   28 s. With a frozen cache container, the restore was still waiting after
   100 s. A sick interceptor must therefore be removed from the path.
5. **GitHub enforces write permissions in the token.** Since June 2026,
   low-trust triggers get a
   [read-only cache token](https://github.blog/changelog/2026-06-26-read-only-actions-cache-for-untrusted-triggers/)
   for the default branch, and since September a workflow can set
   [`cache-mode`](https://github.blog/changelog/2026-09-10-control-github-actions-cache-access-with-cache-mode/).
   A local server that honors the scopes in the token gets these rules too. One
   that scopes by branch name alone would bring the poisoning hole back.

## 4. Decision

- Each cache-enabled pool gets one **cache container**, created and supervised
  by the supervisor. It runs the supervisor's own binary with a new
  `cache-proxy` subcommand and nothing else.
- Runners of that pool are spawned with a **link alias** that points the
  results host at the cache container.
- The cache container terminates TLS for that one hostname with a certificate
  from a **per-pool CA that can only sign that hostname**. It answers the three
  cache RPCs and proxies everything else to GitHub.
- The cache API is **implemented in Go in this repository** (§6).
- If the cache container is unhealthy, it is taken out of DNS and jobs talk to
  GitHub directly.

```mermaid
graph LR
    subgraph Host
        subgraph PN["Pool network (Docker bridge)"]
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
| Supervisor restart or upgrade | Cuts logs and status updates of every running job. This breaks the promise of the `detach` shutdown (docs/03 §7) that a restart never interrupts a job | No effect |
| Exposure to jobs | Untrusted code talks to the process that holds the Docker socket, the database and the GitHub credentials | Untrusted code talks to a non-root process with no socket, no database and no credentials |
| NixOS | The daemon runs on the host: it would need port 443 on a bridge address and a firewall opening for containers | An ordinary container on the pool network. No host port, no firewall rule |
| Compose | The supervisor container must join every pool network | Nothing changes |
| Disabling | Needs a change to every runner | Stop the container; DNS reverts by itself |
| Cost | None | One small extra container per enabled pool |

The single-binary design is kept: the container runs the same CGO-free static
binary.

**Image.** The supervisor builds the image from its own executable: a
small archive (the binary, plus an empty data directory owned by the service
UID) sent to the engine with the image-load API and tagged
`runnero-cache:<binary digest>`. The base is empty, so there is no shell or
package manager in it. CA roots for the connection to GitHub are compiled in
(`golang.org/x/crypto/x509roots/fallback`).

This was preferred over pulling `runnero-supervisor:<version>` because it needs
no registry, cannot drift from the running supervisor, and works for the NixOS
build and for local development builds, neither of which has a matching
published image. If the engine's architecture differs from the supervisor's
(a remote `docker-host`), the feature reports itself as unsupported on that
engine.

**One per pool, not one per host.** The container then belongs to exactly one
pool and one network, so pool isolation is structural and does not depend on
mapping source addresses to pools. A pool deletion removes its cache with it. A
repository served by two pools keeps two separate caches.

### 5.2 Container definition

| Aspect | Value |
| :--- | :--- |
| Name | `runnero-cache-<owner prefix>-<pool id>`: stable across pool renames, distinct per supervisor instance |
| Labels | `com.runnero.role=actions-cache`, `com.runnero.owner`, `com.runnero.pool-id`, `com.runnero.config-hash`. **Not** `com.runnero.managed`, which the runner audit and the exited-container prune select on |
| User | Non-root (10000:10000) |
| Hardening | Read-only root filesystem, `cap_drop: ALL`, `no-new-privileges`, PID and memory limits, no published ports, no Docker socket |
| Mounts | One named volume, `runnero-cache-<owner prefix>-<pool id>` |
| Networks | A managed network of its own at start; the pool network once healthy (§5.4) |
| Restart policy | `unless-stopped`, so it survives a host reboot without the supervisor |

Port 443 needs no capability: Docker sets
`net.ipv4.ip_unprivileged_port_start=0` in container network namespaces.

Ownership follows docs/33: the supervisor only touches cache containers and
volumes whose pool exists, or has a tombstone, in its own database.

### 5.3 Redirection

At spawn, the runner's endpoint on the pool network gets the link alias if all
of these hold; otherwise the runner is spawned exactly as today:

- the pool has the cache enabled and is a GitHub.com pool;
- the pool network is a user-defined bridge (not `none`, `host` or the default
  `bridge`);
- the runner image carries the label `com.runnero.runner.extra-ca=1`, which
  says that its entrypoint can install the CA (§5.5). An older or custom image
  without it never gets redirected, because its log uploads would fail.

The link names a container that need not exist, so spawning does not depend on
the cache container.

| Alternative | Why not |
| :--- | :--- |
| `ExtraHosts` | Pins an IP for the life of the runner. A recreated cache container breaks the logs of every running job, and there is no way back to GitHub |
| Network alias on the cache container | Affects every container on the network, including pools that share it and have the cache off |
| DNS server on the pool network | Another service in the path of all name resolution |
| `HTTPS_PROXY` | Sends all HTTPS traffic of all tools through the proxy, and changes the environment that workflows see |

Docker has deprecated links on the **default** bridge, with removal scheduled
for Engine 30. Links on user-defined networks
[remain supported](https://docs.docker.com/engine/network/links/) and are the
form used here. If they were ever removed, the alias would stop resolving and
jobs would go to GitHub.

### 5.4 Health and the fail-open gate

The name must resolve to the cache container only while it works. The pool
network attachment is the switch:

1. The supervisor creates the container on its own managed network, gives it a
   certificate (§5.5) and waits for a health check.
2. When healthy, it connects the container to the pool network. The alias
   starts to resolve.
3. Every 10 s it runs `cache-proxy health` in the container. The check does a
   full TLS request over loopback and reads the index. After two failures in a
   row, the supervisor kills the container, so that clients see closed
   connections and not a silent hang. It recreates the container detached and
   attaches it again once healthy, with exponential backoff.
4. A watchdog inside the process does the same check and exits on failure or
   when its certificate has expired. This covers the time when the supervisor
   is down. Between restarts, the name resolves to GitHub.

**Upgrades.** A new binary or a changed limit changes the config hash, and the
container is replaced. On `SIGTERM` the process keeps serving, answers new
lookups as misses, waits up to 10 s for running transfers and exits. The
new image is loaded before the old container is stopped, so the gap is short,
and the toolkit keeps retrying a failed call for about 28 s. A transfer that is
cut off ends as a miss or an unsaved cache.

**Shutdown** (docs/03 §7). In `detach` mode the cache container keeps running
with the runners. In `drain` mode it is removed after the last runner.

### 5.5 TLS and trust

**CA per pool.** Enabling the cache creates an ECDSA P-256 CA for the pool. Its
certificate has a **critical name constraint** that permits only
`results-receiver.actions.githubusercontent.com`, and a path length of 0. Even
with the CA key, nobody can impersonate another host to a runner: in the
prototype, a leaf for `api.github.com` from the same CA was rejected
(`permitted subtree violation`). A `*.githubusercontent.com` wildcard would not
work anyway, since it does not match a name with one more label.

| Item | Where it lives | Lifetime |
| :--- | :--- | :--- |
| CA private key | Supervisor database, encrypted at rest like every credential (docs/05 §5). Never in an image, an environment variable, a volume or the cache container | 2 years |
| CA certificate (public) | Database. Passed to each runner of the pool at spawn | 2 years |
| Leaf private key | Generated **inside** the cache container and stored in its volume (`0600`). It never leaves the container | 30 days |
| Leaf certificate | Signed by the supervisor from a signing request that it reads and answers over the exec channel (§5.6) | 30 days, renewed after 15 |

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
   one;
3. exports `NODE_USE_SYSTEM_CA=1` as a second path for Node. A workflow that
   sets its own `NODE_EXTRA_CA_CERTS` still trusts the cache through the system
   store. The runner's Node 24 supports it;
4. checks that the runner's store accepts the results host. If the certificate
   is rejected, the container exits **before** it registers, so no job can land
   on it and the pool's diagnostics show the reason.

These steps do nothing when the variable is absent. The image change is limited
to this block and the label.

### 5.6 Control channel

The supervisor controls the cache container through **Docker exec** and has no
network path to it: `cache-proxy health | stats | purge | csr | install-cert`.
Each command talks to the running process over a Unix socket inside the
container.

The Docker API is the one channel that exists in every deployment shape: the
NixOS daemon, the Compose container, a remote engine. No admin endpoint is
reachable from a job. The cost is that a Docker API proxy in front of the
engine (README, security notes) must additionally allow exec, volumes, image
load and network connect/disconnect. If it does not, enabling the cache fails
with a message that names the missing permission.

### 5.7 Passthrough

Requests that are not handled locally go to the real results host, which the
cache container resolves normally because it has no alias. The proxy is
`net/http/httputil.ReverseProxy` with these rules:

- The upstream is a constant. No part of the request selects the destination.
- Method, path, query, headers and body are forwarded unchanged and streamed in
  both directions, without buffering or a size limit.
- WebSocket upgrades are supported. An upgrade request through the prototype
  got the same answer from GitHub as a direct one.
- The certificate of the upstream is always verified.
- Responses, error statuses included, are returned as they are. If GitHub is
  unreachable, the client gets a 502, which both clients treat as retryable.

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

**Recommendation: implement it in Go.** The hard part of this feature is the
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
for each readable scope, the job's own ref first, then the others: exact `key`,
prefix of `key`, then each restore key as a prefix, newest entry first.
`version` must always be equal.

### 7.2 Blobs

Upload and download URLs point back at the same hostname:

```
https://results-receiver.actions.githubusercontent.com/_runnero/cache/<id>?sig=<capability>
```

The runner already resolves and trusts this name, so no second hostname,
certificate or port is needed. If the cache container goes away in between, the
request reaches GitHub and gets a 404 (checked for `GET` and `PUT`), which ends
as a miss or an unsaved cache.

- **Upload:** the subset of the Azure Blob API that the clients use: `Put Blob`,
  `Put Block` and `Put Block List`. The toolkit uploads 64 MiB blocks, eight at
  a time. Blocks are streamed to disk and kept as separate files. The block
  list only fixes their order, so finalizing copies nothing.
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
| Token cannot be verified (unknown issuer, signing keys unreachable, claims missing) | The call is **forwarded to GitHub**, which decides itself. Nothing is served or stored locally |
| Index unreadable during a lookup | Forwarded to GitHub |
| Quota or disk limit reached after eviction | `CreateCacheEntry` answers `ok: false` with a reason. One warning in the job log, no retries, job continues |
| Upload interrupted | The client warns; the reservation expires |
| Entry evicted between lookup and download | An open file stays readable; otherwise 404, a warning and a miss |
| Cache container stopped, crashed or being replaced | DNS goes back to GitHub. Retries succeed against GitHub or the new container |
| Cache container hung | Removed from DNS after about 20–30 s (§5.4). Requests already in progress wait at most that long |
| Supervisor down | No effect |
| CA rejected in the runner | The runner does not register (§5.5) |

`FinalizeCacheEntryUpload` follows its `CreateCacheEntry`: a reservation made at
GitHub is finalized at GitHub.

The runner treats uploads to the results service as best effort, so an
interruption can delay or lose log lines but does not change a job's result.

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

### 8.1 Token verification and scoping

Every cache RPC carries the job's runtime token, a JWT signed by GitHub:

- **Signature:** RS256 only, against the keys that
  `https://token.actions.githubusercontent.com` publishes. Keys are cached for
  10 minutes. An unknown key ID triggers a refetch, at most every 30 s. If the
  endpoint is unreachable, the last good keys are used for up to 24 h.
- **Checks:** `iss` is exactly that issuer; `exp` is required and `nbf`
  respected, with 60 s of clock leeway.
- **Repository:** `repository_id`. The numeric ID survives renames and cannot
  be taken over by a new repository with the same name.
- **Scopes:** the `ac` claim, a list of refs with permission bits (1 read,
  2 write). A job reads only from scopes with the read bit and writes only to
  the scope with the write bit. The request itself cannot name a scope.

Because the grants come from GitHub, GitHub's rules apply without being
implemented a second time: own branch, base branch and default branch are
readable, `refs/pull/N/merge` is isolated, low-trust triggers are read-only,
and `cache-mode` is honored. The environment variable `ACTIONS_CACHE_MODE` is
ignored, because a job can change it.

There is **no setting to skip verification**.

The claim names come from falcondev's verifier, which self-hosted users run
against GitHub.com. They are not part of GitHub's documentation. If they change,
verification fails and calls fall through to GitHub. The first implementation
step is to confirm them with a real token (§10).

### 8.2 Threats

The attacker is a job with root in its own container.

| Attempt | Outcome |
| :--- | :--- |
| Read or poison another repository's or branch's entries | Not possible without a token for that repository and ref |
| Overwrite an existing entry of its own ref | Refused: entries are immutable |
| Poison entries of its own writable ref | Possible, as on GitHub. A fork PR can write only to its own merge ref |
| Use a valid token from an unrelated repository | Works only in that repository's own namespace, bounded by quotas |
| Guess or replay blob URLs | 256-bit capability, bound to one object and direction, short-lived |
| Impersonate the results host to another runner on the bridge | Needs the leaf key, which only the cache container has |
| Use the CA against other hosts | The job sees only the public certificate; the CA cannot sign other names |
| Fill the disk | Bounded per repository and per pool, plus a free-space floor (§9.2) |
| Exhaust connections or memory | Limits per client address, bounded buffers, container memory and PID limits |
| Exploit the cache server | Gains a non-root process with an empty filesystem, no credentials for GitHub and no Docker access. It would see this pool's tokens and live logs while there, and could tamper with this pool's cache |
| Use the proxy to reach internal services | The upstream is a constant |

**Pools with Docker access.** A job in an `allow_docker` pool controls the host
(docs/05 §4). It can read every cache volume and key, so scoping and pool
isolation do not hold against it. That is no new exposure, but the cache adds a
new thing to tamper with that outlives the job. The toggle shows a notice in
such pools.

**Fork pull requests.** The rules are GitHub's: a fork PR can read the base
branch's entries. As on GitHub, caches must not contain secrets.

**Interception itself.** For enabled pools, the cache container sees decrypted
traffic to the results service, including runtime tokens and the live log if it
uses this host. Everything stays on the host that runs the job. This is the
reason for keeping the component small and unprivileged.

### 8.3 Logging

Structured logs on stdout, collected by Docker:

- **Info:** saves, hits, misses, evictions and purges with repository, ref,
  size and duration; certificate changes; health transitions.
- **Debug:** cache keys, and method and status of passed-through requests.
- **Never:** `Authorization` headers, tokens or token claims beyond repository
  and ref, query strings, request or response bodies, key material. The
  leakage tests (docs/05 §5) are extended to the CA key and to this log.

Enabling, disabling, changing limits, purging and rotating the CA write entries
to `audit_logs`.

## 9. Storage and configuration

### 9.1 Layout

Each pool's volume holds an SQLite index and the blobs:

```
index.db              entries, uploads, access times
blobs/<id>/<n>        blocks of finished entries, in order
uploads/<id>/<block>  blocks of running uploads
pki/                  leaf key and certificate
```

A named volume was chosen over a directory in the supervisor's data directory.
The supervisor often runs in a container itself and does not know the host path
of its data directory, so it could not mount it into another container. A volume
also keeps the cache out of the way of the database and its backups. It is
stored under the engine's data root.

The index lives next to the blobs, not in the supervisor's database, so the two
cannot get out of step and the cache works while the supervisor is down. On
start, blobs without an index row and rows without blobs are removed. A corrupt
index is deleted together with the blobs, and the cache starts empty.

### 9.2 Quotas and eviction

| Limit | Default | Scope |
| :--- | :--- | :--- |
| Pool size | 50 GiB | Per pool, configurable |
| Repository size | 10 GiB | Per repository in a pool; GitHub's default |
| Unused for | 7 days | Per entry since the last hit; GitHub's rule |
| Entry size | 10 GiB | Fixed; the toolkit's own limit |
| Free-space floor | 10 % of the filesystem | Fixed |

Running uploads count toward the limits as they grow. When a limit is reached,
the least recently used entries are removed: first within the repository that
exceeds its share, then in the pool. One busy repository therefore cannot push
out the others beyond its own share. If eviction cannot make room, the save is
refused.

### 9.3 Backup and recovery

- Cache volumes are **not backed up**. Losing one costs one miss per key.
- The database snapshot contains the settings and the encrypted CA key. After a
  restore, a CA that does not match the running cache container is detected at
  the first reconcile, and the container gets a new leaf certificate.
- docs/backup-and-recovery gets a short section that says so.

### 9.4 Settings

| Setting | Where | Default |
| :--- | :--- | :--- |
| `actions_cache_enabled` | Pool | off |
| `actions_cache_max_bytes` | Pool | global default |
| Default pool size, repository size, retention | Global (`app_settings`) | §9.2 |

They are ordinary database settings, edited in the UI and covered by the YAML
export and import. There are no new environment variables. One migration adds
the two pool columns and a `pool_cache_ca` table (pool, certificate, encrypted
key, created, expires).

### 9.5 API and UI

New RPCs: `GetPoolCacheStatus` (viewer), `PurgePoolCache` and `RotatePoolCacheCA`
(admin). The pool create and update messages gain the two fields. Statistics
come from `cache-proxy stats` during the reconcile cycle.

- **Pool wizard, Runner Specs step:** a "Local Actions cache" checkbox with the
  size limit, next to Docker access. It names the two consequences from §7.4
  and §8.2 where they apply. It is disabled, with the reason, for non-GitHub
  pools and unsupported networks.
- **Pool detail, new "Cache" tab:** state (serving; starting; bypassed, with the
  reason), usage against the limit, hit rate and bytes served in the last 24 h,
  usage per repository, and the entries with ref, size and last use. Admins can
  purge the pool, one repository or one entry.
- **Settings, Global Constraints:** default pool size, repository size and
  retention, and a list of all pools with their cache state and usage.
- **"No cache traffic" hint:** shown when a healthy cache saw no request to the
  results host although jobs ran. It means that GitHub changed the hostname or
  that the runner image is too old.

Disabling the cache detaches and removes the container at once, for running
jobs too, and keeps the volume for 24 h in case it was a mistake. Deleting the
pool deletes both.

## 10. Rollout and testing

### 10.1 Deployment

| | Change |
| :--- | :--- |
| Compose | None. The cache container is a sibling created through the mounted Docker socket |
| NixOS module | None in `nix/module.nix`: no port, firewall rule or unit |
| Runner image | CA block in the entrypoint and the `com.runnero.runner.extra-ca` label. Images derived from it inherit both |

**Enabling** affects runners spawned from then on. Idle runners that are already
waiting keep using GitHub's cache until they have run their job.

**Upgrade order** does not matter. A new supervisor with an old runner image
does not redirect and says so on the Cache tab ("Pull Update" fixes it). A new
runner image with an old supervisor sees no variable and does nothing.

**Rollback** to a supervisor without this feature leaves the cache containers
running, and existing runners keep using them. New runners go to GitHub. The
release notes give the command that removes containers and volumes by the
`com.runnero.role` label.

**Checking that it works.** Run a workflow with a cache step twice:

- the second run logs `Cache hit for: <key>`, and the save and restore speeds
  in the step log are those of the local disk;
- the Cache tab shows the entry and the hit;
- `gh cache list` does **not** show the entry;
- with step debug logging on, the logged URL contains `/_runnero/cache/`.

### 10.2 Tests

| Level | Covers |
| :--- | :--- |
| Unit | Matching order, scopes and permission bits, token checks with a test key set (wrong issuer, expired, `none` and HS256 algorithms, unknown key, missing claims), capabilities, quotas and eviction, block assembly, crash recovery of the index, CA constraints, log redaction. Fuzz tests for the block list, range headers and Twirp bodies |
| Orchestrator, mocked Docker API | Spawn with and without the link for each condition in §5.3, attach only when healthy, kill and detach when not, adoption after a restart, ownership rules, removal with the pool |
| Entrypoint, `make test-scripts` | CA installation, an existing `NODE_EXTRA_CA_CERTS`, no-op without the variable, exit before registration on rejection |
| Integration, real Docker, new `make test-cache` | The real runner image, the `cache-proxy` binary and a fake results host. Runs the unmodified `@actions/cache` for save, restore, miss and restore keys, the runner's connection check for .NET trust, a WebSocket through the proxy, and the failure table in §7.3, including a frozen container |
| E2E, Playwright | Toggle, Cache tab, purge and viewer restrictions against the mock Docker engine, which gains the exec, volume, image-load and network calls. It cannot test DNS or TLS, which is why the integration level exists |
| NixOS VM test | Image load from the packaged binary, and the container reaching the attached state offline |

**Simulating GitHub.** The fake results host implements the passthrough side:
health, log metadata calls, a WebSocket echo and a cache service that records
what reaches it. A small issuer publishes a key set and signs runtime tokens
with chosen claims. The upstream, issuer and root overrides that this needs are
in a test-only build (build tag), so the shipped binary cannot be pointed at
another issuer.

**To confirm first**, with one real job on GitHub.com, before the rest is
built:

1. the claims and scope order of a real runtime token for `push`,
   `pull_request`, a fork PR and `pull_request_target`;
2. the host of the live-log WebSocket;
3. sccache with its GitHub Actions backend, in the current and an older release
   (§7.4).

### 10.3 Implementation split

1. Cache server and interceptor (`internal/actionscache`), with unit tests.
2. Runner image trust.
3. Container lifecycle, PKI, spawn link and the integration suite.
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

## 12. Open questions

1. **Pools with Docker access.** Allow the cache with a notice (recommended: it
   adds no privilege, and the wizard preselects Docker access), or refuse it there?
2. **Interception on the log path** (§3, finding 1). It is inherent to the
   network-level approach. Is opt-in per pool with automatic fallback to GitHub
   acceptable?
3. **Defaults:** 50 GiB per pool, 10 GiB per repository, 7 days unused.
4. **Storage location.** Named volumes only for the first version
   (recommended), or a configurable host path as well, for hosts whose Docker
   data root is on a small disk?
5. **Cold start.** One miss per key after enabling (recommended), or copy
   entries from GitHub's cache on the first miss? Copying is possible but makes
   the server fetch and store data from the internet on behalf of a job.
