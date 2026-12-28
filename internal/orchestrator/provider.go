package orchestrator

import (
	"context"
	"errors"
	"io"
	"time"
)

const (
	// DefaultNetworkName is the supervisor-managed bridge network for runner communication (OQ #22).
	DefaultNetworkName = "runnero-supervisor"
)

// RunnerStopTimeout is how long the engine waits after SIGTERM before it
// SIGKILLs a runner container, both for supervisor stops and as the
// container's StopTimeout, which `docker stop` and a Docker daemon shutdown
// use. It only matters to a runner that has a job: cancelling and reporting it
// takes the entrypoint up to 25s (docs/18 §3.9). An idle runner exits in
// 1-2s, and the entrypoint cuts off a hung idle agent after 4s.
const RunnerStopTimeout = 30 * time.Second

// RunnerConfig defines parameters for spawning an ephemeral runner or task container.
type RunnerConfig struct {
	Name        string   `json:"name"`
	RepoURL     string   `json:"repo_url"`
	Token       string   `json:"token"`
	Labels      []string `json:"labels"`
	WorkDir     string   `json:"work_dir"`
	Image       string   `json:"image"`
	CPULimit    string   `json:"cpu_limit"`
	MemoryLimit string   `json:"memory_limit"`
	// MemorySwapLimit mirrors Docker HostConfig.MemorySwap: the TOTAL
	// memory+swap allowance. "" = daemon default (2x memory), "-1" =
	// unlimited, otherwise a memory string >= MemoryLimit (RUN-147).
	MemorySwapLimit string `json:"memory_swap_limit"`
	// PidsLimit is the maximum number of processes the container may spawn,
	// mirroring Docker HostConfig.PidsLimit: 0 = no cap (RUN-148).
	PidsLimit   int64    `json:"pids_limit,omitempty"`
	AllowDocker bool     `json:"allow_docker"`
	Env         []string `json:"env,omitempty"`
	PoolName    string   `json:"pool_name,omitempty"`
	// PoolID is the stable database identifier of the owning runner pool; it
	// survives renames, unlike PoolName (docs/22 §5.4, RUN-126).
	PoolID       int64  `json:"pool_id,omitempty"`
	DockerHostID string `json:"docker_host_id,omitempty"` // Groundwork for multi-host Docker (OQ #22)
	Network      string `json:"network,omitempty"`        // Managed bridge network name (defaults to DefaultNetworkName)
	// Definition identifies what the runner is started with (db.RunnerPool.Definition).
	Definition string `json:"definition,omitempty"`
	// Scope is the scope the runner registers in.
	Scope string `json:"scope,omitempty"`
}

// RunnerStatus represents the current state of a containerized runner.
type RunnerStatus struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	PoolName string `json:"pool_name"`
	// PoolID is the owning pool's stable database id, parsed from the container's
	// pool-id label (RUN-126). Zero for containers spawned before the label
	// existed; the reconciler resolves those by name at adoption time.
	PoolID    int64     `json:"pool_id,omitempty"`
	State     string    `json:"state"` // e.g., "running", "exited", "created"
	IPAddress string    `json:"ip_address"`
	ExitCode  int       `json:"exit_code"`
	SpawnedAt time.Time `json:"spawned_at"`
	// BusySince anchors the runner-lifetime kill switch: the moment this
	// supervisor lifetime first observed the runner busy (docs/23 §4). Set once
	// at the idle→busy transition and sticky until the tracked state is dropped;
	// seeded with SpawnedAt for containers adopted already running (docs/23
	// §4.4.1). Zero means unknown — consumers fall back to SpawnedAt.
	BusySince time.Time `json:"busy_since,omitempty"`
	IsBusy    bool      `json:"is_busy,omitempty"`
	// StateUnknown says that nothing has shown yet what an adopted runner is
	// doing (docs/19 §2.6): IsBusy false does not mean that it is idle, and
	// nothing may stop it as idle. MarkRunnerBusy clears it.
	StateUnknown bool `json:"state_unknown,omitempty"`
	// IdleByContainer says that the container alone showed the runner to be
	// idle. It counts as idle, but a stop of it still needs another look or
	// the provider deleting its registration. MarkRunnerBusy clears it.
	IdleByContainer bool `json:"idle_by_container,omitempty"`
	// JobStartedAt is when the job row found open at adoption started. A job
	// seen on the runner is that one, so its clock starts then.
	JobStartedAt time.Time `json:"job_started_at,omitempty"`
	// AdoptedAt is when this supervisor found the container already there. A
	// runner of unknown state is held to the lifetime limit from then on.
	AdoptedAt time.Time `json:"adopted_at,omitempty"`
	// DeadlineRetryAt is when a runner of unknown state that is past its
	// deadline is looked at again.
	DeadlineRetryAt time.Time `json:"deadline_retry_at,omitempty"`
	// Task marks a one-off task container, as Renovate's, which is no runner.
	Task bool `json:"task,omitempty"`
	// UnknownWarned says that keeping it in a deleted pool was logged.
	UnknownWarned bool `json:"unknown_warned,omitempty"`
	OnDemand      bool `json:"on_demand,omitempty"`
	// RecyclePendingSince is when a recycle of this runner was first deferred
	// (docs/22 §6.2). Such a runner has a stale configuration: it still takes a
	// capacity slot but covers no demand. Zero means not pending.
	RecyclePendingSince time.Time `json:"recycle_pending_since,omitempty"`
	// DeregisterFailedAt is the last failed discretionary deregistration.
	DeregisterFailedAt time.Time `json:"deregister_failed_at,omitempty"`
	// ForgeID is the forge-assigned runner id observed by the busy-state
	// listing (docs/21 §5.3); zero until observed. Conclusion enrichment
	// keys its API calls on it.
	ForgeID   int64  `json:"forge_id,omitempty"`
	TargetURL string `json:"target_url,omitempty"`
	// Owner is the spawning supervisor's instance id from the com.runnero.owner
	// label (RUN-240, docs/33 §3.4); empty for containers spawned before the
	// label existed or by a supervisor without a configured instance id.
	Owner string `json:"owner,omitempty"`
	// Definition is the pool definition the runner was started with, from the
	// com.runnero.definition label; empty for one started before it existed.
	Definition string `json:"definition,omitempty"`
	// Scope is the scope the runner registered in, from the com.runnero.scope
	// label; empty for one started before it existed.
	Scope string `json:"scope,omitempty"`
	// Outdated says that the pool is now defined differently than the runner
	// was started. It still takes a capacity slot but covers no demand.
	Outdated bool `json:"outdated,omitempty"`
	// ReplaceTriedAt is the last attempt at replacing an outdated runner that
	// the provider did not allow.
	ReplaceTriedAt time.Time `json:"replace_tried_at,omitempty"`
	// RegistrationDeleted says that the provider removed the registration when
	// asked: the runner takes no job any more.
	RegistrationDeleted bool `json:"registration_deleted,omitempty"`
	// RemovalRecorded says that a failed stop of the runner has had its removal
	// record.
	RemovalRecorded bool `json:"removal_recorded,omitempty"`
	// KeptReason is the last logged reason why the outdated runner is still
	// there.
	KeptReason string `json:"kept_reason,omitempty"`
}

