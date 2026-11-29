package nntp

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/drakkar-media/drakkar/internal/cache"
	"github.com/drakkar-media/drakkar/internal/metrics"
	"github.com/drakkar-media/drakkar/internal/stream"
	"github.com/drakkar-media/drakkar/internal/yenc"
)

// defaultDecodeSemWaitThreshold is how long decodeArticle may wait to
// acquire a decodeSem slot before logging it as suspiciously slow.
//
// Added during the 2026-08-09 A/V-sync-delay investigation: the scheduler's
// own slow-fetch warning (see scheduler.go) times fetch+decode together, so
// it can't distinguish an NNTP-side stall from queuing here -- and decodeSem
// is deliberately capped at NumCPU (see the field comment on
// DiskCachedDecodedSource), while a single active stream's read-ahead can
// burst up to its full connection-budget share (e.g. 20 concurrent fetches
// against an 8-core box), all funneling through this same semaphore. That's
// a real, mechanistically plausible source of multi-second tail latency for
// the last requests in a burst even though nothing is actually failing or
// even network-slow -- this pinpoints whether that theory is correct the
// next time the scheduler's warning fires.
const defaultDecodeSemWaitThreshold = 500 * time.Millisecond

// DiskCachedDecodedSource wraps an ArticleSource with a disk-backed LRU cache
// of decoded article bodies, an in-memory companion cache of their yEnc
// PartInfo headers, and singleflight coalescing of concurrent fetches for the
// same messageID.
//
// Decoding is additionally bounded by decodeSem (see its field comment) so
// that many concurrent segment fetches don't translate into an unbounded
// number of concurrent CGO yEnc decodes.
//
// DiskCachedDecodedSource is safe for concurrent use.
type DiskCachedDecodedSource struct {
	source       ArticleSource
	cache        *cache.FileCache
	singleflight *cache.SingleFlight
	// partInfo companions the on-disk decoded body cache, which has no size
	// cap of its own (bounded by maxBytes on disk, not entry count) — an
	// unbounded map here would otherwise grow forever across a long-running
	// process. Bounded the same way as CachedDecodedSource's infoCache.
	partInfo *cache.ByteLRU
	// decodeSem bounds how many yEnc decodes run at once, independent of how
	// many segment fetches are in flight (which can be much higher -- e.g.
	// 30 for a single high-bitrate read-ahead stream). The rapidyenc/CGO
	// decoder isn't preemptible mid-call the way pure-Go code is: a goroutine
	// in a CGO call ties up its OS thread for the duration, so many
	// concurrent decodes can starve the Go scheduler of threads for
	// unrelated work (including the HTTP health-check handler) even though
	// each individual decode is fast. Confirmed in production: streaming a
	// ~47 Mbps 4K remux at 30x fetch parallelism drove sustained 400-600%
	// CPU and made the app fail its own health check under load. Decoding
	// itself is CPU-bound and fast, so bounding it to NumCPU lets fetches
	// stay highly concurrent (I/O-bound, cheap to leave in flight) while
	// capping how many CPU-bound CGO calls compete for OS threads at once.
	decodeSem chan struct{}

	// decodeSemWaitThreshold is a per-instance field (not a package-level
	// var) for the same cross-test-race reason as ScheduledSource's
	// slowFetchThreshold -- see that field's comment in scheduler.go.
	decodeSemWaitThreshold time.Duration

	// writes feeds the write-behind disk writer (see writeBehind).
	writerOnce sync.Once
	writes     chan diskWrite
	inflight   sync.WaitGroup
	pendingMu  sync.Mutex
	pending    map[string]diskWrite
	// writing is the key being written right now; invalidatedWhileWriting
	// tells the writer to remove it again once it has landed.
	writing                 string
	invalidatedWhileWriting bool
}

