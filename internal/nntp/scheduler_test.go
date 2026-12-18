package nntp

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/drakkar-media/drakkar/internal/stream"
)

type orderedSource struct {
	mu    sync.Mutex
	order []string
	wait  time.Duration
}

func (s *orderedSource) Body(ctx context.Context, messageID string) ([]byte, error) {
	s.mu.Lock()
	s.order = append(s.order, messageID)
	s.mu.Unlock()
	time.Sleep(s.wait)
	return []byte(messageID), nil
}

// gatedSource is orderedSource whose "low-1" fetch blocks until release is
// closed, so a test controls exactly what is queued while the worker is busy.
type gatedSource struct {
	orderedSource
	started chan struct{}
	release chan struct{}
}

func (s *gatedSource) Body(ctx context.Context, messageID string) ([]byte, error) {
	s.mu.Lock()
	s.order = append(s.order, messageID)
	s.mu.Unlock()
	if messageID == "low-1" {
		close(s.started)
		<-s.release
	}
	return []byte(messageID), nil
}

func TestScheduledSourcePrioritizesHighQueue(t *testing.T) {
	// Deterministic rather than sleep-timed (the sleep version failed about
	// 1 run in 10): low-1 holds the only worker until low-2 and high-1 are
	// both provably queued, then the worker must take high-1 first.
	src := &gatedSource{started: make(chan struct{}), release: make(chan struct{})}
	scheduler := NewScheduledSource(context.Background(), src, 1, 8)

	done := make(chan struct{}, 3)
	fetch := func(id string, p stream.FetchPriority) {
		_, _ = scheduler.BodyPriority(context.Background(), id, p)
		done <- struct{}{}
	}
	go fetch("low-1", stream.PriorityBackground)
	<-src.started
	go fetch("low-2", stream.PriorityBackground)
	go fetch("high-1", stream.PriorityInteractive)
	deadline := time.Now().Add(5 * time.Second)
	for {
		hi, _, lo := scheduler.QueueDepths()
		if hi >= 1 && lo >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("requests never queued: interactive=%d background=%d", hi, lo)
		}
		time.Sleep(time.Millisecond)
	}
	close(src.release)

	for i := 0; i < 3; i++ {
		<-done
	}

	src.mu.Lock()
	defer src.mu.Unlock()
	if len(src.order) != 3 {
		t.Fatalf("unexpected order %#v", src.order)
	}
	if src.order[0] != "low-1" || src.order[1] != "high-1" || src.order[2] != "low-2" {
		t.Fatalf("unexpected order %#v", src.order)
	}
}

// startTrackingSource records when Body is first CALLED (not when it
// returns) for each messageID, so a test can prove a request started
// promptly even if the fake source itself is artificially slow to complete.
type startTrackingSource struct {
	mu      sync.Mutex
	started map[string]time.Time
	wait    time.Duration
}

func (s *startTrackingSource) Body(ctx context.Context, messageID string) ([]byte, error) {
	s.mu.Lock()
	if s.started == nil {
		s.started = make(map[string]time.Time)
	}
	s.started[messageID] = time.Now()
	s.mu.Unlock()
	time.Sleep(s.wait)
	return []byte(messageID), nil
}

func (s *startTrackingSource) startedAt(messageID string) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.started[messageID]
	return t, ok
}

// TestScheduledSourceBackgroundLaneNotBlockedByForeground guards the fix:
// calibration/health-check (low priority) must get its own dedicated worker
// lane, never blocked behind a busy foreground (high/medium) lane. With a
// single shared worker (the pre-fix behaviour), a
// long-running high-priority fetch would starve a concurrently-issued
// low-priority one until the worker freed up; with a dedicated background
// lane, the low-priority fetch starts immediately regardless.
func TestScheduledSourceBackgroundLaneNotBlockedByForeground(t *testing.T) {
	src := &startTrackingSource{wait: 200 * time.Millisecond}
	// One interactive worker (kept busy for 200ms by "high-1"), one read-ahead
	// worker, one dedicated background worker.
	scheduler := NewScheduledSourceLanes(context.Background(), src, 1, 1, 1, 8)

	testStart := time.Now()
	go func() {
		_, _ = scheduler.BodyPriority(context.Background(), "high-1", stream.PriorityInteractive)
	}()
	time.Sleep(10 * time.Millisecond) // let high-1 claim the sole foreground worker

	done := make(chan struct{})
	go func() {
		_, _ = scheduler.BodyPriority(context.Background(), "low-1", stream.PriorityBackground)
		close(done)
	}()
	<-done

	startedAt, ok := src.startedAt("low-1")
	if !ok {
		t.Fatal("low-1 never started")
	}
	if d := startedAt.Sub(testStart); d > 100*time.Millisecond {
		t.Fatalf("expected background fetch to START promptly via its own lane, started %v after test began (foreground worker was busy for 200ms)", d)
	}
}

