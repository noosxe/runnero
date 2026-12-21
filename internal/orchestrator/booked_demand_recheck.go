package orchestrator

import (
	"context"
	"sort"
	"time"

	"github.com/noosxe/runnero/internal/db"
	"github.com/noosxe/runnero/internal/provider"
)

// recoveryRound is the last recovery round on one target: when it ran (which
// starts the per-target interval) and its spawn error, if it failed.
type recoveryRound struct {
	at  time.Time
	err error
}

const (
	// bookedDemandSettleAge is the minimum age of a booking before the
	// reconcile re-check acts on it. It keeps the re-check from racing the
	// queued webhook's own spawn.
	bookedDemandSettleAge = 30 * time.Second

	// bookedRecoverySpawnInterval is the minimum time between recovery spawns
	// on one target, so a recovery runner that keeps dying at registration
	// is respawned at most once a minute (as min-idle replenishment is).
	bookedRecoverySpawnInterval = 60 * time.Second

	// bookedDemandCapLogInterval rate-limits the "at capacity" log line so a
	// pool stuck at max_concurrency does not log every reconcile cycle.
	bookedDemandCapLogInterval = 10 * time.Minute
)

// recheckBookedDemand re-verifies, once per reconcile cycle, that every
// unexpired webhook booking still has a runner able to cover it (RUN-322,
// docs/03 §4). Warm-first provisioning books a queued job against an idle
// runner and skips the spawn; if that runner later disappears (crash, lost
// registration, recycle, any other removal path) nothing else would notice,
// and webhook-only pools never poll. Per target, cover is the tracked
// "running" runners registered against it that are idle (a freshly spawned
// runner is tracked at spawn time, so one still starting or registering
// counts) plus provisioning requests queued for booked demand. The shortfall
// (settled bookings minus cover) is spawned on that target via the same
// capacity gates and spawn path as the queued webhook.
//
// It returns the number of runners actually spawned (queued requests are not
// counted: callers already add them via QueueLengthForPool) and the error of
// the most recent failed recovery spawn that has not yet been superseded by a
// successful round for that target (nil when none): it stays visible until a
// later round succeeds, the target's bookings clear, or the target leaves
// the pool.
func (c *PoolController) recheckBookedDemand(ctx context.Context, p db.RunnerPool, gitProv provider.GitProvider) (int64, error) {
	targetURLs := make(map[string]string)
	for _, t := range c.loadPoolTargets(ctx, p) {
		targetURLs[NormalizeRepositoryURL(t)] = t
	}
	c.pruneRecoveryRounds(p.ID, c.demand.pendingByTarget(p.ID), targetURLs)

	booked := c.demand.settledByTarget(p.ID, bookedDemandSettleAge)
	if len(booked) == 0 {
		c.clearBookedCapLog(p.ID)
		return 0, c.recoveryError(p.ID)
	}

	activeCount := int64(0)
	coverByTarget := make(map[string]int64)
	for _, r := range c.reconciler.TrackedPoolRunners(p.ID) {
		if r.State != "running" {
			continue
		}
		activeCount++
		if r.available() {
			coverByTarget[NormalizeRepositoryURL(r.TargetURL)]++
		}
	}

	c.mu.RLock()
	for _, req := range c.queue {
		if req.PoolID == p.ID && req.Booked {
			coverByTarget[NormalizeRepositoryURL(req.TargetURL)]++
		}
	}
	c.mu.RUnlock()

	keys := make([]string, 0, len(booked))
	for k := range booked {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	now := time.Now().UTC()
	spawned := int64(0)
	capped := false
	for _, key := range keys {
		// Bookings without a target cannot be attributed to a runner or a
		// spawn destination; polling remains their only recovery.
		if key == "" {
			continue
		}
		shortfall := int64(booked[key]) - coverByTarget[key]
		if shortfall <= 0 {
			// Covered again: a stored spawn error no longer describes a live problem.
			c.clearRoundError(p.ID, key)
			continue
		}
		targetURL, ok := targetURLs[key]
		if !ok {
			continue // target removed from the pool since the booking
		}
		c.bookedMu.Lock()
		last := c.bookedRounds[p.ID][key].at
		c.bookedMu.Unlock()
		if now.Sub(last) < bookedRecoverySpawnInterval {
			continue
		}
		// A round that attempted at least one spawn (or queued request) starts
		// the interval even if the cap then cut it short, so a recovery runner
		// that dies at registration is not respawned every cycle. A round the
		// cap blocked before any attempt stays unmarked: a freed slot is used
		// at once.
		roundCapped := false
		var roundErr error
		attempted := false
		for i := int64(0); i < shortfall; i++ {
			if p.MaxConcurrency > 0 && activeCount+int64(c.QueueLengthForPool(p.ID)) >= p.MaxConcurrency {
				roundCapped = true
				break
			}
			attempted = true
			if c.globalMaxRunners > 0 && c.TotalActiveRunners() >= c.globalMaxRunners {
				// Same behavior as the webhook path: queue internally so the
				// drain loop spawns once quota frees. Booked queued requests
				// count as cover on later cycles, so duplicates never pile up.
				c.logger.Warn("global runner quota saturated, queuing booked-demand recovery internally",
					"pool", p.Name, "target", targetURL,
					"global_active", c.TotalActiveRunners(), "global_max", c.globalMaxRunners)
				c.enqueueBookedRequest(p, targetURL)
				continue
			}
			if err := c.spawnSingleRunner(ctx, p, gitProv, true, targetURL); err != nil {
				c.logger.Warn("booked-demand recovery spawn failed",
					"pool", p.Name, "target", targetURL, "err", err)
				roundErr = err
				break
			}
			c.logger.Info("spawned runner for booked webhook demand without cover",
				"pool", p.Name, "target", targetURL,
				"booked", booked[key], "cover_on_target", coverByTarget[key])
			activeCount++
			spawned++
		}
		capped = capped || roundCapped
		if attempted {
			c.markRecoveryRound(p.ID, key, now, roundErr)
		}
	}

	if capped {
		c.logBookedCapped(p, activeCount)
	} else {
		c.clearBookedCapLog(p.ID)
	}
	return spawned, c.recoveryError(p.ID)
}

// clearRoundError drops a target's stored spawn error, keeping its interval.
func (c *PoolController) clearRoundError(poolID int64, key string) {
	c.bookedMu.Lock()
	defer c.bookedMu.Unlock()
	if r, ok := c.bookedRounds[poolID][key]; ok && r.err != nil {
		r.err = nil
		c.bookedRounds[poolID][key] = r
	}
}

// markRecoveryRound records a recovery round on a target: its time starts the
// per-target interval and its error (nil on success) replaces the previous one.
func (c *PoolController) markRecoveryRound(poolID int64, key string, at time.Time, err error) {
	c.bookedMu.Lock()
	defer c.bookedMu.Unlock()
	if c.bookedRounds == nil {
		c.bookedRounds = make(map[int64]map[string]recoveryRound)
	}
	if c.bookedRounds[poolID] == nil {
		c.bookedRounds[poolID] = make(map[string]recoveryRound)
	}
	c.bookedRounds[poolID][key] = recoveryRound{at: at, err: err}
}

// pruneRecoveryRounds drops round state for targets that no longer have
// bookings or are no longer in the pool, so a stale error cannot outlive its
// cause.
func (c *PoolController) pruneRecoveryRounds(poolID int64, allBooked map[string]int, targets map[string]string) {
	c.bookedMu.Lock()
	defer c.bookedMu.Unlock()
	rounds := c.bookedRounds[poolID]
	for key := range rounds {
		if _, inPool := targets[key]; !inPool || allBooked[key] == 0 {
			delete(rounds, key)
		}
	}
	if len(rounds) == 0 {
		delete(c.bookedRounds, poolID)
	}
}

// recoveryError returns the first (by target) unresolved recovery spawn error.
func (c *PoolController) recoveryError(poolID int64) error {
	c.bookedMu.Lock()
	defer c.bookedMu.Unlock()
	rounds := c.bookedRounds[poolID]
	keys := make([]string, 0, len(rounds))
	for k, r := range rounds {
		if r.err != nil {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	sort.Strings(keys)
	return rounds[keys[0]].err
}

// publishReconcileHealth publishes the end-of-cycle pool health; an unresolved
// recovery spawn error is re-applied so the next cycle's healthy reset does
// not hide it while the per-target interval skips the retry.
func (c *PoolController) publishReconcileHealth(p db.RunnerPool, intent string, recoveryErr error) {
	if recoveryErr == nil {
		c.setPoolHealthy(p.Name, p.ID, intent)
		return
	}
	code, msg := ClassifyReconcileError(recoveryErr)
	c.setPoolHealthyWithError(p.Name, p.ID, intent, code, msg)
}

// purgeBookingState drops every piece of per-pool booking state when the pool
// is deleted.
func (c *PoolController) purgeBookingState(poolID int64) {
	c.bookedMu.Lock()
	delete(c.bookedRounds, poolID)
	delete(c.bookedCapLog, poolID)
	c.bookedMu.Unlock()
	c.demand.forgetPool(poolID)
}

// logBookedCapped logs, at most once per bookedDemandCapLogInterval per pool,
// that booked demand lacks cover but the pool is at max_concurrency.
func (c *PoolController) logBookedCapped(p db.RunnerPool, active int64) {
	now := time.Now()
	c.bookedMu.Lock()
	defer c.bookedMu.Unlock()
	if last, ok := c.bookedCapLog[p.ID]; ok && now.Sub(last) < bookedDemandCapLogInterval {
		return
	}
	if c.bookedCapLog == nil {
		c.bookedCapLog = make(map[int64]time.Time)
	}
	c.bookedCapLog[p.ID] = now
	c.logger.Warn("booked webhook demand lacks covering runners but pool is at max_concurrency",
		"pool", p.Name, "active", active, "max_concurrency", p.MaxConcurrency)
}

func (c *PoolController) clearBookedCapLog(poolID int64) {
	c.bookedMu.Lock()
	defer c.bookedMu.Unlock()
	delete(c.bookedCapLog, poolID)
}
