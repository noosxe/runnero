package orchestrator

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/noosxe/runnero/internal/db"
)

func TestLogBookedCapped_RateLimited(t *testing.T) {
	var buf bytes.Buffer
	c := &PoolController{logger: slog.New(slog.NewTextHandler(&buf, nil))}
	p := db.RunnerPool{ID: 7, Name: "p", MaxConcurrency: 1}

	for i := 0; i < 5; i++ {
		c.logBookedCapped(p, 1)
	}
	if n := strings.Count(buf.String(), "at max_concurrency"); n != 1 {
		t.Fatalf("expected 1 log line across repeated cycles, got %d", n)
	}

	// Once the condition clears, the next occurrence logs again.
	c.clearBookedCapLog(p.ID)
	c.logBookedCapped(p, 1)
	if n := strings.Count(buf.String(), "at max_concurrency"); n != 2 {
		t.Fatalf("expected a fresh log after the condition cleared, got %d", n)
	}
}

// Round state (and its error) is dropped for targets that left the pool or
// have no bookings, so a stale error cannot outlive its cause.
func TestPruneRecoveryRounds(t *testing.T) {
	c := &PoolController{}
	gone, cleared, live := "https://github.com/acme/gone", "https://github.com/acme/cleared", "https://github.com/acme/live"
	for _, k := range []string{gone, cleared, live} {
		c.markRecoveryRound(1, k, time.Now(), errors.New("boom"))
	}
	c.pruneRecoveryRounds(1, map[string]int{gone: 1, live: 1}, map[string]string{cleared: cleared, live: live})
	if len(c.bookedRounds[1]) != 1 || c.recoveryError(1) == nil {
		t.Fatalf("expected only the live target's round to remain, got %+v", c.bookedRounds[1])
	}
	c.pruneRecoveryRounds(1, nil, map[string]string{live: live})
	if c.recoveryError(1) != nil || len(c.bookedRounds) != 0 {
		t.Fatal("expected all round state gone once bookings clear")
	}
}

// The re-applied recovery error keeps its original timestamp while unchanged
// and never shows the pool as healthy in between.
func TestSetPoolHealthyWithError_KeepsTimestampWhileUnchanged(t *testing.T) {
	c := &PoolController{diagnostics: make(map[int64]PoolDiagnosticState)}
	c.setPoolHealthyWithError("p", 1, "i", ErrCodeReconcileFailed, "boom")
	first := c.PoolDiagnostics(1)
	time.Sleep(5 * time.Millisecond)
	c.setPoolHealthyWithError("p", 1, "i", ErrCodeReconcileFailed, "boom")
	second := c.PoolDiagnostics(1)
	if !second.LastErrorTimestamp.Equal(first.LastErrorTimestamp) || second.HealthStatus != string(HealthDegraded) {
		t.Fatalf("unchanged error must keep its timestamp and stay degraded: %+v vs %+v", first, second)
	}
	c.setPoolHealthyWithError("p", 1, "i", ErrCodeReconcileFailed, "different")
	if third := c.PoolDiagnostics(1); !third.LastErrorTimestamp.After(first.LastErrorTimestamp) {
		t.Fatalf("a new error must refresh the timestamp: %+v", third)
	}
}
