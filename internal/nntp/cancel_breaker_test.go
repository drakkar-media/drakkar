package nntp

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/drakkar-media/drakkar/internal/stream"
)

// A caller cancelling its own fetch (a seek, a closed player, a read-ahead
// window being replaced) interrupts the connection by expiring its deadline,
// so the session returns "i/o timeout". That is the caller giving up, not the
// provider struggling: a burst of cancellations must never trip the breaker,
// and must never be cached as a missing article.
func TestCancelledFetchesDoNotTripBreakerOrCacheMisses(t *testing.T) {
	srv, ids := startFakeNNTP(t, 300*time.Millisecond, 1)
	pool := fakePool(t, srv, 64)
	defer pool.Close() // else idle sessions keep the fake server's Close waiting
	fallback := NewFallbackSource([]NamedArticleSource{{Name: "fake", Source: pool}}, 0)
	cached := NewCachedFallbackSource(fallback)

	const callers = 2 * breakerTripThreshold
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			// Plain FallbackSource: no singleflight, so every caller really
			// has its own in-flight BODY interrupted by its own cancellation.
			_, _ = fallback.BodyPriority(ctx, ids[0], stream.PriorityInteractive)
		}()
	}
	wg.Wait()

	if !fallback.breaker.Allow("fake") {
		t.Fatalf("breaker tripped by %d caller-side cancellations", callers)
	}
	if hit, _ := cached.isMissing(ids[0]); hit {
		t.Fatal("cancelled fetch cached as missing")
	}
	body, err := cached.BodyPriority(context.Background(), ids[0], stream.PriorityInteractive)
	if err != nil || len(body) == 0 {
		t.Fatalf("healthy article unreadable after cancellations: %v", err)
	}
}

// While the breaker is open the provider was never asked, so nothing is known
// about the article. Caching that as a miss outlived the breaker's own
// cooldown (3s) by the 30s miss TTL and answered every playback retry with
// "article not found".
func TestCircuitOpenIsNotCachedAsMissing(t *testing.T) {
	src := &failThenOKSource{body: []byte("ok")}
	fallback := NewFallbackSource([]NamedArticleSource{{Name: "p", Source: src}}, 0)
	for i := 0; i < breakerTripThreshold; i++ {
		fallback.breaker.RecordFailure("p", errors.New("read tcp: i/o timeout"))
	}
	if fallback.breaker.Allow("p") {
		t.Fatal("setup: breaker should be open")
	}
	cached := NewCachedFallbackSource(fallback)
	if _, err := cached.BodyPriority(context.Background(), "<a@b>", stream.PriorityInteractive); !errors.Is(err, ErrProviderCircuitOpen) {
		t.Fatalf("want circuit-open error, got %v", err)
	}
	if hit, _ := cached.isMissing("<a@b>"); hit {
		t.Fatal("circuit-open result cached as a missing article")
	}
	fallback.breaker.RecordSuccess("p") // breaker recovers
	if body, err := cached.BodyPriority(context.Background(), "<a@b>", stream.PriorityInteractive); err != nil || string(body) != "ok" {
		t.Fatalf("article still unreadable after breaker recovered: %q %v", body, err)
	}
}

// Requests already in flight when the breaker trips finish (and fail) during
// the cooldown. They are the same burst, not fresh evidence: they must not
// re-trip it and double the cooldown from 3s to 30s in one second.
func TestBreakerDoesNotEscalateWhileAlreadyOpen(t *testing.T) {
	b := newProviderCircuitBreaker()
	err := errors.New("read tcp: i/o timeout")
	for i := 0; i < 5*breakerTripThreshold; i++ {
		b.RecordFailure("p", err)
	}
	st := b.state["p"]
	if got := time.Until(st.disabledUntil); got > breakerBaseCooldown {
		t.Fatalf("cooldown escalated to %s within one burst", got)
	}
}
