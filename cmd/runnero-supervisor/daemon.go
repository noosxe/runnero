package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/noosxe/runnero/internal/config"
	"github.com/noosxe/runnero/internal/cron"
	"github.com/noosxe/runnero/internal/db"
	"github.com/noosxe/runnero/internal/keys"
	"github.com/noosxe/runnero/internal/logging"
	"github.com/noosxe/runnero/internal/orchestrator"
	"github.com/noosxe/runnero/internal/orchestrator/docker"
	"github.com/noosxe/runnero/internal/provider"
	_ "github.com/noosxe/runnero/internal/provider/forgejo"
	_ "github.com/noosxe/runnero/internal/provider/gitea"
	_ "github.com/noosxe/runnero/internal/provider/github"
	"github.com/noosxe/runnero/internal/registry"
	"github.com/noosxe/runnero/internal/renovate"
	"github.com/noosxe/runnero/internal/server"
	"github.com/noosxe/runnero/internal/tailscale"
	"github.com/noosxe/runnero/internal/webhook"
)

// daemonShutdownTimeout bounds the default (detach) shutdown on
// SIGTERM/SIGINT: the HTTP drain, Tailscale, and the pool controller's stop
// all share it. Runner containers are left running (docs/03 §7), so nothing
// here waits on a job. The opt-in drain mode adds the pool controller's
// drain timeout on top.
const daemonShutdownTimeout = 10 * time.Second

// httpShutdownTimeout is the share of daemonShutdownTimeout that stopping the
// listeners may use, in both shutdown modes. Open streams are ended at once,
// so only requests still being answered wait. What it leaves is the pool
// controller's, so a drain always has its whole timeout (docs/03 §7).
const httpShutdownTimeout = daemonShutdownTimeout / 2

// startTailscale boots the embedded Tailscale node (RUN-155); the
// package-level seam lets wiring tests substitute a fake node.
var startTailscale = tailscale.Start

func newDaemonCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "daemon",
		Short: "Run the supervisor daemon (default when no subcommand is given)",
		RunE:  runDaemon,
	}
}

// runDaemon boots the supervisor daemon and blocks until SIGINT/SIGTERM.
// Both signals run the configured shutdown mode (docs/03 §7): the default
// detach leaves runner containers running for the next boot to adopt.
func runDaemon(cmd *cobra.Command, _ []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runDaemonContext(ctx)
}

