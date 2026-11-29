package cache

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestSingleFlightCancelsFetchWhenLastWaiterLeaves(t *testing.T) {
	sf := NewSingleFlight()
	cancelled := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	_, err := sf.Do(ctx, "k", func(fctx context.Context) ([]byte, error) {
		<-fctx.Done()
		close(cancelled)
		return nil, fctx.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("fetch was not cancelled after its only waiter left")
	}
}

func TestSingleFlightKeepsFetchForRemainingWaiter(t *testing.T) {
	sf := NewSingleFlight()
	release := make(chan struct{})
	var calls atomic.Int32
	fn := func(fctx context.Context) ([]byte, error) {
		calls.Add(1)
		select {
		case <-release:
			return []byte("ok"), nil
		case <-fctx.Done():
			return nil, fctx.Err()
		}
	}
	readAhead, cancelReadAhead := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { _, err := sf.Do(readAhead, "k", fn); first <- err }()
	time.Sleep(10 * time.Millisecond)
	second := make(chan []byte, 1)
	go func() { b, _ := sf.Do(context.Background(), "k", fn); second <- b }()
	time.Sleep(10 * time.Millisecond)
	cancelReadAhead() // the read-ahead caller gives up; the interactive one stays
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter got %v", err)
	}
	close(release)
	if got := <-second; string(got) != "ok" {
		t.Fatalf("remaining waiter got %q", got)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected one shared fetch, got %d", calls.Load())
	}
}

func TestSingleFlightStartsFreshAfterCancelledFlight(t *testing.T) {
	sf := NewSingleFlight()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _ = sf.Do(ctx, "k", func(fctx context.Context) ([]byte, error) {
		<-fctx.Done()
		return nil, fctx.Err()
	})
	got, err := sf.Do(context.Background(), "k", func(context.Context) ([]byte, error) { return []byte("fresh"), nil })
	if err != nil || string(got) != "fresh" {
		t.Fatalf("new caller joined the cancelled flight: %q %v", got, err)
	}
}
