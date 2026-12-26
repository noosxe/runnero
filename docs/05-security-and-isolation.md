# Security & Isolation Guardrails

GitHub, Gitea, and Forgejo runners execute untrusted workflow code. Security is our absolute priority. The supervisor and dynamic runners incorporate strict isolation features to minimize the attack surface.

## 1. Non-Root Context

Runner containers spawned by the supervisor must execute jobs under a dedicated low-privilege system user (e.g., `runner` UID `1001`), as defined in the base `Dockerfile`. 
The `act_runner` process (for Gitea), `forgejo-runner` process (for Forgejo), and the `run.sh` process (for GitHub) must not be executed as `root`.

## 2. Credential Segregation & Token Generation

Since runner registration tokens expire quickly (typically 1 hour), a long-running supervisor cannot rely on static tokens. It must authenticate dynamically:

- **GitHub App / PAT**: The supervisor loads the private key or PAT. It requests an installation token, and then requests a fresh **Runner Registration Token** via the GitHub API. If spawning a Renovate task container, it simply passes the short-lived installation token itself.
- **Gitea / Forgejo PAT**: The supervisor calls Gitea's / Forgejo's actions runner token API to retrieve a fresh Runner Registration Token.

**Strict Segregation**: Tokens are generated on-the-fly and passed strictly via environment variables (`RUNNER_TOKEN` or `RENOVATE_TOKEN`) to individual ephemeral containers. The master credentials (private keys, supervisor PATs) are **never** shared with or mounted into the ephemeral containers.

### GitHub App Scopes
To support the AIO Supervisor *and* Renovate Bot, the GitHub App must be provisioned with the following permissions:
- **Runner Registration**: `Administration: read`, `Metadata: read`
- **Renovate Execution**: `Contents: write`, `Pull requests: write`, `Workflows: write` (if updating actions)

## 3. Resource Quotas & Saturation

Every runner pool allows specifying CPU and memory boundaries (e.g., `cpus: "2.0"`, `memory: "4g"`) directly in its configuration. The supervisor passes these constraints to the container engine, preventing a single rogue workflow from consuming all host system resources and causing a denial of service. 

Additionally, the `Total Allowed Runners` global limit acts as a circuit breaker, queuing internal provisioning if the host reaches maximum capacity.

## 4. Docker Socket Isolation (DooD Safety)

By default, the host Docker socket (`/var/run/docker.sock`) is **not** mounted into runner containers.
- If a repository strictly requires building Docker images or running containerized actions, the `allow_docker: true` flag must be explicitly set for that pool.
- Gitea's `act_runner` and Forgejo's `forgejo-runner` inherently rely on Docker-in-Docker (DooD) to run workflows. Configuring `allow_docker: true` is strictly required for Gitea and Forgejo. The Web UI enforces this dependency and will prevent users from saving a Gitea or Forgejo pool configuration without Docker access enabled. However, because this exposes the host socket to the runner, sibling container privileges must be carefully considered for untrusted repositories.