// NewDiskCachedDecodedSource creates a DiskCachedDecodedSource backed by a
// disk cache rooted at root and bounded at maxBytes. The decode semaphore is
// sized to runtime.NumCPU regardless of maxBytes or fetch concurrency.
//
// If a FileCache was registered for root via ShareFileCache, that shared
// instance is used instead of a fresh one (maxBytes is then ignored).
func NewDiskCachedDecodedSource(source ArticleSource, root string, maxBytes int64) *DiskCachedDecodedSource {
	fileCache := sharedFileCacheFor(root)
	if fileCache == nil {
		fileCache = cache.NewFileCache(root, maxBytes)
	}
	return &DiskCachedDecodedSource{
		source:                 source,
		cache:                  fileCache,
		singleflight:           cache.NewSingleFlight(),
		partInfo:               cache.NewByteLRU(infoCacheMaxBytes),
		decodeSem:              make(chan struct{}, runtime.NumCPU()),
		decodeSemWaitThreshold: defaultDecodeSemWaitThreshold,
	}
}

// DecodedBody fetches messageID's decoded body at interactive priority; see
// DecodedBodyInfoPriority.
func (s *DiskCachedDecodedSource) DecodedBody(ctx context.Context, messageID string) ([]byte, error) {
	return s.DecodedBodyPriority(ctx, messageID, stream.PriorityInteractive)
}

// DecodedBodyPriority fetches messageID's decoded body, discarding the
// PartInfo that DecodedBodyInfoPriority also computes.
func (s *DiskCachedDecodedSource) DecodedBodyPriority(ctx context.Context, messageID string, priority stream.FetchPriority) ([]byte, error) {
	body, _, err := s.DecodedBodyInfoPriority(ctx, messageID, priority)
	return body, err
}

// DecodedBodyInfo fetches messageID's decoded body and PartInfo at
// interactive priority; see DecodedBodyInfoPriority.
func (s *DiskCachedDecodedSource) DecodedBodyInfo(ctx context.Context, messageID string) ([]byte, yenc.PartInfo, error) {
	return s.DecodedBodyInfoPriority(ctx, messageID, stream.PriorityInteractive)
}

// DecodedBodyInfoPriority returns messageID's decoded body and yEnc PartInfo,
// serving both from cache when possible.
//
// On a disk-cache hit, the body is returned immediately; if the in-memory
// PartInfo companion entry is missing (e.g. after a process restart, since it
// is never persisted to disk) it is recovered via fillPartInfoFromRaw. On a
// miss, the fetch/decode runs through singleflight so concurrent callers for
// the same messageID share one underlying NNTP fetch and one decode.
func (s *DiskCachedDecodedSource) DecodedBodyInfoPriority(ctx context.Context, messageID string, priority stream.FetchPriority) ([]byte, yenc.PartInfo, error) {
	if s == nil || s.source == nil {
		return nil, yenc.PartInfo{}, errors.New("disk cached source unavailable")
	}
	if data, ok, err := s.cachedGet(messageID); err == nil && ok {
		metrics.M.CacheHits.Add(1)
		body, info, framed := unframeCachedBody(data)
		if framed {
			s.storePartInfo(messageID, info)
			return body, info, nil
		}
		if info, ok := s.lookupPartInfo(messageID); ok {
			return body, info, nil
		}
		return s.fillPartInfoFromRaw(ctx, messageID, priority, body)
	} else if err != nil {
		return nil, yenc.PartInfo{}, err
	}
	metrics.M.CacheMisses.Add(1)
	value, err := s.singleflight.Do(ctx, messageID, func(ctx context.Context) ([]byte, error) {
		if data, ok, err := s.cachedGet(messageID); err == nil && ok {
			metrics.M.CacheHits.Add(1)
			body, info, framed := unframeCachedBody(data)
			if framed {
				s.storePartInfo(messageID, info)
			}
			return body, nil
		} else if err != nil {
			return nil, err
		}
		var (
			raw []byte
			err error
		)
		if prioritySource, ok := s.source.(PriorityArticleSource); ok {
			raw, err = prioritySource.BodyPriority(ctx, messageID, priority)
		} else {
			raw, err = s.source.Body(ctx, messageID)
		}
		if err != nil {
			return nil, err
		}
		decoded, info, err := s.decodeArticle(ctx, raw)
		if err != nil {
			return nil, err
		}
		// The PartInfo travels with the body on disk, so a hit after a
		// restart no longer re-downloads the whole article just to re-parse
		// its yEnc header (the in-memory companion cache is lost on restart).
		s.writeBehind(messageID, cachedBodyFrame(info), decoded)
		s.storePartInfo(messageID, info)
		return decoded, nil
	})
	if err != nil {
		return nil, yenc.PartInfo{}, err
	}
	if info, ok := s.lookupPartInfo(messageID); ok {
		return value, info, nil
	}
	return s.fillPartInfoFromRaw(ctx, messageID, priority, value)
}

