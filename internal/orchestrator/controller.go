package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"math/rand"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/noosxe/runnero/internal/config"
	"github.com/noosxe/runnero/internal/db"
	"github.com/noosxe/runnero/internal/labels"
	"github.com/noosxe/runnero/internal/logging"
	"github.com/noosxe/runnero/internal/provider"
	"github.com/noosxe/runnero/internal/server"
)

var (
	// ErrControllerStopped is returned when an operation cannot be performed on a stopped controller.
	ErrControllerStopped = errors.New("controller is stopped")
	// ErrEngineUnreachable is returned when the container engine is unreachable during boot.
	ErrEngineUnreachable = errors.New("container engine is unreachable")
)

const (
	// DefaultControlLoopInterval is the default period between reconciliation cycles (10s per docs/03 §3).
	DefaultControlLoopInterval = 10 * time.Second

	// DefaultHeartbeatTimeout is the maximum duration between heartbeats before the auditor is marked degraded.
	DefaultHeartbeatTimeout = 30 * time.Second

	// DefaultTotalAllowedRunners is the default global circuit breaker limit across all pools (OQ #4, docs/05 §3).
	DefaultTotalAllowedRunners = 20
	// DefaultShutdownTimeout is the default duration to wait for active runners to complete during SIGTERM (OQ #24).
	DefaultShutdownTimeout = 300 * time.Second

	// DefaultShutdownPollInterval is the frequency to poll active containers during graceful shutdown (docs/03 §7).

	// recentRemovalTTL bounds how long a supervisor-initiated container
	// removal suppresses the echo die/destroy events (RUN-234). Matches the
	// ReapDeduplicator's default retention window.
	recentRemovalTTL = 5 * time.Minute

	DefaultShutdownPollInterval = 5 * time.Second

	// DefaultScaleToZeroGracePeriod is the idle startup/job-pickup window before an on-demand runner is considered orphaned (RUN-71).
	DefaultScaleToZeroGracePeriod = 5 * time.Minute

	// DefaultGhostSweepOfflineCycles is how many consecutive audit cycles a listing entry must
	// be offline and locally-untracked before the ghost sweep deregisters it (docs/20 §4.1).
	DefaultGhostSweepOfflineCycles = 3

	// DefaultGhostSweepMaxDeregistrations bounds the per-cycle sweep burst after mass-leak
	// events (e.g. host reboot with a large pool); the remainder is swept on later cycles.
	DefaultGhostSweepMaxDeregistrations = 50

	// DefaultRunnerCaptureTimeout bounds each runner stdout capture attempt
	// before removal (RUN-186, docs/28 §5.2): forensics must never delay
	// the lifecycle, so a stuck Docker log API gives up after this long.
	DefaultRunnerCaptureTimeout = 10 * time.Second
	// DefaultDrainBackstop is the force-terminate backstop for gracefully
	// drained busy runners whose deleted pool set no max_runner_lifetime
	// (docs/25 §4.4, §8.3): drained leftovers can never outlive this cap.
	DefaultDrainBackstop = 6 * time.Hour
	// DefaultIdleRecycleTimeout bounds one background idle-recycle pass —
	// deregistrations, container removals, and the follow-up reconcile —
	// scheduled by a spawn-identity edit (docs/22 §6.2). A stuck provider or
	// Docker API gives up after this long; the regular reconcile and audit
	// cycles converge whatever is left.
	DefaultIdleRecycleTimeout = 5 * time.Minute
)

