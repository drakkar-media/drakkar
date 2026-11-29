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
}

// NewSingleFlight creates an empty SingleFlight.
func NewSingleFlight() *SingleFlight {
	return &SingleFlight{flights: make(map[string]*flight)}
}

// Do deduplicates concurrent fetches for the same key. If a fetch is already
// in progress, the caller waits and shares the result.
//
// The underlying fetch runs with a detached (non-cancellable) context so that
// a prefetch context being cancelled by a seek does not propagate failure to
// interactive readers waiting on the same key. Callers can still cancel their
// own wait by cancelling ctx — they will receive ctx.Err() but the fetch
// continues so the result is available to any remaining waiters.
func (s *SingleFlight) Do(ctx context.Context, key string, fn FetchFunc) ([]byte, error) {
	s.mu.Lock()
	if active, ok := s.flights[key]; ok {
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-active.done:
			return active.data, active.err
		}
	}
	active := &flight{done: make(chan struct{})}
	s.flights[key] = active
	s.mu.Unlock()

	s.run(ctx, key, active, fn)
	return active.data, active.err
}

// run executes fn for active and always releases the flight, even if fn
// panics: without the deferred cleanup a panic left key in flights forever
// with done never closed, wedging every later caller for that key. The panic
// is converted into an error shared by the owner and all waiters.
func (s *SingleFlight) run(ctx context.Context, key string, active *flight, fn FetchFunc) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("singleflight: fetch panicked", "key", key, "panic", r, "stack", string(debug.Stack()))
			active.data = nil
			active.err = fmt.Errorf("singleflight: fetch for %q panicked: %v", key, r)
		}
		s.mu.Lock()
		delete(s.flights, key)
		s.mu.Unlock()
		close(active.done)
	}()
	// Use a detached context so that cancelling the owner (e.g. a prefetch
	// whose window was invalidated by a seek) does not abort the fetch and
	// poison all waiting interactive readers.
	active.data, active.err = fn(context.WithoutCancel(ctx))
}