// TestScheduledSourceInteractiveLaneNotBlockedByReadAhead guards a real
// production incident (2026-08-10, Venom: Let There Be Carnage): interactive
// and read-ahead used to share one "foreground" worker pool, with priority
// ordering (high checked before medium) as the only protection -- which only
// helps a request still queued, not one that arrives after every worker in
// the shared pool is already mid-fetch. A read-ahead burst busy long enough
// left a new interactive fetch nothing to preempt, so it queued behind it
// same as low priority used to queue behind foreground before the
// background lane split. Interactive now gets its own dedicated lane that
// read-ahead saturation can never reach into.
func TestScheduledSourceInteractiveLaneNotBlockedByReadAhead(t *testing.T) {
	src := &startTrackingSource{wait: 200 * time.Millisecond}
	// One interactive worker, one read-ahead worker (kept busy for 200ms by
	// "medium-1"), one dedicated background worker (unused here).
	scheduler := NewScheduledSourceLanes(context.Background(), src, 1, 1, 1, 8)

	testStart := time.Now()
	go func() {
		_, _ = scheduler.BodyPriority(context.Background(), "medium-1", stream.PriorityReadAhead)
	}()
	time.Sleep(10 * time.Millisecond) // let medium-1 claim the sole read-ahead worker

	done := make(chan struct{})
	go func() {
		_, _ = scheduler.BodyPriority(context.Background(), "high-1", stream.PriorityInteractive)
		close(done)
	}()
	<-done

	startedAt, ok := src.startedAt("high-1")
	if !ok {
		t.Fatal("high-1 never started")
	}
	if d := startedAt.Sub(testStart); d > 100*time.Millisecond {
		t.Fatalf("expected interactive fetch to START promptly via its own lane, started %v after test began (read-ahead worker was busy for 200ms)", d)
	}
}

// TestHandleRequestProtectedLogsSlowFetch guards the observability added
// during the 2026-08-09 A/V-sync-delay investigation: a live repro showed a
// several-second stall before a fresh read served any bytes, with nothing in
// the logs pointing at which layer was slow. Every fetch passes through
// handleRequestProtected, so timing it here is the one place that can catch
// the next occurrence with an actual messageID/duration instead of a mystery.
func TestHandleRequestProtectedLogsSlowFetch(t *testing.T) {
	origLogger := slog.Default()
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(origLogger) })

	src := &orderedSource{wait: 20 * time.Millisecond}
	scheduler := NewScheduledSource(context.Background(), src, 1, 8)
	scheduler.slowFetchThreshold = 5 * time.Millisecond
	if _, err := scheduler.BodyPriority(context.Background(), "slow-1", stream.PriorityInteractive); err != nil {
		t.Fatal(err)
	}

	if got := buf.String(); !strings.Contains(got, "slow article fetch") || !strings.Contains(got, "slow-1") {
		t.Fatalf("expected a slow-fetch warning naming slow-1, got: %s", got)
	}
}

// TestHandleRequestProtectedDoesNotLogFastFetch guards against the warning
// firing on every normal, fast fetch -- it should only ever surface the
// genuinely slow ones.
func TestHandleRequestProtectedDoesNotLogFastFetch(t *testing.T) {
	origLogger := slog.Default()
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(origLogger) })

	src := &orderedSource{wait: 0}
	scheduler := NewScheduledSource(context.Background(), src, 1, 8)
	if _, err := scheduler.BodyPriority(context.Background(), "fast-1", stream.PriorityInteractive); err != nil {
		t.Fatal(err)
	}

	if got := buf.String(); strings.Contains(got, "slow article fetch") {
		t.Fatalf("did not expect a slow-fetch warning for a fast fetch, got: %s", got)
	}
}