// stopDue reports whether only the stop of the runner is left to do: its
// registration is deleted and its container still runs.
func (r RunnerStatus) stopDue() bool {
	return r.State == "running" && r.RegistrationDeleted && !r.IsBusy
}

// available reports whether the runner is known to be able to serve new demand.
func (r RunnerStatus) available() bool {
	return !r.StateUnknown && r.standby()
}

// standby reports whether the runner may be a standby of the current
// configuration: it is not known to be busy, not due to be replaced, and still
// registered as far as the supervisor knows.
func (r RunnerStatus) standby() bool {
	return !r.IsBusy && r.RecyclePendingSince.IsZero() && !r.Outdated && !r.RegistrationDeleted
}

// unconfirmed reports whether neither the provider nor this supervisor's own
// spawn says what the runner is doing: nothing stops it as idle without a
// confirmed deregistration or a look into its container (docs/19 §2.6).
func (r RunnerStatus) unconfirmed() bool {
	return r.StateUnknown || r.IdleByContainer
}

// knownIdle reports whether something showed that the runner has no job.
func (r RunnerStatus) knownIdle() bool {
	return !r.IsBusy && !r.StateUnknown
}

// ErrLogsUnavailable is returned by CaptureLogs when the container's logs can
// no longer be fetched: the container is already removed, dead, or its removal
// is in progress. Multiple reap paths (die/destroy events, audit cycle, hung-
// runner sweep) race on the same container; the losing path observes this
// error and must treat it as benign rather than warning (RUN-121).
var ErrLogsUnavailable = errors.New("container logs unavailable: already removed or removal in progress")

// ErrImagePullFailed wraps a failed pull-if-missing during SpawnRunner /
// SpawnTask: the pool's image was absent from the Docker host and fetching
// it from the registry failed. ClassifyReconcileError maps it to
// ErrCodeImagePullFailed regardless of the registry's message wording
// (docs/02 §3.1).
var ErrImagePullFailed = errors.New("image pull failed")

// ErrNoRunnerAgent: a container's processes were read and none of them is a
// runner agent.
var ErrNoRunnerAgent = errors.New("the container shows no runner agent")

// JobProbe is optionally implemented by ContainerProviders that can look into
// a runner container for a job, without asking the Git provider.
type JobProbe interface {
	// RunnerHasJob reports whether the runner in the container has a job. It
	// returns an error when the container does not show either way, as while
	// the runner agent is starting.
	RunnerHasJob(ctx context.Context, containerID string) (bool, error)
}

// ContainerProvider abstracts container lifecycle operations from the underlying container engine.
// See docs/02-architecture-design.md §3.1.
type ContainerProvider interface {
	// SpawnRunner creates and starts an ephemeral runner container.
	SpawnRunner(ctx context.Context, config RunnerConfig) (string, error)

	// SpawnTask creates and starts a one-off task container (e.g., Renovate bot).
	SpawnTask(ctx context.Context, config RunnerConfig) (string, error)

	// TerminateRunner gracefully stops and removes a runner container.
	TerminateRunner(ctx context.Context, containerID string) error

	// AuditRunners inspects all active and exited supervisor-managed runner containers.
	AuditRunners(ctx context.Context) ([]RunnerStatus, error)

	// PruneExitedContainers removes containers that have finished executing.
	PruneExitedContainers(ctx context.Context) error

	// EnsureNetwork verifies that the specified bridge network exists, creating it if needed.
	EnsureNetwork(ctx context.Context, name string) (string, error)

	// CaptureLogs reads full logs from containerID and writes them gzipped to DATA_DIR/logs/<runner-id>.log.jsonl.gz.
	CaptureLogs(ctx context.Context, containerID, dataDir string) (string, error)

	// StreamLogs opens a live follow log stream for containerID via Docker Logs API (OQ #14, #20, #30).
	StreamLogs(ctx context.Context, containerID string) (io.ReadCloser, error)

	// Ping checks connectivity with the container engine daemon.
	Ping(ctx context.Context) error

	// Close releases any allocated resources or connections.
	Close() error
}
