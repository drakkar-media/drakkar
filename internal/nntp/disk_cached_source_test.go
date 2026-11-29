package nntp

import (
	"bytes"
	"context"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/drakkar-media/drakkar/internal/yenc"
)

type countingBodySource struct {
	body  []byte
	calls atomic.Int32
}

func (s *countingBodySource) Body(ctx context.Context, messageID string) ([]byte, error) {
	s.calls.Add(1)
	return s.body, nil
}

func TestDiskCachedDecodedSourceCaches(t *testing.T) {
	src := &countingBodySource{body: []byte("=ybegin line=128 size=5 name=test\r\n" + encode([]byte("hello")) + "\r\n=yend size=5\r\n")}
	cache := NewDiskCachedDecodedSource(src, t.TempDir(), 1024)
	t.Cleanup(cache.Flush)
	for range 2 {
		got, err := cache.DecodedBody(context.Background(), "<msg1>")
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "hello" {
			t.Fatalf("got %q", string(got))
		}
	}
	if src.calls.Load() != 1 {
		t.Fatalf("expected 1 fetch, got %d", src.calls.Load())
	}
}

// TestDiskCachedDecodedSourceInvalidateCachedForcesRefetch guards the
// self-heal path: a cached entry that turned out to hold the wrong article
// must actually be forgotten (not just shadowed), so the next call goes back
// to the source instead of replaying the same bad bytes forever -- the exact
// gap that let a single bad fetch permanently poison a file in production
// (2026-08-23).
func TestDiskCachedDecodedSourceInvalidateCachedForcesRefetch(t *testing.T) {
	src := &countingBodySource{body: []byte("=ybegin line=128 size=5 name=test\r\n" + encode([]byte("hello")) + "\r\n=yend size=5\r\n")}
	cache := NewDiskCachedDecodedSource(src, t.TempDir(), 1024)
	t.Cleanup(cache.Flush)
	if _, err := cache.DecodedBody(context.Background(), "<msg1>"); err != nil {
		t.Fatal(err)
	}
	if src.calls.Load() != 1 {
		t.Fatalf("expected 1 fetch before invalidate, got %d", src.calls.Load())
	}
	cache.InvalidateCached("<msg1>")
	if _, err := cache.DecodedBody(context.Background(), "<msg1>"); err != nil {
		t.Fatal(err)
	}
	if src.calls.Load() != 2 {
		t.Fatalf("expected a fresh fetch after InvalidateCached, got %d total fetches", src.calls.Load())
	}
}

// TestDiskCachedDecodedSourceInvalidateCachedNeverCachedKeyIsNoop confirms
// invalidating a key that was never fetched (or already evicted) is a safe
// no-op rather than a panic.
func TestDiskCachedDecodedSourceInvalidateCachedNeverCachedKeyIsNoop(t *testing.T) {
	cache := NewDiskCachedDecodedSource(&countingBodySource{}, t.TempDir(), 1024)
	t.Cleanup(cache.Flush)
	cache.InvalidateCached("<never-fetched>")
}

// TestDiskCachedDecodedSourceBoundsDecodeConcurrency guards against
// unbounded concurrent yEnc decodes: the rapidyenc/CGO decoder isn't
// preemptible mid-call the way pure-Go code is, so many concurrent decodes
// (one per in-flight segment fetch, which can be 30+ for a single
// high-bitrate stream) can starve the Go scheduler of OS threads for
// unrelated work -- confirmed in production causing the app to fail its own
// health check under load. decodeArticle must serialize through decodeSem,
// sized to runtime.NumCPU(), independent of fetch parallelism.
func TestDiskCachedDecodedSourceBoundsDecodeConcurrency(t *testing.T) {
	src := &countingBodySource{body: []byte("=ybegin line=128 size=5 name=test\r\n" + encode([]byte("hello")) + "\r\n=yend size=5\r\n")}
	cache := NewDiskCachedDecodedSource(src, t.TempDir(), 1024)
	t.Cleanup(cache.Flush)
	if cap(cache.decodeSem) != runtime.NumCPU() {
		t.Fatalf("expected decodeSem capacity %d, got %d", runtime.NumCPU(), cap(cache.decodeSem))
	}

	// Track observed concurrency directly: fill the semaphore, then confirm
	// one more acquire attempt genuinely blocks until a slot is released,
	// rather than just trusting the channel's capacity in isolation.
	held := 0
	for held < cap(cache.decodeSem) {
		cache.decodeSem <- struct{}{}
		held++
	}
	acquired := make(chan struct{})
	go func() {
		cache.decodeSem <- struct{}{}
		close(acquired)
	}()
	select {
	case <-acquired:
		t.Fatal("acquired a slot while decodeSem was already full")
	case <-time.After(50 * time.Millisecond):
	}
	<-cache.decodeSem // release one slot
	select {
	case <-acquired:
	case <-time.After(time.Second):
		t.Fatal("waiting acquire did not proceed after a slot was released")
	}
	for i := 0; i < held; i++ {
		<-cache.decodeSem
	}

	// Confirm decodeArticle itself still works correctly under concurrent load.
	var wg sync.WaitGroup
	for i := 0; i < runtime.NumCPU()*3; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			decoded, _, err := cache.decodeArticle(context.Background(), src.body)
			if err != nil {
				t.Errorf("decode %d: %v", n, err)
				return
			}
			if string(decoded) != "hello" {
				t.Errorf("decode %d: got %q", n, string(decoded))
			}
		}(i)
	}
	wg.Wait()
}