> **Current Scope & Trust Boundary**: Gitea and Forgejo integrations are designed for **private/internal** instances only. The mandatory `allow_docker: true` requirement for these providers is an accepted trade-off within this trust boundary — untrusted third-party workflow code is not expected to run on these pools. Public GitHub is the only provider expected to handle untrusted workflow code, and Docker socket access remains opt-in for GitHub pools.
>
> **Future Mitigation** *(deferred)*: Rootless Docker, Podman support, and Sysbox runtime integration are tracked as future enhancements to reduce socket exposure for all providers.
>
> **Supervisor side**: the supervisor itself mounts the same host socket read-write to orchestrate DooD — an exposure equivalent to host root, accepted because the supervisor is trusted, non-root-hardened infrastructure; the standalone runner service mounts it for the same reason. Risk analysis and hardening options (socket proxy, host isolation) live in the [README security notes](../README.md#-security-notes).

## 5. Configuration & Database Security

- **Encryption at Rest & Secret Derivation**: Sensitive credentials stored in the local SQLite database must be encrypted at rest using AES-256. The AES key is deterministically derived from the single required `SUPERVISOR_DB_ENCRYPTION_KEY` master key via HKDF-SHA256 under its own context label, so operators manage exactly one secret (implemented in `internal/keys`, RUN-9). Since the opaque-session redesign (RUN-230, docs/32) no signing secret is derived: session tokens are random values, not signed artifacts.
- **Local Administrator Hashing**: The initial local administrator password must be securely hashed (using algorithms like bcrypt or argon2) prior to storage in the SQLite database to protect against offline attacks.
- **Export/Import Sanitization & Zero Secret Leakage**:
  - **YAML Export Sanitization**: When exporting configurations (`supervisor export` CLI or future UI export) for GitOps, seeding, or inspection, all credential material is sanitized before serialization:
    - **Private Keys**: Replaced with the explicit placeholder `${REDACTED}` (`db.SanitizedRedactedPlaceholder`). Raw PEM or DER blocks are never emitted.
    - **Tokens & PATs**: Replaced with symbolic environment variable references (e.g., `token_env_var: SUPERVISOR_<NAME>_TOKEN`, `gitea_token_env_var`, `forgejo_token_env_var`). Plaintext token values are never emitted.
    - **File System Permissions**: Export files written by the CLI are restricted strictly to `0600` (`-rw-------`) mode.
    - **Credentials on Re-import**: In both modes, an import keeps an existing auth profile's encrypted credential when the file supplies none, and **drops it** when the profile's `auth_method` changes or its pools would reach a provider or server they did not reach before, so that changing a target in a YAML file does not send a stored token to another server.
    - **A seed file is trusted input.** Without changing any server, it can still hand a kept credential to another Renovate image, run another runner image, or give jobs the host's Docker socket. It can also supply a credential from an environment variable or a key file of the supervisor, though not from the supervisor's own `SUPERVISOR_` settings and secrets, or from the token variable of another profile. `import` shows all of this before asking (docs/02 §4); `--yes` skips the question and means the file has been checked. A first boot imports its seed file without asking.
    - A YAML export holds no secrets and is therefore not a backup; restoring uses the SQLite snapshots.
  - **API Wire Protocol Sanitization**: RPC definitions in `proto/api.proto` strictly omit raw secrets from read schemas. The `AuthProfile` proto message contains only boolean presence flags (`has_private_key`, `has_token`) and write-only inputs during creation. Responses across all RPC endpoints (auth, pools, profiles, onboarding, analytics) are cryptographically free of plaintext credentials, password hashes, or session token hashes.
  - **Negative Leakage Verification**: Continuous integration verifies zero secret leakage via negative scanning test suites (`internal/db/leakage_test.go`, `cmd/supervisor/export_test.go`, `internal/server/leakage_test.go`), which seed realistic secrets (RSA PEM keys, classic and fine-grained PATs, provider tokens, password hashes) and scan all outputs (YAML files, stdout, and binary/JSON RPC responses) to ensure complete secret absence.
- **Session Tokens (opaque, DB-backed — docs/32 section 3)**: Admin session tokens are 32-byte `crypto/rand` values transported exclusively via an `HttpOnly` cookie with `SameSite=Strict`; only their SHA-256 hash is stored server-side. Two clocks bound every session: a sliding idle deadline (default 168h, sliding renewal past half the window, never writing before then) and an absolute cap (default 720h, fixed at issuance and never extended). `Max-Age` tracks the idle deadline so browser expiry tracks the server row. The `Secure` attribute is three-mode (`SUPERVISOR_SECURE_COOKIES=auto|always|never`, default `auto`: attached only for HTTPS requests, detecting direct TLS or `X-Forwarded-Proto: https` behind a configured trusted proxy); the legacy `SUPERVISOR_SECURE_COOKIE` boolean still works (`true` = `always`). Tokens never appear in `Authorization` headers or client-side storage. Session state is tracked in the database for visibility and forced revocation.
- **Hardened Login (docs/32 section 4)**: every login failure — unknown username and wrong password alike — feeds an in-memory rate limiter keyed by username + client IP (sliding 15-minute window; the 5th failure locks the key with exponential backoff 1, 2, 4... minutes capped at 15, answered `ResourceExhausted` with a retry hint; a successful login resets only that key). The client IP comes from the socket address; the first `X-Forwarded-For` entry is trusted only when `SUPERVISOR_TRUSTED_PROXY=true`. A bcrypt hash generated once at startup makes the unknown-username path burn the same comparison as the wrong-password path, so timing and error shape cannot reveal whether an account exists; the audit reason stays coarse (`invalid_credentials`).
- **Password Policy (docs/32 section 4.4)**: passwords are bcrypt-hashed at the configurable cost (4-31, default 12; stored hashes always compare at their own cost). The class-C floor at every set path is 12 characters — no composition rules, no forced rotation.
- **Audit & Maintenance (docs/32 section 5)**: auth decisions land in `audit_logs` (`auth.setup_admin`, `auth.login_success`, `auth.login_failed`, `auth.logout`, `auth.session_revoked`, `auth.rate_limited`, `auth.access_denied`) with the resolved client IP in a dedicated column; details never carry credentials, tokens, or challenge bytes (leakage-tested). An hourly supervisor job purges sessions past either clock and audit rows older than `SUPERVISOR_AUDIT_RETENTION` (default 90 days); a failed sweep logs a warning and never crashes the daemon.
- **Fail-Closed Authorization (docs/32 section 2.3)**: a static procedure-to-role matrix classifies every Connect RPC (public: setup, login, onboarding status; admin: everything else). An unclassified procedure is rejected with an internal error at request time, and a coverage test enumerates the generated protobuf descriptor so a new RPC cannot ship unclassified. Enforcement covers unary and streaming calls alike: the session and role are checked before the request is read, and again before the handler runs (section 8). Handlers never re-check.

## 6. Transport Security & Reverse-Proxy TLS Termination

The supervisor daemon listens exclusively on plain HTTP (`SUPERVISOR_PORT`, default `8090`) and delegates TLS termination, certificate renewal, and port 80/443 binding to an external reverse proxy (Caddy or Traefik) per the architectural decisions in [open-questions.md](open-questions.md#question-25-tls-termination-for-web-ui).

- **No Self-Signed Certificates**: Avoids certificate errors, trust establishment hurdles, and TLS library bloat inside the container.
- **Unbuffered ConnectRPC Streaming**: Proxies must disable response buffering (e.g. Caddy `flush_interval -1`, Traefik `flushInterval: -1`) to support real-time runner log tailing (`StreamRunnerLogs`) and live dashboard watch feeds (`WatchDashboard`).
- **HTTP/2 Multiplexing**: Proxies terminate TLS and negotiate HTTP/2 (or HTTP/3), circumventing browser 6-connection limits per host for concurrent streaming RPCs.
- **Reference Configurations**: Complete production setups with copy-paste Caddy and Traefik Compose manifests are documented in [docs/10-reverse-proxy-tls.md](10-reverse-proxy-tls.md).

## 7. In-Container Elevation (Passwordless Sudo)

For parity with GitHub-hosted runners, the runner image grants the `runner`
user **passwordless sudo** (`/etc/sudoers.d/90-runner` with `NOPASSWD:ALL`, plus
`sudo` group membership; validated by `visudo -c` at build time). This mirrors
the hosted-runner contract that community workflows depend on (`sudo apt-get
install …` in setup steps) and is scoped strictly to inside the ephemeral
runner container:

- **Trust boundary unchanged**: workflow code already executes as `runner`; the
  decision to trust a repository with a runner pool is made by the supervisor
  administrator. Sudo widens only the *in-container* blast radius.
- **No escape path**: sudo cannot grant capabilities outside the container's
  bounding set — `cap_drop` hardening (§4 guidance) remains fully effective, and
  no new host mounts or socket access are introduced.
- **Ephemerality limits persistence**: elevated modifications (packages,
  `/actions-runner` contents, sudoers) live only for the container's single-job
  lifetime; containers are pruned on completion and deregister on `SIGTERM`.
- **Deliberate exclusions**: `openssh-server` and other listening daemons are
  not preinstalled; workflows needing them install them per job via sudo.
- **Deployment caveat**: do not set `security_opt: ["no-new-privileges:true"]`
  on the runner service — setuid-based `sudo` requires privilege transitions
  and would break workflow parity. The default `docker-compose.yml` is
  compatible.

Package-parity scope and the full tiering rationale are documented in
[docs/18-runner-image-package-parity.md](18-runner-image-package-parity.md).

---

## 8. Request Size Limits

On the management listeners (the direct HTTP port and the Tailscale listener) the session and role are checked before the request is read, and again before the handler runs. A call to a procedure that needs a session is refused before its message is read. Calls that need no session have a smaller limit. There is no setting for either limit.

The first check is a Connect request gate (docs/32 §2.1). The second is an interceptor, which runs once the request is in: it reads the session and user from the database again, and the handler runs as the user it finds. For a protected procedure it fails closed. It does not renew, delete or otherwise change a session.


| Procedures | Message limit | Largest legitimate request |
| --- | --- | --- |
| Callable without a session (the public bucket of the role matrix) | **16 KiB** (`server.MaxPublicRPCMessageBytes`) | A passkey assertion, a few KiB |
| All others, and any other route | **1 MiB** (`server.MaxRPCMessageBytes`) | A GitHub App private key or a pool's target list, a few tens of KiB at the very most |

Each limit applies in two places, because neither is enough alone:

| Where | What it bounds |
| --- | --- |
| Echo middleware, every route: the HTTP body, at the message limit plus 5 bytes (one message and its envelope prefix) | What is read from a client at all. A declared `Content-Length` over the limit is refused without reading the body, and the connection is closed (on HTTP/2 it is retired with `GOAWAY` once its open streams finish). A chunked body is cut off at the limit; the connection is then closed, or on HTTP/2 only the stream is reset. |
| `BinaryConnectHandlerOptions`, every Connect handler: each message, as sent and after decompression | What a compressed message may expand to. The gzip decompressor stops one byte past the limit, so the rest is never expanded. |

- **Clients** (Connect, gRPC and gRPC-Web alike) get the Connect code `resource_exhausted`, which the web UI shows as the error message of the failed action. A request on a non-RPC route with an oversized `Content-Length` gets `413`.
- **Without a session**, a call to a procedure that needs one gets `unauthenticated`, or `resource_exhausted` if its declared length is over the limit.
- **Streams:** every RPC takes a single request message (there are no client-streaming RPCs), so the body limit is also the limit for a whole call. A client-streaming RPC would need its own body limit.
- **Webhooks:** `POST /hooks/{provider}` has its own 1 MiB cap and `413` in the receiver, on the direct listener and the public Funnel listener alike, and is exempt from the middleware.
- A new HTTP route is covered by the middleware without further work. A new RPC service must be mounted with `ConnectHandlerOptions`, which carries the session check. A new procedure is refused until it is classified in the role matrix, and takes the 16 KiB limit only if classified public. Tests call every procedure in the schema.