// fillPartInfoFromRaw recovers messageID's yEnc PartInfo when a disk-cache
// hit yielded a decoded body but no in-memory PartInfo companion entry (the
// companion cache is never persisted, so this happens on every disk-cache hit
// following a process restart). It refetches the raw article solely to
// re-parse its yEnc header; decoded is returned unchanged even if the refetch
// fails, falling back to estimated offsets rather than failing the caller.
func (s *DiskCachedDecodedSource) fillPartInfoFromRaw(ctx context.Context, messageID string, priority stream.FetchPriority, decoded []byte) ([]byte, yenc.PartInfo, error) {
	raw, err := s.fetchRaw(ctx, messageID, priority)
	if err != nil {
		// The decoded body already came from disk cache and is still
		// returned — this refetch is only to recover yEnc header info lost
		// across a process restart (partInfo is in-memory only). Log so a
		// persistently failing refetch (e.g. dead provider) is visible
		// instead of silently degrading every disk-cache hit to estimated
		// offsets with no signal.
		slog.Warn("nntp: could not refetch article for part-info enrichment; using estimated offsets", "messageID", messageID, "err", err)
		return decoded, yenc.PartInfo{}, nil
	}
	info, _ := yenc.ParsePartInfo(raw)
	s.storePartInfo(messageID, info)
	return decoded, info, nil
}

// decodeArticle runs the yEnc decode under decodeSem -- see the field comment
// on DiskCachedDecodedSource for why this needs its own, smaller concurrency
// bound separate from fetch parallelism.
func (s *DiskCachedDecodedSource) decodeArticle(ctx context.Context, raw []byte) ([]byte, yenc.PartInfo, error) {
	waitStart := time.Now()
	select {
	case s.decodeSem <- struct{}{}:
	case <-ctx.Done():
		return nil, yenc.PartInfo{}, ctx.Err()
	}
	if waited := time.Since(waitStart); waited >= s.decodeSemWaitThreshold {
		slog.Warn("nntp: decode semaphore contention", "waited", waited, "rawBytes", len(raw))
	}
	defer func() { <-s.decodeSem }()
	return yenc.DecodeArticleWithInfo(raw)
}

func (s *DiskCachedDecodedSource) fetchRaw(ctx context.Context, messageID string, priority stream.FetchPriority) ([]byte, error) {
	if prioritySource, ok := s.source.(PriorityArticleSource); ok {
		return prioritySource.BodyPriority(ctx, messageID, priority)
	}
	return s.source.Body(ctx, messageID)
}

func (s *DiskCachedDecodedSource) lookupPartInfo(messageID string) (yenc.PartInfo, bool) {
	raw, ok := s.partInfo.Get(messageID)
	if !ok {
		return yenc.PartInfo{}, false
	}
	return decodePartInfo(raw)
}

func (s *DiskCachedDecodedSource) storePartInfo(messageID string, info yenc.PartInfo) {
	s.partInfo.Put(messageID, encodePartInfo(info))
}