// TestDiskCachedDecodedSourceLogsDecodeSemContention guards the observability
// added during the 2026-08-09 A/V-sync-delay investigation: the scheduler's
// own slow-fetch warning times fetch+decode together and can't tell a slow
// NNTP fetch apart from queuing here for a decodeSem slot. This proves the
// warning actually fires when decodeArticle genuinely has to wait, so the
// next live occurrence can be attributed to one or the other.
func TestDiskCachedDecodedSourceLogsDecodeSemContention(t *testing.T) {
	origLogger := slog.Default()
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(origLogger) })

	src := &countingBodySource{body: []byte("=ybegin line=128 size=5 name=test\r\n" + encode([]byte("hello")) + "\r\n=yend size=5\r\n")}
	cache := NewDiskCachedDecodedSource(src, t.TempDir(), 1024)
	t.Cleanup(cache.Flush)
	cache.decodeSemWaitThreshold = 20 * time.Millisecond

	// Fill every decodeSem slot so the next acquire genuinely has to wait.
	held := 0
	for held < cap(cache.decodeSem) {
		cache.decodeSem <- struct{}{}
		held++
	}
	go func() {
		time.Sleep(40 * time.Millisecond)
		<-cache.decodeSem // release one slot so the blocked call below can proceed
	}()

	if _, _, err := cache.decodeArticle(context.Background(), src.body); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < held-1; i++ {
		<-cache.decodeSem
	}

	if got := buf.String(); !strings.Contains(got, "decode semaphore contention") {
		t.Fatalf("expected a decode-semaphore-contention warning, got: %s", got)
	}
}

// TestDiskCachedDecodedSourceDoesNotLogWithoutContention guards against the
// warning firing on every normal decode -- it should only surface genuine
// semaphore contention.
func TestDiskCachedDecodedSourceDoesNotLogWithoutContention(t *testing.T) {
	origLogger := slog.Default()
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(origLogger) })

	src := &countingBodySource{body: []byte("=ybegin line=128 size=5 name=test\r\n" + encode([]byte("hello")) + "\r\n=yend size=5\r\n")}
	cache := NewDiskCachedDecodedSource(src, t.TempDir(), 1024)
	t.Cleanup(cache.Flush)

	if _, _, err := cache.decodeArticle(context.Background(), src.body); err != nil {
		t.Fatal(err)
	}

	if got := buf.String(); strings.Contains(got, "decode semaphore contention") {
		t.Fatalf("did not expect a decode-semaphore-contention warning for an uncontended decode, got: %s", got)
	}
}

func TestDiskCachedDecodedSourceReturnsPartInfo(t *testing.T) {
	src := &countingBodySource{body: []byte("=ybegin line=128 size=10 name=test\r\n=ypart begin=11 end=15\r\n" + encode([]byte("hello")) + "\r\n=yend size=5\r\n")}
	cache := NewDiskCachedDecodedSource(src, t.TempDir(), 1024)
	t.Cleanup(cache.Flush)
	got, info, err := cache.DecodedBodyInfo(context.Background(), "<msg1>")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello" {
		t.Fatalf("got %q", string(got))
	}
	if !info.Valid() || info.Begin != 11 || info.End != 15 || info.DecodedStart() != 10 {
		t.Fatalf("unexpected part info %+v", info)
	}
}

func TestDiskCachedDecodedSourceBackfillsPartInfoFromRawWhenDiskHit(t *testing.T) {
	src := &countingBodySource{body: []byte("=ybegin line=128 size=10 name=test\r\n=ypart begin=11 end=15\r\n" + encode([]byte("hello")) + "\r\n=yend size=5\r\n")}
	cache := NewDiskCachedDecodedSource(src, t.TempDir(), 1024)
	t.Cleanup(cache.Flush)
	if err := cache.cache.Put("<msg1>", []byte("hello")); err != nil {
		t.Fatal(err)
	}
	got, info, err := cache.DecodedBodyInfo(context.Background(), "<msg1>")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello" {
		t.Fatalf("got %q", string(got))
	}
	if info != (yenc.PartInfo{TotalSize: 10, Begin: 11, End: 15}) {
		t.Fatalf("unexpected part info %+v", info)
	}
	if src.calls.Load() != 1 {
		t.Fatalf("expected one raw backfill fetch, got %d", src.calls.Load())
	}
}

