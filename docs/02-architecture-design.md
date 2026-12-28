# Architecture Design

This document describes the high-level architecture, directory structure, and core backend abstractions for the GitHub, Gitea & Forgejo Actions Runner AIO Supervisor.

## 1. System Architecture

The following diagram illustrates how the Supervisor manages the lifecycle of ephemeral runner containers and communicates with Git providers and the host container engine. Transport security for the Web Control UI and ConnectRPC API is terminated via an external reverse proxy (Caddy, Traefik) in front of the supervisor daemon (see [10-reverse-proxy-tls.md](10-reverse-proxy-tls.md)).

```mermaid
graph TD
    subgraph Users
        User[Browser / Developer]
    end

    subgraph Git Providers
        GH[GitHub Actions API]
        GT[Gitea Actions API]
        FJ[Forgejo Actions API]
    end

    subgraph Host Machine [Container Compose Stack]
        subgraph Supervisor Container
            SD[Supervisor Engine]
            CS[Cron Scheduler]
            WebUI[Web Control UI]
        end

        subgraph Database Container
            DB[(Database)]
        end

        subgraph Host Engine Socket
            Engine[Container Engine Socket]
        end

        subgraph Ephemeral Runner Containers
            R1[GitHub Runner - Repo A]
            R2[Gitea Runner - Repo B]
            R3[Forgejo Runner - Repo C]
        end

        subgraph Ephemeral Task Containers
            RV[Renovate Bot - Repo A]
        end
    end

    %% Communication Pathways
    User -->|Monitors & Configures| WebUI
    WebUI <-->|API Calls & Sync| SD
    SD <-->|Reads/Writes Pools Config| DB
    SD -->|1. Request Reg/Install Tokens| GH
    SD -->|1. Request Reg/Install Tokens| GT
    SD -->|1. Request Reg/Install Tokens| FJ
    CS -.->|Triggers Scheduled Tasks| SD
    SD -->|2. Container Engine API Call| Engine
    Engine -->|3. Spawn Ephemeral Container| R1
    Engine -->|3. Spawn Ephemeral Container| R2
    Engine -->|3. Spawn Ephemeral Container| R3
    Engine -->|3. Spawn Task Container| RV
    R1 -.->|4. Pulls & Executes Job| GH
    R2 -.->|4. Pulls & Executes Job| GT
    R3 -.->|4. Pulls & Executes Job| FJ
    RV -.->|4. Fetches Code & Creates PRs| GH
    R1 -->|5. Self-Terminates after 1 Job| Engine
    R2 -->|5. Self-Terminates after 1 Job| Engine
    RV -->|5. Self-Terminates after Run| Engine
    SD -.->|6. Audit & Prune| Engine
    SD -.->|7. Maintain Target Pools| DB
```

### 1.1 Deployment Shapes

The same daemon (one CGO-free binary with the SPA embedded via `web/embed.go`) ships in two shapes. Runners are always containers on the host Docker engine, pulled from the registry per pool; only the supervisor's packaging differs.

