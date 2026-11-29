package nntp

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/drakkar-media/drakkar/internal/stream"
)

// slowFirstSession answers instantly except for the first request of the
// whole pool, which stalls until cancelled -- a tail-latency connection.
type slowFirstSession struct{ calls *atomic.Int32 }

func (s *slowFirstSession) Body(ctx context.Context, id string) ([]byte, error) {
	if s.calls.Add(1) == 1 {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return []byte("body"), nil
}
func (s *slowFirstSession) Stat(context.Context, string) error { return nil }
func (s *slowFirstSession) Close() error                       { return nil }

func TestHedgedBodyRescuesAStalledPlaybackFetch(t *testing.T) {
	var calls atomic.Int32
	pool := NewPooledSource(context.Background(), func(context.Context) (BodySession, error) {
		return &slowFirstSession{calls: &calls}, nil
	}, 4)
	start := time.Now()
	body, err := pool.BodyPriority(context.Background(), "<a@x>", stream.PriorityInteractive)
	if err != nil || string(body) != "body" {
		t.Fatalf("body=%q err=%v", body, err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("hedge did not rescue the stall in time: %s", elapsed)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected primary + one hedge, got %d requests", calls.Load())
	}
	// Background reads are never hedged.
	calls.Store(0)
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if _, err := pool.BodyPriority(ctx, "<b@x>", stream.PriorityBackground); err == nil {
		t.Fatal("background read must not be hedged")
	}
	if calls.Load() != 1 {
		t.Fatalf("background read made %d requests", calls.Load())
	}
}
