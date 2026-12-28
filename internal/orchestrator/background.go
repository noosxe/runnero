package orchestrator

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/noosxe/runnero/internal/server"
)

// The pool RPCs change the database and schedule the container work here
// (docs/22 §5.5, docs/25 §4.2). That work waits for the provisioning lock and
// calls the engine and the provider, which a response must not; removing a
// container also changes host network links, which the embedded tsnet node
// reacts to mid-response. It runs on the controller's lifecycle, never the
// request's, and shutdown waits for it (awaitBackground).

var (
	_ server.PoolStatsProvider = (*PoolController)(nil)
	_ server.PoolDrainer       = (*PoolController)(nil)
)

// ScheduleReconcile asks for a reconcile in the background and returns at
// once. It has a worker of its own rather than a turn in the control loop,
// which pauses while lifetime stops are in flight although the provisioning
// lock is free then (see reconcileInBackground). Requests coalesce: however many arrive while a reconcile runs,
// exactly one more follows it.
func (c *PoolController) ScheduleReconcile() {
	c.bgMu.Lock()
	defer c.bgMu.Unlock()
	if c.bgCtx.Err() != nil {
		c.logger.Info("reconcile not scheduled: controller is shutting down")
		return
	}
	if c.reconcileScheduled {
		c.reconcileAgain = true
		return
	}
	c.reconcileScheduled = true
	c.bgWG.Add(1)
	go c.runScheduledReconcile()
}

func (c *PoolController) runScheduledReconcile() {
	defer c.bgWG.Done()
	for {
		c.logger.Info("reconciling after a pool change")
		if err := c.reconcileInBackground(c.bgCtx); err != nil {
			c.logger.Warn("reconcile after a pool change failed", "err", err)
		}

		c.bgMu.Lock()
		again := c.reconcileAgain
		c.reconcileAgain = false
		c.reconcileScheduled = again
		c.bgMu.Unlock()
		if !again {
			return
		}
	}
}

// reconcileInBackground is Reconcile for the workers, which must not hold the
// next request for up to RunnerStopTimeout: lifetime stops are left running,
// tracked by bgWG, and markStopping keeps later cycles off their runners. Only
// a goroutine bgWG counts may call it.
func (c *PoolController) reconcileInBackground(ctx context.Context) error {
	hung, err := c.reconcileCycle(ctx)
	hung = c.startDeadlineChecks(hung)
	if len(hung) > 0 {
		c.bgWG.Add(1)
		go func() {
			defer c.bgWG.Done()
			c.terminateHungRunners(c.bgCtx, hung)
		}()
	}
	return err
}

// SchedulePoolDrain tears down a deleted pool's runners in the background, as
// DrainPool does, reconciles afterwards, and returns at once. Until the drain
// has finished, reconciles leave the pool to it: their removed-pool fallback
// knows neither the drain mode nor the pool's lifetime limit.
func (c *PoolController) SchedulePoolDrain(poolID int64, poolName string, lifetime time.Duration, graceful bool) {
	c.bgMu.Lock()
	defer c.bgMu.Unlock()
	// Accepted after the signal too, while the last requests are answered.
	if c.bgClosed {
		c.logger.Warn("pool drain not scheduled: controller is shutting down, the next start drains the pool gracefully",
			"pool", poolName, "pool_id", poolID)
		return
	}
	c.drainMu.Lock()
	c.pendingDrains[poolID]++
	c.drainMu.Unlock()
	c.bgWG.Add(1)
	go c.runPoolDrain(poolID, poolName, lifetime, graceful)
}

func (c *PoolController) runPoolDrain(poolID int64, poolName string, lifetime time.Duration, graceful bool) {
	defer c.bgWG.Done()

	seen := make(map[string]bool)
	if c.reconciler != nil {
		for _, r := range c.reconciler.TrackedPoolRunners(poolID) {
			seen[r.ID] = true
		}
	}
	// Supersedes a drain the removed-pool fallback may have recorded between
	// the delete and the scheduling of this one.
	c.drainMu.Lock()
	delete(c.drainingPools, poolID)
	c.drainMu.Unlock()

	c.DrainPool(c.drainCtx, poolID, poolName, lifetime, graceful)
	c.drainLateRunners(poolID, poolName, lifetime, seen, graceful)
	c.finishDrain(poolID)

	// The removals freed capacity that queued requests and other pools wait for.
	c.ScheduleReconcile()
}

// finishDrain ends one of the pool's scheduled drains or retries.
func (c *PoolController) finishDrain(poolID int64) {
	c.drainMu.Lock()
	defer c.drainMu.Unlock()
	if c.pendingDrains[poolID]--; c.pendingDrains[poolID] <= 0 {
		delete(c.pendingDrains, poolID)
	}
}

// retryDrain schedules another try on the runners a deleted pool's hard drain
// could not stop, and reports whether there are any: until they are gone, the
// reconcile has nothing else to do for the pool. The caller holds the
// provisioning lock; the stops run without it.
func (c *PoolController) retryDrain(poolID int64) bool {
	c.bgMu.Lock()
	defer c.bgMu.Unlock()
	tracked := c.reconciler.TrackedPoolRunners(poolID)
	c.drainMu.Lock()
	defer c.drainMu.Unlock()

	var targets []RunnerStatus
	for _, r := range tracked {
		if c.unstopped[r.ID] {
			targets = append(targets, r)
		}
	}
	if len(targets) == 0 {
		return false
	}
	if c.bgClosed {
		return true // left to the shutdown
	}
	c.pendingDrains[poolID]++
	c.bgWG.Add(1)
	go func() {
		defer c.bgWG.Done()
		var wg sync.WaitGroup
		stopRunners(&wg, newIdleStopSlots(), targets, func(r RunnerStatus) {
			c.drainRunner(c.drainCtx, poolID, r, false)
		})
		wg.Wait()
		c.finishDrain(poolID)
	}()
	return true
}

// drainLateRunners removes runners a reconcile spawned for the deleted pool
// while it was being drained, having loaded the pools before the delete. A
// graceful drain that left busy runners would never revisit them.
func (c *PoolController) drainLateRunners(poolID int64, poolName string, lifetime time.Duration, seen map[string]bool, graceful bool) {
	if c.reconciler == nil || c.engine == nil {
		return
	}
	if c.drainCtx.Err() != nil {
		return
	}
	// The lock holder may still be spawning: wait for it.
	c.provisionMu.Lock()
	tracked := c.reconciler.TrackedPoolRunners(poolID)
	c.provisionMu.Unlock()

	tracked = slices.DeleteFunc(tracked, func(r RunnerStatus) bool {
		return seen[r.ID] || r.State != "running" || (graceful && r.IsBusy)
	})
	var wg sync.WaitGroup
	var notStopped atomic.Bool
	stopRunners(&wg, newIdleStopSlots(), tracked, func(r RunnerStatus) {
		if c.drainRunner(c.drainCtx, poolID, r, graceful) != drainStopped {
			notStopped.Store(true)
		}
	})
	wg.Wait()
	if graceful && notStopped.Load() && c.drainCtx.Err() == nil {
		c.backstopDrain(poolID, poolName, lifetime)
	}
}

// drainScheduled reports whether a deleted pool's own drain has yet to finish.
func (c *PoolController) drainScheduled(poolID int64) bool {
	c.drainMu.Lock()
	defer c.drainMu.Unlock()
	return c.pendingDrains[poolID] > 0
}
