package database

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/drakkar-media/drakkar/internal/stream"
)

func vfWithSpans(n int) *cachedVF {
	e := &cachedVF{name: "f", readerKind: "direct_nzb", spans: make([]stream.SegmentSpan, n)}
	for i := range e.spans {
		e.spans[i].MessageID = "0123456789@example"
	}
	return e
}

func TestVFLRUEvictsLeastRecentlyUsedByBytes(t *testing.T) {
	one := cachedVFCost(vfWithSpans(100))
	c := newVFLRU(one*3 + one/2) // room for exactly 3
	for id := int64(1); id <= 3; id++ {
		c.add(id, vfWithSpans(100), 0)
	}
	if _, ok := c.get(1); !ok { // touch 1 so 2 becomes LRU
		t.Fatal("expected 1 cached")
	}
	c.add(4, vfWithSpans(100), 0)
	if _, ok := c.get(2); ok {
		t.Fatal("expected LRU entry 2 evicted")
	}
	for _, id := range []int64{1, 3, 4} {
		if _, ok := c.get(id); !ok {
			t.Fatalf("expected %d cached", id)
		}
	}
	if c.bytes > c.maxBytes || c.len() != 3 {
		t.Fatalf("bytes=%d max=%d len=%d", c.bytes, c.maxBytes, c.len())
	}
	// Re-adding an existing id must not double-count its cost.
	c.add(4, vfWithSpans(100), 0)
	if c.len() != 3 || c.bytes != one*3 {
		t.Fatalf("re-add miscounted: len=%d bytes=%d want %d", c.len(), c.bytes, one*3)
	}
}

func TestVFLRUSkipsOversizedAndStaleGeneration(t *testing.T) {
	c := newVFLRU(cachedVFCost(vfWithSpans(10)))
	c.add(1, vfWithSpans(10), 0)
	c.add(2, vfWithSpans(1000), 0) // bigger than whole budget
	if _, ok := c.get(2); ok {
		t.Fatal("oversized entry must not be cached")
	}
	if _, ok := c.get(1); !ok {
		t.Fatal("oversized entry must not flush others")
	}
	gen := c.generation()
	c.purge()
	if c.len() != 0 || c.bytes != 0 {
		t.Fatal("purge must clear")
	}
	c.add(3, vfWithSpans(1), gen) // load started before purge
	if _, ok := c.get(3); ok {
		t.Fatal("pre-purge load must not repopulate cache")
	}
}

func withFakeVFLoader(t *testing.T, fn func(db *DB, ctx context.Context, id int64) (*cachedVF, error)) {
	t.Helper()
	orig := loadVFEntry
	loadVFEntry = fn
	t.Cleanup(func() { loadVFEntry = orig })
}

func TestLoadVFCacheSingleflightsConcurrentMisses(t *testing.T) {
	var loads atomic.Int32
	release := make(chan struct{})
	withFakeVFLoader(t, func(_ *DB, _ context.Context, id int64) (*cachedVF, error) {
		loads.Add(1)
		<-release
		return vfWithSpans(5), nil
	})
	db := &DB{}
	var wg sync.WaitGroup
	results := make([]*cachedVF, 32)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			e, err := db.loadVFCache(context.Background(), 7)
			if err != nil {
				t.Error(err)
			}
			results[i] = e
		}(i)
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	if n := loads.Load(); n != 1 {
		t.Fatalf("expected 1 load, got %d", n)
	}
	for _, r := range results {
		if r != results[0] {
			t.Fatal("expected all callers to share one entry")
		}
	}
	if _, err := db.loadVFCache(context.Background(), 7); err != nil || loads.Load() != 1 {
		t.Fatalf("expected cache hit, loads=%d err=%v", loads.Load(), err)
	}
}

func TestLoadVFCacheCallerCancelDoesNotFailOthers(t *testing.T) {
	release := make(chan struct{})
	withFakeVFLoader(t, func(_ *DB, ctx context.Context, _ int64) (*cachedVF, error) {
		select {
		case <-release:
			return vfWithSpans(1), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	db := &DB{}
	ctx1, cancel1 := context.WithCancel(context.Background())
	errc := make(chan error, 2)
	go func() { _, err := db.loadVFCache(ctx1, 9); errc <- err }()
	go func() { _, err := db.loadVFCache(context.Background(), 9); errc <- err }()
	time.Sleep(30 * time.Millisecond)
	cancel1()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled caller to return context.Canceled, got %v", err)
	}
	close(release)
	if err := <-errc; err != nil {
		t.Fatalf("other caller must still succeed, got %v", err)
	}
}

func TestLoadVFCacheInvalidateDuringLoadDropsStaleResult(t *testing.T) {
	var loads atomic.Int32
	release := make(chan struct{})
	withFakeVFLoader(t, func(_ *DB, _ context.Context, _ int64) (*cachedVF, error) {
		if loads.Add(1) == 1 {
			<-release
		}
		return vfWithSpans(1), nil
	})
	db := &DB{}
	done := make(chan struct{})
	go func() { _, _ = db.loadVFCache(context.Background(), 3); close(done) }()
	time.Sleep(30 * time.Millisecond)
	db.InvalidateVFCacheForNZBFile(0)
	// A post-invalidation caller must start a fresh load, not join the stale one.
	if _, err := db.loadVFCache(context.Background(), 3); err != nil {
		t.Fatal(err)
	}
	close(release)
	<-done
	if n := loads.Load(); n != 2 {
		t.Fatalf("expected 2 loads, got %d", n)
	}
}

func TestLoadVFCachePanicBecomesError(t *testing.T) {
	withFakeVFLoader(t, func(*DB, context.Context, int64) (*cachedVF, error) { panic("boom") })
	db := &DB{}
	if _, err := db.loadVFCache(context.Background(), 1); err == nil {
		t.Fatal("expected error from panicking loader")
	}
}
