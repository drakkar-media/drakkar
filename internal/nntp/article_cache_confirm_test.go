package nntp

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/drakkar-media/drakkar/internal/stream"
)

// bodyMissingStatSource 430s every BODY and STAT, counting each.
type bodyMissingStatSource struct {
	bodyCalls, statCalls atomic.Int32
}

func (s *bodyMissingStatSource) Body(ctx context.Context, messageID string) ([]byte, error) {
	s.bodyCalls.Add(1)
	return nil, fmt.Errorf("unexpected BODY status 430")
}

func (s *bodyMissingStatSource) Stat(ctx context.Context, messageID string) error {
	s.statCalls.Add(1)
	return ErrArticleMissing
}

// Background BODY 430s: confirmation is deduped per messageID, capped at
// maxPendingConfirmations, and re-checks via STAT rather than a second BODY.
func TestMarkAndMaybeConfirmDedupAndCap(t *testing.T) {
	original := confirmMissingDelay
	confirmMissingDelay = 300 * time.Millisecond // long enough that all marks land before any confirmation finishes
	t.Cleanup(func() { confirmMissingDelay = original })

	var finished atomic.Int32
	allDone := make(chan struct{})
	confirmMissingDone = func() {
		if finished.Add(1) == maxPendingConfirmations {
			close(allDone)
		}
	}
	t.Cleanup(func() { confirmMissingDone = nil })

	stub := &bodyMissingStatSource{}
	cached := NewCachedFallbackSource(NewFallbackSource([]NamedArticleSource{{Name: "p", Source: stub}}, 0))

	// Same messageID repeatedly: only one confirmation may be pending.
	for range 5 {
		cached.markAndMaybeConfirm("dup", stream.PriorityBackground, missingArticleTTL)
	}
	cached.mu.Lock()
	if n := len(cached.confirmPending); n != 1 {
		cached.mu.Unlock()
		t.Fatalf("pending after duplicate marks = %d, want 1", n)
	}
	cached.mu.Unlock()

	// Distinct IDs beyond capacity are dropped.
	for i := range 3 * maxPendingConfirmations {
		cached.markAndMaybeConfirm(fmt.Sprintf("m%d", i), stream.PriorityBackground, missingArticleTTL)
	}
	cached.mu.Lock()
	if n := len(cached.confirmPending); n != maxPendingConfirmations {
		cached.mu.Unlock()
		t.Fatalf("pending = %d, want cap %d", n, maxPendingConfirmations)
	}
	cached.mu.Unlock()

	select {
	case <-allDone:
	case <-time.After(5 * time.Second):
		t.Fatal("confirmations did not finish")
	}
	cached.mu.Lock()
	pending := len(cached.confirmPending)
	expiry := cached.missing["dup"].expiry
	cached.mu.Unlock()
	if pending != 0 {
		t.Fatalf("pending after completion = %d, want 0", pending)
	}
	if expiry.Before(time.Now().Add(missingArticleTTL - time.Minute)) {
		t.Fatalf("confirmed entry not upgraded to missingArticleTTL: %v", expiry)
	}
	if got := stub.statCalls.Load(); got != maxPendingConfirmations {
		t.Fatalf("STAT confirmations = %d, want %d", got, maxPendingConfirmations)
	}
	if got := stub.bodyCalls.Load(); got != 0 {
		t.Fatalf("confirmation issued %d BODY re-fetches, want 0", got)
	}

	// Slot released: the same ID may be confirmed again later.
	if !cached.reserveConfirm("dup") {
		t.Fatal("slot for dup not released")
	}
}