// ProvisionRequest represents a queued runner provisioning request when the global quota is saturated.
type ProvisionRequest struct {
	PoolID    int64     `json:"pool_id"`
	PoolName  string    `json:"pool_name,omitempty"` // logging aid; spawn identity is the DB row
	TargetURL string    `json:"target_url,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	// Booked marks requests queued to serve booked webhook demand (RUN-322);
	// only these count as cover for bookings in the re-check.
	Booked bool `json:"booked,omitempty"`

	// seq identifies the request inside the queue (RUN-330): drainQueue works
	// on a snapshot without holding c.mu and uses it to tell requests it saw
	// from requests enqueued or purged meanwhile.
	seq uint64
}

// JobHistoryRecorder records runner job execution statuses into the database (docs/03 §4, §7).
// The lifecycle methods (docs/21 §5.2) maintain one open job_history row per busy runner:
// opened when the busy-state sync observes idle→busy, closed on busy→idle, runner death,
// timeout, or crash recovery. All implementations must fail open from the caller's perspective.
type JobHistoryRecorder interface {
	RecordJobTimeout(ctx context.Context, poolID int64, runnerName, logPath string, startedAt, completedAt time.Time) error
	OpenTransitionJob(ctx context.Context, poolID int64, runnerName string, startedAt time.Time) error
	CloseTransitionJob(ctx context.Context, poolID int64, runnerName, status string, jobID int64, logPath string, completedAt time.Time) error
	CloseInterruptedOpenJobs(ctx context.Context, completedAt time.Time, keep []db.JobRunnerKey) (int64, error)
	CloseStaleOpenJobs(ctx context.Context, poolID int64, cutoff, completedAt time.Time, keep []string) (int64, error)

	// Webhook enrichment (docs/21 §5.5): upsert/merge/close rows keyed by the
	// forge's external job id. Best-effort like the transition methods —
	// failures must never fail the webhook handling itself.
	RecordWebhookQueued(ctx context.Context, poolID, jobID int64, meta db.WebhookJobMeta, queuedAt time.Time) error
	RecordWebhookStarted(ctx context.Context, poolID, jobID int64, runnerName string, startedAt, queuedAt time.Time, meta db.WebhookJobMeta) error
	RecordWebhookCompleted(ctx context.Context, poolID, jobID int64, runnerName, status string, completedAt time.Time) error
}

// openJobReader is optionally implemented by a JobHistoryRecorder that can say
// when a runner's open job row started; the zero time means there is none.
type openJobReader interface {
	OpenJobStartedAt(ctx context.Context, poolID int64, runnerName string) (time.Time, error)
}

// The daemon's recorder can, and losing that would go unnoticed otherwise.
var _ openJobReader = (*db.DB)(nil)

// noteOpenJobs notes on the adopted runners when the job of their open row
// started, so that a restart does not give a running job a fresh lifetime limit
// (docs/23 §4.4.1). Runner names are unique per spawn, so an open row under the
// name is this runner's; one started before the runner was spawned is not.
func (c *PoolController) noteOpenJobs(ctx context.Context, adopted []RunnerStatus) {
	jobs, ok := c.jobRecorder.(openJobReader)
	if !ok {
		return
	}
	for _, r := range adopted {
		if r.Task || r.PoolID == 0 || r.Name == "" || r.SpawnedAt.IsZero() {
			continue
		}
		started, err := jobs.OpenJobStartedAt(ctx, r.PoolID, r.Name)
		if err != nil {
			c.logger.Warn("reading the open job row of an adopted runner", "pool_id", r.PoolID, "runner", r.Name, "err", err)
			continue
		}
		// The forge's clock stamps some rows: allow for a little skew.
		if started.IsZero() || started.Before(r.SpawnedAt.Add(-time.Minute)) {
			continue
		}
		c.reconciler.update(r.ID, func(s *RunnerStatus) { s.JobStartedAt = started })
	}
}

// AppSettingsReader reads application-wide configuration from the database (docs/02 §4).
type AppSettingsReader interface {
	GetAppSetting(ctx context.Context, key string) (db.AppSetting, error)
}

// PoolRepository abstracts loading active runner pools from the database.
type PoolRepository interface {
	ListRunnerPools(ctx context.Context) ([]db.RunnerPool, error)
}

// PoolNameHistoryReader lists the names pools were renamed away from
// (RUN-333, docs/20 §4.1). It is an optional capability of the pool
// repository: without it the ghost sweep only knows each pool's current
// name, the pre-RUN-333 behaviour. *db.DB implements it.
type PoolNameHistoryReader interface {
	ListPoolNameHistory(ctx context.Context) ([]db.ListPoolNameHistoryRow, error)
}

// PoolTombstoneChecker reports whether a deleted pool left a tombstone
// (RUN-239, docs/33 section 3.1). It is an optional capability of the pool
// repository: without it (or without a repository at all) the controller has
// no ownership evidence and must treat every tracked-but-missing pool as
// foreign. *db.DB implements it via generated sqlc queries.
type PoolTombstoneChecker interface {
	PoolTombstoneExists(ctx context.Context, poolID int64) (bool, error)
}

// ForeignPool describes a tracked pool the supervisor has no ownership
// evidence for (docs/33 section 3.2): its runners are never stopped or
// deregistered.
type ForeignPool struct {
	PoolID    int64    `json:"pool_id"`
	PoolName  string   `json:"pool_name"`
	RunnerIDs []string `json:"runner_ids"`
	// Owners are the distinct com.runnero.owner instance ids observed on
	// the foreign runners (RUN-240, docs/33 §3.4); empty when the labels
	// predate the owner stamp or the spawning supervisor had none.
	Owners []string `json:"owners,omitempty"`
}

// PoolTargetsRepository abstracts loading pool targets from the database.
type PoolTargetsRepository interface {
	ListPoolTargetsByPoolId(ctx context.Context, poolID int64) ([]db.PoolTarget, error)
}

// TaskExitHandler processes termination events for one-off task containers (e.g. Renovate bot) (docs/03 §5).
type TaskExitHandler interface {
	HandleContainerExit(ctx context.Context, containerID string, exitCode int, logPath string) (bool, error)
}

// GitProviderResolver resolves a GitProvider instance for a given auth profile ID.
type GitProviderResolver interface {
	ResolveProvider(ctx context.Context, authProfileID int64) (provider.GitProvider, error)
}

// RegistryAdapter adapts a *provider.Registry and *db.DB into a GitProviderResolver.
type RegistryAdapter struct {
	Database *db.DB
	Registry *provider.Registry
}

// ResolveProvider loads the decrypted auth profile and builds the GitProvider.
func (a *RegistryAdapter) ResolveProvider(ctx context.Context, authProfileID int64) (provider.GitProvider, error) {
	if a.Database == nil || a.Registry == nil {
		return nil, fmt.Errorf("database or provider registry is nil")
	}
	return a.Registry.BuildFromDB(ctx, a.Database, authProfileID)
}

// ControllerState represents the operational status of the lifecycle controller.
type ControllerState string

const (
	StateStopped ControllerState = "stopped"
	StateBooting ControllerState = "booting"
	StateRunning ControllerState = "running"
	StatePaused  ControllerState = "paused"
)

// ControllerOptions configures the PoolController.
type ControllerOptions struct {
	DB               PoolRepository
	JobRecorder      JobHistoryRecorder
	ContainerEngine  ContainerProvider
	ProviderResolver GitProviderResolver
	Reconciler       *Reconciler
	EventListener    *EventListener
	DataDir          string
	// RemovalLog persists structured removal records (RUN-186,
	// docs/28 §5.4). Nil disables record emission (tests, CLI).
	RemovalLog *RemovalLogger
	// CaptureTimeout bounds each runner log capture attempt (RUN-186,
	// docs/28 §5.2). Zero defaults to 10s.
	CaptureTimeout time.Duration
	// IdleRecycleTimeout bounds one background idle-recycle pass (docs/22
	// §6.2). Zero applies DefaultIdleRecycleTimeout.
	IdleRecycleTimeout           time.Duration
	GlobalMaxRunners             int
	ShutdownTimeout              time.Duration
	ShutdownPollInterval         time.Duration
	Interval                     time.Duration
	ScaleToZeroGracePeriod       time.Duration
	TaskExitHandler              TaskExitHandler
	GhostSweepOfflineCycles      int
	GhostSweepMaxDeregistrations int
	// EnrichConclusions enables conclusion enrichment on job completion
	// (docs/21 §5.3): when a busy-to-idle transition closes a job row, the
	// controller asks the forge for the runner's latest job once and stores
	// the external job id and conclusion. Effective only when the resolved
	// provider implements RunnerJobsLister; failures fail open. Enabled by
	// the enrich-job-conclusions config default.
	EnrichConclusions bool
	// EngineOwnership selects the cross-instance engine safety mode (RUN-241,
	// docs/33 §3.5): config.EngineOwnershipStrict (default, tombstone-gated
	// destructive actions) or config.EngineOwnershipAdoptAll (one-shot escape
	// hatch that treats every managed container as owned). Empty is strict.
	EngineOwnership string
}

// PoolController orchestrates the lifecycle control loop across all runner pools (docs/03 §1).
type PoolController struct {
	mu                      sync.RWMutex
	provisionMu             sync.Mutex // single-writer provisioning lock (RUN-38)
	db                      PoolRepository
	jobRecorder             JobHistoryRecorder
	engine                  ContainerProvider
	providerResolver        GitProviderResolver
	reconciler              *Reconciler
	eventListener           *EventListener
	taskExitHandler         TaskExitHandler
	dataDir                 string
	removalLog              *RemovalLogger
	captureTimeout          time.Duration
	globalMaxRunners        int
	shutdownTimeout         time.Duration
	shutdownPollInterval    time.Duration
	interval                time.Duration
	scaleToZeroGracePeriod  time.Duration
	ghostOfflineCycles      int
	ghostMaxDeregistrations int
	enrichConclusions       bool
	engineOwnership         string   // cross-instance safety mode (RUN-241, docs/33 §3.5): strict default, adopt-all escape hatch
	stopping                sync.Map // container id -> lifetime stop in flight
	drainMu                 sync.Mutex
	drainingPools           map[int64]drainEntry // pool id -> drain metadata for gracefully deleted pools (docs/25 §4.2)
	pendingDrains           map[int64]int        // pool id -> scheduled drains not yet finished; guarded by drainMu
	unstopped               map[string]bool      // runners a hard delete could not stop, tried again even while busy; guarded by drainMu
	ghostMu                 sync.Mutex
	removedMu               sync.Mutex
	recentlyRemoved         map[string]time.Time     // container id -> when we removed it (RUN-234 die-event suppression)
	ghostCounters           map[int64]map[string]int // pool id -> runner name -> consecutive offline-untracked cycles (docs/20 §4.1)
	foreignMu               sync.Mutex
	foreignPools            map[int64]ForeignPool // pool id -> foreign discovery (RUN-239, docs/33 §3.2)
	foreignWarned           map[int64]bool        // pool id -> warning already logged this boot

	pollMu      sync.Mutex
	lastPollAt  map[int64]time.Time // pool id -> last completed demand poll (docs/24 §5.4)
	pollBackoff map[int64]int       // pool id -> consecutive poll failures; each adds one interval (cap 5×)
	jitterFn    func() float64      // returns [0,1); injectable for deterministic tests

	poolIDsMu     sync.RWMutex
	poolIDsByName map[string]int64 // spawn-time name -> pool id; resolves legacy events/containers (RUN-126)

	queue    []ProvisionRequest // internal provisioning queue for quota saturation (RUN-39); guarded by mu
	queueSeq uint64             // last ProvisionRequest.seq handed out; guarded by mu

	demand        webhookDemandTracker // queued-webhook jobs awaiting a runner, per pool (warm-first provisioning)
	bookedMu      sync.Mutex
	bookedCapLog  map[int64]time.Time                // pool id -> last "booked demand capped" log (RUN-322)
	bookedRounds  map[int64]map[string]recoveryRound // pool id -> target -> last recovery round (RUN-322)
	state         ControllerState
	lastHeartbeat time.Time
	lifetimeStops int // Reconcile calls waiting for lifetime stops
	logger        *slog.Logger

	diagMu      sync.RWMutex
	diagnostics map[int64]PoolDiagnosticState

	// Background work the pool RPCs schedule, so they return as soon as the
	// database is changed (docs/22 §5.5): reconciles, drains of deleted pools
	// and, for spawn-identity edits, per-pool idle recycles (docs/22 §6.2). It
	// runs on the controller's lifecycle, never the request: drains on
	// drainCtx, the rest on bgCtx, which ends with the control loop. A drain
	// only removes what the delete asked for, so it outlives the signal: a
	// drain shutdown lets it finish (awaitBackground).
	bgCtx              context.Context
	bgCancel           context.CancelFunc
	drainCtx           context.Context
	drainCancel        context.CancelFunc
	bgClosed           bool // shutdown is waiting for bgWG; nothing more starts
	idleRecycleTimeout time.Duration
	bgMu               sync.Mutex
	recycleRuns        map[int64]bool // pool id -> pass in flight; true = rerun requested by a newer edit
	reconcileScheduled bool           // a scheduled reconcile has yet to finish
	reconcileAgain     bool           // another was asked for since the worker's cycle began
	bgWG               sync.WaitGroup
	// deregisterHolds maps a pool target to when discretionary removals may
	// try to deregister on it again. Guarded by bgMu.
	deregisterHolds  map[string]time.Time
	deregisterBudget time.Duration // per cycle, see idleDeregisterBudget
	// removalTimeout bounds one removal nothing else bounds: the log capture, a
	// whole runner stop and the container removal.
	removalTimeout time.Duration
	now            func() time.Time // clock for deferral bookkeeping
}

// NewPoolController creates a new lifecycle control loop engine.
// engineOwnershipMode normalizes the ControllerOptions value: empty (the
// zero value in most constructions) resolves to strict so the safe
// behavior is what happens by accident (RUN-241, docs/33 §3.5). Unknown
// non-empty values are validated upstream by config.Validate and rejected
// at boot; here they are treated as strict, failing safe.
func engineOwnershipMode(v string) string {
	switch v {
	case config.EngineOwnershipAdoptAll:
		return config.EngineOwnershipAdoptAll
	default:
		return config.EngineOwnershipStrict
	}
}

func NewPoolController(opts ControllerOptions) *PoolController {
	if opts.Interval <= 0 {
		opts.Interval = DefaultControlLoopInterval
	}
	if opts.Reconciler == nil && opts.ContainerEngine != nil {
		opts.Reconciler = NewReconciler(opts.ContainerEngine)
	}

	globalMax := opts.GlobalMaxRunners
	if globalMax <= 0 {
		globalMax = DefaultTotalAllowedRunners
	}

	shutdownTimeout := opts.ShutdownTimeout
	if shutdownTimeout <= 0 {
		shutdownTimeout = DefaultShutdownTimeout
	}
	shutdownPollInterval := opts.ShutdownPollInterval
	if shutdownPollInterval <= 0 {
		shutdownPollInterval = DefaultShutdownPollInterval
	}

	jobRec := opts.JobRecorder
	if jobRec == nil && opts.DB != nil {
		if rec, ok := opts.DB.(JobHistoryRecorder); ok {
			jobRec = rec
		}
	}

	gracePeriod := opts.ScaleToZeroGracePeriod
	if gracePeriod <= 0 {
		gracePeriod = DefaultScaleToZeroGracePeriod
	}

	ghostCycles := opts.GhostSweepOfflineCycles
	if ghostCycles <= 0 {
		ghostCycles = DefaultGhostSweepOfflineCycles
	}
	ghostMax := opts.GhostSweepMaxDeregistrations
	if ghostMax <= 0 {
		ghostMax = DefaultGhostSweepMaxDeregistrations
	}

	captureTimeout := opts.CaptureTimeout
	if captureTimeout <= 0 {
		captureTimeout = DefaultRunnerCaptureTimeout
	}

	recycleTimeout := opts.IdleRecycleTimeout
	if recycleTimeout <= 0 {
		recycleTimeout = DefaultIdleRecycleTimeout
	}
	bgCtx, bgCancel := context.WithCancel(context.Background())
	drainCtx, drainCancel := context.WithCancel(context.Background())

	ctrl := PoolController{
		db:                      opts.DB,
		jobRecorder:             jobRec,
		engine:                  opts.ContainerEngine,
		providerResolver:        opts.ProviderResolver,
		reconciler:              opts.Reconciler,
		eventListener:           opts.EventListener,
		taskExitHandler:         opts.TaskExitHandler,
		dataDir:                 opts.DataDir,
		removalLog:              opts.RemovalLog,
		captureTimeout:          captureTimeout,
		removalTimeout:          captureTimeout + 2*RunnerStopTimeout,
		globalMaxRunners:        globalMax,
		shutdownTimeout:         shutdownTimeout,
		shutdownPollInterval:    shutdownPollInterval,
		interval:                opts.Interval,
		scaleToZeroGracePeriod:  gracePeriod,
		state:                   StateStopped,
		ghostOfflineCycles:      ghostCycles,
		ghostMaxDeregistrations: ghostMax,
		enrichConclusions:       opts.EnrichConclusions,
		engineOwnership:         engineOwnershipMode(opts.EngineOwnership),
		ghostCounters:           make(map[int64]map[string]int),
		lastPollAt:              make(map[int64]time.Time),
		pollBackoff:             make(map[int64]int),
		jitterFn:                func() float64 { return rand.Float64() },
		poolIDsByName:           make(map[string]int64),
		logger:                  logging.For("controller"),
		drainingPools:           make(map[int64]drainEntry),
		pendingDrains:           make(map[int64]int),
		unstopped:               make(map[string]bool),
		recentlyRemoved:         make(map[string]time.Time),
		foreignPools:            make(map[int64]ForeignPool),
		foreignWarned:           make(map[int64]bool),
		diagnostics:             make(map[int64]PoolDiagnosticState),
		bgCtx:                   bgCtx,
		bgCancel:                bgCancel,
		drainCtx:                drainCtx,
		drainCancel:             drainCancel,
		idleRecycleTimeout:      recycleTimeout,
		recycleRuns:             make(map[int64]bool),
		deregisterHolds:         make(map[string]time.Time),
		deregisterBudget:        idleDeregisterBudget,
		now:                     time.Now,
	}

	// Legacy adoption (RUN-126): containers spawned before the pool-id label
	// existed carry only a pool-name label; resolve those by name at audit time
	// so boot-time adoption of in-flight runners survives the upgrade (docs/03 §2).
	if ctrl.reconciler != nil && ctrl.db != nil {
		ctrl.reconciler.SetPoolNameResolver(ctrl.resolvePoolIDByName)
	}

	return &ctrl
}

// resolvePoolIDByName maps a pool name to its database id, falling back to a
// direct database lookup on cache misses (boot-time audits run before the
// first Reconcile refreshes the cache).
func (c *PoolController) resolvePoolIDByName(name string) (int64, bool) {
	c.poolIDsMu.RLock()
	id, ok := c.poolIDsByName[name]
	c.poolIDsMu.RUnlock()
	if ok {
		return id, true
	}

	if c.db == nil {
		return 0, false
	}
	pools, err := c.db.ListRunnerPools(context.Background())
	if err != nil {
		return 0, false
	}
	c.refreshPoolIDs(pools)
	c.poolIDsMu.RLock()
	defer c.poolIDsMu.RUnlock()
	id, ok = c.poolIDsByName[name]
	return id, ok
}

// refreshPoolIDs rebuilds the name->id cache from the current pool list.
func (c *PoolController) refreshPoolIDs(pools []db.RunnerPool) {
	c.poolIDsMu.Lock()
	defer c.poolIDsMu.Unlock()
	c.poolIDsByName = make(map[string]int64, len(pools))
	for _, p := range pools {
		c.poolIDsByName[p.Name] = p.ID
	}
}

// State returns the current lifecycle state of the controller.
func (c *PoolController) State() ControllerState {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.state
}

// Pause temporarily halts runner provisioning and pool reconciliation.
func (c *PoolController) Pause() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state == StateRunning {
		c.state = StatePaused
		c.logger.Info("pool controller paused")
	}
}

// Resume unpauses the controller, restoring active reconciliation.
func (c *PoolController) Resume() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state == StatePaused {
		c.state = StateRunning
		c.logger.Info("pool controller resumed")
	}
}

// Boot executes the structured startup sequence per docs/03 §1:
// 1. Rebuild in-memory container state from host engine
// 2. Verify container engine connectivity
// 3. Load active runner pools from DB
// 4. Validate provider credentials
// 5. Provision min_idle_runners per pool
func (c *PoolController) Boot(ctx context.Context) error {
	c.mu.Lock()
	c.state = StateBooting
	c.mu.Unlock()

	c.logger.Info("executing control loop boot sequence")

	if c.engineOwnership == config.EngineOwnershipAdoptAll {
		c.logger.Warn("engine ownership escape hatch ACTIVE: every managed container on this engine is treated as owned and cross-instance protection is disabled (RUN-241, docs/33 §3.5)",
			"mode", c.engineOwnership,
			"hint", "SUPERVISOR_ENGINE_OWNERSHIP=adopt-all is a one-shot recovery switch - remove it after the orphans are claimed so strict protection returns on the next boot")
	}

	// 1. Rebuild state by querying supervisor-managed containers. Runners a
	// previous lifetime detached from on shutdown (docs/03 §7) are adopted
	// here and count toward pool targets from the first reconcile on.
	rebuilt := c.reconciler == nil
	if c.reconciler != nil {
		report, err := c.reconciler.RebuildState(ctx)
		if err != nil {
			c.logger.Warn("failed to rebuild state from engine during boot", "err", err)
		} else {
			rebuilt = true
			c.logger.Info("boot state sync completed", "adopted", len(report.Adopted), "active", len(report.Active))
			c.noteOpenJobs(ctx, report.Adopted)
			for _, r := range report.Adopted {
				c.logger.Info("adopted runner container from previous supervisor lifetime",
					"pool", r.PoolName, "pool_id", r.PoolID, "id", r.ID, "name", r.Name, "state", r.State)
			}
		}
	}

	// Crash recovery (docs/21 §5.4): a job_history row still open from a
	// previous supervisor lifetime is closed as 'interrupted' unless its
	// runner's container was just adopted - that job survived the restart,
	// and the busy-state sync or the reap path closes the row with the real
	// outcome. Skipped while the engine listing is unavailable: without it
	// every surviving job would be misrecorded, and Start re-runs Boot.
	if c.jobRecorder != nil && rebuilt {
		var keep []db.JobRunnerKey
		if c.reconciler != nil {
			keep = c.reconciler.TrackedJobKeys()
		}
		if n, err := c.jobRecorder.CloseInterruptedOpenJobs(ctx, time.Now().UTC(), keep); err != nil {
			c.logger.Warn("boot job-row recovery failed", "err", err)
		} else if n > 0 {
			c.logger.Info("closed interrupted job rows from previous run", "count", n)
		}
	}

	// 2. Verify container engine connectivity
	if c.engine != nil {
		if err := c.engine.Ping(ctx); err != nil {
			c.mu.Lock()
			c.state = StateStopped
			c.mu.Unlock()
			return fmt.Errorf("%w: %v", ErrEngineUnreachable, err)
		}
	}

	// 3. Load active pools
	pools, err := c.loadPools(ctx)
	if err != nil {
		c.mu.Lock()
		c.state = StateStopped
		c.mu.Unlock()
		return fmt.Errorf("loading pools during boot: %w", err)
	}

	// 4. Validate provider credentials & 5. Provision min_idle_runners
	ctx = c.withDeregisterBudget(ctx)
	c.markOutdatedPools(ctx, pools)
	for _, p := range pools {
		if err := c.validateAndProvisionPool(ctx, p); err != nil {
			c.logger.Error("failed validating or provisioning pool on boot", "pool", p.Name, "err", err)
		}
	}

	c.mu.Lock()
	c.state = StateRunning
	c.lastHeartbeat = time.Now()
	c.mu.Unlock()

	c.logger.Info("control loop boot completed successfully", "pools", len(pools))
	return nil
}

// Reconcile executes a single reconciliation cycle across all pools:
// audits running containers, detects exited containers, reaps them, and provisions replacements (docs/03 §1, §4).
// Runners over their lifetime limit are stopped last, without provisionMu, so
// webhook and event driven spawning goes on. The call still waits for them, so
// the control loop's periodic work pauses for up to about a runner stop.
func (c *PoolController) Reconcile(ctx context.Context) error {
	hung, err := c.reconcileCycle(ctx)
	hung = c.startDeadlineChecks(hung)
	if len(hung) == 0 {
		return err
	}
	c.mu.Lock()
	c.lifetimeStops++
	c.mu.Unlock()

	c.terminateHungRunners(ctx, hung)

	// The loop is alive: the next cycle gets a full heartbeat period.
	c.mu.Lock()
	c.lifetimeStops--
	c.lastHeartbeat = time.Now()
	c.mu.Unlock()
	return err
}

// reconcileCycle is the part of Reconcile that holds provisionMu. It returns
// the runners to lifetime-terminate.
func (c *PoolController) reconcileCycle(ctx context.Context) (hung []hungRunner, err error) {
	c.provisionMu.Lock()
	defer c.provisionMu.Unlock()
	ctx = c.withDeregisterBudget(ctx)

	c.mu.RLock()
	state := c.state
	c.mu.RUnlock()

	// A cancelled cycle does nothing: a scheduled one may have waited for the
	// lock past the start of a shutdown.
	if ctx.Err() != nil || state == StatePaused || state == StateStopped {
		return nil, nil
	}

	// 1. Audit containers across all pools
	if c.reconciler != nil {
		report, err := c.reconciler.Audit(ctx)
		if err != nil {
			c.logger.Warn("audit cycle failed", "err", err)
		} else {
			c.noteOpenJobs(ctx, report.Adopted)
			// Reap any exited containers detected during audit cycle
			for _, exited := range report.Exited {
				c.reapContainer(ctx, exited.ID, exited.PoolID, exited.PoolName, exited.ExitCode, true)
			}
		}
	}

	// 2. Refresh runtime settings from DB if available (docs/02 §4)
	if reader, ok := c.db.(AppSettingsReader); ok {
		if setting, err := reader.GetAppSetting(ctx, "total_allowed_runners"); err == nil {
			if val, err := strconv.Atoi(setting.Value); err == nil && val > 0 {
				c.globalMaxRunners = val
			}
		}
	}

	// Deferred, so that a removed pool's drain below is done with its runners
	// first, and so that a cycle that fails early still retries.
	defer c.retryDeregisteredStops()

	// 3. Drain queued provisioning requests if global capacity has freed
	c.drainQueue(ctx)

	// 4. Load active pools from DB
	pools, err := c.loadPools(ctx)
	if err != nil {
		return nil, fmt.Errorf("loading pools for reconcile: %w", err)
	}
	c.refreshPoolIDs(pools)
	c.markOutdatedPools(ctx, pools)

	// 5. Detect removed pools and drain their runners (keyed by pool id so
	// renames never look like deletes; RUN-126, docs/22 §5.4)
	currentPools := make(map[int64]struct{}, len(pools))
	for _, p := range pools {
		currentPools[p.ID] = struct{}{}
	}

	type removedPool struct {
		id   int64
		name string
	}
	var removedPools []removedPool
	if c.reconciler != nil {
		c.reconciler.mu.RLock()
		for trackedID, poolMap := range c.reconciler.tracked {
			if _, exists := currentPools[trackedID]; !exists {
				name := ""
				for _, r := range poolMap {
					name = r.PoolName
					break
				}
				removedPools = append(removedPools, removedPool{id: trackedID, name: name})
			}
		}
		c.reconciler.mu.RUnlock()
		c.forgetUnstopped()
	}

	for _, removed := range removedPools {
		if c.drainScheduled(removed.id) {
			continue // DeletePool's own drain is tearing it down
		}
		if c.retryDrain(removed.id) {
			continue
		}
		if c.engineOwnership != config.EngineOwnershipAdoptAll {
			// Ownership gate (RUN-239, docs/33 §3.2): a tracked pool missing from
			// the database is only "removed" if this database deleted it
			// (tombstone). Without the tombstone the pool belongs to a foreign
			// supervisor instance on the shared engine - its runners are never
			// stopped or deregistered.
			owned, err := c.poolHasTombstone(ctx, removed.id)
			if err != nil {
				c.logger.Error("ownership check failed, skipping removed-pool drain", "pool", removed.name, "pool_id", removed.id, "err", err)
				c.recordForeignPool(removed.id, removed.name)
				continue
			}
			if !owned {
				c.skipForeignPool(ctx, removed.id, removed.name)
				continue
			}
			// Escape hatch (RUN-241, docs/33 §3.5): adopt-all falls through to the
			// pre-docs/33 drain below, restoring one-shot orphan takeover after a
			// wiped/restored data dir or engine move. Boot logs a prominent notice.
		}
		// Restart and out-of-band deletes converge gracefully: idle runners
		// are terminated now, busy runners finish their job under the
		// DefaultDrainBackstop (docs/25 §4.5). An explicit hard drain via
		// DeletePool supersedes this through the draining-set check.
		c.logger.Info("pool removed from database, draining gracefully", "pool", removed.name, "pool_id", removed.id)
		c.drainPool(ctx, removed.id, removed.name, 0, true)
	}

	// 6. Pick the busy runners whose job exceeds max_runner_lifetime_seconds (docs/03 §4, §7; docs/23)
	hung = c.checkHungRunners(ctx, pools)

	// 7. Reconcile pool targets (converges up or down to live targets)
	for _, p := range pools {
		if err := c.reconcilePool(ctx, p); err != nil {
			c.logger.Error("failed reconciling pool target", "pool", p.Name, "err", err)
		}
	}

	c.mu.Lock()
	c.lastHeartbeat = time.Now()
	c.mu.Unlock()

	return hung, nil
}

// CheckHungRunners inspects all pools and force-terminates busy runners whose
// job exceeds the pool's max_runner_lifetime_seconds, anchored at first busy
// assignment (docs/03 §4, §7; docs/23). Idle standbys are never terminated; the
// kill records a job_history 'timeout' row for the mid-job runner.
func (c *PoolController) CheckHungRunners(ctx context.Context) error {
	hung, err := c.findHungRunners(ctx)
	if err != nil {
		return err
	}
	c.terminateHungRunners(ctx, hung)
	return nil
}

func (c *PoolController) findHungRunners(ctx context.Context) ([]hungRunner, error) {
	c.provisionMu.Lock()
	defer c.provisionMu.Unlock()

	pools, err := c.loadPools(ctx)
	if err != nil {
		return nil, fmt.Errorf("loading pools for hung check: %w", err)
	}

	return c.checkHungRunners(ctx, pools), nil
}

// hungRunner is a busy runner, or one of unknown state, picked for lifetime
// termination.
type hungRunner struct {
	poolID   int64
	poolName string
	r        RunnerStatus
	anchor   time.Time
	now      time.Time
	// unknown marks a runner past its deadline that the provider has yet to
	// answer for: it is looked into before anything is decided (checkDeadline).
	// limited says that its pool has a lifetime limit.
	unknown bool
	limited bool
}

// checkHungRunners picks the runners to lifetime-terminate and marks them as
// stopping. The caller holds provisionMu and must pass the result to
// terminateHungRunners after releasing it: stopping a runner waits for its job
// to be cancelled (RUN-319), which must not happen under the lock spawning
// needs.
func (c *PoolController) checkHungRunners(ctx context.Context, pools []db.RunnerPool) (hung []hungRunner) {
	if c.engine == nil || c.reconciler == nil {
		return nil
	}

	now := time.Now().UTC()
	for _, p := range pools {
		lifetimeLimit := time.Duration(p.MaxRunnerLifetimeSeconds) * time.Second

		// docs/21 §5.4: belt-and-braces — open rows older than 2x the lifetime
		// limit are crash leftovers; close them as 'interrupted'. Not those of
		// tracked runners: a job that survived a restart can be that old, and
		// its runner's stop or exit closes its row.
		if c.jobRecorder != nil && lifetimeLimit > 0 {
			var tracked []string
			for _, r := range c.reconciler.TrackedPoolRunners(p.ID) {
				tracked = append(tracked, r.Name)
			}
			if n, err := c.jobRecorder.CloseStaleOpenJobs(ctx, p.ID, now.Add(-2*lifetimeLimit), now, tracked); err != nil {
				c.logger.Warn("closing stale open job rows", "pool", p.Name, "err", err)
			} else if n > 0 {
				c.logger.Info("closed stale open job rows", "pool", p.Name, "count", n)
			}
		}

		// A runner of unknown state has a deadline even without a limit: one
		// whose agent is gone, or that is never listed, would otherwise hold
		// its slot for good (docs/19 §2.6).
		deadline := lifetimeLimit
		if deadline <= 0 {
			deadline = DefaultDrainBackstop
		}

		tracked := c.reconciler.TrackedPoolRunners(p.ID)
		for _, r := range tracked {
			// One without a registration is retryDeregisteredStops'.
			if r.State != "running" || r.stopDue() {
				continue
			}
			// Idle by its container alone counts too: the provider has yet to answer.
			if r.unconfirmed() {
				if r.AdoptedAt.IsZero() || now.Sub(r.AdoptedAt) <= deadline || now.Before(r.DeadlineRetryAt) {
					continue
				}
				if c.claimStop(p.ID, r.ID) {
					hung = append(hung, hungRunner{poolID: p.ID, poolName: p.Name, r: r, anchor: r.AdoptedAt, now: now,
						unknown: true, limited: lifetimeLimit > 0})
				}
				continue
			}
			if !r.IsBusy || lifetimeLimit <= 0 {
				continue // idle standbys are never lifetime-terminated (docs/23 §4.3)
			}

			// docs/23 §4.3: the lifetime clock is anchored at first busy
			// assignment, not spawn (BusySince, spawn-clock fallback docs/23 §4.4.1).
			anchor, anchorSrc, ok := c.busyAnchor(p.Name, r)
			if !ok {
				continue
			}

			if elapsed := now.Sub(anchor); elapsed > lifetimeLimit {
				c.logger.Warn("hung runner exceeded max lifetime, force terminating",
					"pool", p.Name,
					"runner_id", r.ID,
					"runner_name", r.Name,
					"elapsed", elapsed,
					"limit", lifetimeLimit,
					"anchor", anchor,
					"anchor_source", anchorSrc,
				)

				if c.claimStop(p.ID, r.ID) {
					hung = append(hung, hungRunner{poolID: p.ID, poolName: p.Name, r: r, anchor: anchor, now: now})
				}
			}
		}
	}

	// Graceful-drain backstop (docs/25 §4.4): whatever is still running in a
	// deleted pool keeps a lifetime kill switch — the pool's
	// max_runner_lifetime when it had one, else DefaultDrainBackstop. It holds
	// whatever state the runner is in: a webhook may call one idle that nothing
	// will try to stop again. Only one without a registration is left to
	// retryDeregisteredStops, which tries it every cycle: it takes no job, so it
	// has no limit to run out. Entries retire once the pool's last container is
	// gone.
	c.drainMu.Lock()
	draining := make(map[int64]drainEntry, len(c.drainingPools))
	for id, e := range c.drainingPools {
		draining[id] = e
	}
	c.drainMu.Unlock()

	for poolID, entry := range draining {
		tracked := c.reconciler.TrackedPoolRunners(poolID)
		alive := 0
		for _, r := range tracked {
			if r.State != "running" {
				continue
			}
			alive++
			if r.stopDue() {
				continue
			}
			// The job's start, else when the runner was found, else its spawn.
			anchor := r.BusySince
			if anchor.IsZero() {
				anchor = r.AdoptedAt
			}
			if anchor.IsZero() {
				anchor = r.SpawnedAt
			}
			if anchor.IsZero() {
				continue
			}

			if now.Sub(anchor) > entry.limit {
				c.logger.Warn("drained runner exceeded backstop, force terminating",
					"pool", entry.name,
					"pool_id", poolID,
					"runner_id", r.ID,
					"runner_name", r.Name,
					"elapsed", now.Sub(anchor),
					"limit", entry.limit,
					"anchor", anchor,
				)

				if c.claimStop(poolID, r.ID) {
					hung = append(hung, hungRunner{poolID: poolID, poolName: entry.name, r: r, anchor: anchor, now: now})
				}
			}
		}

		if alive == 0 {
			c.drainMu.Lock()
			delete(c.drainingPools, poolID)
			c.drainMu.Unlock()
			c.logger.Info("graceful drain complete", "pool", entry.name, "pool_id", poolID)
		}
	}
	return hung
}

// busyAnchor returns the docs/23 lifetime clock for a busy runner: BusySince
// when set, else the spawn clock (docs/23 §4.4.1) so the guarantee never
// depends on anchor bookkeeping being complete. ok=false means no anchor at
// all — the caller must skip the runner.
func (c *PoolController) busyAnchor(poolName string, r RunnerStatus) (time.Time, string, bool) {
	anchor := r.BusySince
	src := "busy"
	if anchor.IsZero() {
		anchor, src = r.SpawnedAt, "spawn"
		if anchor.IsZero() {
			return time.Time{}, "", false
		}
		c.logger.Warn("busy runner without busy anchor, falling back to spawn time",
			"pool", poolName,
			"runner_id", r.ID,
			"runner_name", r.Name,
		)
	}
	return anchor, src, true
}

// terminateHungRunners stops the picked runners in parallel, then lets queued
// requests use the freed capacity. It must be called without provisionMu.
func (c *PoolController) terminateHungRunners(ctx context.Context, hung []hungRunner) {
	if len(hung) == 0 {
		return
	}
	var wg sync.WaitGroup
	for _, h := range hung {
		wg.Add(1)
		go func(h hungRunner) {
			defer wg.Done()
			defer c.unmarkStopping(h.r.ID)
			if h.unknown {
				c.checkDeadline(ctx, h)
				return
			}
			c.terminateHungRunner(ctx, h.poolID, h.poolName, h.r, h.anchor, h.now)
		}(h)
	}
	wg.Wait()

	c.provisionMu.Lock()
	defer c.provisionMu.Unlock()
	c.drainQueue(ctx)
}

// terminateHungRunner force-terminates a busy runner that exceeded its
// lifetime limit — shared by the per-pool lifetime check (docs/23 §4.3) and
// the graceful-drain backstop (docs/25 §4.4). anchor is the docs/23 busy
// clock the elapsed time was measured from; job-history rows for deleted
// pools are already cascade-gone, making the timeout record a benign no-op
// (docs/25 §4.3).
//
// The row is recorded before the stop: the runner reports the cancelled job
// while it stops, and that webhook must find the row already closed as
// 'timeout'.
func (c *PoolController) terminateHungRunner(ctx context.Context, poolID int64, poolName string, r RunnerStatus, anchor, now time.Time) {
	// Record timeout in job_history (docs/21 §5.2, docs/23 §4.3): every
	// lifetime termination is mid-job (busy-only switch, docs/23 §4.3); the
	// row anchors at the same clock that fired the kill, not at spawn.
	recordTimeout := func(logPath string) {
		if c.jobRecorder == nil {
			return
		}
		runnerName := r.Name
		if runnerName == "" {
			runnerName = r.ID
		}
		if err := c.jobRecorder.RecordJobTimeout(ctx, poolID, runnerName, logPath, anchor, now); err != nil {
			c.logger.Error("failed recording job timeout", "runner", runnerName, "err", err)
		}
	}

	// Capture, terminate, untrack, and record via the RUN-186 choke point.
	_, termErr := c.terminateAndRecord(ctx, removalOpts{
		poolID:     poolID,
		r:          r,
		reason:     RemovalReasonLifetimeLimit,
		untrack:    true,
		beforeStop: recordTimeout,
	})
	if termErr != nil {
		c.logger.Error("failed to force terminate hung runner", "id", r.ID, "err", termErr)
	}
}

// deadlineRetryInterval is how long a runner of unknown state that nothing
// could settle is left alone before it is looked at again.
const deadlineRetryInterval = 10 * time.Minute

// startDeadlineChecks starts the checks on runners of unknown state in the
// background and returns the other runners. A check asks the engine and the
// provider, either of which may hang, so no cycle waits for one. The stopping
// marks keep later cycles off these runners meanwhile.
func (c *PoolController) startDeadlineChecks(hung []hungRunner) (others []hungRunner) {
	var checks []hungRunner
	for _, h := range hung {
		if h.unknown {
			checks = append(checks, h)
		} else {
			others = append(others, h)
		}
	}
	if len(checks) == 0 {
		return others
	}

	c.bgMu.Lock()
	defer c.bgMu.Unlock()
	if c.bgClosed {
		for _, h := range checks {
			c.unmarkStopping(h.r.ID)
		}
		return others
	}
	c.bgWG.Add(1)
	go func() {
		defer c.bgWG.Done()
		c.terminateHungRunners(c.bgCtx, checks)
	}()
	return others
}

// checkDeadline settles a runner whose deadline has passed with the provider yet
// to say what it is doing (docs/19 §2.6). Its container comes first: a job there
// starts the lifetime clock. Else the provider is asked to delete the
// registration, as a job can leave a process that only looks like a waiting
// agent. Where the provider cannot answer, a runner that shows such an agent is
// kept as idle by its container, and one that shows nothing is stopped in a pool
// with a lifetime limit and kept in one without.
func (c *PoolController) checkDeadline(ctx context.Context, h hungRunner) {
	log := c.logger.With("pool", h.poolName, "pool_id", h.poolID, "runner_id", h.r.ID, "runner_name", h.r.Name)
	r, ok := c.reconciler.lookup(h.poolID, h.r.ID)
	if !ok || r.State != "running" || !r.unconfirmed() {
		return
	}

	busy, probeErr := c.hasJob(ctx, r.ID)
	switch {
	case ctx.Err() != nil:
		return
	case probeErr == nil && busy:
		c.reconciler.MarkRunnerBusy(r.ID, true)
		return
	}
	// A container that cannot be read takes back nothing it showed before.
	waiting := probeErr == nil || (r.IdleByContainer && !errors.Is(probeErr, ErrNoRunnerAgent))

	callCtx, cancel := context.WithTimeout(ctx, c.deregisterBudget)
	deregErr := c.deregisterRunner(callCtx, r)
	cancel()
	if deregErr == nil {
		// Without its registration it takes no job any more.
		c.reconciler.MarkRunnerBusy(r.ID, false)
	}
	if ctx.Err() != nil {
		return
	}
	if errors.Is(deregErr, provider.ErrRunnerBusy) {
		c.reconciler.MarkRunnerBusy(r.ID, true)
		return
	}
	// Something else may have shown its state meanwhile: unless the
	// registration is deleted now, the rules for that state apply. A container
	// that exited meanwhile is left to the reap, which knows how its job ended.
	current, ok := c.reconciler.lookup(h.poolID, r.ID)
	if !ok || current.State != "running" || (!current.unconfirmed() && deregErr != nil) {
		return
	}
	gone := deregErr == nil || (errors.Is(deregErr, provider.ErrRunnerNotRegistered) && !errors.Is(deregErr, errGuessedRegistration))
	if !gone && (waiting || !h.limited) {
		if waiting {
			c.reconciler.markIdleByContainer(r.ID)
		}
		c.reconciler.update(r.ID, func(s *RunnerStatus) {
			if !waiting && s.IdleByContainer {
				s.IdleByContainer, s.StateUnknown = false, true
			}
			s.DeadlineRetryAt = time.Now().UTC().Add(deadlineRetryInterval)
			s.UnknownWarned = true
		})
		if !r.UnknownWarned {
			log.Warn("keeping a runner the provider cannot answer for; check it and remove its container if it has no job",
				"since_adoption", h.now.Sub(h.anchor), "waiting_agent", waiting, "container", probeErr, "err", deregErr)
		}
		return
	}

	log.Warn("stopping a runner at its deadline", "since_adoption", h.now.Sub(h.anchor),
		"waiting_agent", waiting, "container", probeErr, "err", deregErr)
	// A job it had before the restart may have left its row open. One shown
	// waiting did not run out of time.
	closeRow := func(logPath string) {
		if !h.limited || waiting {
			c.closeJobRowOnDeath(ctx, h.poolID, r.Name, 0, 0, false, logPath)
			return
		}
		if c.jobRecorder == nil {
			return
		}
		started := r.JobStartedAt
		if started.IsZero() {
			started = h.anchor
		}
		if err := c.jobRecorder.RecordJobTimeout(ctx, h.poolID, r.Name, logPath, started, h.now); err != nil {
			log.Error("failed recording job timeout", "err", err)
		}
	}
	if _, err := c.terminateAndRecord(ctx, removalOpts{
		poolID: h.poolID, r: r, reason: RemovalReasonLifetimeLimit, deregErr: deregErr, untrack: true,
		beforeStop: closeRow,
	}); err != nil {
		log.Error("failed to stop a runner past its deadline", "err", err)
	}
}

// errStopCutOff marks a stop that the caller's context cut off: it may not have
// happened, so the runner is still tracked and no removal is recorded.
var errStopCutOff = errors.New("runner stop cut off")

// errKeptForJob marks a runner that was not stopped after all (stillIdle).
var errKeptForJob = errors.New("runner kept: it may have a job")

// removalOpts carries the per-path context for terminateAndRecord.
type removalOpts struct {
	poolID      int64
	r           RunnerStatus
	reason      string
	exitCode    *int
	deregErr    error  // deregisterRunner result (nil = ok or does not apply)
	untrack     bool   // remove the runner from reconciler tracking after termination
	skipCapture string // non-empty: capture is skipped and this reason is recorded
	// stillIdle, when set, is asked right before the stop; false keeps the runner.
	stillIdle func(context.Context) bool
	// beforeStop, when set, runs between the log capture and the stop.
	beforeStop func(logPath string)
	// recorded says that an earlier try at this removal wrote its record:
	// neither the capture nor the record is repeated.
	recorded bool
}

// terminateAndRecord is the RUN-186 removal choke point (docs/28 §5.2):
// every termination path flows through best-effort stdout capture, force
// termination, optional tracking cleanup, and exactly one structured
// removal record in removals.jsonl. Persistence never gates the lifecycle —
// capture and record failures are logged and swallowed. The terminate error
// is returned so callers that surface it (API) keep doing so.
//
// A stop that fails once ctx is done is the exception (errStopCutOff): the
// engine client gave up, or never sent it, so the container may well be
// running. It stays tracked, for a shutdown to stop or the next start to adopt,
// and nothing is recorded.
func (c *PoolController) terminateAndRecord(ctx context.Context, o removalOpts) (string, error) {
	var capture RemovalCapture
	switch {
	case o.recorded:
	case o.skipCapture != "":
		capture.Skipped = o.skipCapture
	case c.dataDir != "" && c.engine != nil:
		// Hard cap on the capture attempt (docs/28 §5.2): removal must never
		// wait on a stuck Docker log API longer than the knob allows.
		captureCtx, cancelCapture := context.WithTimeout(ctx, c.captureTimeout)
		path, err := c.engine.CaptureLogs(captureCtx, o.r.ID, c.dataDir)
		cancelCapture()
		switch {
		case err == nil:
			capture = RemovalCapture{OK: true, File: path}
			if info, statErr := os.Stat(path); statErr == nil {
				capture.Bytes = info.Size()
			}
		case errors.Is(err, ErrLogsUnavailable):
			// A concurrent reap path already captured and removed the
			// container (RUN-121): benign, but still recorded.
			capture = RemovalCapture{Error: "logs unavailable (already reaped or removed)"}
		default:
			capture = RemovalCapture{Error: err.Error()}
			c.logger.Warn("capturing exit logs before removal", "id", o.r.ID, "err", err)
		}
	default:
		capture.Skipped = "capture disabled"
	}

	if o.beforeStop != nil {
		o.beforeStop(capture.File)
	}

	if o.stillIdle != nil && !o.stillIdle(ctx) {
		return capture.File, errKeptForJob
	}

	termErr := error(nil)
	if c.engine != nil {
		termErr = c.engine.TerminateRunner(ctx, o.r.ID)
		if termErr != nil && ctx.Err() != nil {
			c.logger.Warn("runner stop cut off, keeping the runner tracked", "id", o.r.ID, "reason", o.reason, "err", termErr)
			return capture.File, fmt.Errorf("%w: %w", errStopCutOff, termErr)
		}
		if termErr != nil {
			c.logger.Warn("terminating runner container", "id", o.r.ID, "reason", o.reason, "err", termErr)
			if c.reconciler != nil {
				// The record below is this runner's only one, however many
				// tries it takes.
				c.reconciler.update(o.r.ID, func(s *RunnerStatus) { s.RemovalRecorded = true })
			}
		} else {
			// The removal succeeded: the die/destroy events Docker fires next are
			// echoes of THIS removal, not an independent death (RUN-234).
			c.markEngineRemoved(o.r.ID)
		}
	}
	if o.untrack && c.reconciler != nil {
		c.reconciler.UntrackRunner(o.poolID, o.r.ID)
	}
	if o.recorded {
		return capture.File, termErr
	}

	c.removalLog.Record(RemovalRecord{
		RunnerID:     o.r.ID,
		RunnerName:   o.r.Name,
		PoolID:       o.poolID,
		PoolName:     o.r.PoolName,
		Container:    o.r.ID,
		Reason:       o.reason,
		ProviderBusy: errors.Is(o.deregErr, provider.ErrRunnerBusy),
		DeregError:   deregErrorString(o.deregErr),
		ExitCode:     o.exitCode,
		Capture:      capture,
	})
	return capture.File, termErr
}

// claimStop marks a lifetime stop of a tracked runner as in flight. It returns
// false when one already is, and when the runner is no longer tracked: a stop
// that ended since the caller's snapshot untracked it before unmarking it.
func (c *PoolController) claimStop(poolID int64, containerID string) bool {
	if !c.markStopping(containerID) {
		return false
	}
	for _, r := range c.reconciler.TrackedPoolRunners(poolID) {
		if r.ID == containerID {
			return true
		}
	}
	c.unmarkStopping(containerID)
	return false
}

// markStopping records that a lifetime stop of the container is in flight. It
// returns false when one already is.
func (c *PoolController) markStopping(containerID string) bool {
	_, loaded := c.stopping.LoadOrStore(containerID, struct{}{})
	return !loaded
}

func (c *PoolController) unmarkStopping(containerID string) { c.stopping.Delete(containerID) }

func (c *PoolController) isStopping(containerID string) bool {
	_, ok := c.stopping.Load(containerID)
	return ok
}

// markEngineRemoved records that the supervisor itself just removed a
// container (RUN-234): the die/destroy events Docker fires afterwards are
// echoes of our own removal, not evidence of an independent death.
func (c *PoolController) markEngineRemoved(containerID string) {
	if containerID == "" {
		return
	}
	now := time.Now()
	c.removedMu.Lock()
	defer c.removedMu.Unlock()
	// Prune expired entries opportunistically (same retention idea as the
	// ReapDeduplicator).
	for id, t := range c.recentlyRemoved {
		if now.Sub(t) > recentRemovalTTL {
			delete(c.recentlyRemoved, id)
		}
	}
	c.recentlyRemoved[containerID] = now
}

// wasRemovedByUs reports whether the supervisor removed this container
// recently enough that incoming die events are echoes of that removal
// (RUN-234).
func (c *PoolController) wasRemovedByUs(containerID string) bool {
	if containerID == "" {
		return false
	}
	c.removedMu.Lock()
	defer c.removedMu.Unlock()
	t, ok := c.recentlyRemoved[containerID]
	return ok && time.Since(t) <= recentRemovalTTL
}

// deregErrorString flattens the deregistration outcome for the record: busy
// vetoes surface as provider_busy; failed calls and failed lookups as
// dereg_error; success and deregistration that does not apply stay empty.
func deregErrorString(err error) string {
	if err == nil || errors.Is(err, provider.ErrRunnerBusy) {
		return ""
	}
	return err.Error()
}

// HandleContainerEvent processes real-time Docker events ("die", "destroy").
// Reaps exited containers and immediately provisions a replacement idle runner (single-writer per docs/03 §1, §4).
func (c *PoolController) HandleContainerEvent(ctx context.Context, event ContainerEvent) error {
	c.mu.RLock()
	state := c.state
	c.mu.RUnlock()

	if state == StatePaused || state == StateStopped {
		return nil
	}

	if event.Action != "die" && event.Action != "destroy" {
		return nil
	}

	c.provisionMu.Lock()
	defer c.provisionMu.Unlock()

	c.logger.Info("handling container exit event", "pool", event.PoolName, "id", event.ContainerID, "action", event.Action)

	// Check if this was a one-off task container (e.g. Renovate bot per docs/03 §5)
	if c.taskExitHandler != nil {
		logPath := ""
		if c.dataDir != "" {
			logPath = LogPath(c.dataDir, event.ContainerID)
		}
		if handled, err := c.taskExitHandler.HandleContainerExit(ctx, event.ContainerID, event.ExitCode, logPath); handled {
			if err != nil {
				c.logger.Error("failed to handle task container exit", "id", event.ContainerID, "err", err)
			}
			_, _ = c.terminateAndRecord(ctx, removalOpts{
				r:           RunnerStatus{ID: event.ContainerID, PoolName: event.PoolName},
				reason:      RemovalReasonTaskExit,
				untrack:     true,
				skipCapture: "task exit (the task exit handler owns task logs)",
			})
			c.drainQueue(ctx)
			return nil
		}
	}

	poolID := event.PoolID
	if poolID == 0 && event.PoolName != "" {
		// Legacy container spawned before the pool-id label existed
		// (RUN-126): resolve its pool by the spawn-time name.
		poolID, _ = c.resolvePoolIDByName(event.PoolName)
	}

	// 1. Reap dead container
	c.reapContainer(ctx, event.ContainerID, poolID, event.PoolName, event.ExitCode, true)

	// 2. Replenish target pool immediately
	if poolID != 0 {
		pools, err := c.loadPools(ctx)
		if err != nil {
			return fmt.Errorf("loading pools during event reap: %w", err)
		}
		c.refreshPoolIDs(pools)
		for _, p := range pools {
			if p.ID == poolID {
				return c.reconcilePool(ctx, p)
			}
		}
	}

	return nil
}

func (c *PoolController) reapContainer(ctx context.Context, containerID string, poolID int64, poolName string, exitCode int, exitKnown bool) {
	// Resolve the job-row identity BEFORE the removal: terminateAndRecord
	// untracks the runner, and the close below must still know which open
	// job row belongs to this container (RUN-252).
	runnerName, forgeID := c.trackedJobRunner(poolID, containerID)

	if c.isStopping(containerID) {
		// A lifetime stop is in flight: it captures, removes and records the
		// runner itself, and has closed the job row. A deadline check may still
		// be deciding: noting the exit makes it leave the runner to the next
		// audit, which records how its job ended.
		if c.reconciler != nil {
			c.reconciler.update(containerID, func(s *RunnerStatus) { s.State = "exited" })
		}
		return
	}

	if c.wasRemovedByUs(containerID) {
		// Echo branch: the removal that already happened captured the logs and
		// recorded itself in removals.jsonl, so the job row closes without a
		// fresh path — the RUN-252 resolver recovers the capture from the
		// removal record when the UI asks for it.
		c.closeJobRowOnDeath(ctx, poolID, runnerName, forgeID, exitCode, exitKnown, "")
		// Echo branch: the removal that already happened captured the logs and
		// recorded itself in removals.jsonl, so the job row closes without a
		// fresh path — the RUN-252 resolver recovers the capture from the
		// removal record when the UI asks for it.
		// Echo suppression (RUN-234): a supervisor-initiated removal (drain,
		// idle-reap, shutdown, manual RPC) already captured, removed, and
		// recorded this container; its die/destroy events carry no new
		// information. Recording again would emit a guaranteed-failed capture
		// — during the 2026-09-16 churn 248 of 255 reap records were exactly
		// such echoes, drowning the genuinely lost captures. Finish the
		// lifecycle bookkeeping and stop.
		if c.reconciler != nil {
			c.reconciler.UntrackRunner(poolID, containerID)
		}
		c.drainQueue(ctx)
		return
	}
	var code *int
	if exitKnown {
		code = &exitCode
	}
	// Capture, terminate, untrack, and record via the RUN-186 choke point;
	// the audit-cycle reap also closes the recreation window (docs/28 §5.3):
	// leftovers from a previous supervisor lifetime flow through here too.
	logPath, _ := c.terminateAndRecord(ctx, removalOpts{
		poolID: poolID,
		// runnerName was resolved from tracked state above (RUN-252); thread it
		// into the removal record so the log resolver's by-name stage can match
		// die-event reaps — the production ephemeral-runner path (RUN-253).
		r:        RunnerStatus{ID: containerID, Name: runnerName, PoolName: poolName},
		reason:   RemovalReasonReap,
		exitCode: code,
		untrack:  true,
	})

	// Close the job row with the capture path (RUN-252): the row is closed
	// AFTER the capture so its log_retention_path points at the file the UI
	// will read.
	c.closeJobRowOnDeath(ctx, poolID, runnerName, forgeID, exitCode, exitKnown, logPath)

	// Drain internal provisioning queue as global capacity freed up
	c.drainQueue(ctx)
}

// trackedJobRunner resolves the open-job identity (runner name, forge id)
// for a tracked container, or empty/zero when it is not tracked (RUN-252:
// the identity must be resolved before terminateAndRecord untracks it).
func (c *PoolController) trackedJobRunner(poolID int64, containerID string) (string, int64) {
	if c.reconciler == nil || poolID == 0 {
		return "", 0
	}
	for _, r := range c.reconciler.TrackedPoolRunners(poolID) {
		if r.ID == containerID {
			return r.Name, r.ForgeID
		}
	}
	return "", 0
}

// closeJobRowOnDeath closes a runner's open job_history row when its container
// is reaped (docs/21 §5.2): a clean exit (code 0) closes the row as 'completed',
// anything else as 'interrupted' — the job outcome is unknowable without the
// forge API. Best-effort; boot recovery (docs/21 §5.4) catches any leftovers.
// logPath is the capture filed by this removal (RUN-252); empty when none was
// taken (echo-suppressed reaps rely on the resolver's removal-record stage).
func (c *PoolController) closeJobRowOnDeath(ctx context.Context, poolID int64, runnerName string, forgeID int64, exitCode int, exitKnown bool, logPath string) {
	if c.jobRecorder == nil || poolID == 0 || runnerName == "" {
		return
	}
	status := "interrupted"
	jobID := int64(0)
	if exitKnown && exitCode == 0 {
		status = "completed"
		// Clean exit: try to resolve the real conclusion before settling for a
		// plain completed row — poll-fallback pools have no webhooks to correct
		// it later (docs/21 section 5.3). Fail open, like the busy-sync path.
		if c.enrichConclusions && forgeID > 0 {
			if pool, gitProv, ok := c.deathEnrichmentProvider(ctx, poolID); ok {
				status, jobID = c.enrichedCloseStatus(ctx, gitProv, pool, forgeID)
			}
		}
	}
	if err := c.jobRecorder.CloseTransitionJob(ctx, poolID, runnerName, status, jobID, logPath, time.Now().UTC()); err != nil {
		c.logger.Warn("closing job row on runner death", "pool_id", poolID, "runner", runnerName, "err", err)
	}
}

// deathEnrichmentProvider gathers the pool row and a jobs-listing-capable
// provider for the death-path enrichment. ok=false when anything is missing;
// the caller then keeps the plain completed row (docs/21 G3).
func (c *PoolController) deathEnrichmentProvider(ctx context.Context, poolID int64) (db.RunnerPool, provider.GitProvider, bool) {
	pools, err := c.loadPools(ctx)
	if err != nil {
		return db.RunnerPool{}, nil, false
	}
	var pool db.RunnerPool
	found := false
	for _, p := range pools {
		if p.ID == poolID {
			pool = p
			found = true
			break
		}
	}
	if !found {
		return db.RunnerPool{}, nil, false
	}
	gitProv, err := c.providerResolver.ResolveProvider(ctx, pool.AuthProfileID)
	if err != nil {
		return db.RunnerPool{}, nil, false
	}
	if _, ok := gitProv.(provider.RunnerJobsLister); !ok {
		return db.RunnerPool{}, nil, false
	}
	return pool, gitProv, true
}

// Start boots the controller and runs the continuous periodic reconciliation loop until ctx is canceled.
func (c *PoolController) Start(ctx context.Context) error {
	if c.State() != StateRunning {
		if err := c.Boot(ctx); err != nil {
			return err
		}
	}

	// Background work other than pool drains is bound to the control loop's
	// lifecycle: when the loop's context ends, it aborts, whatever the loop is
	// doing. The loop cancels it again as it returns, so that it has happened by
	// then: a stop of this func could overtake it.
	context.AfterFunc(ctx, c.bgCancel)

	if c.eventListener != nil {
		go func() {
			_ = c.eventListener.Listen(ctx, func(evt ContainerEvent) {
				_ = c.HandleContainerEvent(ctx, evt)
			})
		}()
	}

	ticker := time.NewTicker(c.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			c.bgCancel()
			c.mu.Lock()
			c.state = StateStopped
			c.mu.Unlock()
			c.logger.Info("control loop terminated by context")
			return ctx.Err()

		case <-ticker.C:
			if err := c.Reconcile(ctx); err != nil {
				c.logger.Warn("reconciliation cycle error", "err", err)
			}
		}
	}
}

// ReadinessCheck adapts the control loop's heartbeat into a server.Check probe (OQ #19).
func (c *PoolController) ReadinessCheck() server.Check {
	return server.NewCheck("auditor", func(ctx context.Context) server.Status {
		c.mu.RLock()
		defer c.mu.RUnlock()

		if c.state == StateStopped {
			return server.StatusFail
		}
		limit := DefaultHeartbeatTimeout
		if c.lifetimeStops > 0 {
			// The loop is waiting for runners to stop. The allowance is
			// bounded, so a stop that never returns still shows.
			limit += RunnerStopTimeout
		}
		if c.lastHeartbeat.IsZero() || time.Since(c.lastHeartbeat) > limit {
			return server.StatusDegraded
		}
		return server.StatusOK
	})
}

// DetachShutdown is the default signal shutdown (docs/03 §7): it stops the
// controller and leaves every runner container - idle and busy - running and
// registered, for the next boot to adopt (docs/03 §2). Nothing is
// deregistered or terminated. It waits, bounded by ctx, for background work
// and any in-flight reconcile cycle to finish, so no cycle races the process
// exit.
func (c *PoolController) DetachShutdown(ctx context.Context) error {
	c.Pause()
	c.cancelBackground()
	c.awaitBackground(ctx, 0)

	locked := make(chan struct{})
	go func() {
		c.provisionMu.Lock()
		close(locked)
	}()
	select {
	case <-locked:
		defer c.provisionMu.Unlock()
	case <-ctx.Done():
		// The in-flight cycle runs on the daemon's cancelled context and
		// fails fast; the goroutine above takes and leaks the mutex, which
		// is harmless on the way out.
		c.logger.Warn("detach shutdown proceeding with a reconcile cycle still in flight", "err", ctx.Err())
	}

	c.mu.Lock()
	c.state = StateStopped
	c.mu.Unlock()

	busy, idle, unknown := 0, 0, 0
	if c.reconciler != nil {
		c.reconciler.mu.RLock()
		for _, poolMap := range c.reconciler.tracked {
			for _, r := range poolMap {
				if r.State != "running" {
					continue
				}
				switch {
				case r.IsBusy:
					busy++
				case r.StateUnknown:
					unknown++
				default:
					idle++
				}
			}
		}
		c.reconciler.mu.RUnlock()
	}
	c.logger.Info("detached from runner containers; they keep running and are adopted on next boot",
		"busy", busy, "idle", idle, "unknown", unknown)
	return nil
}

// maxDrainSeconds is the largest drain timeout that still fits a time.Duration
// with room for the reserve the daemon adds to it.
const maxDrainSeconds = int64((math.MaxInt64 - time.Hour) / time.Second)

// DrainTimeout returns how long a drain shutdown waits for busy runners:
// the shutdown_timeout_seconds app setting when set and positive, else the
// controller's configured ShutdownTimeout (docs/03 §7).
func (c *PoolController) DrainTimeout(ctx context.Context) time.Duration {
	if reader, ok := c.db.(AppSettingsReader); ok {
		if setting, err := reader.GetAppSetting(ctx, "shutdown_timeout_seconds"); err == nil {
			if val, err := strconv.Atoi(setting.Value); err == nil && val > 0 {
				return time.Duration(min(int64(val), maxDrainSeconds)) * time.Second
			}
		}
	}
	return c.shutdownTimeout
}

// GracefulShutdown is the opt-in drain shutdown (shutdown-mode: drain,
// docs/03 §7, OQ #24), for taking a host out of service:
// 1. Pauses the pool replenishing loop
// 2. Immediately deregisters and terminates all IDLE runners; one the provider
// refuses to deregister as busy is waited for like the ACTIVE ones
// 3. Waits up to DrainTimeout (polling every shutdownPollInterval) for ACTIVE runners to complete
// 4. Force-terminates any remaining containers if the timeout or ctx expires
// 5. Exits cleanly with state StateStopped.
func (c *PoolController) GracefulShutdown(ctx context.Context) error {
	started := c.now()
	timeout := c.DrainTimeout(ctx)
	c.Pause()
	c.logger.Info("initiated drain shutdown protocol", "timeout", timeout)
	c.cancelBackground()

	stops := &shutdownStops{slots: newIdleStopSlots(), begun: make(map[string]bool)}

	// Idle runners of pools nothing is draining need not wait for the drains.
	c.provisionMu.Lock()
	idle, _ := c.shutdownTargets(stops.started())
	c.provisionMu.Unlock()
	idle = slices.DeleteFunc(idle, func(r RunnerStatus) bool { return c.drainScheduled(r.PoolID) })
	c.startStops(ctx, stops, idle, "idle")

	// Pool drains finish first: their runners are stopped as the delete asked,
	// not waited for like the other busy ones.
	c.awaitBackground(ctx, drainWaitLimit(ctx, timeout))
	c.provisionMu.Lock()
	defer c.provisionMu.Unlock()

	if c.reconciler == nil || c.engine == nil {
		c.mu.Lock()
		c.state = StateStopped
		c.mu.Unlock()
		return nil
	}

	// 1. Terminate the remaining IDLE runners immediately (in parallel: each
	// stop can take seconds, and the daemon's shutdown budget is shared).
	idle, activeRunners := c.shutdownTargets(stops.started())
	c.startStops(ctx, stops, idle, "idle")

	// Those in an unknown state are waited for like busy ones, unless their
	// container shows that they have no job.
	c.stopIdleUnknown(ctx, stops, activeRunners)
	_, waitedFor := c.shutdownTargets(stops.started())
	if len(waitedFor) == 0 {
		// Nothing left to wait for, unless one of those got a job before its
		// stop.
		stops.wg.Wait()
		_, waitedFor = c.shutdownTargets(stops.started())
	}

	if len(waitedFor) > 0 {
		c.logger.Info("waiting for active runners to complete", "count", len(waitedFor), "timeout", timeout)

		// 2. Poll active containers every shutdownPollInterval up to the drain
		// timeout. The jobs ran on while the shutdown waited for background
		// work, so that wait counts against it and the whole stays within the
		// daemon's budget.
		timeoutChan := time.After(timeout - c.now().Sub(started))
		ticker := time.NewTicker(c.shutdownPollInterval)
		defer ticker.Stop()

	waiting:
		for {
			select {
			case <-ctx.Done():
				c.logger.Warn("context canceled during graceful shutdown, force-terminating remainder")
				c.forceTerminateRemaining(ctx, stops)
				break waiting

			case <-timeoutChan:
				c.logger.Warn("shutdown timeout exceeded, force-terminating remaining active runners", "timeout", timeout)
				c.forceTerminateRemaining(ctx, stops)
				break waiting

			case <-ticker.C:
				// Audit host containers to detect finished jobs
				report, err := c.reconciler.Audit(ctx)
				if err == nil {
					for _, exited := range report.Exited {
						c.reapContainer(ctx, exited.ID, exited.PoolID, exited.PoolName, exited.ExitCode, true)
					}
				}

				if c.TotalActiveRunners() == 0 {
					break waiting
				}
				_, waitedFor := c.shutdownTargets(stops.started())
				c.stopIdleUnknown(ctx, stops, waitedFor)
				c.logger.Info("active runners still in progress", "remaining", c.TotalActiveRunners())
			}
		}
	}

	stops.wg.Wait()
	c.mu.Lock()
	c.state = StateStopped
	c.mu.Unlock()
	// Only ctx cuts a stop off, so its error stands for any runner left running.
	if err := ctx.Err(); err != nil {
		return err
	}
	c.logger.Info("graceful shutdown completed")
	return nil
}

// drainWaitLimit is how long a drain shutdown waits for pool drains: at most
// the drain timeout, after which running jobs are stopped anyway, and never
// into the last RunnerStopTimeout of ctx, which the force pass needs.
func drainWaitLimit(ctx context.Context, timeout time.Duration) time.Duration {
	if deadline, ok := ctx.Deadline(); ok {
		timeout = min(timeout, time.Until(deadline)-RunnerStopTimeout)
	}
	return max(timeout, 0)
}

// shutdownStops are the runner stops of a drain shutdown. None is waited for
// where it starts, so one the engine hangs on delays nothing else.
type shutdownStops struct {
	wg    sync.WaitGroup
	slots chan struct{} // for the stops of idle runners
	mu    sync.Mutex
	begun map[string]bool // runners a stop was started for; no later pass starts another
	ended bool            // the wait is over: every runner is stopped
}

// started returns a copy of the runners a stop was started for.
func (s *shutdownStops) started() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.begun)
}

func (s *shutdownStops) markStarted(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.begun[id] = true
}

// giveBack returns a runner whose stop was abandoned to those waited for. It
// reports false once the wait is over, as no later pass would stop it then.
// unmark runs before a later pass can start on the runner again.
func (s *shutdownStops) giveBack(id string, unmark func(string)) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return false
	}
	unmark(id)
	delete(s.begun, id)
	return true
}

// end ends the wait: from here on no stop is given back.
func (s *shutdownStops) end() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ended = true
}

func (s *shutdownStops) over() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ended
}

// stopIdleUnknown stops the runners in an unknown state whose container shows
// that they have no job.
func (c *PoolController) stopIdleUnknown(ctx context.Context, stops *shutdownStops, runners []RunnerStatus) {
	var unknown []RunnerStatus
	for _, r := range runners {
		if r.StateUnknown {
			unknown = append(unknown, r)
		}
	}
	// In parallel: an engine that hangs on one must not eat up the wait.
	var wg sync.WaitGroup
	idle := make([]bool, len(unknown))
	for i, r := range unknown {
		wg.Go(func() { idle[i], _ = c.mayStop(ctx, r) })
	}
	wg.Wait()
	var confirmed []RunnerStatus
	for i, r := range unknown {
		if idle[i] {
			confirmed = append(confirmed, r)
		}
	}
	c.startStops(ctx, stops, confirmed, "idle")
}

// shutdownTargets splits the running runners a drain shutdown has not begun to
// stop into those to stop at once (idle ones, and those a deleted pool's drain
// failed to stop without waiting for their job) and busy ones to wait for.
func (c *PoolController) shutdownTargets(begun map[string]bool) (stopNow, busy []RunnerStatus) {
	if c.reconciler == nil || c.engine == nil {
		return nil, nil
	}
	var running []RunnerStatus
	c.reconciler.mu.RLock()
	for _, poolMap := range c.reconciler.tracked {
		for _, r := range poolMap {
			if r.State == "running" {
				running = append(running, r)
			}
		}
	}
	c.reconciler.mu.RUnlock()

	for _, r := range running {
		switch {
		case begun[r.ID]:
		case r.knownIdle() || c.couldNotStop(r.ID):
			stopNow = append(stopNow, r)
		default:
			busy = append(busy, r)
		}
	}
	return stopNow, busy
}

// startStops begins to deregister and terminate runners during a drain
// shutdown, as stopRunners does. A stopped runner is untracked; one whose stop
// was cut off stays tracked. A runner is marked until its stop ends, so the
// poll for finished jobs leaves it alone. kind labels the log.
func (c *PoolController) startStops(ctx context.Context, stops *shutdownStops, runners []RunnerStatus, kind string) {
	for _, r := range runners {
		stops.markStarted(r.ID)
		c.markStopping(r.ID)
	}
	stopRunners(&stops.wg, stops.slots, runners, func(r RunnerStatus) {
		marked := true
		defer func() {
			if marked {
				c.unmarkStopping(r.ID)
			}
		}()
		c.logger.Info("terminating runner during graceful shutdown", "kind", kind, "pool", r.PoolName, "id", r.ID, "name", r.Name)
		deregErr := c.deregisterRunner(ctx, r)
		opts := removalOpts{r: r, reason: RemovalReasonShutdown, deregErr: deregErr}
		// A runner the provider calls busy has a job, however idle it was
		// believed to be, and one the container alone showed to be idle may
		// have one. The force pass stops whatever either says, as does the
		// shutdown of a runner a hard delete could not stop.
		refused := errors.Is(deregErr, provider.ErrRunnerBusy)
		// Nor does an error from where the runner was only guessed to be
		// registered show it to be idle.
		unanswered := errors.Is(deregErr, errGuessedRegistration)
		if (refused || unanswered || r.unconfirmed()) && kind != "force" && !c.couldNotStop(r.ID) {
			opts.stillIdle = func(ctx context.Context) bool {
				if stops.over() {
					return true
				}
				if refused {
					c.logger.Info("runner has a job, waiting for it", "pool", r.PoolName, "id", r.ID, "name", r.Name)
					c.reconciler.MarkRunnerBusy(r.ID, true)
					return false
				}
				// Without its registration it takes no job any more.
				if deregErr == nil {
					return true
				}
				ok, _ := c.mayStop(ctx, r)
				return ok
			}
		}
		_, err := c.terminateAndRecord(ctx, opts)
		if errors.Is(err, errKeptForJob) {
			if stops.giveBack(r.ID, c.unmarkStopping) {
				marked = false // back to being waited for
				return
			}
			// The wait ended during the last look, and the force pass left
			// this runner to us.
			opts.stillIdle = nil
			_, err = c.terminateAndRecord(ctx, opts)
		}
		if !errors.Is(err, errStopCutOff) {
			c.reconciler.UntrackRunner(r.PoolID, r.ID)
		}
	})
}

// forceTerminateRemaining starts a stop for every runner still tracked as
// running that this shutdown has not begun to stop, all busy ones at once: the
// pass must fit the short post-drain headroom (daemonShutdownTimeout).
// Background loops are already stopped by GracefulShutdown and provisionMu is
// held, so nothing re-adds runners.
func (c *PoolController) forceTerminateRemaining(ctx context.Context, stops *shutdownStops) {
	stops.end()
	idle, busy := c.shutdownTargets(stops.started())
	c.startStops(ctx, stops, append(idle, busy...), "force")
}

// deregisterRunner deregisters the runner via the provider API. It returns:
//   - nil when the registration is gone, or deregistration can never apply (no
//     provider resolver, pool gone, provider without RunnerDeregistrar);
//   - an error when a pool, provider or target lookup failed, so the provider
//     was never asked;
//   - the provider error when the API call failed: provider.ErrRunnerBusy is a
//     veto (RUN-182), provider.ErrDeregistrationImpossible can never succeed,
//     anything else may work later.
//
// For a runner in an unknown state, or idle by its container alone, nil means
// that the provider has just removed the registration, which it refuses for a
// busy one (docs/19 §2.6). Whatever else happens is an error: a registration
// that is missing or cannot be asked about says nothing about the runner.
//
// A runner is asked about where it was registered, not where its pool registers
// runners now (docs/19 §2.7). Where that is only a guess, nil means a removed
// registration too, and every error of the call but the busy veto is wrapped
// with errGuessedRegistration. A registration removed here is remembered, so
// that a stop which failed afterwards is not held back by finding none.
//
// Every skip and failure is logged at WARN. Callers decide whether an error
// stops the termination (docs/03 §3b).
func (c *PoolController) deregisterRunner(ctx context.Context, r RunnerStatus) error {
	log := c.logger.With("runner", r.ID, "name", r.Name, "pool", r.PoolName, "pool_id", r.PoolID)
	notAttempted := func(step string, err error) error {
		log.Warn("skipping runner deregistration: "+step+" failed", "err", err)
		return fmt.Errorf("runner deregistration not attempted: %s: %w", step, err)
	}

	nothingToDo := func(reason string) error {
		log.Warn("skipping runner deregistration: " + reason)
		if r.unconfirmed() {
			return fmt.Errorf("runner registration not removed: %s", reason)
		}
		return nil
	}

	if r.RegistrationDeleted {
		return nil
	}
	if c.providerResolver == nil {
		return nothingToDo("no provider resolver configured")
	}
	pools, err := c.loadPools(ctx)
	if err != nil {
		return notAttempted("loading pools", err)
	}
	for _, p := range pools {
		// Match by id: r.PoolName is the spawn-time name and goes stale on a
		// rename (RUN-332). Name is the legacy fallback for id-less runners.
		if (r.PoolID != 0 && p.ID == r.PoolID) || (r.PoolID == 0 && p.Name == r.PoolName) {
			gitProv, err := c.providerResolver.ResolveProvider(ctx, p.AuthProfileID)
			if err != nil {
				return notAttempted("resolving provider", err)
			}
			dereg, ok := gitProv.(provider.RunnerDeregistrar)
			if !ok {
				return nothingToDo("provider does not support it")
			}
			runnerName := r.Name
			if runnerName == "" {
				runnerName = r.ID
			}
			targetURL := r.TargetURL
			if targetURL == "" {
				targets, err := c.listPoolTargets(ctx, p)
				if err != nil {
					return notAttempted("listing pool targets", err)
				}
				if len(targets) > 0 {
					targetURL = targets[0]
				}
			}
			scope, certain := registration(r, targetURL, p.Scope)
			// The conditional call tells a deletion from finding nothing.
			deregister, conditional := dereg.DeregisterRunner, false
			if idle, ok := gitProv.(provider.IdleRunnerDeregistrar); ok {
				deregister, conditional = idle.DeregisterIdleRunner, true
			} else if r.unconfirmed() {
				return nothingToDo("provider cannot show that a runner is idle")
			}
			err = deregister(ctx, scope, targetURL, runnerName)
			// Where the place is certain and the runner is known, finding
			// nothing leaves nothing to remove. It is not remembered: a runner
			// that has only just started may still register.
			nothingFound := certain && !r.unconfirmed() && errors.Is(err, provider.ErrRunnerNotRegistered)
			if err != nil && !nothingFound {
				log.Warn("failed to deregister runner via provider API", "target", targetURL, "err", err)
				if !certain && !errors.Is(err, provider.ErrRunnerBusy) {
					return fmt.Errorf("%w: %w", errGuessedRegistration, err)
				}
				return err
			}
			if conditional && !nothingFound {
				c.noteRegistrationDeleted(r.ID)
			}
			c.logger.Info("successfully deregistered runner via provider API", "runner", runnerName, "target", targetURL)
			return nil
		}
	}
	return nothingToDo("pool not found")
}

// noteRegistrationDeleted records that the provider removed the runner's
// registration on this supervisor's request.
func (c *PoolController) noteRegistrationDeleted(containerID string) {
	if c.reconciler != nil {
		c.reconciler.update(containerID, func(s *RunnerStatus) { s.RegistrationDeleted = true })
	}
}

// idleDereg is the verdict of deregisterIdleRunner.
type idleDereg int

const (
	idleDeregRemove   idleDereg = iota // terminate the runner
	idleDeregBusy                      // provider veto: the runner is mid-job
	idleDeregDeferred                  // keep the runner and try again later
)

const (
	// deregisterRetryInterval is how long discretionary removals leave a
	// target alone after a failed deregistration on it. The runner that failed
	// waits twice as long, and candidates are tried oldest failure first, so
	// failures specific to some runners cannot starve the rest.
	deregisterRetryInterval = time.Minute
	// idleDeregisterBudget bounds the time one cycle spends on discretionary
	// deregistrations: they run under provisionMu, and a provider can hang or
	// back off for minutes.
	idleDeregisterBudget = 30 * time.Second
	// recycleDeferLimit is how long a recycle is retried before the runner is
	// terminated anyway: its configuration is stale.
	recycleDeferLimit = 10 * time.Minute
)

type deregisterBudgetKey struct{}

// withDeregisterBudget attaches a cycle's shared deregistration time budget.
func (c *PoolController) withDeregisterBudget(ctx context.Context) context.Context {
	remaining := c.deregisterBudget
	return context.WithValue(ctx, deregisterBudgetKey{}, &remaining)
}

func deregisterTargetKey(r RunnerStatus) string {
	return fmt.Sprintf("%d\x00%s\x00%s", r.PoolID, r.PoolName, NormalizeRepositoryURL(r.TargetURL))
}

// deregisterHeld reports whether a recent failure means this runner must not be
// tried yet.
func (c *PoolController) deregisterHeld(r RunnerStatus) bool {
	now := c.now()
	if !r.DeregisterFailedAt.IsZero() && now.Before(r.DeregisterFailedAt.Add(2*deregisterRetryInterval)) {
		return true
	}
	c.bgMu.Lock()
	defer c.bgMu.Unlock()
	return now.Before(c.deregisterHolds[deregisterTargetKey(r)])
}

func (c *PoolController) holdDeregister(r RunnerStatus) {
	now := c.now()
	c.reconciler.update(r.ID, func(s *RunnerStatus) { s.DeregisterFailedAt = now })
	c.bgMu.Lock()
	defer c.bgMu.Unlock()
	for key, until := range c.deregisterHolds {
		if !now.Before(until) {
			delete(c.deregisterHolds, key)
		}
	}
	c.deregisterHolds[deregisterTargetKey(r)] = now.Add(deregisterRetryInterval)
}

func sortByDeregisterFailure(runners []RunnerStatus) {
	slices.SortStableFunc(runners, func(a, b RunnerStatus) int {
		return a.DeregisterFailedAt.Compare(b.DeregisterFailedAt)
	})
}

// deregisterIdleRunner deregisters a runner ahead of a discretionary removal.
// Unless the provider confirmed the registration is gone, or deregistration can
// never succeed, the provider has not had its chance to veto, so the runner
// stays. With overdue set the runner is tried despite any hold and removed
// whatever fails, the veto excepted.
func (c *PoolController) deregisterIdleRunner(ctx context.Context, r RunnerStatus, overdue bool) (idleDereg, error) {
	if !overdue && c.deregisterHeld(r) {
		return idleDeregDeferred, nil
	}
	remaining, ok := ctx.Value(deregisterBudgetKey{}).(*time.Duration)
	if !ok {
		budget := c.deregisterBudget
		remaining = &budget
	}
	if *remaining <= 0 {
		return idleDeregDeferred, nil
	}
	granted := *remaining
	first := granted == c.deregisterBudget
	callCtx, cancel := context.WithTimeout(ctx, granted)
	defer cancel()
	start := c.now()
	err := c.deregisterRunner(callCtx, r)
	*remaining -= c.now().Sub(start)
	cut := errors.Is(callCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	if cut {
		*remaining = 0
	}

	switch {
	case errors.Is(err, provider.ErrRunnerBusy):
		return idleDeregBusy, err
	// For a runner in an unknown state only the provider removing the
	// registration will do (docs/19 §2.6), and so it is for one whose place of
	// registration is a guess (§2.7). These two say nothing about the other
	// runners of the target, so they hold back this one alone.
	case (r.StateUnknown || errors.Is(err, errGuessedRegistration)) &&
		(errors.Is(err, provider.ErrRunnerNotRegistered) || errors.Is(err, provider.ErrDeregistrationImpossible)):
		c.reconciler.update(r.ID, func(s *RunnerStatus) { s.DeregisterFailedAt = c.now() })
		return idleDeregDeferred, err
	case err == nil || errors.Is(err, provider.ErrDeregistrationImpossible):
		return idleDeregRemove, err
	// No registration for an idle runner: it is removed, after a look.
	case r.IdleByContainer && errors.Is(err, provider.ErrRunnerNotRegistered):
		return idleDeregRemove, err
	// An overdue runner is only given up on after a fair attempt: not one the
	// rest of the cycle had left no time for, or the caller canceled.
	// One asked at a guessed place has not had one.
	case overdue && ctx.Err() == nil && (first || *remaining > 0) && !errors.Is(err, errGuessedRegistration):
		return idleDeregRemove, err
	// Cut off by what earlier calls left of the budget: that says nothing about
	// this target. A call given at least half the budget is held like any
	// other, so a hanging target cannot stay unheld by never being first.
	case cut && !first && granted < c.deregisterBudget/2:
		return idleDeregDeferred, err
	default:
		c.holdDeregister(r)
		return idleDeregDeferred, err
	}
}

// anyDrainable reports whether any of the runners may be tried now.
func (c *PoolController) anyDrainable(idle []RunnerStatus) bool {
	return slices.ContainsFunc(idle, func(r RunnerStatus) bool { return !c.deregisterHeld(r) })
}

// drainIdleRunner terminates an idle runner as part of scale-down. The
// provider gets the final word: if it refuses deregistration because the
// runner is mid-job (provider.ErrRunnerBusy, RUN-182 — possible whenever
// local idle state is stale, e.g. right after a supervisor restart), the
// runner is preserved and locally re-marked busy so classification converges.
// A runner whose deregistration failed in a way that may pass is preserved too,
// and a later cycle tries again. Returns true when the runner was actually
// drained.
func (c *PoolController) drainIdleRunner(ctx context.Context, p db.RunnerPool, r RunnerStatus) bool {
	verdict, deregErr := c.deregisterIdleRunner(ctx, r, false)
	switch verdict {
	case idleDeregBusy:
		c.logger.Warn("provider vetoed idle drain: runner is mid-job, preserving it",
			"pool", p.Name, "pool_id", p.ID, "runner", r.ID, "name", r.Name)
		if c.reconciler != nil && r.Name != "" {
			c.reconciler.MarkRunnerBusy(r.Name, true)
			c.recordJobTransition(ctx, p, r.Name, true)
		}
		return false
	case idleDeregDeferred:
		return false
	}
	_, err := c.terminateAndRecord(ctx, removalOpts{
		poolID: p.ID, r: r, reason: RemovalReasonIdleDrain, deregErr: deregErr, untrack: true,
		stillIdle: c.lookAgain(r, deregErr),
	})
	return !errors.Is(err, errKeptForJob)
}

func (c *PoolController) loadPools(ctx context.Context) ([]db.RunnerPool, error) {
	if c.db == nil {
		return nil, nil
	}
	return c.db.ListRunnerPools(ctx)
}

func (c *PoolController) loadPoolTargets(ctx context.Context, p db.RunnerPool) []string {
	urls, _ := c.listPoolTargets(ctx, p)
	return urls
}

// listPoolTargets is loadPoolTargets for callers that must tell a failed
// lookup from a pool without targets.
func (c *PoolController) listPoolTargets(ctx context.Context, p db.RunnerPool) ([]string, error) {
	tr, ok := c.db.(PoolTargetsRepository)
	if !ok {
		return nil, nil
	}
	targets, err := tr.ListPoolTargetsByPoolId(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	var urls []string
	for _, t := range targets {
		if tURL := strings.TrimSpace(t.TargetUrl); tURL != "" {
			urls = append(urls, tURL)
		}
	}
	return urls, nil
}

func (c *PoolController) validateAndProvisionPool(ctx context.Context, p db.RunnerPool) error {
	if c.providerResolver == nil {
		c.setPoolError(p.Name, p.ID, ErrCodeProviderAuthFailed, "No Git provider resolver configured")
		return nil
	}

	gitProv, err := c.providerResolver.ResolveProvider(ctx, p.AuthProfileID)
	if err != nil {
		code, msg := ClassifyReconcileError(err)
		c.setPoolError(p.Name, p.ID, code, msg)
		c.noteKeptWithoutProvider(p)
		return fmt.Errorf("resolving provider for pool %q: %w", p.Name, err)
	}

	if err := gitProv.ValidateCredentials(ctx); err != nil {
		code, msg := ClassifyReconcileError(err)
		c.setPoolError(p.Name, p.ID, code, msg)
		c.noteKeptWithoutProvider(p)
		return fmt.Errorf("validating provider credentials for pool %q: %w", p.Name, err)
	}

	return c.reconcilePoolWithProvider(ctx, p, gitProv)
}

// targetRunners pairs one target's successful runner listing with the target
// it was fetched from (docs/19 §2.3, docs/20 §4.2): consumers that act on the
// forge — busy-state convergence and ghost deregistration — must use the same
// scope their listing came from.
type targetRunners struct {
	Target  string
	Runners []provider.RemoteRunnerStatus
}

// listRemoteRunnersByTarget lists registered runners for every configured
// pool target (docs/19 §2.3, docs/20 §4.2). Each target is listed
// independently; a failing target is logged and skipped so one unreachable
// repo cannot blind the cycle to the rest of the pool (RUN-260). Returns nil
// when the provider lacks RunnerLister support or no targets are configured;
// an empty result means every target failed — callers fail open (no data this
// cycle).
func (c *PoolController) listRemoteRunnersByTarget(ctx context.Context, gitProv provider.GitProvider, p db.RunnerPool) []targetRunners {
	if gitProv == nil {
		return nil
	}
	lister, ok := gitProv.(provider.RunnerLister)
	if !ok {
		return nil
	}

	targets := c.loadPoolTargets(ctx, p)
	if len(targets) == 0 {
		return nil
	}

	scope := provider.RegistrationScope(p.Scope)
	var listings []targetRunners
	for _, target := range targets {
		remote, err := lister.ListRunners(ctx, scope, target)
		if err != nil {
			c.logger.Warn("listing registered runners failed",
				"pool", p.Name, "target", target, "err", err)
			continue
		}
		listings = append(listings, targetRunners{Target: target, Runners: remote})
	}
	return listings
}

// applyRemoteBusyState converges tracked runners' IsBusy flags with the
// provider's registered-runner state (docs/19 §2.3). The forge API is the
// authoritative source; workflow_job webhooks remain the sub-second fast
// path. Best-effort by design: empty listings and per-runner guards are
// skipped without blocking the reconcile (fail-open).
//
// Listings arrive per target (docs/19 §2.3, RUN-260): they are merged into
// one name→state map so runners registered against any pool target converge.
// Registration names are globally unique per pool (spawn-time random suffix),
// so a cross-target name collision is a forge anomaly; the first target in
// stable pool-target order wins deterministically.
//
// The same transitions drive job-history recording (docs/21 §5.2):
// idle→busy opens a job row, busy→idle closes it.
func (c *PoolController) applyRemoteBusyState(ctx context.Context, p db.RunnerPool, gitProv provider.GitProvider, listings []targetRunners) {
	if c.reconciler == nil || len(listings) == 0 {
		return
	}

	remoteByName := make(map[string]provider.RemoteRunnerStatus)
	for _, listing := range listings {
		for _, r := range listing.Runners {
			if _, dup := remoteByName[r.Name]; !dup {
				remoteByName[r.Name] = r
			}
		}
	}

	tracked := c.reconciler.TrackedPoolRunners(p.ID)
	if len(tracked) == 0 {
		return
	}
	for _, r := range tracked {
		state, found := remoteByName[r.Name]
		if !found {
			// Absent from the listing: leave state untouched — the
			// deregistration lifecycle owns runner removal (docs/19 §2.3).
			continue
		}
		if !state.Online {
			// Offline guard: preserve current state against
			// registration/contact races (docs/19 §2.3).
			continue
		}
		// Persist the forge-assigned runner id for conclusion enrichment
		// (docs/21 §5.3): the listing is the only id source, so each
		// observation refreshes the tracked state.
		if state.ID > 0 && state.ID != r.ForgeID {
			c.reconciler.SetRunnerForgeID(r.Name, state.ID)
		}
		if r.IsBusy == state.Busy {
			if r.unconfirmed() {
				c.reconciler.MarkRunnerBusy(r.Name, state.Busy)
			}
		} else {
			c.reconciler.MarkRunnerBusy(r.Name, state.Busy)
			if state.Busy {
				c.recordJobTransition(ctx, p, r.Name, true)
			} else {
				// Job completion (docs/21 §5.3): prefer the forge's
				// conclusion and external job id, falling back to a plain
				// completed row when enrichment is disabled, unsupported,
				// or fails (G3).
				forgeID := r.ForgeID
				if state.ID > 0 {
					forgeID = state.ID
				}
				status, jobID := c.enrichedCloseStatus(ctx, gitProv, p, forgeID)
				c.recordJobClose(ctx, p, r.Name, r.ID, status, jobID)
			}
		}
	}
}

// recordJobTransition opens a job-history row for a runner observed flipping
// idle to busy (docs/21 §5.2). Best-effort: recording failures are logged and
// never block the reconcile cycle (docs/21 G3).
func (c *PoolController) recordJobTransition(ctx context.Context, p db.RunnerPool, runnerName string, busy bool) {
	if c.jobRecorder == nil {
		return
	}
	if err := c.jobRecorder.OpenTransitionJob(ctx, p.ID, runnerName, time.Now().UTC()); err != nil {
		c.logger.Warn("job lifecycle recording failed", "pool", p.Name, "runner", runnerName, "busy", busy, "err", err)
	}
}

// recordJobClose closes a runner's open job-history row with the given terminal
// status, enriching it with the forge's external job id when known (docs/21
// §5.2, §5.3). Best-effort per G3.
func (c *PoolController) recordJobClose(ctx context.Context, p db.RunnerPool, runnerName string, containerID, status string, jobID int64) {
	if c.jobRecorder == nil {
		return
	}
	// Capture the logs at close time (RUN-252): on the busy->idle flip the
	// runner container keeps living as a warm idle runner, so without a
	// snapshot here no capture would ever be filed for this job until the
	// runner's eventual removal. Best-effort per docs/21 G3: a failed
	// capture closes the row without a path (the removal-time capture and
	// the resolver's removal-record fallback still cover the job later).
	logPath := ""
	if containerID != "" && c.dataDir != "" && c.engine != nil {
		captureCtx, cancelCapture := context.WithTimeout(ctx, c.captureTimeout)
		if path, err := c.engine.CaptureLogs(captureCtx, containerID, c.dataDir); err == nil {
			logPath = path
		} else {
			c.logger.Warn("capturing job logs at completion", "pool", p.Name, "runner", runnerName, "err", err)
		}
		cancelCapture()
	}
	if err := c.jobRecorder.CloseTransitionJob(ctx, p.ID, runnerName, status, jobID, logPath, time.Now().UTC()); err != nil {
		c.logger.Warn("job lifecycle recording failed", "pool", p.Name, "runner", runnerName, "status", status, "err", err)
	}
}

// conclusionEnrichTimeout bounds the single per-completion forge call (docs/21
// §5.3): enrichment must never stall the reconcile loop.
const conclusionEnrichTimeout = 5 * time.Second

// enrichedCloseStatus resolves the terminal status and external job id for a
// just-completed job by asking the forge for the runner's latest jobs once
// (docs/21 §5.3). Fail-open contract (G3): disabled via config, missing forge
// id, missing RunnerJobsLister capability, unsupported scope, API error, or no
// concluded job all degrade to a plain completed row with no job id.
func (c *PoolController) enrichedCloseStatus(ctx context.Context, gitProv provider.GitProvider, p db.RunnerPool, forgeID int64) (string, int64) {
	if !c.enrichConclusions || forgeID <= 0 || gitProv == nil {
		return "completed", 0
	}
	lister, ok := gitProv.(provider.RunnerJobsLister)
	if !ok {
		return "completed", 0
	}

	ctx, cancel := context.WithTimeout(ctx, conclusionEnrichTimeout)
	defer cancel()

	targets := c.loadPoolTargets(ctx, p)
	if len(targets) == 0 {
		return "completed", 0
	}
	jobs, err := lister.RunnerLatestJobs(ctx, provider.RegistrationScope(p.Scope), targets[0], forgeID)
	if err != nil {
		c.logger.Warn("conclusion enrichment failed, closing as completed", "pool", p.Name, "forge_id", forgeID, "err", err)
		return "completed", 0
	}
	for _, j := range jobs {
		// Newest-first: the first job the forge reports as concluded is the
		// one that just finished; running entries (empty completed_at) are
		// skipped rather than trusted, since busy-flag lag can race the
		// forge's own job state.
		if j.CompletedAt.IsZero() {
			continue
		}
		return webhookConclusionStatus(j.Conclusion), j.ID
	}
	return "completed", 0
}

// ghostSweep deregisters orphaned runner registrations — idle, offline,
// locally-untracked runnero-* entries observed offline-untracked for
// ghostOfflineCycles consecutive audit cycles (docs/20 §4.1). Ghosts arise
// when containers die ungracefully (OOM kills, docker kill, host power
// loss), bypassing --ephemeral cleanup and the entrypoint's signal trap.
// Purely API-side reconciliation: busy, tracked, and foreign (non-runnero)
// registrations are never touched; failures fail open and retry naturally
// on the next cycle. Listings arrive per target (RUN-260): each listing is
// swept against the scope it was fetched from, so ghosts on secondary pool
// targets are covered too. The counters map is guarded by ghostMu for the
// whole body: reconcilePool can run concurrently (control loop + die-event
// handler), and a network deregistration under lock matches the existing
// drain-path precedent.
func (c *PoolController) ghostSweep(ctx context.Context, gitProv provider.GitProvider, p db.RunnerPool, listings []targetRunners) {
	if c.reconciler == nil || len(listings) == 0 || c.ghostOfflineCycles <= 0 {
		return
	}
	dereg, ok := gitProv.(provider.RunnerDeregistrar)
	if !ok {
		return
	}

	trackedNames := make(map[string]struct{})
	for _, r := range c.reconciler.TrackedPoolRunners(p.ID) {
		trackedNames[r.Name] = struct{}{}
	}
	slugs := c.ghostSweepSlugs(ctx, p)
	var allTracked map[string]struct{}
	for _, s := range slugs {
		if s.shared {
			allTracked = c.reconciler.TrackedRunnerNames()
			break
		}
	}

	c.ghostMu.Lock()
	defer c.ghostMu.Unlock()

	counters := c.ghostCounters[p.ID]
	if counters == nil {
		counters = make(map[string]int)
		c.ghostCounters[p.ID] = counters
	}

	seen := make(map[string]struct{})
	swept := 0
	for _, listing := range listings {
		for _, rr := range listing.Runners {
			seen[rr.Name] = struct{}{}
			matched, shared := matchRunnerSlug(rr.Name, slugs)
			if rr.Online || rr.Busy || !matched {
				delete(counters, rr.Name)
				continue
			}
			if shared {
				// Another pool may own runners under this slug: never touch
				// one that any pool still tracks (RUN-333).
				if _, tracked := allTracked[rr.Name]; tracked {
					delete(counters, rr.Name)
					continue
				}
			}
			if _, isTracked := trackedNames[rr.Name]; isTracked {
				// Tracked runners are owned by drain logic and the M23 offline
				// guard (docs/19 §2.3) — never swept here.
				delete(counters, rr.Name)
				continue
			}

			counters[rr.Name]++
			if counters[rr.Name] < c.ghostOfflineCycles {
				continue
			}
			if swept >= c.ghostMaxDeregistrations {
				// Burst guard: counter keeps growing, remainder swept next cycle.
				continue
			}
			if err := dereg.DeregisterRunner(ctx, provider.RegistrationScope(p.Scope), listing.Target, rr.Name); err != nil {
				c.logger.Warn("ghost sweep deregistration failed",
					"pool", p.Name, "runner", rr.Name, "target", listing.Target, "err", err)
				continue // counter persists; retried next cycle
			}
			delete(counters, rr.Name)
			swept++
			c.logger.Info("ghost sweep deregistered orphaned runner",
				"pool", p.Name, "runner", rr.Name, "target", listing.Target,
				"offlineCycles", c.ghostOfflineCycles)
		}
	}

	// Drop counters for names no longer in the listing (deregistered
	// server-side or self-removed) so a re-registration starts fresh.
	for name := range counters {
		if _, stillListed := seen[name]; !stillListed {
			delete(counters, name)
		}
	}
	if len(counters) == 0 {
		delete(c.ghostCounters, p.ID)
	}
}

// ghostSlug is one pool-name slug the ghost sweep may match, and whether
// another pool could also own runners under it.
type ghostSlug struct {
	slug   string
	shared bool
}

// ghostSweepSlugs returns the pool-name slugs whose runnero-<slug>-<hex>
// registrations the sweep may treat as pool p's own (RUN-333, docs/20 §4.1).
// Runner names embed the slug of the pool name at spawn time, so after a
// rename the registrations of older runners carry a previous slug. The set is
// the current slug plus the slugs of the names p was renamed away from. Names
// carry no pool id, so a slug that is another pool's current name or appears
// in its rename history is marked shared: the sweep still deregisters
// untracked runners under it (as it did before RUN-333 for current names) but
// never one that any pool tracks. Without a history reader, or without any
// history rows, only the current names of the pools decide whether the
// current slug is shared (RUN-334). When the history or the pools cannot be
// loaded, the result is just the current slug, unshared, as before RUN-333.
func (c *PoolController) ghostSweepSlugs(ctx context.Context, p db.RunnerPool) []ghostSlug {
	current := SlugifyPoolName(p.Name)
	legacy := []ghostSlug{{slug: current}}
	var history []db.ListPoolNameHistoryRow
	if reader, ok := c.db.(PoolNameHistoryReader); ok {
		var err error
		history, err = reader.ListPoolNameHistory(ctx)
		if err != nil {
			// Fail closed to the legacy behaviour: the current slug only, which
			// cannot match more than before. Prior-name ghosts retry next cycle.
			c.logger.Warn("ghost sweep: loading pool name history failed", "pool", p.Name, "err", err)
			return legacy
		}
	}
	// The pools are loaded even without history: two pools whose current
	// names slugify alike (RUN-334) share a slug too.
	pools, err := c.loadPools(ctx)
	if err != nil {
		c.logger.Warn("ghost sweep: loading pools failed", "pool", p.Name, "err", err)
		return legacy
	}

	// claims: slug -> ids of the pools whose current name or history uses it.
	claims := make(map[string]map[int64]struct{})
	claim := func(name string, id int64) {
		slug := SlugifyPoolName(name)
		if claims[slug] == nil {
			claims[slug] = make(map[int64]struct{})
		}
		claims[slug][id] = struct{}{}
	}
	for _, h := range history {
		claim(h.PoolName, h.PoolID)
	}
	for _, other := range pools {
		claim(other.Name, other.ID)
	}
	sharedSlug := func(slug string) bool {
		for id := range claims[slug] {
			if id != p.ID {
				return true
			}
		}
		return false
	}

	slugs := []ghostSlug{{slug: current, shared: sharedSlug(current)}}
	seen := map[string]struct{}{current: {}}
	for _, h := range history {
		if h.PoolID != p.ID {
			continue
		}
		slug := SlugifyPoolName(h.PoolName)
		if _, dup := seen[slug]; dup {
			continue
		}
		seen[slug] = struct{}{}
		slugs = append(slugs, ghostSlug{slug: slug, shared: sharedSlug(slug)})
	}
	return slugs
}

// matchRunnerSlug reports whether name is runnero-<slug>-<suffix> for one of
// the slugs, where the suffix is the single random token GenerateContainerName
// appends (non-empty, no further dash), and whether the matching slug is
// shared with another pool. Requiring the single token keeps pool "foo" from
// claiming pool "foo-bar"'s runners.
func matchRunnerSlug(name string, slugs []ghostSlug) (matched, shared bool) {
	for _, s := range slugs {
		rest, ok := strings.CutPrefix(name, "runnero-"+s.slug+"-")
		if !ok || rest == "" || strings.Contains(rest, "-") {
			continue
		}
		if !s.shared {
			return true, false
		}
		matched, shared = true, true
	}
	return matched, shared
}

func (c *PoolController) reconcilePool(ctx context.Context, p db.RunnerPool) error {
	if c.providerResolver == nil {
		c.setPoolError(p.Name, p.ID, ErrCodeProviderAuthFailed, "No Git provider resolver configured")
		return nil
	}
	gitProv, err := c.providerResolver.ResolveProvider(ctx, p.AuthProfileID)
	if err != nil {
		code, msg := ClassifyReconcileError(err)
		c.setPoolError(p.Name, p.ID, code, msg)
		c.noteKeptWithoutProvider(p)
		return fmt.Errorf("resolving provider: %w", err)
	}
	return c.reconcilePoolWithProvider(ctx, p, gitProv)
}

func (c *PoolController) reconcilePoolWithProvider(ctx context.Context, p db.RunnerPool, gitProv provider.GitProvider) error {
	if c.engine == nil || c.reconciler == nil {
		return nil
	}
	// Reconcile and Boot share one budget across pools; any other caller (the
	// container die event) gets one for this pool.
	if _, ok := ctx.Value(deregisterBudgetKey{}).(*time.Duration); !ok {
		ctx = c.withDeregisterBudget(ctx)
	}

	// Fetch the provider's registered-runner listing once per cycle and feed
	// Fetch the provider's registered-runner listings once per cycle, across
	// every configured target, and feed both consumers: busy-state convergence
	// (docs/19 §2.3) and the ghost sweep (docs/20 §4). This runs BEFORE the
	// classification below feeds scaling decisions, so missed webhook events
	// cannot cause mid-job drains or phantom idle, and ungraceful container
	// deaths cannot leave orphaned registrations behind. Webhooks remain the
	// sub-second fast path.
	listings := c.listRemoteRunnersByTarget(ctx, gitProv, p)
	c.applyRemoteBusyState(ctx, p, gitProv, listings)
	c.ghostSweep(ctx, gitProv, p, listings)
	// Replace outdated runners and retry deferred recycles first, so the
	// classification below sees what they removed and what the provider vetoed
	// as busy.
	c.markOutdatedRunners(ctx, p)
	c.replaceOutdatedRunners(ctx, gitProv, p)
	c.retryPendingRecycles(ctx, p)

	tracked := c.reconciler.TrackedPoolRunners(p.ID)
	// idleRunners are the standbys able to serve demand. A runner waiting to
	// be recycled is active but neither idle nor busy.
	var idleRunners []RunnerStatus
	activeCount := int64(0)
	recyclePending := 0
	unremoved := 0 // deregistered, and their stop failed
	// Runners in an unknown state count as standbys for min_idle, so a restart
	// starts no second set beside them, but they serve no demand and are not
	// drained (docs/19 §2.6).
	unknownCount := int64(0)
	for _, r := range tracked {
		if r.State != "running" {
			continue
		}
		activeCount++
		switch {
		case r.available():
			idleRunners = append(idleRunners, r)
		case r.standby():
			unknownCount++
		case !r.IsBusy && r.RegistrationDeleted:
			unremoved++
		case !r.IsBusy:
			recyclePending++
		}
	}
	sortByDeregisterFailure(idleRunners)

	targets := c.loadPoolTargets(ctx, p)
	if len(targets) == 0 {
		c.setPoolError(p.Name, p.ID, ErrCodeTargetNotFound, "No target repository or organization configured")
		return nil
	}

	// Standby backfill: min_idle counts IDLE standbys ready for dispatch
	// (docs/03 §3), so a runner that went busy frees the standby slot it was
	// occupying. The pool's total target therefore grows by the busy count:
	// the freed idle position is replenished here (and instantly via the
	// in_progress webhook hook) instead of the next queued job paying for a
	// cold spawn. Capacity constraints below (max_concurrency, global quota)
	// bound the backfill; the excess-idle drain reverses it when jobs
	// complete and idle exceeds the target again. Runners waiting to be
	// recycled count like busy ones: they are no standby.
	busyCount := activeCount - int64(len(idleRunners)) - unknownCount
	effectiveTarget := p.MinIdleRunners + busyCount

	// demandQueue holds demand-directed spawn targets (RUN-151): one entry per
	// queued job that no idle runner on that same target can cover, in stable
	// targets-slice order. Empty unless this cycle polled demand.
	var demandQueue []string

	// Polling-based scaling for providers without webhook support (e.g. Forgejo per docs/03 §3b, RUN-70):
	// Demand polling (docs/24 §5.1): natively polling providers (Forgejo) always
	// poll; webhook providers poll only when the pool opts in via poll_fallback.
	pollsDemand := gitProv != nil && (p.PollFallback || gitProv.ScalingMode() == provider.ScalingPolling)
	if pollsDemand && c.pollDue(p) {
		totalQueued := 0
		note := ""
		pollFailures := 0
		demandByTarget := make(map[string]int, len(targets))
		for _, target := range targets {
			pollTarget := provider.PollTarget{
				URL:    target,
				Scope:  provider.RegistrationScope(p.Scope),
				Labels: p.Labels,
			}
			queuedJobs, err := gitProv.PollQueuedJobs(ctx, pollTarget)
			switch {
			case errors.Is(err, provider.ErrPollingScopeUnsupported):
				// Org/global targets keep webhook-only demand (docs/24 §5.2):
				// skip with a diagnostic note, never an error-level failure.
				note = fmt.Sprintf("poll skipped: no org-level queued-jobs API for %s", target)
				c.logger.Info("demand polling skipped unsupported target scope",
					"pool", p.Name, "target", target, "scope", p.Scope)
				continue
			case errors.Is(err, provider.ErrPollingUnsupported):
				note = fmt.Sprintf("poll unsupported: %v", err)
				c.logger.Warn("demand polling unsupported for provider", "pool", p.Name, "err", err)
				continue
			case err != nil:
				pollFailures++
				c.logger.Warn("polling queued jobs for target failed", "pool", p.Name, "target", target, "err", err)
				continue
			}
			demandByTarget[target] = queuedJobs
			totalQueued += queuedJobs
		}
		c.recordPollOutcome(p.Name, p.ID, totalQueued, pollFailures, len(targets), note)

		// RUN-151: attribute idle runners to the target they registered against,
		// so demand on one repo is not masked by idle runners on another, and
		// deficit spawns are directed at the repo that actually has queued jobs.
		idleByTarget := make(map[string]int64, len(idleRunners))
		for _, r := range idleRunners {
			if r.TargetURL != "" {
				idleByTarget[r.TargetURL]++
			}
		}

		idleCount := int64(len(idleRunners))
		totalDeficit := int64(0)
		for _, target := range targets {
			deficit := int64(demandByTarget[target]) - idleByTarget[target]
			if deficit <= 0 {
				continue
			}
			totalDeficit += deficit
			for i := int64(0); i < deficit; i++ {
				demandQueue = append(demandQueue, target)
			}
		}
		if totalDeficit > 0 {
			c.logger.Info("polling detected queued jobs exceeding idle runners",
				"pool", p.Name,
				"queued_jobs", totalQueued,
				"idle_runners", idleCount,
				"additional_needed", totalDeficit,
				"demand_by_target", demandByTarget,
			)
			if activeCount+totalDeficit > effectiveTarget {
				effectiveTarget = activeCount + totalDeficit
			}
		}
	}

	if p.MaxConcurrency > 0 && effectiveTarget > p.MaxConcurrency {
		effectiveTarget = p.MaxConcurrency
	}

	// 1. Enforce per-pool MaxConcurrency cap if active runners exceed it (e.g. reduced live)
	if p.MaxConcurrency > 0 && activeCount > p.MaxConcurrency && c.anyDrainable(idleRunners) {
		excess := activeCount - p.MaxConcurrency
		c.logger.Info("pool active runners exceed max_concurrency, draining idle runners",
			"pool", p.Name, "active", activeCount, "max_concurrency", p.MaxConcurrency, "excess", excess)
		drained := int64(0)
		var remainingIdle []RunnerStatus
		for _, r := range idleRunners {
			if drained < excess && c.drainIdleRunner(ctx, p, r) {
				drained++
				continue
			}
			// Not drained (excess satisfied or provider veto): the runner stays
			// alive and keeps its idle slot in this cycle's math (RUN-182).
			remainingIdle = append(remainingIdle, r)
		}
		activeCount -= drained
		idleRunners = remainingIdle
	}

	// 2. Scale down idle runners according to pool scaling mode:
	// - Scale-to-zero mode (MinIdleRunners == 0): idle standby runners are drained immediately,
	//   while on-demand runners are preserved during their startup grace period so they can accept queued jobs (RUN-71).
	//   Orphaned on-demand runners that exceed the grace period without picking up a job are drained.
	//   The lifetime switch never caps the grace period: it is busy-only since
	//   docs/23 §4.6, so unpicked on-demand runners are governed by the grace
	//   period alone.
	// - Fixed idle target (MinIdleRunners > 0): excess idle runners beyond target are drained (RUN-42),
	//   but on-demand runners are spared during the same startup grace period (RUN-156).
	if p.MinIdleRunners == 0 {
		gracePeriod := c.scaleToZeroGracePeriod
		now := time.Now().UTC()
		// Booked webhook demand protects the idle runners it was promised to,
		// exactly as in the fixed-idle excess drain below.
		booked := c.demand.pendingByTarget(p.ID)
		idleLeft := make(map[string]int64, len(idleRunners))
		for _, r := range idleRunners {
			idleLeft[NormalizeRepositoryURL(r.TargetURL)]++
		}
		for _, r := range idleRunners {
			isStaleStandby := !r.OnDemand
			isStaleOnDemand := r.OnDemand && (!r.SpawnedAt.IsZero() && now.Sub(r.SpawnedAt) >= gracePeriod)
			if (isStaleStandby || isStaleOnDemand) && !c.deregisterHeld(r) {
				target := NormalizeRepositoryURL(r.TargetURL)
				if int(idleLeft[target]) <= booked[target] {
					c.logger.Info("sparing idle runner covering booked demand",
						"pool", p.Name, "runner", r.ID, "target", r.TargetURL, "booked", booked[target])
					continue
				}
				c.logger.Info("scale-to-zero draining idle runner",
					"pool", p.Name,
					"runner", r.ID,
					"on_demand", r.OnDemand,
					"stale_standby", isStaleStandby,
					"stale_on_demand", isStaleOnDemand,
				)
				if c.drainIdleRunner(ctx, p, r) {
					idleLeft[target]--
					activeCount--
				}
			}
		}
	} else if int64(len(idleRunners)) > effectiveTarget && c.anyDrainable(idleRunners) {
		excess := int64(len(idleRunners)) - effectiveTarget
		c.logger.Info("pool idle runners exceed target, draining excess idle runners",
			"pool", p.Name, "idle_count", len(idleRunners), "target", effectiveTarget, "excess", excess)
		// RUN-156: on-demand runners inside their startup grace period are spared —
		// they may still be registering with the provider to pick up a queued job
		// (same guarantee as the scale-to-zero branch above, RUN-71). Without this,
		// a reconcile tick landing between a demand spawn and its first job pickup
		// kills the runner before it can go busy. On-demand runners with unknown
		// age (zero SpawnedAt) drain as before, matching legacy behavior.
		gracePeriod := c.scaleToZeroGracePeriod
		now := time.Now().UTC()
		// Booked webhook demand protects the idle runners it was promised to:
		// a queued job counted as covered by a warm runner is only re-served by
		// polling, so draining that runner would strand the job. Runners on
		// demand-free targets drain first; a runner is drained from a target
		// with booked demand only while idle runners there outnumber the
		// bookings.
		booked := c.demand.pendingByTarget(p.ID)
		idleLeft := make(map[string]int64, len(idleRunners))
		for _, r := range idleRunners {
			idleLeft[NormalizeRepositoryURL(r.TargetURL)]++
		}
		var demandFree, surplus []RunnerStatus
		for _, r := range idleRunners {
			if r.OnDemand && !r.SpawnedAt.IsZero() && now.Sub(r.SpawnedAt) < gracePeriod {
				continue
			}
			if booked[NormalizeRepositoryURL(r.TargetURL)] == 0 {
				demandFree = append(demandFree, r)
			} else {
				surplus = append(surplus, r)
			}
		}
		drained := int64(0)
		for _, r := range append(demandFree, surplus...) {
			if drained >= excess {
				break
			}
			target := NormalizeRepositoryURL(r.TargetURL)
			if int(idleLeft[target]) <= booked[target] {
				c.logger.Info("sparing idle runner covering booked demand",
					"pool", p.Name, "runner", r.ID, "target", r.TargetURL, "booked", booked[target])
				continue
			}
			if !c.drainIdleRunner(ctx, p, r) {
				continue
			}
			idleLeft[target]--
			drained++
			activeCount--
		}
	}

	// RUN-322: re-verify booked webhook demand still has covering runners
	// (works for webhook-only pools, independent of polling) and spawn the
	// shortfall. Runs after the drains so a runner removed this cycle is seen.
	recoverySpawned, recoveryErr := c.recheckBookedDemand(ctx, p, gitProv)
	activeCount += recoverySpawned

	queuedForPool := int64(c.QueueLengthForPool(p.ID))
	needed := effectiveTarget - (activeCount + queuedForPool)
	if needed <= 0 {
		intent := ""
		if p.MinIdleRunners == 0 {
			intent = fmt.Sprintf("Scale-to-zero active (%d active runner(s))", activeCount)
		} else {
			intent = fmt.Sprintf("Warm pool satisfied (%d/%d idle runner(s))", len(idleRunners), p.MinIdleRunners)
		}
		if unknownCount > 0 {
			intent = fmt.Sprintf("Waiting to learn the state of %d runner(s) (%d idle)", unknownCount, len(idleRunners))
		}
		if recyclePending > 0 {
			intent = fmt.Sprintf("Waiting to recycle %d runner(s) with a previous configuration (%d idle)", recyclePending, len(idleRunners))
		}
		if unremoved > 0 {
			intent = fmt.Sprintf("Waiting to stop %d deregistered runner(s) (%d idle)", unremoved, len(idleRunners))
		}
		c.publishReconcileHealth(p, intent, recoveryErr)
		return nil
	}

	c.setPoolProvisioning(p.Name, p.ID, fmt.Sprintf("Launching %d runner(s) (target idle: %d, current idle: %d)", needed, effectiveTarget, len(idleRunners)))

	c.logger.Info("reconciling idle runners for pool",
		"pool", p.Name,
		"needed", needed,
		"active", activeCount,
		"queued", queuedForPool,
		"target", effectiveTarget,
		"max_concurrency", p.MaxConcurrency,
	)

	onDemand := (p.MinIdleRunners == 0 || pollsDemand)
	for i := int64(0); i < needed; i++ {
		// Check per-pool max_concurrency
		if p.MaxConcurrency > 0 && (activeCount+int64(c.QueueLengthForPool(p.ID))) >= p.MaxConcurrency {
			c.logger.Info("pool reached max concurrency limit, skipping further spawns", "pool", p.Name, "max_concurrency", p.MaxConcurrency)
			break
		}

		// RUN-151: honor demand-directed targets first (queued jobs on a specific
		// repo); fall back to round-robin for plain min-idle replenishment.
		targetURL := ""
		if len(demandQueue) > 0 {
			targetURL = demandQueue[0]
			demandQueue = demandQueue[1:]
		} else {
			targetURL = targets[int(activeCount)%len(targets)]
		}

		// Check global quota circuit breaker (Total Allowed Runners per docs/03 §4, docs/05 §3)
		if c.globalMaxRunners > 0 && c.TotalActiveRunners() >= c.globalMaxRunners {
			c.logger.Warn("global runner quota saturated, queuing provisioning request internally",
				"pool", p.Name,
				"global_active", c.TotalActiveRunners(),
				"global_max", c.globalMaxRunners,
			)
			c.setPoolError(p.Name, p.ID, ErrCodeGlobalQuotaSaturated, fmt.Sprintf("Global runner quota saturated (%d/%d): queued provisioning request", c.TotalActiveRunners(), c.globalMaxRunners))
			c.enqueueRequest(p, targetURL)
			continue
		}

		if err := c.spawnSingleRunner(ctx, p, gitProv, onDemand, targetURL); err != nil {
			code, msg := ClassifyReconcileError(err)
			c.setPoolError(p.Name, p.ID, code, msg)
			return err
		}
		activeCount++
	}

	intent := ""
	if p.MinIdleRunners == 0 {
		intent = fmt.Sprintf("Scale-to-zero active (%d active runner(s))", activeCount)
	} else {
		intent = fmt.Sprintf("Warm pool satisfied (%d/%d idle runner(s))", len(idleRunners)+int(needed), p.MinIdleRunners)
	}
	if unknownCount > 0 {
		intent = fmt.Sprintf("Waiting to learn the state of %d runner(s) (%d idle)", unknownCount, len(idleRunners)+int(needed))
	}
	c.publishReconcileHealth(p, intent, recoveryErr)
	return nil
}

func (c *PoolController) spawnSingleRunner(ctx context.Context, p db.RunnerPool, gitProv provider.GitProvider, onDemand bool, targetURL string) error {
	if gitProv == nil {
		var err error
		gitProv, err = c.providerResolver.ResolveProvider(ctx, p.AuthProfileID)
		if err != nil {
			return fmt.Errorf("resolving provider for pool %q: %w", p.Name, err)
		}
	}

	// What the runner is marked with must be what it is started with, so it
	// comes from the same p.
	targets, targetsErr := c.listPoolTargets(ctx, p)
	definition := ""
	if targetsErr == nil {
		definition = p.Definition(targets)
	}
	if targetURL == "" {
		if len(targets) == 0 {
			return fmt.Errorf("pool %q has no targets", p.Name)
		}
		targetURL = targets[0]
	}

	token, err := gitProv.GetRegistrationToken(ctx, provider.RegistrationScope(p.Scope), targetURL)
	if err != nil {
		return fmt.Errorf("getting registration token for pool %q target %q: %w", p.Name, targetURL, err)
	}

	containerName := GenerateContainerName(p.Name)
	labels := formatLabels(p.Labels)

	env := []string{
		"GITHUB_REPOSITORY_URL=" + targetURL,
		"RUNNER_TOKEN=" + token,
		"RUNNER_NAME=" + containerName,
		"RUNNER_LABELS=" + labels,
		"RUNNER_WORKDIR=_work",
		"RUNNER_EPHEMERAL=1",
		// The supervisor deregisters runners through the provider API
		// (RUN-306); the entrypoint must not attempt its own removal.
		"RUNNER_SUPERVISED=1",
	}
	if strings.Contains(strings.ToLower(p.Provider), "gitea") {
		env = append(env, "GITEA_INSTANCE_URL="+targetURL)
	} else if strings.Contains(strings.ToLower(p.Provider), "forgejo") {
		env = append(env, "FORGEJO_INSTANCE_URL="+targetURL)
	}

	config := RunnerConfig{
		Name:        containerName,
		PoolName:    p.Name,
		PoolID:      p.ID,
		RepoURL:     targetURL,
		Token:       token,
		Image:       p.RunnerImage,
		AllowDocker: p.AllowDocker,
		Env:         env,
		Definition:  definition,
		Scope:       p.Scope,
	}
	if p.CpuLimit.Valid {
		config.CPULimit = p.CpuLimit.String
	}
	if p.MemoryLimit.Valid {
		config.MemoryLimit = p.MemoryLimit.String
	}
	if p.MemorySwapLimit.Valid {
		config.MemorySwapLimit = p.MemorySwapLimit.String
	}
	if p.PidsLimit.Valid {
		config.PidsLimit = p.PidsLimit.Int64
	}

	id, err := c.engine.SpawnRunner(ctx, config)
	if err != nil {
		c.removalLog.Record(RemovalRecord{
			RunnerName: containerName,
			PoolID:     p.ID,
			PoolName:   p.Name,
			Container:  containerName,
			Reason:     RemovalReasonCreateFailure,
			Capture:    RemovalCapture{Skipped: "container never started"},
		})
		return fmt.Errorf("spawning runner for pool %q: %w", p.Name, err)
	}

	c.reconciler.TrackRunner(RunnerStatus{
		ID:         id,
		Name:       containerName,
		PoolName:   p.Name,
		PoolID:     p.ID,
		State:      "running",
		SpawnedAt:  time.Now().UTC(),
		OnDemand:   onDemand,
		TargetURL:  targetURL,
		Definition: definition,
		Scope:      p.Scope,
	})

	if onDemand {
		c.logger.Info("spawned on-demand runner", "pool", p.Name, "id", id, "target", targetURL)
	} else {
		c.logger.Info("spawned standby runner", "pool", p.Name, "id", id, "target", targetURL)
	}
	return nil
}

// TotalActiveRunners returns the total count of running runner containers across all pools.
func (c *PoolController) TotalActiveRunners() int {
	if c.reconciler == nil {
		return 0
	}
	c.reconciler.mu.RLock()
	defer c.reconciler.mu.RUnlock()

	count := 0
	for _, poolMap := range c.reconciler.tracked {
		for _, r := range poolMap {
			if r.State == "running" {
				count++
			}
		}
	}
	return count
}

// PoolStats returns the active (busy running a job) and idle runner counts for a pool.
func (c *PoolController) PoolStats(poolID int64) (active int32, idle int32) {
	if c.reconciler == nil {
		return 0, 0
	}
	c.reconciler.mu.RLock()
	defer c.reconciler.mu.RUnlock()

	poolMap, ok := c.reconciler.tracked[poolID]
	if !ok {
		return 0, 0
	}
	for _, r := range poolMap {
		if r.State == "running" {
			switch {
			case r.IsBusy:
				active++
			case r.knownIdle():
				idle++
			}
		}
	}
	return active, idle
}

// PoolDiagnostics returns the live operational health, intent, and reconciliation diagnostics for a pool.
func (c *PoolController) PoolDiagnostics(poolID int64) server.PoolDiagnostics {
	c.diagMu.RLock()
	defer c.diagMu.RUnlock()

	diag, ok := c.diagnostics[poolID]
	if !ok {
		// Every reconcile of a pool records its state, so this one has not been
		// reached yet: it is new, or the reconciles since have failed.
		return server.PoolDiagnostics{
			HealthStatus:  string(HealthProvisioning),
			CurrentIntent: "Waiting for reconcile",
		}
	}
	return server.PoolDiagnostics{
		HealthStatus:        string(diag.HealthStatus),
		CurrentIntent:       diag.CurrentIntent,
		LastError:           diag.LastError,
		LastErrorCode:       diag.LastErrorCode,
		LastErrorTimestamp:  diag.LastErrorTimestamp,
		LastReconciledAt:    diag.LastReconciledAt,
		LastPollAt:          diag.LastPollAt,
		LastPollQueuedCount: diag.LastPollQueuedCount,
		LastPollError:       diag.LastPollError,
	}
}

func (c *PoolController) setPoolProvisioning(poolName string, poolID int64, intent string) {
	c.diagMu.Lock()
	defer c.diagMu.Unlock()

	diag, ok := c.diagnostics[poolID]
	if !ok {
		diag = PoolDiagnosticState{
			PoolID:   poolID,
			PoolName: poolName,
		}
	}
	diag.HealthStatus = HealthProvisioning
	diag.CurrentIntent = intent
	diag.LastReconciledAt = time.Now().UTC()
	c.diagnostics[poolID] = diag
}

// setPoolHealthyWithError applies the end-of-cycle state in one locked step:
// the pool stays degraded with the given error (never visibly healthy in
// between), and an unchanged error keeps its original timestamp.
func (c *PoolController) setPoolHealthyWithError(poolName string, poolID int64, intent, code, msg string) {
	c.diagMu.Lock()
	defer c.diagMu.Unlock()

	diag, ok := c.diagnostics[poolID]
	if !ok {
		diag = PoolDiagnosticState{PoolID: poolID, PoolName: poolName}
	}
	now := time.Now().UTC()
	if diag.LastError != msg || diag.LastErrorCode != code || diag.LastErrorTimestamp.IsZero() {
		diag.LastErrorTimestamp = now
	}
	diag.HealthStatus = HealthDegraded
	diag.CurrentIntent = intent
	diag.LastError = msg
	diag.LastErrorCode = code
	diag.LastReconciledAt = now
	c.diagnostics[poolID] = diag
}

func (c *PoolController) setPoolHealthy(poolName string, poolID int64, intent string) {
	c.diagMu.Lock()
	defer c.diagMu.Unlock()

	diag, ok := c.diagnostics[poolID]
	if !ok {
		diag = PoolDiagnosticState{
			PoolID:   poolID,
			PoolName: poolName,
		}
	}
	diag.HealthStatus = HealthHealthy
	diag.CurrentIntent = intent
	diag.LastError = ""
	diag.LastErrorCode = ""
	diag.LastReconciledAt = time.Now().UTC()
	c.diagnostics[poolID] = diag
}

func (c *PoolController) setPoolError(poolName string, poolID int64, code, msg string) {
	c.diagMu.Lock()
	defer c.diagMu.Unlock()

	diag, ok := c.diagnostics[poolID]
	if !ok {
		diag = PoolDiagnosticState{
			PoolID:   poolID,
			PoolName: poolName,
		}
	}
	diag.HealthStatus = HealthDegraded
	diag.LastErrorCode = code
	diag.LastError = msg
	diag.LastErrorTimestamp = time.Now().UTC()
	diag.LastReconciledAt = time.Now().UTC()
	c.diagnostics[poolID] = diag
}

func (c *PoolController) removePoolDiagnostics(poolID int64) {
	c.diagMu.Lock()
	defer c.diagMu.Unlock()
	delete(c.diagnostics, poolID)
}

// SystemRunnerStats returns the total active (busy executing job) and idle runner counts across all pools.
func (c *PoolController) SystemRunnerStats() (active int32, idle int32) {
	if c.reconciler == nil {
		return 0, 0
	}
	c.reconciler.mu.RLock()
	defer c.reconciler.mu.RUnlock()

	for _, poolMap := range c.reconciler.tracked {
		for _, r := range poolMap {
			if r.State == "running" {
				switch {
				case r.IsBusy:
					active++
				case r.knownIdle():
					idle++
				}
			}
		}
	}
	return active, idle
}

// QueueLength returns the number of currently queued provisioning requests.
func (c *PoolController) QueueLength() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.queue)
}

// QueueLengthForPool returns the number of queued requests for a specific pool.
func (c *PoolController) QueueLengthForPool(poolID int64) int {
	c.mu.RLock()
	defer c.mu.RUnlock()

	count := 0
	for _, req := range c.queue {
		if req.PoolID == poolID {
			count++
		}
	}
	return count
}

// enqueueBookedRequest queues a provisioning request that serves booked
// webhook demand (RUN-322): the re-check counts these as cover for bookings.
func (c *PoolController) enqueueBookedRequest(pool db.RunnerPool, targetURL string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.appendRequestLocked(ProvisionRequest{
		PoolID:    pool.ID,
		PoolName:  pool.Name,
		TargetURL: targetURL,
		CreatedAt: time.Now().UTC(),
		Booked:    true,
	})
}

func (c *PoolController) enqueueRequest(pool db.RunnerPool, targetURL string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.appendRequestLocked(ProvisionRequest{
		PoolID:    pool.ID,
		PoolName:  pool.Name,
		TargetURL: targetURL,
		CreatedAt: time.Now().UTC(),
	})
}

// appendRequestLocked stamps req with the next queue sequence number and
// appends it. The caller holds c.mu.
func (c *PoolController) appendRequestLocked(req ProvisionRequest) {
	c.queueSeq++
	req.seq = c.queueSeq
	c.queue = append(c.queue, req)
}

// requeueAfterDrainLocked builds the queue that replaces the snapshot a drain
// worked on: the requests the drain left unconsumed (in their original order),
// still present in the live queue, followed by every request enqueued since
// the snapshot, in arrival order. A request purged meanwhile stays gone. The
// caller holds c.mu.
func (c *PoolController) requeueAfterDrainLocked(snapshotMax uint64, remaining []ProvisionRequest) []ProvisionRequest {
	live := make(map[uint64]struct{}, len(c.queue))
	var added []ProvisionRequest
	for _, req := range c.queue {
		if req.seq > snapshotMax {
			added = append(added, req)
		}
		live[req.seq] = struct{}{}
	}
	var out []ProvisionRequest
	for _, req := range remaining {
		if _, ok := live[req.seq]; ok {
			out = append(out, req)
		}
	}
	return append(out, added...)
}

// requestStillQueued reports whether the request with the given seq is still
// in the live queue.
func (c *PoolController) requestStillQueued(seq uint64) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	// The live queue is in ascending seq order (appends take the next seq and
	// a drain write-back keeps old requests ahead of newer ones).
	i := sort.Search(len(c.queue), func(i int) bool { return c.queue[i].seq >= seq })
	return i < len(c.queue) && c.queue[i].seq == seq
}

// purgeQueueForPool drops every queued request of a pool.
func (c *PoolController) purgeQueueForPool(poolID int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var kept []ProvisionRequest
	for _, req := range c.queue {
		if req.PoolID != poolID {
			kept = append(kept, req)
		}
	}
	c.queue = kept
}

// drainQueue processes queued requests fairly when global capacity becomes available (docs/03 §4).
func (c *PoolController) drainQueue(ctx context.Context) {
	c.mu.Lock()
	if len(c.queue) == 0 {
		c.mu.Unlock()
		return
	}
	queueCopy := append([]ProvisionRequest(nil), c.queue...)
	snapshotMax := c.queueSeq // c.mu is released while spawning: later enqueues must survive (RUN-330)
	c.mu.Unlock()

	pools, err := c.loadPools(ctx)
	if err != nil {
		return
	}
	// Key by the immutable pool id: a rename must not orphan queued requests
	// (RUN-332, docs/22 §5.4). PoolName on the request is a logging aid only.
	poolMap := make(map[int64]db.RunnerPool, len(pools))
	for _, p := range pools {
		poolMap[p.ID] = p
	}

	var remaining []ProvisionRequest
	for _, req := range queueCopy {
		// Stop if global quota is saturated
		if c.globalMaxRunners > 0 && c.TotalActiveRunners() >= c.globalMaxRunners {
			remaining = append(remaining, req)
			continue
		}

		p, exists := poolMap[req.PoolID]
		if !exists {
			// Pool no longer exists, discard request
			continue
		}

		poolActive := int64(0)
		for _, r := range c.reconciler.TrackedPoolRunners(p.ID) {
			if r.State == "running" {
				poolActive++
			}
		}

		// Respect per-pool max_concurrency
		if p.MaxConcurrency > 0 && poolActive >= p.MaxConcurrency {
			remaining = append(remaining, req)
			continue
		}

		// The snapshot is stale once c.mu is released: skip a request removed
		// from the live queue since (pool deleted, purged) so it is never
		// spawned (RUN-331). A concurrent purge after this check is the
		// unavoidable in-flight spawn; the pool's drain tears that down.
		if !c.requestStillQueued(req.seq) {
			continue
		}

		targetURL := req.TargetURL
		if targetURL == "" {
			targets := c.loadPoolTargets(ctx, p)
			if len(targets) > 0 {
				targetURL = targets[int(poolActive)%len(targets)]
			}
		}

		if err := c.spawnSingleRunner(ctx, p, nil, true, targetURL); err != nil {
			c.logger.Error("failed spawning queued runner", "pool", p.Name, "err", err)
			remaining = append(remaining, req)
			continue
		}
	}

	c.mu.Lock()
	c.queue = c.requeueAfterDrainLocked(snapshotMax, remaining)
	c.mu.Unlock()
}

func formatLabels(raw string) string {
	return labels.Join(provider.ParsePoolLabels(raw))
}

// drainEntry records a pool being gracefully drained: the deleted pool's
// lifetime switch (or DefaultDrainBackstop) applied to its leftover busy
// runners (docs/25 §4.2, §4.4).
type drainEntry struct {
	name  string
	limit time.Duration
}

// DrainPool tears down a deleted pool's runners after the pool row is gone
// (docs/25 §4.2), and returns when it has. Hard mode (graceful=false) is the
// pre-RUN-127 behavior: every running runner is deregistered, terminated, and
// untracked. Graceful mode terminates idle runners immediately and leaves busy
// runners to finish their current job — the ephemeral runner exits, the
// container exits, and the generic audit reap path cleans it up (docs/25
// §4.3); a lifetime backstop bounds hung leftovers (docs/25 §4.4). DeletePool
// reaches it through
// SchedulePoolDrain; the reconciler's removed-pool detection uses the graceful
// fallback (docs/25 §4.5).
func (c *PoolController) DrainPool(ctx context.Context, poolID int64, poolName string, lifetime time.Duration, graceful bool) {
	c.drainPool(ctx, poolID, poolName, lifetime, graceful)
}

// poolHasTombstone reports whether this database deleted the pool (RUN-239,
// docs/33 §3.1). A missing repository or a repository without tombstone
// capability means no ownership evidence: (false, nil). Lookup errors return
// err so the caller can fail safe - on uncertainty nothing is destroyed.
func (c *PoolController) poolHasTombstone(ctx context.Context, poolID int64) (bool, error) {
	if c.db == nil {
		return false, nil
	}
	checker, ok := c.db.(PoolTombstoneChecker)
	if !ok {
		return false, nil
	}
	return checker.PoolTombstoneExists(ctx, poolID)
}

// skipForeignPool records and warns about a tracked pool the supervisor has
// no ownership evidence for (RUN-239, docs/33 §3.2). Its runners are left
// entirely alone: they belong to another supervisor instance on this engine.
// The warning fires once per pool per boot; later cycles stay silent.
func (c *PoolController) skipForeignPool(ctx context.Context, poolID int64, poolName string) {

	c.foreignMu.Lock()
	warned := c.foreignWarned[poolID]
	c.foreignWarned[poolID] = true
	c.foreignMu.Unlock()
	if warned {
		return
	}

	runnerIDs := []string{}
	owners := map[string]bool{}
	if c.reconciler != nil {
		for _, r := range c.reconciler.TrackedPoolRunners(poolID) {
			if len(runnerIDs) < 10 {
				runnerIDs = append(runnerIDs, r.ID)
			}
			if r.Owner != "" {
				owners[r.Owner] = true
			}
		}
	}
	ownerList := make([]string, 0, len(owners))
	for o := range owners {
		ownerList = append(ownerList, o)
	}
	c.recordForeignPoolOwners(poolID, poolName, ownerList)
	c.logger.Warn("foreign runner pool on engine, skipping drain (docs/33 §3.2)",
		"pool", poolName, "pool_id", poolID, "runners", runnerIDs, "owners", ownerList,
		"hint", "these runners belong to another supervisor instance; "+
			"they are left untouched - take ownership via SUPERVISOR_ENGINE_OWNERSHIP=adopt-all or remove them manually")
}

// recordForeignPool stores the discovery for the ForeignPools status view
// without logging (used on tombstone-lookup failures, which log their own
// error).
func (c *PoolController) recordForeignPool(poolID int64, poolName string) {
	c.recordForeignPoolOwners(poolID, poolName, nil)
}

// recordForeignPoolOwners stores the discovery for the ForeignPools status
// view without logging (used on tombstone-lookup failures, which log their
// own error). First discovery wins for the runner/owner snapshot; later
// cycles keep the pool foreign without churn.
func (c *PoolController) recordForeignPoolOwners(poolID int64, poolName string, owners []string) {
	c.foreignMu.Lock()
	defer c.foreignMu.Unlock()
	if _, exists := c.foreignPools[poolID]; exists {
		return
	}
	c.foreignPools[poolID] = ForeignPool{PoolID: poolID, PoolName: poolName, Owners: owners}
}

// ForeignPools returns the pools discovered as foreign (no ownership
// evidence) so status surfaces can report them (docs/33 §3.2).
func (c *PoolController) ForeignPools() []ForeignPool {
	c.foreignMu.Lock()
	defer c.foreignMu.Unlock()
	out := make([]ForeignPool, 0, len(c.foreignPools))
	for _, fp := range c.foreignPools {
		out = append(out, fp)
	}
	return out
}

// drainPool implements DrainPool. Graceful drains are idempotent per pool:
// once recorded in the draining set, repeat calls (RPC and removed-pool
// fallback alike) return early; checkHungRunners retires the entry when the
// pool's last runner is gone.
func (c *PoolController) drainPool(ctx context.Context, poolID int64, poolName string, lifetime time.Duration, graceful bool) {
	if c.reconciler == nil || c.engine == nil {
		return
	}

	if poolName == "" {
		poolName = fmt.Sprintf("pool-%d", poolID)
	}

	if graceful {
		c.drainMu.Lock()
		if _, draining := c.drainingPools[poolID]; draining {
			c.drainMu.Unlock()
			c.drainUnknownRunners(ctx, poolID)
			return
		}
		c.drainMu.Unlock()
	} else {
		// A hard drain supersedes any in-flight graceful drain: everything
		// is terminated now and nothing needs a backstop afterwards.
		c.drainMu.Lock()
		delete(c.drainingPools, poolID)
		c.drainMu.Unlock()
	}

	// Purge the queue before terminating anything: a drainQueue already running
	// re-checks the live queue before each spawn, so it can no longer start a
	// runner for this pool while the teardown below is in progress (RUN-331).
	// The check-to-spawn window itself is unavoidable.
	c.purgeQueueForPool(poolID)

	var targets []RunnerStatus
	busyLeft := 0
	for _, r := range c.reconciler.TrackedPoolRunners(poolID) {
		if r.State != "running" {
			continue
		}
		if graceful && r.IsBusy {
			// Busy runners finish their current job (docs/25 §4.2). No
			// deregistration: the supervisor cannot use a deleted pool's
			// credentials, and the ephemeral runner self-deregisters at exit
			// (docs/25 §4.6).
			busyLeft++
			continue
		}
		targets = append(targets, r)
	}
	// Pool deletion is destructive by definition (docs/25 §4.2): a busy veto
	// must not block hard cleanup, the removed-pool fallback reconciles.
	var wg sync.WaitGroup
	var notStopped, withJob, unknown atomic.Int32
	stopRunners(&wg, newIdleStopSlots(), targets, func(r RunnerStatus) {
		switch c.drainRunner(ctx, poolID, r, graceful) {
		case drainStopFailed:
			notStopped.Add(1)
		case drainHasJob:
			withJob.Add(1)
		case drainStateUnknown:
			unknown.Add(1)
		}
	})
	wg.Wait()
	left := int(notStopped.Load())
	busyLeft += int(withJob.Load())
	// Runners nothing could say anything about are tried again (drainUnknownRunners).
	unknownLeft := int(unknown.Load())

	// Diagnostics removal happens in both modes: the pool row is gone either
	// way (docs/25 §4.2). The queue was purged first (above).
	c.removePoolDiagnostics(poolID)
	c.purgeBookingState(poolID)

	// Runners left to a job keep a lifetime kill switch, also those the drain
	// could not stop (drainRunner). A drain cut short records none while runners
	// are left to stop: it would keep a later drain from stopping them.
	var limit time.Duration
	if graceful && busyLeft+left+unknownLeft > 0 && (left == 0 || ctx.Err() == nil) {
		limit = c.backstopDrain(poolID, poolName, lifetime)
	}

	log := c.logger.With("pool", poolName, "pool_id", poolID)
	switch {
	case left > 0 && ctx.Err() != nil:
		log.Warn("pool drain cut short, not every runner was stopped", "left_running", left, "err", ctx.Err())
	case left > 0 && graceful:
		log.Warn("graceful pool drain could not stop every idle runner; one still registered may take a job and is counted as busy",
			"left_running", left, "lifetime_backstop", limit)
	case left > 0:
		log.Warn("pool drain could not stop every runner, trying again", "left_running", left)
	case !graceful:
		log.Info("pool drained (hard)")
	case unknownLeft > 0:
		log.Info("pool draining gracefully, some runners are in an unknown state", "busy_left", busyLeft, "unknown_left", unknownLeft, "lifetime_backstop", limit)
	case busyLeft == 0:
		log.Info("pool drained gracefully, no busy runners remained")
	default:
		log.Info("pool draining gracefully", "busy_left", busyLeft, "lifetime_backstop", limit)
	}
}

// backstopDrain records that runners of a gracefully deleted pool are left to a
// job, so that checkHungRunners stops any of them past the pool's lifetime, and
// returns that limit.
func (c *PoolController) backstopDrain(poolID int64, poolName string, lifetime time.Duration) time.Duration {
	if lifetime <= 0 {
		lifetime = DefaultDrainBackstop
	}
	c.drainMu.Lock()
	defer c.drainMu.Unlock()
	c.drainingPools[poolID] = drainEntry{name: poolName, limit: lifetime}
	return lifetime
}

// idleStopConcurrency bounds how many idle runner containers a pool drain or a
// drain shutdown stops at once.
const idleStopConcurrency = 8

func newIdleStopSlots() chan struct{} { return make(chan struct{}, idleStopConcurrency) }

// stopRunners starts stop for every runner, each on a goroutine counted by wg,
// and returns. Idle runners take a slot each. A busy one, whose stop cancels
// its job and takes long, or one that may be, starts at once.
func stopRunners(wg *sync.WaitGroup, slots chan struct{}, runners []RunnerStatus, stop func(RunnerStatus)) {
	for _, r := range runners {
		wg.Go(func() {
			// One in an unknown state may have a job, and takes as long.
			if r.knownIdle() {
				slots <- struct{}{}
				defer func() { <-slots }()
			}
			stop(r)
		})
	}
}

// drainUnknownRunners tries again on the runners of a gracefully deleted pool
// that nothing could say anything about yet.
func (c *PoolController) drainUnknownRunners(ctx context.Context, poolID int64) {
	var targets []RunnerStatus
	for _, r := range c.reconciler.TrackedPoolRunners(poolID) {
		if r.State == "running" && r.StateUnknown {
			targets = append(targets, r)
		}
	}
	var wg sync.WaitGroup
	stopRunners(&wg, newIdleStopSlots(), targets, func(r RunnerStatus) {
		c.drainRunner(ctx, poolID, r, true)
	})
	wg.Wait()
}

// jobProbeTimeout bounds one look into a runner container.
const jobProbeTimeout = 5 * time.Second

// errNoJobProbe: the container engine cannot look into containers.
var errNoJobProbe = errors.New("the container engine cannot look into containers")

// hasJob looks into the runner container for a job, without the Git provider.
func (c *PoolController) hasJob(ctx context.Context, containerID string) (bool, error) {
	probe, ok := c.engine.(JobProbe)
	if !ok {
		return false, errNoJobProbe
	}
	ctx, cancel := context.WithTimeout(ctx, jobProbeTimeout)
	defer cancel()
	return probe.RunnerHasJob(ctx, containerID)
}

// mayStop looks into the container right before a stop that must not end a
// job. A job seen is recorded. A runner in an unknown state, or idle by its
// container alone, may only be stopped if the container shows it to have none;
// the latter is unknown again if the container does not say. One known to be
// idle may be stopped then too.
func (c *PoolController) mayStop(ctx context.Context, r RunnerStatus) (bool, error) {
	busy, err := c.hasJob(ctx, r.ID)
	switch {
	case err != nil:
		if r.IdleByContainer {
			c.reconciler.update(r.ID, func(s *RunnerStatus) {
				if s.IdleByContainer {
					s.IdleByContainer, s.StateUnknown = false, true
				}
			})
		}
		return !r.unconfirmed(), err
	case busy:
		c.reconciler.MarkRunnerBusy(r.ID, true)
		return false, nil
	}
	return true, nil
}

// lookAgain is the look before a discretionary stop of a runner that its
// container alone showed to be idle, or nil if the stop needs none: the runner
// is confirmed idle, or its registration is deleted.
func (c *PoolController) lookAgain(r RunnerStatus, deregErr error) func(context.Context) bool {
	if !r.IdleByContainer || deregErr == nil {
		return nil
	}
	return func(ctx context.Context) bool {
		ok, _ := c.mayStop(ctx, r)
		return ok
	}
}

type drainResult int

const (
	drainStopped      drainResult = iota
	drainStopFailed               // the stop was cut off
	drainHasJob                   // graceful: left to finish its job
	drainStateUnknown             // graceful: kept until something shows it idle
)

// keptInDrain classifies a runner a graceful drain did not stop, and logs once
// that it is kept because nothing shows what it is doing.
func (c *PoolController) keptInDrain(poolID int64, r RunnerStatus, err error) drainResult {
	if err == nil {
		c.logger.Info("leaving a runner of a deleted pool to finish its job", "pool_id", poolID, "name", r.Name, "id", r.ID)
		return drainHasJob
	}
	if !r.UnknownWarned && !errors.Is(err, context.Canceled) {
		c.reconciler.update(r.ID, func(s *RunnerStatus) { s.UnknownWarned = true })
		c.logger.Warn("keeping a runner of a deleted pool: nothing shows whether it has a job; check it and remove its container if it has none",
			"pool", r.PoolName, "pool_id", poolID, "name", r.Name, "id", r.ID, "err", err)
	}
	return drainStateUnknown
}

// drainRunner deregisters and removes a runner of a deleted pool. A graceful
// drain looks into the container first and keeps a runner with a job. The stop
// has a time limit, so an engine that hangs on one runner does not hold the
// drain up for good. A runner that could not be stopped stays tracked. A hard
// delete tries it again (retryDrain). A graceful one must not kill a job, and
// nothing syncs the busy state of a deleted pool's runners: if the stop hung,
// the runner counts as busy from then on.
func (c *PoolController) drainRunner(ctx context.Context, poolID int64, r RunnerStatus, graceful bool) drainResult {
	// A retry of a deregistered runner's stop may be under way: a second stop
	// beside it would only record the removal twice. Should it fail, the
	// reconciles try again, and after a hard delete the drain's retries do.
	if current, ok := c.reconciler.lookup(poolID, r.ID); ok && current.RegistrationDeleted && c.isStopping(r.ID) {
		if !graceful {
			c.drainMu.Lock()
			defer c.drainMu.Unlock()
			c.unstopped[r.ID] = true
		}
		return drainStopFailed
	}

	var stillIdle func(context.Context) bool
	var keptErr error
	if graceful {
		if ok, err := c.mayStop(ctx, r); !ok {
			return c.keptInDrain(poolID, r, err)
		}
		// A job may arrive while the logs are captured.
		stillIdle = func(ctx context.Context) bool {
			var ok bool
			ok, keptErr = c.mayStop(ctx, r)
			return ok
		}
	}
	deregErr := c.deregisterRunner(ctx, r)
	stopCtx, cancelStop := context.WithTimeout(ctx, c.removalTimeout)
	defer cancelStop()
	_, err := c.terminateAndRecord(stopCtx, removalOpts{
		poolID: poolID, r: r, reason: RemovalReasonPoolDrain, deregErr: deregErr, untrack: true,
		stillIdle: stillIdle,
	})
	if errors.Is(err, errKeptForJob) {
		return c.keptInDrain(poolID, r, keptErr)
	}
	if !errors.Is(err, errStopCutOff) {
		return drainStopped
	}

	switch {
	case !graceful:
		c.drainMu.Lock()
		defer c.drainMu.Unlock()
		c.unstopped[r.ID] = true
	case ctx.Err() == nil: // the stop hung, the caller did not give up
		// Without its registration it takes no job: counted as busy it would
		// only be kept from retryDeregisteredStops.
		if current, ok := c.reconciler.lookup(poolID, r.ID); ok && current.RegistrationDeleted {
			break
		}
		// The backstop runs from now: an adopted runner is anchored at its
		// spawn, and would be past it at once.
		c.reconciler.update(r.ID, func(s *RunnerStatus) {
			s.IsBusy = true
			s.StateUnknown, s.IdleByContainer = false, false
			s.BusySince = time.Now().UTC()
		})
		c.logger.Warn("runner stop hung in a graceful drain, counting the runner as busy",
			"pool_id", poolID, "name", r.Name, "id", r.ID)
	}
	return drainStopFailed
}

// couldNotStop reports whether a hard delete's drain failed to stop the runner.
func (c *PoolController) couldNotStop(containerID string) bool {
	c.drainMu.Lock()
	defer c.drainMu.Unlock()
	return c.unstopped[containerID]
}

// forgetUnstopped drops the notes about runners that are no longer tracked.
func (c *PoolController) forgetUnstopped() {
	c.drainMu.Lock()
	defer c.drainMu.Unlock()
	if len(c.unstopped) == 0 {
		return
	}
	c.reconciler.mu.RLock()
	defer c.reconciler.mu.RUnlock()
	tracked := make(map[string]bool)
	for _, poolMap := range c.reconciler.tracked {
		for id := range poolMap {
			tracked[id] = true
		}
	}
	maps.DeleteFunc(c.unstopped, func(id string, _ bool) bool { return !tracked[id] })
}

// RecycleIdleRunners deregisters and terminates all non-busy tracked runners
// of poolName so the next reconcile respawns them with the pool's current
// configuration (docs/22 §6.2). Busy runners are never touched; failed
// terminations stay tracked for the next audit cycle to reap. Unlike drainPool
// it keeps pool diagnostics and queued provisioning requests — the pool
// continues to exist.
func (c *PoolController) RecycleIdleRunners(ctx context.Context, poolID int64) error {
	if c.reconciler == nil || c.engine == nil {
		return nil
	}

	c.provisionMu.Lock()
	defer c.provisionMu.Unlock()

	var idle []RunnerStatus
	for _, r := range c.reconciler.TrackedPoolRunners(poolID) {
		// A deregistered one is retryDeregisteredStops'.
		if !r.IsBusy && r.State == "running" && !r.RegistrationDeleted {
			idle = append(idle, r)
		}
	}
	if len(idle) == 0 {
		return nil
	}
	sortByDeregisterFailure(idle)
	ctx = c.withDeregisterBudget(ctx)
	poolName := idle[0].PoolName
	// Progress for the UI (WatchPools streams the intent); the follow-up
	// reconcile replaces it once respawns are under way.
	noun := "idle runner(s)"
	if slices.ContainsFunc(idle, func(r RunnerStatus) bool { return r.StateUnknown }) {
		noun = "runner(s)" // not all of them are known to be idle
	}
	c.setPoolProvisioning(poolName, poolID,
		fmt.Sprintf("Recycling %d %s to apply the new configuration", len(idle), noun))

	recycled := 0
	for _, r := range idle {
		if c.recycleIdleRunner(ctx, poolID, r) {
			recycled++
		}
	}
	// Summary log for auditability (RUN-164): the per-runner deregistration
	// is silent on success, and a recycle without a summary is
	// indistinguishable from an unknown removal path in production logs.
	if recycled > 0 {
		c.logger.Info("recycled idle runners after spawn-identity change", "pool", poolName, "pool_id", poolID, "recycled", recycled)
	}
	// A pass cut short by its deadline or by shutdown reports why; the
	// runners it did not reach stay tracked for the next cycle.
	return ctx.Err()
}

// recycleIdleRunner deregisters and terminates one idle runner for a recycle,
// and reports whether it was. A runner whose deregistration failed is marked
// pending, so later reconciles retry it: nothing else would replace an idle
// runner with a stale configuration. After recycleDeferLimit it is terminated
// even so.
func (c *PoolController) recycleIdleRunner(ctx context.Context, poolID int64, r RunnerStatus) bool {
	now := c.now()
	// The limit does not remove a runner of unknown state, so it must not get
	// past the hold either: asked on every cycle, it would hold back its target.
	overdue := !r.StateUnknown && !r.RecyclePendingSince.IsZero() && now.Sub(r.RecyclePendingSince) >= recycleDeferLimit
	// RUN-182: stale local idle state must not kill a runner the provider
	// still considers mid-job — preserve it and converge the classification.
	verdict, deregErr := c.deregisterIdleRunner(ctx, r, overdue)
	switch verdict {
	case idleDeregBusy:
		c.logger.Warn("recycle: provider vetoed idle recycle, runner is mid-job",
			"pool", r.PoolName, "pool_id", poolID, "runner", r.ID, "name", r.Name)
		c.reconciler.MarkRunnerBusy(r.ID, true)
		return false
	case idleDeregDeferred:
		c.reconciler.update(r.ID, func(s *RunnerStatus) {
			if s.RecyclePendingSince.IsZero() {
				s.RecyclePendingSince = now
			}
		})
		return false
	}
	if r.StateUnknown {
		// Without its registration it takes no job any more, so it is idle even
		// if the stop below fails.
		c.reconciler.MarkRunnerBusy(r.ID, false)
	}
	if overdue && deregErr != nil && !errors.Is(deregErr, provider.ErrDeregistrationImpossible) {
		c.logger.Warn("recycle deferral limit reached, terminating the runner without deregistering it",
			"pool", r.PoolName, "pool_id", poolID, "runner", r.ID, "name", r.Name,
			"limit", recycleDeferLimit, "err", deregErr)
	}
	_, err := c.terminateAndRecord(ctx, removalOpts{
		poolID: poolID, r: r, reason: RemovalReasonRecycle, deregErr: deregErr, untrack: true,
		stillIdle: c.lookAgain(r, deregErr),
	})
	if errors.Is(err, errKeptForJob) {
		c.reconciler.update(r.ID, func(s *RunnerStatus) {
			if s.RecyclePendingSince.IsZero() {
				s.RecyclePendingSince = now
			}
		})
		return false
	}
	if err != nil {
		c.logger.Warn("recycle: failed terminating idle runner", "pool", r.PoolName, "pool_id", poolID, "runner", r.ID, "err", err)
		return false
	}
	return true
}

// retryDeregisteredStops starts a stop for the runners that are still there
// although their registration was deleted, as after a failed stop (docs/19
// §2.7): they take no job any more. Nothing is asked of the provider, so it
// needs neither the pool nor its credential. The stops run in the background, so
// an engine that hangs on one holds up neither the provisioning lock nor the
// others, and markStopping allows one at a time for each runner. A busy runner
// is left alone, and so is one that a pool drain is working on.
func (c *PoolController) retryDeregisteredStops() {
	if c.engine == nil || c.reconciler == nil {
		return
	}
	c.bgMu.Lock()
	defer c.bgMu.Unlock()
	if c.bgClosed {
		return
	}

	var candidates []RunnerStatus
	c.reconciler.mu.RLock()
	for poolID, poolMap := range c.reconciler.tracked {
		for _, r := range poolMap {
			if r.stopDue() {
				r.PoolID = poolID
				candidates = append(candidates, r)
			}
		}
	}
	c.reconciler.mu.RUnlock()

	due := slices.DeleteFunc(candidates, func(r RunnerStatus) bool {
		return c.drainScheduled(r.PoolID) || !c.claimStop(r.PoolID, r.ID)
	})
	if len(due) == 0 {
		return
	}
	c.bgWG.Add(1)
	go func() {
		defer c.bgWG.Done()
		var wg sync.WaitGroup
		stopRunners(&wg, newIdleStopSlots(), due, func(r RunnerStatus) {
			defer c.unmarkStopping(r.ID)
			c.retryDeregisteredStop(c.bgCtx, r)
		})
		wg.Wait()
	}()
}

// retryDeregisteredStop is one try at stopping a deregistered runner. One that
// fails stays tracked for the next cycle.
func (c *PoolController) retryDeregisteredStop(ctx context.Context, r RunnerStatus) {
	stopCtx, cancel := context.WithTimeout(ctx, c.removalTimeout)
	defer cancel()
	_, err := c.terminateAndRecord(stopCtx, removalOpts{
		poolID: r.PoolID, r: r, reason: RemovalReasonRecycle,
		// The failed tries before have had their record.
		recorded: r.RemovalRecorded,
		// It may have been found busy while it waited for its turn.
		stillIdle: func(context.Context) bool {
			current, ok := c.reconciler.lookup(r.PoolID, r.ID)
			return ok && current.stopDue() && !c.drainScheduled(r.PoolID)
		},
	})
	switch {
	case errors.Is(err, errKeptForJob):
	case err != nil:
		c.logger.Warn("failed to stop a deregistered runner, trying again",
			"pool", r.PoolName, "pool_id", r.PoolID, "runner", r.ID, "name", r.Name, "err", err)
	default:
		c.reconciler.UntrackRunner(r.PoolID, r.ID)
		c.logger.Info("stopped a deregistered runner", "pool", r.PoolName, "pool_id", r.PoolID, "runner", r.ID, "name", r.Name)
	}
}

func (c *PoolController) markOutdatedPools(ctx context.Context, pools []db.RunnerPool) {
	for _, p := range pools {
		c.markOutdatedRunners(ctx, p)
	}
}

// markOutdatedRunners notes which of the pool's runners were started with
// another definition than it has now. An import changes the database without
// telling the supervisor, which may not even have been running.
func (c *PoolController) markOutdatedRunners(ctx context.Context, p db.RunnerPool) {
	if c.reconciler == nil {
		return
	}
	targets, err := c.listPoolTargets(ctx, p)
	if err != nil {
		c.logger.Warn("could not check runners for an older pool definition", "pool", p.Name, "pool_id", p.ID, "err", err)
		return
	}
	definition := p.Definition(targets)
	marked := 0
	for _, r := range c.reconciler.TrackedPoolRunners(p.ID) {
		outdated := db.DefinitionOutdated(r.Definition, definition)
		if outdated == r.Outdated {
			continue
		}
		c.reconciler.update(r.ID, func(s *RunnerStatus) {
			s.Outdated = outdated
			if !outdated {
				s.KeptReason = ""
			}
		})
		if outdated {
			marked++
		}
	}
	if marked > 0 {
		c.logger.Info("runners were started with an older pool definition", "pool", p.Name, "pool_id", p.ID, "runners", marked)
	}
}

// replaceOutdatedRunners removes the outdated runners that the provider shows
// to be idle by deleting their registration, which it refuses for a busy one.
// Whatever else happens, the runner is kept until its job ends it: what the
// supervisor knows about its state may be older than the change that made it
// outdated. So there is no deferral limit here. The caller holds provisionMu.
func (c *PoolController) replaceOutdatedRunners(ctx context.Context, gitProv provider.GitProvider, p db.RunnerPool) {
	dereg, canShowIdle := gitProv.(provider.IdleRunnerDeregistrar)
	now := c.now()
	var due []RunnerStatus
	for _, r := range c.reconciler.TrackedPoolRunners(p.ID) {
		// A pending recycle is a UI edit's to finish, and a runner without a
		// registration is retryDeregisteredStops'.
		if r.State != "running" || !r.Outdated || !r.RecyclePendingSince.IsZero() || r.RegistrationDeleted {
			continue
		}
		switch {
		case r.IsBusy:
			c.noteKept(p, r, keptBusy)
		case !canShowIdle:
			c.noteKept(p, r, "its provider cannot show that a runner is idle")
		case r.Name == "" || r.TargetURL == "":
			c.noteKept(p, r, "its name or target is unknown")
		case now.Sub(r.ReplaceTriedAt) >= deregisterRetryInterval:
			due = append(due, r)
		}
	}
	slices.SortStableFunc(due, func(a, b RunnerStatus) int { return a.ReplaceTriedAt.Compare(b.ReplaceTriedAt) })

	remaining, ok := ctx.Value(deregisterBudgetKey{}).(*time.Duration)
	if !ok {
		budget := c.deregisterBudget
		remaining = &budget
	}
	replaced := 0
	for _, r := range due {
		if *remaining <= 0 || ctx.Err() != nil {
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, *remaining)
		start := c.now()
		scope, _ := registration(r, r.TargetURL, p.Scope) // only a deletion counts
		err := dereg.DeregisterIdleRunner(callCtx, scope, r.TargetURL, r.Name)
		*remaining -= c.now().Sub(start)
		cancel()

		log := c.logger.With("pool", p.Name, "pool_id", p.ID, "runner", r.ID, "name", r.Name, "target", r.TargetURL)
		switch {
		case errors.Is(err, provider.ErrRunnerBusy):
			c.noteKept(p, r, keptBusy)
			c.reconciler.MarkRunnerBusy(r.ID, true)
			c.recordJobTransition(ctx, p, r.Name, true)
		case err != nil:
			c.noteKept(p, r, keptReason(err))
			log.Debug("provider did not show the outdated runner to be idle, keeping it", "err", err)
			c.reconciler.update(r.ID, func(s *RunnerStatus) { s.ReplaceTriedAt = c.now() })
		default:
			// Without its registration it takes no job any more.
			c.noteRegistrationDeleted(r.ID)
			c.reconciler.MarkRunnerBusy(r.ID, false)
			if _, err := c.terminateAndRecord(ctx, removalOpts{
				poolID: p.ID, r: r, reason: RemovalReasonRecycle, untrack: true,
			}); err != nil {
				// The next audit adopts it again, and a reconcile stops it.
				log.Warn("failed terminating a deregistered outdated runner", "err", err)
				continue
			}
			replaced++
		}
	}
	if replaced > 0 {
		c.logger.Info("replaced idle runners started with an older pool definition", "pool", p.Name, "pool_id", p.ID, "runners", replaced)
	}
}

const keptBusy = "it is running a job"

// keptReason says why the provider did not show a runner to be idle. It holds
// nothing the provider sent, which could be anything.
func keptReason(err error) string {
	switch {
	case errors.Is(err, provider.ErrRunnerNotRegistered):
		return "the provider lists no runner of this name"
	case errors.Is(err, provider.ErrDeregistrationImpossible):
		return "the provider cannot delete its registration with this pool's credential"
	case errors.Is(err, context.DeadlineExceeded):
		return "the provider did not answer in time"
	default:
		return "asking the provider failed"
	}
}

// noteKept logs why an outdated runner is still there, when it is first kept
// and again only when the reason changes.
func (c *PoolController) noteKept(p db.RunnerPool, r RunnerStatus, reason string) {
	changed := false
	c.reconciler.update(r.ID, func(s *RunnerStatus) {
		changed = s.KeptReason != reason
		s.KeptReason = reason
	})
	if changed {
		c.logger.Info("keeping a runner started with an older pool definition",
			"pool", p.Name, "pool_id", p.ID, "runner", r.ID, "name", r.Name, "reason", reason)
	}
}

// noteKeptWithoutProvider covers the pool's outdated runners when its provider
// cannot be used, so that none of them is asked about.
func (c *PoolController) noteKeptWithoutProvider(p db.RunnerPool) {
	if c.reconciler == nil {
		return
	}
	for _, r := range c.reconciler.TrackedPoolRunners(p.ID) {
		if r.State != "running" || !r.Outdated || !r.RecyclePendingSince.IsZero() {
			continue
		}
		reason := "its pool's auth profile cannot be used (see the pool's status)"
		if r.IsBusy {
			reason = keptBusy
		}
		c.noteKept(p, r, reason)
	}
}

// retryPendingRecycles retries the pool's deferred recycles. Only marked
// runners are touched, never ones spawned since. The caller holds provisionMu.
func (c *PoolController) retryPendingRecycles(ctx context.Context, p db.RunnerPool) {
	var pending []RunnerStatus
	for _, r := range c.reconciler.TrackedPoolRunners(p.ID) {
		if r.State == "running" && !r.IsBusy && !r.RecyclePendingSince.IsZero() && !r.RegistrationDeleted {
			pending = append(pending, r)
		}
	}
	sortByDeregisterFailure(pending)
	recycled := 0
	for _, r := range pending {
		if c.recycleIdleRunner(ctx, p.ID, r) {
			recycled++
		}
	}
	if recycled > 0 {
		c.logger.Info("recycled previously deferred idle runners", "pool", p.Name, "pool_id", p.ID, "recycled", recycled)
	}
}

// ScheduleIdleRecycle queues a background recycle of the pool's idle runners
// followed by a reconcile that respawns them under the pool's current
// configuration (docs/22 §6.2). It returns immediately: UpdatePool must not
// block on deregistrations and container removals (docs/22 §5.5). Passes are
// serialized per pool; an edit landing while a pass is in flight coalesces into
// exactly one rerun. Progress is published through the pool diagnostics
// (current intent), which WatchPools streams to the UI.
func (c *PoolController) ScheduleIdleRecycle(poolID int64) {
	c.bgMu.Lock()
	defer c.bgMu.Unlock()
	if c.bgCtx.Err() != nil {
		c.logger.Warn("idle recycle not scheduled: controller is shutting down", "pool_id", poolID)
		return
	}
	if _, inFlight := c.recycleRuns[poolID]; inFlight {
		c.recycleRuns[poolID] = true
		return
	}
	c.recycleRuns[poolID] = false
	c.bgWG.Add(1)
	go c.runIdleRecycle(poolID)
}

// runIdleRecycle is the per-pool recycle worker: it runs passes until no
// newer edit requested a rerun, or the controller shuts down.
func (c *PoolController) runIdleRecycle(poolID int64) {
	defer c.bgWG.Done()
	for {
		c.idleRecyclePass(poolID)

		c.bgMu.Lock()
		if !c.recycleRuns[poolID] || c.bgCtx.Err() != nil {
			delete(c.recycleRuns, poolID)
			c.bgMu.Unlock()
			return
		}
		c.recycleRuns[poolID] = false
		c.bgMu.Unlock()
	}
}

// idleRecyclePass runs one bounded recycle + reconcile. Failures are logged
// and never surface to the RPC that scheduled the pass: the next reconcile
// tick and audit cycle converge leftovers.
func (c *PoolController) idleRecyclePass(poolID int64) {
	ctx, cancel := context.WithTimeout(c.bgCtx, c.idleRecycleTimeout)
	defer cancel()

	if err := c.RecycleIdleRunners(ctx, poolID); err != nil {
		c.logger.Warn("background idle recycle failed", "pool_id", poolID, "err", err)
	}
	if ctx.Err() != nil {
		c.logger.Warn("background idle recycle aborted", "pool_id", poolID, "err", ctx.Err())
		return
	}
	if err := c.reconcileInBackground(ctx); err != nil {
		c.logger.Warn("reconcile after idle recycle failed", "pool_id", poolID, "err", err)
	}
}

// cancelBackground refuses new background work and cancels the scheduled
// reconciles and idle recycles. Pool drains go on until awaitBackground.
func (c *PoolController) cancelBackground() {
	c.bgMu.Lock()
	defer c.bgMu.Unlock()
	c.bgClosed = true
	c.bgCancel()
}

// awaitBackground gives the pool drains drainWait to finish, cancels those
// still running and waits for every worker to exit, bounded by ctx, so shutdown
// never races them.
func (c *PoolController) awaitBackground(ctx context.Context, drainWait time.Duration) {
	done := make(chan struct{})
	go func() {
		c.bgWG.Wait()
		close(done)
	}()
	if drainWait > 0 {
		limit := time.NewTimer(drainWait)
		defer limit.Stop()
		select {
		case <-done:
		case <-limit.C:
			c.logger.Warn("cancelling pool drains still running", "waited", drainWait)
		case <-ctx.Done():
		}
	}
	c.drainCancel()
	select {
	case <-done:
	case <-ctx.Done():
		c.logger.Warn("shutdown proceeding with background work still in flight", "err", ctx.Err())
	}
}

var _ server.IdleRecycler = (*PoolController)(nil)

// PoolRunners returns all active/idle runners currently tracked for a pool as server.RunnerInstanceInfo.
func (c *PoolController) PoolRunners(poolID int64) []server.RunnerInstanceInfo {
	if c.reconciler == nil {
		return nil
	}
	statuses := c.reconciler.TrackedPoolRunners(poolID)
	res := make([]server.RunnerInstanceInfo, 0, len(statuses))
	for _, s := range statuses {
		res = append(res, server.RunnerInstanceInfo{
			ID:        s.ID,
			Name:      s.Name,
			PoolName:  s.PoolName,
			State:     s.State,
			IPAddress: s.IPAddress,
			SpawnedAt: s.SpawnedAt,
			IsBusy:    s.IsBusy,

			StateUnknown: s.StateUnknown,
		})
	}
	return res
}

// TerminateRunner manually terminates a runner container and reconciles pool tracking state.
// Once asked for, the stop is carried through even if the caller goes away: the
// UI closes its confirm dialog at once, and leaving the page cancels the request.
func (c *PoolController) TerminateRunner(ctx context.Context, poolID int64, containerID string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.removalTimeout)
	defer cancel()
	_, err := c.terminateAndRecord(ctx, removalOpts{
		poolID:  poolID,
		r:       RunnerStatus{ID: containerID},
		reason:  RemovalReasonManual,
		untrack: true,
	})
	return err
}