// runDaemonContext is the daemon body, parameterized by its shutdown
// context so tests drive boot and shutdown deterministically; runDaemon
// derives it from process signals.
func runDaemonContext(ctx context.Context) error {
	logger.Info("supervisor daemon starting",
		"version", version,
		"data_dir", cfg.DataDir,
		"db_path", cfg.DBPath,
		"port", cfg.Port,
	)

	// RUN-160: long-lived components below run on a daemon-owned derivative of
	// the caller's context. On the graceful path the caller's cancellation
	// propagates here exactly as before; on any early-error return the gated
	// teardown pass at the end of the boot sequence cancels it and waits for
	// the loops, so no controller/scheduler goroutine outlives the returned
	// error (before RUN-160 a failed boot leaked the /events stream and the
	// audit/reconcile loops behind it).
	daemonCtx, cancelDaemon := context.WithCancel(ctx)
	defer cancelDaemon()

	bootLoops := &sync.WaitGroup{}
	serving := false
	defer func() {
		if serving {
			return // the graceful shutdown block drained everything explicitly
		}
		cancelDaemon()
		bootLoops.Wait()
	}()

	derivedKeys, err := keys.Derive(cfg.DBEncryptionKey)
	if err != nil {
		return fmt.Errorf("daemon: deriving runtime keys: %w", err)
	}

	database, err := db.Open(db.Options{
		Path:          cfg.DBPath,
		EncryptionKey: derivedKeys.DBEncryptionKey,
	})
	if err != nil {
		return fmt.Errorf("daemon: database: %w", err)
	}
	defer func() {
		if err := database.Close(); err != nil {
			logger.Error("closing database", "err", err)
		}
	}()

	if err := checkAndImportSeed(ctx, database); err != nil {
		logger.Error("failed to import seed configuration on first boot", "err", err)
		return fmt.Errorf("daemon: seed import: %w", err)
	}

	backupMgr := db.NewBackupManager(database, cfg.DataDir, cfg.BackupIntervalHours, cfg.BackupRetentionCount)
	go backupMgr.Start(daemonCtx)

	// RUN-186: durable log persistence (docs/28). The supervisor may be
	// recreated at any time, so everything here derives from durable state:
	// a fresh boot id per lifetime, an append-only ndjson boot file for the
	// structured log stream, and boot+hourly retention sweeps over
	// <data-dir>/logs. bootID is generated unconditionally so removal
	// records always carry it, even with persistence disabled.
	bootID, err := newBootID()
	if err != nil {
		return fmt.Errorf("daemon: generating boot id: %w", err)
	}

	var removalLog *orchestrator.RemovalLogger
	var bootLogSink *logging.BootFileSink
	if cfg.LogPersistenceEnabled {
		sink, err := logging.OpenBootFileSink(cfg.DataDir, bootID, time.Now().UTC(), version, cfg.LogSupervisorRotationBytes)
		if err != nil {
			logger.Warn("supervisor boot log persistence disabled", "err", err)
		} else {
			bootLogSink = sink
			defer func() {
				if err := sink.Close(); err != nil {
					logger.Warn("closing boot log file", "err", err)
				}
			}()
			// Re-Setup (safe: last call wins) so the structured stream keeps
			// going to stdout and is mirrored into the boot file unchanged.
			if err := logging.Setup(logging.Options{
				Level:  cfg.LogLevel,
				Writer: io.MultiWriter(os.Stdout, sink),
			}); err != nil {
				logger.Warn("mirroring logs into boot file failed", "err", err)
			}
			go sweepDurableLogs(daemonCtx, cfg, logger)
		}
		removalLog = orchestrator.NewRemovalLogger(cfg.DataDir, bootID)
	}

	retentionScheduler := db.NewRetentionScheduler(database, nil)
	go retentionScheduler.Start(daemonCtx)
	// Auth maintenance (docs/32 section 5.2): hourly purge of sessions past
	// either expiry clock and audit rows beyond the retention horizon.
	go sweepAuthMaintenance(daemonCtx, database, cfg.AuditRetention, logger)
	var dockerOpts []docker.Option
	// Instance identity (RUN-240, docs/33 §3.4): a persistent UUID stamped as
	// com.runnero.owner on every spawned container, so operators can tell
	// which supervisor spawned what. Metadata only, never authorization.
	instanceID, err := database.EnsureInstanceID(ctx)
	if err != nil {
		return fmt.Errorf("daemon: instance id: %w", err)
	}
	if cfg.DockerHost != "" {
		dockerOpts = append(dockerOpts, docker.WithHost(cfg.DockerHost))
	}
	dockerOpts = append(dockerOpts, docker.WithOwnerInstance(instanceID), docker.WithLogger(logger))
	dockerClient, err := docker.NewClient(ctx, dockerOpts...)
	if err != nil {
		return fmt.Errorf("daemon: docker client: %w", err)
	}

	providerResolver := &orchestrator.RegistryAdapter{
		Database: database,
		Registry: provider.DefaultRegistry,
	}

	renovateExecutor, err := renovate.NewExecutor(renovate.ExecutorOptions{
		DB:        database,
		Providers: providerResolver,
		Spawner:   dockerClient,
		DataDir:   cfg.DataDir,
	})
	if err != nil {
		return fmt.Errorf("daemon: renovate executor: %w", err)
	}

	cronScheduler := cron.NewScheduler(cron.Options{})
	if err := cronScheduler.SyncFromDB(daemonCtx, database, renovateExecutor.TaskFactory(), renovateExecutor.LastRunResolver()); err != nil {
		logger.Error("failed to initialize cron schedules from database", "err", err)
	}
	if err := cronScheduler.Start(daemonCtx); err != nil {
		return fmt.Errorf("daemon: cron scheduler: %w", err)
	}
	defer cronScheduler.Stop()

	reconciler := orchestrator.NewReconciler(dockerClient)
	eventListener := orchestrator.NewEventListener(dockerClient, nil)
	poolCtrl := orchestrator.NewPoolController(orchestrator.ControllerOptions{
		DB:                database,
		JobRecorder:       database,
		ContainerEngine:   dockerClient,
		ProviderResolver:  providerResolver,
		Reconciler:        reconciler,
		EventListener:     eventListener,
		DataDir:           cfg.DataDir,
		RemovalLog:        removalLog,
		CaptureTimeout:    time.Duration(cfg.LogRunnerCaptureTimeout) * time.Second,
		EnrichConclusions: cfg.EnrichJobConclusions,
		EngineOwnership:   cfg.EngineOwnership,
		TaskExitHandler:   renovateExecutor,
	})

	if err := poolCtrl.Boot(ctx); err != nil {
		logger.Warn("initial pool controller boot failed", "err", err)
	}

	bootLoops.Add(1)
	go func() {
		defer bootLoops.Done()
		for {
			if err := poolCtrl.Start(daemonCtx); err != nil {
				if errors.Is(err, context.Canceled) || daemonCtx.Err() != nil {
					return
				}
				logger.Warn("pool controller error, retrying in 5s", "err", err)
				select {
				case <-daemonCtx.Done():
					return
				case <-time.After(5 * time.Second):
				}
			} else {
				return
			}
		}
	}()

	health := server.NewHealth()
	registerHealthChecks(health, database, dockerClient, poolCtrl)

	regClient := registry.NewClient()
	// Session clocks come from the validated config (absolute >= idle is
	// enforced by config.Validate, docs/32 section 6).
	idleTimeout, absoluteTimeout := cfg.SessionClocks()

	serverOpts := server.Options{
		Port:                cfg.Port,
		Version:             version,
		Health:              health,
		AuthDB:              database,
		PoolDB:              database,
		PoolStats:           poolCtrl,
		RunnerMgr:           poolCtrl,
		AuthProfileDB:       database,
		OnboardingDB:        database,
		AnalyticsDB:         database,
		ImageUpdateDB:       database,
		ImagePuller:         dockerClient,
		LocalImageInspector: dockerClient,
		RegistryChecker:     regClient,
		SystemStats:         poolCtrl,
		LogStreamer:         dockerClient,
		RunnerLogResolver:   server.NewDBRunnerLogResolver(database, cfg.DataDir),
		RenovateExecutor:    renovateExecutor,
		CronScheduler:       cronScheduler,
		DataDir:             cfg.DataDir,
		DBEncryptionKey:     derivedKeys.DBEncryptionKey,
		Session: server.SessionConfig{
			IdleTimeout:     idleTimeout,
			AbsoluteTimeout: absoluteTimeout,
			SecureMode:      cfg.SecureCookies,
			BcryptCost:      cfg.BcryptCost,
			TrustedProxy:    cfg.TrustedProxy,
		},
		// Passkey (WebAuthn) login (RUN-247, docs/34 section 3.5): the
		// validated config resolves origins (default https://<rp-id>); a
		// nil/empty config keeps the feature completely off. The static
		// RP display name shows up in the browser's authenticator prompt.
		WebAuthn: passkeyServerConfig(cfg),
		BootLog:  bootLogSink,
	}

	// Webhook receiver (M11, RUN-68 / RUN-153): mount POST /hooks/{provider} only
	// when at least one provider HMAC secret is configured. Deployments without
	// secrets keep the route unmounted (POST answers 405) and demand detection stays
	// polling-only; verified events flow to the pool controller for webhook-driven
	// scaling (docs/03 §4). Rotation = restart (secrets come from the environment).
	webhookSecrets := configuredWebhookSecrets()
	var webhookReceiver *webhook.Receiver
	if len(webhookSecrets) > 0 {
		providers := slices.Sorted(maps.Keys(webhookSecrets))
		logger.Info("webhook receiver enabled", "providers", strings.Join(providers, ", "))
		webhookReceiver = webhook.NewReceiver(
			webhook.StaticSecretResolver(webhookSecrets),
			webhook.WithEventHandler(poolCtrl),
			webhook.WithLogger(logger),
			// Dispatch outlives the delivery's connection but not the
			// daemon: shutdown cancels in-flight provisioning (docs/26 §5).
			webhook.WithDispatchContext(daemonCtx),
		)
		serverOpts.WebhookReceiver = webhookReceiver
	}

	srv := server.New(serverOpts)

	// Embedded Tailscale (RUN-155, docs/26): completely off unless
	// SUPERVISOR_TAILSCALE_AUTHKEY is set; on-mode boot is fail-fast (bounded
	// retry, then abort) because a deployment that asked for Tailscale wants
	// breakage visible, not a silent fallback. Constructed here — after srv —
	// so the funnel mux can reuse the webhook receiver mounted above.
	var tsStack *tailscale.Stack
	if cfg.TailscaleEnabled() {
		if cfg.TailscaleFunnelOn() && len(webhookSecrets) == 0 {
			logger.Warn("tailscale funnel enabled but no webhook secrets configured; the public listener will only answer 405/404",
				"docs", "docs/26 §3")
		}
		var funnelReceiver tailscale.WebhookHandler
		if webhookReceiver != nil {
			funnelReceiver = webhookReceiver
		}
		var err error
		tsStack, err = startTailscale(ctx, tailscale.Config{
			AuthKey:     cfg.TailscaleAuthKey,
			Hostname:    cfg.TailscaleHostname,
			StateDir:    cfg.TailscaleStateDir,
			Funnel:      cfg.TailscaleFunnelOn(),
			UI:          cfg.TailscaleUIOn(),
			TailnetAddr: cfg.TailscaleUIAddr(),
		}, tailscale.Handlers{
			Funnel:  tailscale.FunnelHandler(funnelReceiver),
			Tailnet: srv.TailnetHandler(),
		}, tailscale.Options{})
		if err != nil {
			return fmt.Errorf("daemon: tailscale: %w", err)
		}
	}
	// Start blocks, so serve from a goroutine and surface fatal errors
	// (port already bound, permission denied) through the select below.
	serveErr := make(chan error, 1)
	go func() {
		if err := srv.Start(); err != nil {
			serveErr <- err
		}
	}()

	select {
	case err := <-serveErr:
		// HTTP listener failed: the gated teardown pass below stops the loops
		// before this error returns (RUN-160).
		return fmt.Errorf("daemon: %w", err)
	case <-ctx.Done():
		serving = true // graceful block below owns the teardown from here
	}

	drain := cfg.ShutdownMode == config.ShutdownModeDrain
	logger.Info("shutdown signal received, stopping http server and pool controller", "shutdown_mode", cfg.ShutdownMode)
	budget := daemonShutdownTimeout
	if drain {
		budget = drainShutdownBudget(poolCtrl.DrainTimeout(context.Background()))
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	httpCtx, cancelHTTP := context.WithTimeout(shutdownCtx, httpShutdownTimeout)
	defer cancelHTTP()
	if err := srv.Shutdown(httpCtx); err != nil {
		logger.Warn("http server graceful shutdown error", "err", err)
	}
	if tsStack != nil {
		// Tailscale failure must never block the supervisor's core shutdown
		// path (docs/26 §3): drain both listeners, close the node, warn only.
		if err := tsStack.Shutdown(httpCtx); err != nil {
			logger.Warn("tailscale shutdown error", "err", err)
		}
	}
	// Both listeners are down: report what the call log still holds back.
	srv.FlushRPCLog()
	if drain {
		if err := poolCtrl.GracefulShutdown(shutdownCtx); err != nil {
			logger.Warn("pool controller drain shutdown error", "err", err)
		}
	} else if err := poolCtrl.DetachShutdown(shutdownCtx); err != nil {
		logger.Warn("pool controller detach shutdown error", "err", err)
	}
	// The loops already saw the signal through daemonCtx; wait for them
	// (bounded) so none outlives the database close below.
	loopsDone := make(chan struct{})
	go func() {
		bootLoops.Wait()
		close(loopsDone)
	}()
	select {
	case <-loopsDone:
	case <-shutdownCtx.Done():
		logger.Warn("shutdown proceeding with the control loop still exiting", "err", shutdownCtx.Err())
	}
	logger.Info("supervisor daemon stopped")
	return nil
}

// drainShutdownBudget bounds a drain shutdown: the wait for busy runners, the
// final force-terminate pass, which may need a whole runner stop to cancel the
// jobs still running, and daemonShutdownTimeout for the HTTP drain and the
// idle runners (docs/03 §7). Service managers must allow at least this long.
func drainShutdownBudget(drainTimeout time.Duration) time.Duration {
	return drainTimeout + orchestrator.RunnerStopTimeout + daemonShutdownTimeout
}

// stubCheck is a placeholder probe reporting a fixed status: it exists so
// the health endpoints answer with the full probe set from day one, while
// the milestones that own each dependency swap in real probes.
type stubCheck struct {
	name   string
	status server.Status
}

func (c stubCheck) Name() string                          { return c.name }
func (c stubCheck) Check(_ context.Context) server.Status { return c.status }

// registerHealthChecks wires the daemon's probe set (OQ #19):
// the database backs both liveness and readiness via a real SQLite ping (RUN-12);
// Docker and the auditor / control loop back readiness via reachability and heartbeat probes.
func registerHealthChecks(h *server.Health, database *db.DB, dockerClient *docker.Client, poolCtrl *orchestrator.PoolController) {
	dbCheck := server.NewCheck("db", func(ctx context.Context) server.Status {
		if database == nil || database.Ping(ctx) != nil {
			return server.StatusFail
		}
		return server.StatusOK
	})
	h.RegisterLiveness(dbCheck)
	h.RegisterReadiness(dbCheck)

	if dockerClient != nil {
		h.RegisterReadiness(dockerClient.ReadinessCheck())
	} else {
		h.RegisterReadiness(stubCheck{name: "docker", status: server.StatusOK})
	}

	if poolCtrl != nil {
		h.RegisterReadiness(poolCtrl.ReadinessCheck())
	} else {
		h.RegisterReadiness(stubCheck{name: "auditor", status: server.StatusOK})
	}
}

// checkAndImportSeed handles the first-boot YAML seed import (docs/02 §4, OQ #2):
// if the database is empty and a configuration file exists at candidate locations,
// it is imported as seed data into the database. Once evaluated or imported,
// YAML is never re-read on subsequent boots.
func checkAndImportSeed(ctx context.Context, database *db.DB) error {
	should, err := database.ShouldAutoImportSeed(ctx)
	if err != nil {
		return fmt.Errorf("evaluating seed status: %w", err)
	}
	if !should {
		return nil
	}

	// The settings file (--config / SUPERVISOR_CONFIG) has a different schema
	// and is never a seed, even when it sits at one of the seed paths.
	// A failed Stat leaves settings nil, which os.SameFile matches to nothing.
	settings, _ := os.Stat(strings.TrimSpace(cfg.ConfigFile))

	var seedPath string
	for _, p := range []string{
		filepath.Join(cfg.DataDir, "config.yml"),
		filepath.Join(cfg.DataDir, "config.yaml"),
		"/config.yml",
		"/config.yaml",
	} {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && !os.SameFile(fi, settings) {
			seedPath = p
			break
		}
	}

	if seedPath == "" {
		// No seed config file mounted; mark evaluated so future boots skip
		return database.MarkSeedImported(ctx)
	}

	logger.Info("first boot detected with seed configuration; importing seed data", "path", seedPath)
	data, err := os.ReadFile(seedPath)
	if err != nil {
		return fmt.Errorf("reading seed file %q: %w", seedPath, err)
	}

	seedCfg, err := db.ParseSeedConfig(data)
	if err != nil {
		return fmt.Errorf("parsing seed file %q: %w", seedPath, err)
	}

	report, err := database.ImportSeedConfig(ctx, seedCfg, db.ImportModeMerge, nil)
	if err != nil {
		return fmt.Errorf("importing seed config from %q: %w", seedPath, err)
	}
	if seedCfg.Empty() {
		logger.Warn("seed file declares nothing; it is read again on the next boot", "path", seedPath)
		return nil
	}
	// The seed file may name a variable or a file the credential comes from.
	for _, p := range report.Plan.Profiles {
		for _, source := range []string{p.TokenSource, p.KeySource} {
			if source != "" && source != db.SourceFile {
				logger.Info("seeded auth profile takes a credential from outside the seed file",
					"profile", p.Name, "source", source, "servers", p.Servers)
			}
		}
	}
	if len(report.MissingCredentials) > 0 {
		logger.Warn("seeded auth profiles have no credential; add it in the web UI", "profiles", report.MissingCredentials)
	}

	logger.Info("seed configuration imported successfully on first boot", "path", seedPath)
	return nil
}

// configuredWebhookSecrets collects the per-provider webhook HMAC secrets from
// the environment contract (RUN-153). Empty or whitespace-only values count as
// unconfigured; keys are the canonical lowercase /hooks/{provider} segments
// the webhook receiver validates against.
func configuredWebhookSecrets() map[string]string {
	candidates := map[string]string{
		"github":  cfg.WebhookGitHubSecret,
		"gitea":   cfg.WebhookGiteaSecret,
		"forgejo": cfg.WebhookForgejoSecret,
	}
	secrets := make(map[string]string, len(candidates))
	for provider, secret := range candidates {
		if secret = strings.TrimSpace(secret); secret != "" {
			secrets[provider] = secret
		}
	}
	return secrets
}

// newBootID generates the 8-hex-char identifier every durable log artifact
// of this supervisor lifetime is tagged with (RUN-186, docs/28 §4).
func newBootID() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("reading randomness: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// sweepAuthMaintenance enforces the docs/32 §5.2 maintenance contract: one
// sweep at boot, then hourly. Best-effort — a failed sweep logs a warning
// and the next tick retries; it never blocks or crashes the daemon.
func sweepAuthMaintenance(ctx context.Context, database *db.DB, auditRetention time.Duration, log *slog.Logger) {
	sweep := func() {
		sweepCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
		res, err := database.AuthMaintenance(sweepCtx, auditRetention)
		cancel()
		if err != nil {
			log.Warn("auth maintenance sweep failed", "err", err)
			return
		}
		if res.SessionsPurged > 0 || res.AuditsPurged > 0 {
			log.Info("auth maintenance sweep purged rows",
				"sessions", res.SessionsPurged,
				"audit_logs", res.AuditsPurged,
			)
		}
	}
	sweep()
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sweep()
		}
	}
}

