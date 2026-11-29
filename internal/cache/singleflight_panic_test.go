package cache

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// A panicking fn must not leave its key stuck in flights: the owner and every
// waiter get an error, and the next call for the key runs a fresh fetch.
func TestSingleFlightPanicReleasesKey(t *testing.T) {
	sf := NewSingleFlight()
	entered := make(chan struct{})
	release := make(chan struct{})
	panicky := func(ctx context.Context) ([]byte, error) {
		close(entered)
		<-release
		panic("boom")
	}

	var ownerErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, ownerErr = sf.Do(context.Background(), "k", panicky)
	}()
	<-entered

	const waiters = 3
	waiterErrs := make([]error, waiters)
	for i := range waiters {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, waiterErrs[i] = sf.Do(context.Background(), "k", func(context.Context) ([]byte, error) {
				t.Error("waiter should have joined the in-flight call")
				return nil, nil
			})
		}()
	}
	time.Sleep(20 * time.Millisecond) // let waiters attach to the flight
	close(release)

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("callers wedged after fn panicked")
	}

	if ownerErr == nil || !strings.Contains(ownerErr.Error(), "panicked") {
		t.Fatalf("owner err = %v, want panic error", ownerErr)
	}
	for i, err := range waiterErrs {
		if err == nil || !strings.Contains(err.Error(), "panicked") {
			t.Fatalf("waiter %d err = %v, want panic error", i, err)
		}
	}

	data, err := sf.Do(context.Background(), "k", func(context.Context) ([]byte, error) {
		return []byte("ok"), nil
	})
	if err != nil || string(data) != "ok" {
		t.Fatalf("follow-up Do = %q, %v; want fresh fetch", data, err)
	}
}