| | Container (default) | NixOS module ([docs/39](39-nixos-module.md)) |
| :--- | :--- | :--- |
| Distribution | `ghcr.io/noosxe/runnero-supervisor` image (`Dockerfile.supervisor`), Compose stack | `nixosModules.default` from this flake; built from source (`nix/package.nix`), pinned by the consumer's `flake.lock` |
| Process supervision | s6-overlay inside the container | systemd unit `runnero.service` (`Restart=on-failure`, hardened sandbox) |
| Identity | `supervisor` user via `s6-setuidgid` | static system user/group `runnero` |
| Docker socket access | s6 `init-socket-perms` joins the socket's group at start | `SupplementaryGroups=docker`, scoped to the unit (the user is not in `docker`); omitted for a `tcp://` `docker-host` |
| Data dir | `/data` (volume) | `/var/lib/runnero` (`StateDirectory`, `0750`, read-only option) |
| Configuration | `.env` / `SUPERVISOR_*` environment | typed `services.runnero.settings` rendered to YAML and passed as `--config`; secrets via `environmentFile` (never in the store) |
| Logs | Docker log driver (+ the docs/28 files under the data dir) | journal (+ the docs/28 files under the data dir) |
| CLI subcommands | `docker exec … supervisor <cmd>` | `sudo runnero-admin <cmd>` (`systemd-run` as `runnero` with the unit's environment file) |
| Version string | release tag via the `VERSION` build arg | content of the root `VERSION` file (docs/39 §3.6) |

Configuration precedence (flags > environment > config file > defaults) is the same in both shapes, which is why the module's environment file can carry secrets without any code change.

## 2. Directory & Package Structure (Go Backend)

To support clean architecture and swappable components, the Go-based supervisor daemon is structured as follows:

```text
.
├── cmd/
│   └── supervisor/         # Go Main entrypoint (Cobra CLI & daemon runner)
├── internal/
│   ├── config/             # Koanf config parser (YAML/TOML/ENV/Flags)
│   ├── db/                 # DB abstraction (sqlc, goose migrations, modernc.org/sqlite)
│   ├── provider/           # Swappable Git Provider interface
│   │   ├── github/         # GitHub API client & authentication
│   │   ├── gitea/          # Gitea API client & authentication
│   │   └── forgejo/        # Forgejo API client & authentication
│   ├── orchestrator/       # Container orchestration abstraction
│   │   └── docker/         # Docker Engine SDK orchestrator implementation (Primary)
│   └── server/             # Echo v5 Web Server (Static UI serving, ConnectRPC API)
├── proto/                  # ConnectRPC Protobuf schemas (api.proto)
├── web/                    # Vite/React/TS Frontend (TanStack Router & Query, TailwindCSS)
└── src/                    # Runner-image shell scripts (entrypoint.sh, install-parity-packages.sh) — not part of the Go module; runner registration is inlined in entrypoint.sh
```

> The Go module (`go.mod`, `github.com/noosxe/runnero`) lives at the **repository root** — packages import as `github.com/noosxe/runnero/internal/...`. The `src/` directory retains only the runner-image shell scripts.

## 3. Abstractions

### 3.1 Orchestration Abstraction

To maintain a clean boundary with the host environment, container interactions are abstracted via a Go interface. Docker is the primary and only supported container engine:

```go
package orchestrator

import "context"

type RunnerConfig struct {
	Name          string   `json:"name"`
	RepoURL       string   `json:"repo_url"`
	Token         string   `json:"token"`
	Labels        []string `json:"labels"`
	WorkDir       string   `json:"work_dir"`
	Image         string   `json:"image"`
	CPULimit      string   `json:"cpu_limit"`
	MemoryLimit   string   `json:"memory_limit"`
	// MemorySwapLimit mirrors Docker HostConfig.MemorySwap (the TOTAL
	// memory+swap allowance): "" = daemon default (2x memory), "-1" =
	// unlimited, otherwise a memory string >= MemoryLimit (RUN-147).
	MemorySwapLimit string `json:"memory_swap_limit"`
	// PidsLimit is the maximum number of processes the container may spawn:
	// 0 = no cap (opt-out), otherwise the process ceiling (RUN-148).
	PidsLimit     int64    `json:"pids_limit"`
	AllowDocker   bool     `json:"allow_docker"`
}

type RunnerStatus struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	PoolName  string `json:"pool_name"`
	State     string `json:"state"`
	IPAddress string `json:"ip_address"`
}

type ContainerProvider interface {
	SpawnRunner(ctx context.Context, config RunnerConfig) (string, error)
	SpawnTask(ctx context.Context, config RunnerConfig) (string, error) // For one-off jobs like Renovate
	TerminateRunner(ctx context.Context, containerID string) error
	AuditRunners(ctx context.Context) ([]RunnerStatus, error)
	PruneExitedContainers(ctx context.Context) error
}
```

- **Optional `JobProbe`**: a provider that can look into a runner container reports whether the runner has a job (`RunnerHasJob`). It is asked before stopping a runner when the Git provider cannot say (docs/19 §2.6). The Docker provider answers from the container's process list.
- **Docker Provider**: Utilizes the official Docker Go SDK via `/var/run/docker.sock` to manage sibling containers. Podman and Kubernetes are not planned for support at this stage.
- **Pull-if-missing**: `SpawnRunner` / `SpawnTask` never require a pre-pulled image. When `ContainerCreate` fails with a 404 and an `ImageInspect` confirms the image is absent from the host (a 404 can also name a missing network, which is not pulled for), the provider pulls the image and retries the create exactly once. Present images are never re-pulled on spawn; moving a tag to a newer digest stays with the image-update flow (docs/03 §6).
  - **Single pull per image**: concurrent spawns that hit the same miss join one in-flight pull instead of starting parallel ones.
  - **Bounded**: the pull runs on a context detached from the spawning caller and capped at 15 minutes (the "Pull Update" deadline). A caller whose own context ends first gives up without aborting the shared pull, and the next reconcile joins it. Reconciliation is sequential, so a cold first pull holds up the reconcile loop until it completes or times out.
  - **Diagnostics**: a failed pull wraps `orchestrator.ErrImagePullFailed`, so the pool reports `IMAGE_PULL_FAILED` (docs/16 §3) whatever the registry's error wording. The pull consumes the daemon's progress stream and surfaces errors reported in-stream (auth, manifest unknown). The provider logs the start, completion, and failure of each pull with the image and pool.
  - **Registry auth**: pulls send no registry credentials. Only images the Docker daemon can pull anonymously (public ghcr.io / Docker Hub images) are fetched automatically. For a private registry, pre-pull the image on the host.

### 3.2 Git Provider Abstraction

To decouple the supervisor engine from specific VCS APIs (GitHub vs Gitea vs Forgejo), we implement a `GitProvider` interface:

```go
package provider

import "context"

type RegistrationScope string

const (
	ScopeRepo     RegistrationScope = "repo"
	ScopeOrg      RegistrationScope = "org"
	ScopeGlobal   RegistrationScope = "global"
)

type ScalingMode string

const (
	ScalingWebhook ScalingMode = "webhook"  // GitHub, Gitea
	ScalingPolling ScalingMode = "polling"   // Forgejo
)

type DiscoveredTarget struct {
	Name        string `json:"name"`
	FullName    string `json:"full_name"`
	HTMLURL     string `json:"html_url"`
	Description string `json:"description"`
	IsPrivate   bool   `json:"is_private"`
	AvatarURL   string `json:"avatar_url"`
}

type GitProvider interface {
	GetRegistrationToken(ctx context.Context, scope RegistrationScope, targetURL string) (string, error)
	ValidateCredentials(ctx context.Context) error
	ScalingMode() ScalingMode
	// Polling-only: check for queued jobs via forge API (used when ScalingMode() == ScalingPolling)
	PollQueuedJobs(ctx context.Context, targetURL string) (int, error)
	// Target Discovery: queries visible entities from upstream forge
	DiscoverOrganizations(ctx context.Context) ([]DiscoveredTarget, error)
	DiscoverRepositories(ctx context.Context) ([]DiscoveredTarget, error)
}
```

- **Scaling Mode**: Each provider declares its scaling strategy. GitHub and Gitea support `workflow_job` webhooks for event-driven scaling. Forgejo lacks webhook support for job events and uses API polling as a fallback.
- **`PollQueuedJobs`**: Only called for providers with `ScalingPolling` mode. Queries the forge's API for jobs in a `queued` state, returning the count to the orchestrator.
- **Target Discovery**: `DiscoverOrganizations` and `DiscoverRepositories` allow the supervisor backend to enumerate entities accessible by the configured authentication profile without exposing credentials to the web client.
- **Runner State (docs/19)**: An optional `RunnerLister` interface lets providers expose registered-runner state (`name`, `busy`, `online`) — e.g. GitHub's `GET .../actions/runners`. The orchestrator polls it every audit cycle as the authoritative busy-state source, with `workflow_job` webhooks remaining the sub-second fast path. GitHub implements it today; providers without support are never asked.

### 3.3 Multi-Target Runner Pools

A runner pool can target **multiple repositories** OR **multiple organizations** under a shared concurrency and resource quota (see [14-multi-target-pool-wizard.md](14-multi-target-pool-wizard.md)).
- **Runner Invariant**: Upstream runner binaries (`config.sh`, `act_runner`, `forgejo-runner`) accept only a single `--url` target per container.
- **Dynamic Routing**: When a webhook or polling event arrives for a specific target URL in the pool's target list, the supervisor spins up an ephemeral runner configured specifically for that repository or organization.
- **Global Concurrency Ceiling**: Active containers across all targets in the pool count towards the pool's `max_concurrency`. Idle warm runners are distributed or maintained according to pool scheduling policies.
- **Scope Homogeneity**: A pool is strictly scoped to either `repo` (multiple repositories) or `org` (multiple organizations). Heterogeneous mixing of repositories and organizations within the same pool is prohibited.

## 4. Configuration & Database Sync

> **Database is authoritative at runtime.** The embedded SQLite database is the single source of truth for all configuration during normal operation. YAML serves as an import/export format for seeding and versioning configuration; it is not a backup:
>
> - **First boot** (empty DB): If a seed file is mounted at one of the seed paths, it is imported into the database as seed data. The YAML file is not re-read on subsequent boots.
> - **Running system**: All configuration changes flow through the Web UI → Database. The YAML file is ignored at runtime.
> - **Export**: Administrators can export the current configuration as sanitized YAML for GitOps versioning via the CLI ([what it covers](#what-an-export-covers)). It holds no secrets and no history; restoring uses the SQLite snapshots ([backup and recovery](backup-and-recovery.md)).
> - **Re-import**: An explicit CLI command (`supervisor import --config config.yml`) can merge or overwrite database state from YAML. It requires confirmation.

### Settings file and seed file

The two are separate files with different schemas:

- The **settings file** (`--config` / `SUPERVISOR_CONFIG`, YAML or TOML) configures the daemon itself: port, log level, data directory and so on. An unknown key, pool data included, stops the boot.
- The **seed file** (schema below) declares auth profiles and pools. The first boot reads the first of these that exists:
  1. `<data-dir>/config.yml`
  2. `<data-dir>/config.yaml`
  3. `/config.yml`
  4. `/config.yaml`

The settings file is never imported as a seed. If `--config` points at one of the seed paths, the file is read as settings only and the seed lookup skips it.

The first boot is strict about the file it reads:

- An unknown key stops the boot, naming the key and its line, and nothing is imported. An install that has booted before never reads the seed file again, so it is not affected.
- A file with nothing to import (empty, or only comments) does not mark the database as seeded: the next boot reads it again. With no seed file at all, the database is marked and a file added later is not read.

### Schema Definition
```yaml
version: "1.0"

global:
  check_interval_seconds: 10
  default_labels: ["self-hosted", "linux", "dynamic"]

auth_profiles:
  my_github_app:
    auth_method: github_app
    app_id: 123456
    private_key_path: "/run/secrets/gh_app_key.pem"
  my_gitea:
    auth_method: gitea_token
    gitea_token_env_var: "SUPERVISOR_MY_GITEA_TOKEN"
  my_forgejo:
    auth_method: forgejo_token
    forgejo_token_env_var: "SUPERVISOR_MY_FORGEJO_TOKEN"

pools:
  - name: "frontend-repo-runners"
    provider: github
    target_urls: # repositories, or organizations with scope: org
      - "https://github.com/my-org/frontend-project"
      - "https://github.com/my-org/frontend-docs"
    scope: repo
    auth_profile: "my_github_app"
    min_idle_runners: 2
    max_concurrency: 5
    labels: ["frontend", "node-20"]
    runner_image: "ghcr.io/noosxe/runnero:latest"
    allow_docker: false
    max_runner_lifetime_seconds: 7200 # max busy wall-clock per job, anchored at pickup (docs/23); idle standbys are never lifetime-terminated
    cpu_limit: "2.0"
    memory_limit: "4g"
    memory_swap_limit: "4g" # RUN-147: total mem+swap; equal to memory_limit = no extra swap (omit to get the Docker default of 2x)
    pids_limit: 4096 # RUN-148: max processes per runner container (fork-bomb bound); 0 = unlimited
    poll_fallback: false # docs/24: poll for queued jobs (no webhooks)
    poll_interval_seconds: 30 # 15-3600, or 0 to poll on every audit cycle
    renovate:
      enabled: true
      cron_schedule: "0 2 * * *" # Run at 2 AM daily
      image: "renovate/renovate:latest"

  - name: "gitea-project-runners"
    provider: gitea
    target_urls: ["https://gitea.example.com/my-org/gitea-project"]
    auth_profile: "my_gitea"
    min_idle_runners: 1
    max_concurrency: 3
    labels: ["backend"]
    runner_image: "ghcr.io/noosxe/runnero:latest"
    allow_docker: true
    max_runner_lifetime_seconds: 7200
    cpu_limit: "4.0"
    memory_limit: "8g"

  - name: "forgejo-project-runners"
    provider: forgejo
    target_urls: ["https://code.forgejo.org/my-org/forgejo-project"]
    auth_profile: "my_forgejo"
    min_idle_runners: 1
    max_concurrency: 3
    labels: ["backend", "forgejo"]
    runner_image: "ghcr.io/noosxe/runnero:latest"
    allow_docker: true
    max_runner_lifetime_seconds: 7200
    cpu_limit: "2.0"
    memory_limit: "4g"
```

### Re-import

`import` reads the file named by `--config` (`supervisor import --config seed.yml`). Without that flag it fails and changes nothing: `SUPERVISOR_CONFIG` names the settings file and is never imported in its place. On this subcommand the flag names the file to import wherever it stands, so `supervisor --config <file> import` means the same.

Pools and auth profiles are matched **by name** and updated in place, so their ids, job history, Renovate run history and name history stay. A renamed entry is a new one. The import is one transaction: on any error nothing changes.

| | `--mode overwrite` (default) | `--mode merge` |
| :--- | :--- | :--- |
| In the file and the database | updated | updated |
| In the file only | created | created |
| In the database only | deleted, if the file has that section | kept |

A deleted pool takes its job history, Renovate run history and name history with it, and is tombstoned like a pool deleted in the web UI (docs/33). Overwrite treats each section on its own:

- A missing `pools:` or `auth_profiles:` section, or one with no value, leaves that section alone. A file with only pools is therefore enough to overwrite the pools.
- An explicitly empty one (`pools: []`, `auth_profiles: {}`) deletes all of them.
- A profile that a remaining pool uses cannot be deleted: the import fails and names the pools.

Before changing anything, and even with `--yes`, the command refuses:

- in overwrite mode, the settings file itself, including through a symlink or a relative path;
- in overwrite mode, a file that declares neither pools nor auth profiles;
- an unknown key at any level, naming the key and its line;
- a file with more than one YAML document;
- a pool or auth profile name with a control character, a bidirectional override or a line separator;
- a credential reference to the supervisor's own settings and secrets, or to another profile's token variable ([credentials](#credentials)).

#### What the command shows before it writes

Both modes print the whole plan and ask for confirmation. It is read from the database before and after a run of the import that is rolled back, column by column, so that it holds every change:

1. **Access to credentials and to the host**, first: each pool whose runner image is new or changed (that image runs the jobs and gets a registration token), whose jobs newly get the host's Docker socket (full control of the host), and whose Renovate image, or enablement, means an image **receives the stored credential** of its auth profile. A custom Renovate image is named even with Renovate off, because a run started by hand uses it. On a pool with Docker access the Renovate image gets the socket too, and the line says so; a new target or another scope lists such a pool again, naming whose jobs reach the host. A secret of this host that the file only names, an environment variable or a key file, is listed here with the server it is newly used against.
2. **Credentials**, per auth profile: kept, added, replaced, dropped or missing; the environment variable or key file a supplied one is taken from; and the servers it is sent to, with the previous ones if that changes. A secret is never printed.
3. **Removals**: pools and auth profiles to delete, targets to remove, and targets kept although the file does not list them.
4. **Settings written**: every setting of a new pool or auth profile, each changed one of an existing entry as old and new value, and changed global settings.

Every value from the file or the database is quoted and escaped, and a very long one is shown by its two ends and its length. The line above the question counts the changes of the first section. If the database changes while the prompt waits, so that the plan differs, nothing is imported. Saying no changes nothing: if there is no database yet, or it has an older schema, the prompt says so, finds the plan on a stand-in (in memory, or a copy next to the database that is removed again), and creates or migrates only after a yes. Ctrl-C or SIGTERM during this removes the copy; one left by a killed run is removed by the next import.

**`--yes` means that the file has been checked.** It prints the same plan to stderr and imports without asking. Only use it with a file you wrote or read: a seed file decides which images run your jobs, whether they control the host, and which image is given your tokens.

#### Running runners

An import writes to the database without telling the supervisor. Each runner container is therefore labelled with the definition of its pool (`com.runnero.definition`, a hash of what a runner is started with: provider, scope, auth profile, targets, labels, image, Docker access and limits). On its next cycle, or at its next start, the supervisor treats a runner with another definition as no standby, starts new ones as far as `max_concurrency` allows, and removes an old one only after the provider has deleted its registration, which GitHub refuses for a runner that is running a job. If that cannot be shown (an error, no access to the old target, a registration that is not found, Gitea or Forgejo), the runner stays until its job ends it (docs/22 §6.2). One that never gets a job stays until you remove its container, unless it is a runner of unknown state that its deadline stops (docs/19 §2.6). Before removing it, check at the provider or in the container that it runs no job: the supervisor may not know. Editing the pool in the web UI is no substitute: it leaves a runner of unknown state (docs/19 §2.6) on the same condition, and can stop one that the supervisor last saw idle and can no longer follow. The log names each kept runner and why, once, and again when the reason changes.

Runners started by an earlier version carry no label and are only replaced after they have run a job. While a pool's auth profile has no usable credential, as after the import dropped it, its idle runners stay until one is added.

#### Settings a file leaves out

For an existing pool or auth profile, **a setting missing from the file keeps its current value**, in both modes. A `0`, `false` or `""` in the file is stored as written. A key with no value (`cpu_limit:`) counts as missing.

`max_runner_lifetime_seconds: 0` turns off the limit that stops a hung runner. Versions up to v1.0.0-rc.2 turned a `0` into 7200 on import, so check old files for it.

Labels are compared as the pool stores them, in whichever form, and written separated by commas, as the web UI does. An entry holding commas counts as several labels, since a runner is registered that way. `labels: []` is what `export` writes for a pool without labels, which the API can create: it is accepted for a new pool and for one that has none, and never removes a pool's labels.

A new pool must have `provider`, `auth_profile`, `labels`, `runner_image` and a target. A new profile must have `auth_method`, and `app_id` for `github_app`. Other settings of a new pool default as follows:

| Pool setting | Default for a new pool |
| :--- | :--- |
| `scope` | `repo` |
| `min_idle_runners` | 1 |
| `max_concurrency` | 5 (0 is unlimited) |
| `max_runner_lifetime_seconds` | 7200 |
| `allow_docker` | `false` |
| `cpu_limit`, `memory_limit` | no limit |
| `memory_swap_limit` | equal to `memory_limit` (no extra swap); none without one |
| `pids_limit` | 4096 (0 is unlimited) |
| `poll_fallback` (docs/24) | `false`; Forgejo pools poll regardless |
| `poll_interval_seconds` (docs/24) | 30 |
| `renovate` | none. In a new block: `enabled: false`, no `cron_schedule`, `image: renovate/renovate:latest` |

A value the import would newly set must be usable: counts must not be negative, `poll_interval_seconds` must be 0 or 15 to 3600, `runner_image` must not be empty, and a `memory_swap_limit` other than `-1` needs a `memory_limit` no larger than it.

#### Targets

`target_urls` is the pool's whole target set: targets not listed are removed, in both modes.

Files written by `export` up to v1.0.0-rc.2 name only the pool's first target, as `repository_url`. That key still imports: it adds the target if the pool does not have it, keeps all others, and the command says which it kept. A pool takes one of the two keys, not both.

Each target is `https://host/path` (any scheme) or `git@host:path`, because a credential is sent to its host. A file with a target that has no scheme and host that can be read, or that holds a user name or password, is refused. A target already in the database is left as it is: the supervisor starts and `export` writes it, but that file only imports once the target is corrected.

#### Credentials

An export holds no secrets. A file supplies them as an inline `token:` or `private_key:`, a `private_key_path` pointing at a real key file, or an environment variable it names; an export names `SUPERVISOR_<NAME>_TOKEN`, except for profiles whose names would share that variable, such as `ci` and `CI`. A supplied credential replaces the stored one.

A file cannot name the supervisor's own settings and secrets, which would send them to the server it names: of the `SUPERVISOR_` variables, only a `SUPERVISOR_<X>_TOKEN` one can supply a token, and not the `SUPERVISOR_<NAME>_TOKEN` of another profile in the file or the database. A `private_key_path` must hold a PEM private key. This applies to the first boot too, which logs the variables and key files it used. Other variables of the supervisor's environment can be named; the plan shows each with the server it is sent to.

Without a supplied credential the stored one stays, **unless it would now be sent somewhere else**:

- the profile's `auth_method` changes; or
- after the import, the profile's pools reach a combination of provider and server (scheme and host of a target URL) that they did not reach before. Every auth method is judged this way, because a Renovate run is given the credential with the target as its endpoint. A GitHub profile that no pool used is taken to belong to `https://github.com`. Nothing says where the token of an unused Gitea or Forgejo profile belongs, so any server it gains through an import is new: supply the token again with the file, or add it in the web UI afterwards.

The credential is then dropped, and the command says which profiles need a new one. A change to the pools alone is enough for this, so a file without `auth_profiles` cannot point a stored token at another server. Importing into an empty database cannot bring credentials back, so the command lists every profile that needs one.

#### What an export covers

| Exported | Not exported |
| :--- | :--- |
| Global settings `total_allowed_runners`, `total_idle_warm_pool`, `shutdown_timeout_seconds`, `job_retention_days` | Credentials: private keys and tokens |
| Auth profiles: name, `auth_method`, `app_id` | Admin users, sessions, passkeys and the audit log |
| Pools: every setting, all targets, the Renovate block | Job history, Renovate run history, pool name history |
| | Database ids and timestamps |

The schema also accepts `global.check_interval_seconds` and `global.default_labels`; the database holds neither, so import ignores them and export does not write them.

An export is therefore not a backup. To restore a database, use a snapshot ([backup and recovery](backup-and-recovery.md)).

---

## 5. Health & Readiness Endpoints

The supervisor serves two unauthenticated probes — `GET /healthz` (liveness)
and `GET /readyz` (readiness; resolved open question #19). Both are exempt
from session auth and allowlisted in the security middleware
(`internal/server/server.go`), so orchestrators, Docker Compose, and reverse
proxies can gate on them without credentials. Implementation lives in a
pluggable probe registry (`internal/server/health.go`); probes register at
boot in `cmd/runnero-supervisor/daemon.go` and run per-request under the
request's context, so a slow dependency cannot pin the endpoint open.

### 5.1 `GET /healthz` — liveness

Answers *is the process able to run at all?* Every registered liveness
probe must pass (today: the SQLite ping). Degraded dependencies do not
fail liveness.

- All probes pass → `200 {"status":"healthy","checks":{...}}`
- Any probe fails → `503 {"status":"unhealthy",...}`

### 5.2 `GET /readyz` — readiness

Answers *should traffic be routed here?* Registered readiness probes: the
SQLite ping, Docker daemon reachability, and the pool control-loop
heartbeat. Docker being unreachable is **degraded, not failed** — pools
cannot reconcile while it is down, but the API keeps serving — so the
endpoint stays `200 {"status":"ready","checks":{"docker":"degraded",...}}`
with the degradation visible in the body. Only a failed probe produces
`503 {"status":"not_ready",...}`.

### 5.3 Compose wiring (and the deliberate image-level omission)

- **Supervisor** (`docker-compose.yml`): probes `/readyz` only — it is the
  strictest useful signal (db + control loop required, degraded docker
  tolerated, 503 when not ready), and `/healthz` adds nothing: the server
  answering `/readyz` proves liveness, and its db ping duplicates a
  readiness probe. `start_period: 30s` covers s6 init and migrations.
- **Standalone runner** (`docker-compose.yml`, `runner-standalone`
  profile): provider-agnostic `pgrep` probe matching whichever binary
  `entrypoint.sh` exec'd — `Runner.Listener` (GitHub), `act_runner`
  (Gitea), `forgejo-runner` (Forgejo); `procps` is installed in the
  runtime stage for it, and `start_period` covers first registration.
- **The runner image carries no `HEALTHCHECK` instruction on purpose**: the
  same image runs as the ephemeral, minutes-lived job containers spawned
  by the supervisor, where per-container health status would be
  meaningless noise. Runner health probes live at the compose layer,
  which only the long-lived standalone profile uses.
- **E2E compose** gates service boot on `/healthz` only: the suite needs a
  listening process before Playwright starts; readiness belongs to
  scenario assertions.
