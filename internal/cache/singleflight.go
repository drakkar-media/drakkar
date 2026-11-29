package cache

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
)

// FetchFunc retrieves the data for a single SingleFlight key.
type FetchFunc func(context.Context) ([]byte, error)

// SingleFlight deduplicates concurrent fetches for the same key so that
// multiple callers requesting the same data (e.g. overlapping read-ahead
// and interactive reads for the same segment) trigger only one underlying
// fetch, with all callers sharing its result.
//
// SingleFlight is safe for concurrent use.
type SingleFlight struct {
	mu      sync.Mutex
	flights map[string]*flight
}

type flight struct {
	done chan struct{}
	data []byte
	err  error

	// waiters counts callers still waiting for this flight (owner
	// included); cancel aborts the fetch once the last one has gone.
	waiters int
	cancel  context.CancelFunc
}

// NewSingleFlight creates an empty SingleFlight.
func NewSingleFlight() *SingleFlight {
	return &SingleFlight{flights: make(map[string]*flight)}
}

// Do deduplicates concurrent fetches for the same key. If a fetch is already
// in progress, the caller waits and shares the result.
//
// The fetch runs on its own context, detached from any single caller (it
// keeps the first caller's values, such as fetch priority): a read-ahead
// caller cancelled by a seek must not fail an interactive reader waiting on
// the same key. Each caller can still stop waiting by cancelling its own
// ctx and gets ctx.Err(); once the LAST waiter has gone the fetch itself is
// cancelled, so a seek or stopped stream no longer keeps downloading every
// already-queued read-ahead article nobody will read.
func (s *SingleFlight) Do(ctx context.Context, key string, fn FetchFunc) ([]byte, error) {
	s.mu.Lock()
	active, ok := s.flights[key]
	if !ok {
		fetchCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		active = &flight{done: make(chan struct{}), cancel: cancel}
		s.flights[key] = active
		go s.run(fetchCtx, key, active, fn)
	}
	active.waiters++
	s.mu.Unlock()

	select {
	case <-active.done:
		return active.data, active.err
	case <-ctx.Done():
		s.leave(key, active)
		return nil, ctx.Err()
	}
}

// leave drops one waiter; the last one cancels the fetch and unpublishes
// the flight so a later caller starts a fresh fetch instead of joining a
// cancelled one.
func (s *SingleFlight) leave(key string, active *flight) {
	s.mu.Lock()
	defer s.mu.Unlock()
	active.waiters--
	if active.waiters > 0 {
		return
	}
	select {
	case <-active.done:
		return // finished anyway
	default:
	}
	if s.flights[key] == active {
		delete(s.flights, key)
	}
	active.cancel()
}

// run executes fn for active and always releases the flight, even if fn
// panics: without the deferred cleanup a panic left key in flights forever
// with done never closed, wedging every later caller for that key. The panic
// is converted into an error shared by all waiters.
func (s *SingleFlight) run(ctx context.Context, key string, active *flight, fn FetchFunc) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("singleflight: fetch panicked", "key", key, "panic", r, "stack", string(debug.Stack()))
			active.data = nil
			active.err = fmt.Errorf("singleflight: fetch for %q panicked: %v", key, r)
		}
		s.mu.Lock()
		if s.flights[key] == active {
			delete(s.flights, key)
		}
		s.mu.Unlock()
		active.cancel()
		close(active.done)
	}()
	active.data, active.err = fn(ctx)
}