// sweepDurableLogs enforces the RUN-186 retention knobs (docs/28 §5.5):
// one sweep at boot, then hourly. Best-effort and counted — retention
// problems must be visible without ever blocking the daemon.
func sweepDurableLogs(ctx context.Context, cfg *config.Config, log *slog.Logger) {
	targets := []logging.SweepTarget{
		{Dir: filepath.Join(cfg.DataDir, "logs", "supervisor"), MaxFiles: cfg.LogSupervisorMaxFiles},
		{Dir: filepath.Join(cfg.DataDir, "logs"), MaxFiles: cfg.LogRunnerMaxFiles},
	}
	sweep := func() {
		if n := logging.SweepLogs(targets, cfg.LogTotalBudgetBytes); n > 0 {
			log.Info("durable log retention sweep removed files", "count", n)
		}
	}
	sweep()
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sweep()
		}
	}
}

// passkeyServerConfig resolves the server-level passkey configuration from
// the validated supervisor config (RUN-247, docs/34 section 3.5). Empty
// webauthn-rp-id means the feature is completely off (fail-closed); the
// origin list is already normalized (default https://<rp-id>) and
// validated (effective-domain rule, localhost carve-out) by config.Validate.
func passkeyServerConfig(cfg *config.Config) *server.WebAuthnConfig {
	if !cfg.WebAuthnEnabled() {
		return nil
	}
	return &server.WebAuthnConfig{
		RPID:          cfg.WebAuthnRPID,
		RPDisplayName: server.DefaultWebAuthnRPDisplayName,
		Origins:       cfg.WebAuthnOriginList(),
	}
}
