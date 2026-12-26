package orchestrator

import (
	"log/slog"
	"time"

	"github.com/noosxe/runnero/internal/db"
)

// AgeBookedDemandForTest shifts every booking's timestamp back by d so tests
// can exercise the settle window and TTL without sleeping.
func (c *PoolController) AgeBookedDemandForTest(d time.Duration) {
	c.demand.mu.Lock()
	defer c.demand.mu.Unlock()
	for _, set := range c.demand.queued {
		for id, e := range set {
			e.at = e.at.Add(-d)
			set[id] = e
		}
	}
}

// ExpireRecoverySpawnIntervalForTest ends every per-target recovery spawn interval.
func (c *PoolController) ExpireRecoverySpawnIntervalForTest() {
	c.bookedMu.Lock()
	defer c.bookedMu.Unlock()
	for _, rounds := range c.bookedRounds {
		for k, r := range rounds {
			r.at = time.Time{}
			rounds[k] = r
		}
	}
}

// EnqueuePlainRequestForTest queues a non-booked provisioning request.
func (c *PoolController) EnqueuePlainRequestForTest(poolID int64, poolName, target string) {
	c.enqueueRequest(db.RunnerPool{ID: poolID, Name: poolName}, target)
}

// BookingStateForTest counts the pool's remaining bookings and recovery state.
func (c *PoolController) BookingStateForTest(poolID int64) int {
	c.bookedMu.Lock()
	defer c.bookedMu.Unlock()
	_, capped := c.bookedCapLog[poolID]
	n := c.demand.pending(poolID) + len(c.bookedRounds[poolID])
	if capped {
		n++
	}
	return n
}

// QueueForTest returns a copy of the internal provisioning queue.
func (c *PoolController) QueueForTest() []ProvisionRequest {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]ProvisionRequest(nil), c.queue...)
}

// PurgeQueueForPoolForTest drops a pool's queued requests, as pool removal does.
func (c *PoolController) PurgeQueueForPoolForTest(poolID int64) {
	c.purgeQueueForPool(poolID)
}

// SetClockForTest replaces the clock behind deregistration holds and recycle
// deferral limits.
func (c *PoolController) SetClockForTest(now func() time.Time) { c.now = now }

// SetLoggerForTest replaces the controller's logger.
func (c *PoolController) SetLoggerForTest(logger *slog.Logger) { c.logger = logger }

// SetDeregisterBudgetForTest shortens the per-cycle deregistration budget.
func (c *PoolController) SetDeregisterBudgetForTest(d time.Duration) { c.deregisterBudget = d }

// WaitForBackgroundForTest blocks until all scheduled background work
// (reconciles, drains, idle recycles) has finished.
func (c *PoolController) WaitForBackgroundForTest() { c.bgWG.Wait() }

// AgeHeartbeatForTest moves the control loop's last heartbeat back by d.
func (c *PoolController) AgeHeartbeatForTest(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastHeartbeat = time.Now().Add(-d)
}

// BackgroundDoneForTest is closed once shutdown has cancelled background work.
func (c *PoolController) BackgroundDoneForTest() <-chan struct{} { return c.bgCtx.Done() }

// DrainLimitForTest returns the lifetime backstop of a pool's graceful drain,
// zero when none is recorded.
func (c *PoolController) DrainLimitForTest(poolID int64) time.Duration {
	c.drainMu.Lock()
	defer c.drainMu.Unlock()
	return c.drainingPools[poolID].limit
}

// IsStoppingForTest reports whether a lifetime stop of the container is in flight.
func (c *PoolController) IsStoppingForTest(containerID string) bool { return c.isStopping(containerID) }

// SetRemovalTimeoutForTest shortens the bound on one runner removal.
func (c *PoolController) SetRemovalTimeoutForTest(d time.Duration) { c.removalTimeout = d }

// UnstoppedForTest counts the runners noted as not stopped by a hard delete.
func (c *PoolController) UnstoppedForTest() int {
	c.drainMu.Lock()
	defer c.drainMu.Unlock()
	return len(c.unstopped)
}