// InvalidateCached forgets messageID's cached decoded body and PartInfo
// companion entry, if any, so the next fetch goes back to source instead of
// replaying a previously-cached result. Used when a caller has independently
// determined that a cached body doesn't actually match the article it's
// supposed to be (see the fetchRangeInfo mismatch guard in fetcher.go) --
// without this, a single bad fetch (e.g. a provider returning the wrong
// article body for a messageID with no transport-level error) would poison
// this entry on disk forever, since a cache hit is otherwise never
// re-validated against anything.
func (s *DiskCachedDecodedSource) InvalidateCached(messageID string) {
	if s == nil {
		return
	}
	s.pendingMu.Lock()
	delete(s.pending, messageID) // a queued write of the bad body is skipped
	if s.writing == messageID {
		s.invalidatedWhileWriting = true // the writer removes it after landing
	}
	s.pendingMu.Unlock()
	_ = s.cache.Remove(messageID)
	s.partInfo.Remove(messageID)
}

// Stat reports whether messageID exists, preferring the cheapest available
// signal: a disk-cache hit is itself proof of existence and is returned
// without recovering PartInfo or fetching anything further (see the inline
// comment below for why that matters to earlyChecker's preflight use of this
// path). Otherwise it defers to the wrapped source's Stat when available,
// falling back to a full decode only as a last resort.
func (s *DiskCachedDecodedSource) Stat(ctx context.Context, messageID string) error {
	if s == nil || s.source == nil {
		return errors.New("disk cached source unavailable")
	}
	if _, ok, err := s.cachedGet(messageID); err == nil && ok {
		// The decoded body already being on disk is itself proof the
		// article exists -- that's all a Stat caller needs. Don't call
		// fillPartInfoFromRaw here: its only purpose is recovering the
		// yEnc PartInfo lost across a restart (partInfo is in-memory
		// only), which no Stat caller ever observes, and doing so degrades
		// this supposedly-cheap existence check into a full live article
		// body fetch. earlyChecker (used as a preflight gate before every
		// selected-release fetch/retry) calls exactly this path, so that
		// degradation defeated the entire point of using a cheap check
		// there. A missing partInfo entry is instead filled in lazily by
		// DecodedBodyInfoPriority the next time this article is actually
		// read for playback, which already needs to hold the body in hand.
		metrics.M.CacheHits.Add(1)
		return nil
	} else if err != nil {
		return err
	}
	if statSource, ok := s.source.(StatSource); ok {
		return statSource.Stat(ctx, messageID)
	}
	_, _, err := s.DecodedBodyInfoPriority(ctx, messageID, stream.PriorityBackground)
	return err
}

// sharedFileCaches maps a cleaned cache root directory to the one FileCache
// the app uses for it (see ShareFileCache).
var sharedFileCaches sync.Map

// ShareFileCache registers fileCache as the instance every subsequent
// NewDiskCachedDecodedSource over root uses. The app creates one FileCache
// per block-cache directory and shares it between the fetch pipeline (which
// is rebuilt on every Usenet settings change), the cache stats/prune service
// and the metrics collector; separate instances over the same directory would
// each keep their own in-memory index, so stats/prune would see stale data.
func ShareFileCache(root string, fileCache *cache.FileCache) {
	sharedFileCaches.Store(filepath.Clean(root), fileCache)
}

func sharedFileCacheFor(root string) *cache.FileCache {
	if v, ok := sharedFileCaches.Load(filepath.Clean(root)); ok {
		return v.(*cache.FileCache)
	}
	return nil
}

// cachedBodyMagic prefixes disk-cache files that carry their yEnc PartInfo.
// Files written before this format have no prefix and are still read as a
// bare decoded body (a random body starting with these 8 bytes is a 2^-64
// coincidence).
var cachedBodyMagic = [8]byte{'D', 'K', 'P', 'I', 0x00, 0x01, 0xfe, 0xff}

