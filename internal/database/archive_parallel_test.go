package database

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestParallelEachRunsEveryIndexWithinLimit(t *testing.T) {
	var running, peak atomic.Int32
	seen := make([]bool, 40)
	start := time.Now()
	parallelEach(context.Background(), len(seen), 8, func(i int) {
		n := running.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		seen[i] = true
		running.Add(-1)
	})
	for i, ok := range seen {
		if !ok {
			t.Fatalf("index %d never ran", i)
		}
	}
	if peak.Load() > 8 {
		t.Fatalf("peak concurrency %d > 8", peak.Load())
	}
	if time.Since(start) > 400*time.Millisecond { // sequential would be 800ms
		t.Fatalf("not parallel: took %s", time.Since(start))
	}
	// A cancelled context still runs every index (callers fall back to estimates).
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var ran atomic.Int32
	parallelEach(ctx, 5, 2, func(int) { ran.Add(1) })
	if ran.Load() != 5 {
		t.Fatalf("ran %d of 5 with a cancelled context", ran.Load())
	}
}
