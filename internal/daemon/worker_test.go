package daemon

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// TestRigWorkerPoolConcurrencyLimit verifies that the pool never runs more than
// the configured number of rigs simultaneously.
func TestRigWorkerPoolConcurrencyLimit(t *testing.T) {
	const (
		numRigs    = 20
		maxWorkers = 5
	)

	pool := newRigWorkerPool(maxWorkers, 10*time.Second, nil)

	var active atomic.Int64
	var peak atomic.Int64

	rigs := make([]string, numRigs)
	for i := range rigs {
		rigs[i] = "rig"
	}

	pool.runPerRig(context.Background(), rigs, func(ctx context.Context, rigName string) error {
		cur := active.Add(1)
		// Record peak concurrency.
		for {
			p := peak.Load()
			if cur <= p || peak.CompareAndSwap(p, cur) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond) // hold the slot briefly
		active.Add(-1)
		return nil
	})

	got := peak.Load()
	if got > maxWorkers {
		t.Errorf("peak concurrency %d exceeded limit %d", got, maxWorkers)
	}
	if got == 0 {
		t.Error("no rigs were processed")
	}
}

// TestRigWorkerPoolContextTimeout verifies that per-rig context timeouts fire and
// allow the remaining rigs to proceed unblocked.
func TestRigWorkerPoolContextTimeout(t *testing.T) {
	const (
		numRigs    = 5
		rigTimeout = 50 * time.Millisecond
		slowDelay  = 500 * time.Millisecond // much longer than timeout
	)

	pool := newRigWorkerPool(numRigs, rigTimeout, nil)

	var cancelled atomic.Int64
	var completed atomic.Int64

	rigs := make([]string, numRigs)
	for i := range rigs {
		rigs[i] = "rig"
	}

	pool.runPerRig(context.Background(), rigs, func(ctx context.Context, _ string) error {
		select {
		case <-time.After(slowDelay):
			completed.Add(1)
			return nil
		case <-ctx.Done():
			cancelled.Add(1)
			return ctx.Err()
		}
	})

	if cancelled.Load() == 0 {
		t.Error("expected at least one rig to be cancelled by timeout, got 0")
	}
	// All rigs should have responded (either completed or cancelled), not hung.
	total := cancelled.Load() + completed.Load()
	if total != numRigs {
		t.Errorf("expected %d rigs total, got %d (cancelled=%d completed=%d)",
			numRigs, total, cancelled.Load(), completed.Load())
	}
}

// TestRigWorkerPoolSlowRigDoesNotBlockOthers verifies that one slow rig does not
// prevent the remaining rigs from running. The slow rig holds its worker slot
// until every fast rig has finished, and the fast rigs wait for it to hold that
// slot, so the test passes only if they run alongside it. The result does not
// depend on how fast the host is; rigTimeout only bounds a failing run.
func TestRigWorkerPoolSlowRigDoesNotBlockOthers(t *testing.T) {
	const (
		slowRig    = "slow-rig"
		numFast    = 4
		rigTimeout = 30 * time.Second
	)

	pool := newRigWorkerPool(numFast+1, rigTimeout, nil)

	slowStarted := make(chan struct{})
	allFastDone := make(chan struct{})
	var fastDone atomic.Int64
	var slowOutlastedFast atomic.Bool

	rigs := []string{slowRig, "fast-1", "fast-2", "fast-3", "fast-4"}

	pool.runPerRig(context.Background(), rigs, func(ctx context.Context, rigName string) error {
		if rigName == slowRig {
			close(slowStarted)
			select {
			case <-allFastDone:
				slowOutlastedFast.Store(true)
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		select {
		case <-slowStarted:
		case <-ctx.Done():
			return ctx.Err()
		}
		if fastDone.Add(1) == numFast {
			close(allFastDone)
		}
		return nil
	})

	if got := fastDone.Load(); got != numFast {
		t.Errorf("expected %d fast rigs to complete, got %d", numFast, got)
	}
	if !slowOutlastedFast.Load() {
		t.Error("fast rigs did not complete while the slow rig was still running")
	}
}

// BenchmarkRigWorkerPool100RigsOneSlow measures the wall-clock time of a simulated
// heartbeat tick with 100 rigs, where one rig is slow (100ms).
//
// Run with: go test ./internal/daemon/ -bench=BenchmarkRigWorkerPool100RigsOneSlow -benchtime=5s
func BenchmarkRigWorkerPool100RigsOneSlow(b *testing.B) {
	const (
		numRigs   = 100
		slowIndex = 7
		slowDelay = 100 * time.Millisecond
		fastDelay = 1 * time.Millisecond
		rigTimeout = 5 * time.Second
	)

	pool := newRigWorkerPool(defaultRigConcurrency, rigTimeout, nil)

	rigs := make([]string, numRigs)
	for i := range rigs {
		rigs[i] = "rig"
	}

	b.ResetTimer()
	for range b.N {
		i := 0
		pool.runPerRig(context.Background(), rigs, func(ctx context.Context, _ string) error {
			delay := fastDelay
			if i == slowIndex {
				delay = slowDelay
			}
			i++
			time.Sleep(delay)
			return nil
		})
	}
}