// countingStatBodySource additionally implements StatSource, matching the
// real production wiring (app.go stacks DiskCachedDecodedSource over a
// source that also implements Stat).
type countingStatBodySource struct {
	countingBodySource
	statCalls atomic.Int32
}

func (s *countingStatBodySource) Stat(ctx context.Context, messageID string) error {
	s.statCalls.Add(1)
	return nil
}

// TestDiskCachedDecodedSourceStatDoesNotRefetchOnDiskHit guards against a
// real gap found in the 2026-07-17 exhaustive audit: Stat() on a disk-cache
// hit whose in-memory partInfo companion was missing (e.g. after a process
// restart, since partInfo is in-memory only) called fillPartInfoFromRaw,
// which performs a full live article body fetch -- silently degrading the
// "quick/cheap NNTP STAT check" used as earlyChecker (a preflight gate
// before every selected-release fetch/retry) into a full download. The
// decoded body already being on disk is itself sufficient proof the article
// exists; Stat() must not fetch anything else to answer that.
func TestDiskCachedDecodedSourceStatDoesNotRefetchOnDiskHit(t *testing.T) {
	src := &countingStatBodySource{countingBodySource: countingBodySource{
		body: []byte("=ybegin line=128 size=10 name=test\r\n=ypart begin=11 end=15\r\n" + encode([]byte("hello")) + "\r\n=yend size=5\r\n"),
	}}
	cache := NewDiskCachedDecodedSource(src, t.TempDir(), 1024)
	t.Cleanup(cache.Flush)
	if err := cache.cache.Put("<msg1>", []byte("hello")); err != nil {
		t.Fatal(err)
	}
	// partInfo is intentionally left unpopulated -- simulating a process
	// that just restarted and lost its in-memory partInfo cache while the
	// on-disk decoded-body cache survived.

	if err := cache.Stat(context.Background(), "<msg1>"); err != nil {
		t.Fatal(err)
	}
	if got := src.calls.Load(); got != 0 {
		t.Fatalf("expected Stat on a disk-cache hit not to fetch the raw article body, got %d fetches", got)
	}
	if got := src.statCalls.Load(); got != 0 {
		t.Fatalf("expected Stat on a disk-cache hit not to issue a live NNTP STAT either, got %d", got)
	}
}

func encode(src []byte) string {
	out := make([]byte, 0, len(src)*2)
	for _, b := range src {
		enc := b + 42
		if enc == 0 || enc == '\n' || enc == '\r' || enc == '=' {
			out = append(out, '=')
			enc += 64
		}
		out = append(out, enc)
	}
	return string(out)
}

// After a restart the in-memory PartInfo companion is gone; a disk-cache hit
// must recover it from the file itself instead of re-downloading the article.
func TestDiskCachedDecodedSourcePartInfoSurvivesRestart(t *testing.T) {
	root := t.TempDir()
	src := &countingBodySource{body: []byte("=ybegin part=2 line=128 size=10 name=test\r\n=ypart begin=6 end=10\r\n" + encode([]byte("hello")) + "\r\n=yend size=5\r\n")}
	first := NewDiskCachedDecodedSource(src, root, 1<<20)
	_, info, err := first.DecodedBodyInfo(context.Background(), "<msg1>")
	if err != nil {
		t.Fatal(err)
	}
	if src.calls.Load() != 1 {
		t.Fatalf("expected one fetch to populate the cache, got %d", src.calls.Load())
	}

	first.Flush()
	restarted := NewDiskCachedDecodedSource(src, root, 1<<20) // fresh in-memory state, same disk
	body, info2, err := restarted.DecodedBodyInfo(context.Background(), "<msg1>")
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "hello" || info2 != info {
		t.Fatalf("restart hit returned body=%q info=%+v, want hello %+v", body, info2, info)
	}
	if src.calls.Load() != 1 {
		t.Fatalf("restart hit must not refetch the article, got %d fetches", src.calls.Load())
	}
}

func TestUnframeCachedBodyLegacyFile(t *testing.T) {
	body, _, framed := unframeCachedBody([]byte("plain body"))
	if framed || string(body) != "plain body" {
		t.Fatalf("legacy file must be returned unchanged, got framed=%v body=%q", framed, body)
	}
}
