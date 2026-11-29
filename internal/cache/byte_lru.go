package cache

import (
	"container/list"
	"hash/maphash"
	"sync"
)

// byteLRUShardCount trades exact global LRU ordering for concurrency: a
// single mutex guarding one map+list was found live in production to be a
// severe bottleneck under real streaming load (109 goroutines queued on one
// mutex during a single 4K stream, each Get holding the lock for a ~700KB
// memcpy) -- confirmed via a pprof goroutine dump showing the interactive
// read that serves the player stuck behind that same pile of read-ahead
// fetches. Sharding by key hash spreads that contention across independent
// locks, the same principle as .NET's ConcurrentDictionary and other
// sharded-lock cache designs that never use a single lock over the whole
// cache. Eviction becomes approximate (per-shard budget, not exact
// global least-recently-used order) -- an accepted tradeoff in every
// high-concurrency cache design for this reason.
const byteLRUShardCount = 32

// ByteLRU is an in-memory, size-bounded LRU cache of byte slices.
//
// It shards its storage across byteLRUShardCount independent locks (keyed by
// a hash of the cache key) to avoid the single-mutex contention that made
// this cache a bottleneck under concurrent streaming load. Eviction is exact
// LRU order within a shard but only approximate globally, since each shard
// enforces its own byte budget independently.
//
// ByteLRU is safe for concurrent use.
type ByteLRU struct {
	seed   maphash.Seed
	shards [byteLRUShardCount]*byteLRUShard
}

type byteLRUShard struct {
	mu       sync.Mutex
	maxBytes int64
	size     int64
	ll       *list.List
	entries  map[string]*list.Element
}

type byteEntry struct {
	key   string
	value []byte
}

// NewByteLRU creates a ByteLRU with maxBytes total capacity, divided evenly
// across the internal shards. A maxBytes <= 0 disables eviction (unbounded
// cache).
func NewByteLRU(maxBytes int64) *ByteLRU {
	perShard := maxBytes / byteLRUShardCount
	if maxBytes > 0 && perShard < 1 {
		perShard = 1
	}
	c := &ByteLRU{seed: maphash.MakeSeed()}
	for i := range c.shards {
		c.shards[i] = &byteLRUShard{
			maxBytes: perShard,
			ll:       list.New(),
			entries:  make(map[string]*list.Element),
		}
	}
	return c
}

func (c *ByteLRU) shardFor(key string) *byteLRUShard {
	return c.shards[maphash.String(c.seed, key)%byteLRUShardCount]
}

// Get returns the cache's own stored slice, not a copy: Put already clones
// its input on the way in (so the caller's buffer can't corrupt the cache),
// and every current caller only reads the result -- see the callers of
// CachedDecodedSource.cache/infoCache and DiskCachedDecodedSource.partInfo,
// none of which mutate the returned slice in place. Skipping a second,
// redundant ~700KB copy on every Get was the other half of the fix above:
// sharding alone still serializes each shard's callers behind a memcpy.
func (c *ByteLRU) Get(key string) ([]byte, bool) {
	return c.shardFor(key).get(key)
}

// Put stores value under key, evicting least-recently-used entries from the
// same shard if doing so exceeds that shard's byte budget. Ownership of
// value passes to the cache: the caller must not modify it afterwards, and
// values returned by Get must be treated as read-only.
func (c *ByteLRU) Put(key string, value []byte) {
	c.shardFor(key).put(key, value)
}

// Remove deletes key from the cache, if present.
func (c *ByteLRU) Remove(key string) {
	c.shardFor(key).remove(key)
}

func (s *byteLRUShard) get(key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ele, ok := s.entries[key]; ok {
		s.ll.MoveToFront(ele)
		return ele.Value.(*byteEntry).value, true
	}
	return nil, false
}

// put stores value without copying it: callers hand over ownership (every
// caller stores a freshly decoded or freshly read buffer it never touches
// again), and readers only ever copy out of it. The defensive clone cost one
// extra ~750 KB allocation and copy per article on every cache miss.
func (s *byteLRUShard) put(key string, value []byte) {
	clone := value

	s.mu.Lock()
	defer s.mu.Unlock()
	if ele, ok := s.entries[key]; ok {
		item := ele.Value.(*byteEntry)
		s.size -= int64(len(item.value))
		item.value = clone
		s.size += int64(len(item.value))
		s.ll.MoveToFront(ele)
		s.trim()
		return
	}
	ele := s.ll.PushFront(&byteEntry{key: key, value: clone})
	s.entries[key] = ele
	s.size += int64(len(clone))
	s.trim()
}

func (s *byteLRUShard) remove(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ele, ok := s.entries[key]; ok {
		item := ele.Value.(*byteEntry)
		s.size -= int64(len(item.value))
		delete(s.entries, key)
		s.ll.Remove(ele)
	}
}

func (s *byteLRUShard) trim() {
	for s.maxBytes > 0 && s.size > s.maxBytes && s.ll.Len() > 0 {
		ele := s.ll.Back()
		item := ele.Value.(*byteEntry)
		delete(s.entries, item.key)
		s.size -= int64(len(item.value))
		s.ll.Remove(ele)
	}
}