const cachedBodyHeaderLen = len(cachedBodyMagic) + encodedPartInfoLen

func cachedBodyFrame(info yenc.PartInfo) []byte {
	buf := make([]byte, 0, cachedBodyHeaderLen)
	buf = append(buf, cachedBodyMagic[:]...)
	return append(buf, encodePartInfo(info)...)
}

// unframeCachedBody splits a disk-cache file into body and PartInfo; framed
// is false for legacy files, which are returned unchanged.
func unframeCachedBody(data []byte) (body []byte, info yenc.PartInfo, framed bool) {
	if len(data) < cachedBodyHeaderLen || [8]byte(data[:8]) != cachedBodyMagic {
		return data, yenc.PartInfo{}, false
	}
	info, ok := decodePartInfo(data[8:cachedBodyHeaderLen])
	if !ok {
		return data, yenc.PartInfo{}, false
	}
	return data[cachedBodyHeaderLen:], info, true
}

// diskWriteQueueSize bounds pending write-behind disk cache writes; past it
// writes are dropped (the RAM tier already holds the body).
const diskWriteQueueSize = 64

type diskWrite struct {
	key    string
	header []byte
	body   []byte
}

// writeBehind queues a disk-cache write instead of doing it inside the
// shared fetch: WriteFile, rename and an LRU trim with unlinks used to run
// while every waiter on that article -- including interactive playback --
// sat waiting on the disk. Queued bodies stay readable (cachedGet) until
// they are on disk.
func (s *DiskCachedDecodedSource) writeBehind(key string, header, body []byte) {
	s.writerOnce.Do(func() {
		s.writes = make(chan diskWrite, diskWriteQueueSize)
		go func() {
			for w := range s.writes {
				s.pendingMu.Lock()
				p, ok := s.pending[w.key]
				current := ok && &p.body[0] == &w.body[0]
				if current {
					s.writing, s.invalidatedWhileWriting = w.key, false
				}
				s.pendingMu.Unlock()
				if !current { // invalidated (or superseded) while queued
					s.inflight.Done()
					continue
				}
				_ = s.cache.PutParts(w.key, w.header, w.body) // no-op when the disk cache root is empty
				s.pendingMu.Lock()
				if s.invalidatedWhileWriting {
					_ = s.cache.Remove(w.key)
				}
				if p, ok := s.pending[w.key]; ok && &p.body[0] == &w.body[0] {
					delete(s.pending, w.key)
				}
				s.writing, s.invalidatedWhileWriting = "", false
				s.pendingMu.Unlock()
				s.inflight.Done()
			}
		}()
	})
	if len(body) == 0 {
		return
	}
	w := diskWrite{key: key, header: header, body: body}
	s.pendingMu.Lock()
	if s.pending == nil {
		s.pending = make(map[string]diskWrite)
	}
	s.pending[key] = w
	s.pendingMu.Unlock()
	s.inflight.Add(1)
	select {
	case s.writes <- w:
	default:
		s.inflight.Done()
		s.pendingMu.Lock()
		delete(s.pending, key)
		s.pendingMu.Unlock()
		metrics.M.CacheWriteDrops.Add(1)
	}
}

// Flush waits until every queued disk-cache write has been written.
func (s *DiskCachedDecodedSource) Flush() {
	s.inflight.Wait()
}

// cachedGet returns key's framed disk entry, including a write still
// queued in writeBehind.
func (s *DiskCachedDecodedSource) cachedGet(key string) ([]byte, bool, error) {
	s.pendingMu.Lock()
	w, ok := s.pending[key]
	invalidated := s.writing == key && s.invalidatedWhileWriting
	s.pendingMu.Unlock()
	if invalidated {
		return nil, false, nil // landing on disk right now, about to be removed
	}
	if ok {
		return append(append(make([]byte, 0, len(w.header)+len(w.body)), w.header...), w.body...), true, nil
	}
	return s.cache.Get(key)
}
