package nntp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/drakkar-media/drakkar/internal/stream"
)

// statPipelineDepth is how many STAT commands are written before their
// replies are read. STAT replies are one short line each, so a whole batch
// costs about one round trip instead of one per article.
const statPipelineDepth = 50

// BatchStatter checks many articles at once. results[i] is the outcome for
// ids[i]: nil (present), an error wrapping ErrArticleMissing, or another
// error when that article could not be checked.
type BatchStatter interface {
	StatMany(ctx context.Context, ids []string, priority stream.FetchPriority) []error
}

// batchSession is a BodySession that can pipeline STATs.
type batchSession interface {
	statMany(ctx context.Context, ids []string) ([]error, bool)
}

// statMany pipelines STAT commands on one connection, statPipelineDepth at
// a time. Each reply must echo its own message-id; a mismatch or I/O error
// means the connection is out of sync, so the rest of the batch fails and
// healthy=false tells the pool to discard the connection.
func (s *clientSession) statMany(ctx context.Context, ids []string) (results []error, healthy bool) {
	results = make([]error, len(ids))
	deadline := time.Now().Add(s.timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := s.conn.SetDeadline(deadline); err != nil {
		fillErr(results, 0, err)
		return results, false
	}
	stop := context.AfterFunc(ctx, func() { _ = s.conn.SetDeadline(time.Now()) })
	defer stop()

	for start := 0; start < len(ids); start += statPipelineDepth {
		end := min(start+statPipelineDepth, len(ids))
		for _, id := range ids[start:end] {
			if _, err := s.writer.WriteString("STAT " + normalizeMessageID(id) + "\r\n"); err != nil {
				fillErr(results, start, err)
				return results, false
			}
		}
		if err := s.writer.Flush(); err != nil {
			fillErr(results, start, err)
			return results, false
		}
		for i := start; i < end; i++ {
			normalized := normalizeMessageID(ids[i])
			code, text, err := readStatusLine(s.reader)
			switch {
			case err != nil:
				fillErr(results, i, err)
				return results, false
			case code == 430 || code == 423:
				results[i] = fmt.Errorf("unexpected STAT status %d: %w", code, ErrArticleMissing)
			case code != 223:
				results[i] = fmt.Errorf("unexpected STAT status %d", code)
			case !strings.Contains(text, normalized):
				fillErr(results, i, fmt.Errorf("nntp: pipelined STAT response for %s did not echo the requested message-id (got %q) -- connection desynced", normalized, text))
				return results, false
			}
		}
	}
	return results, true
}

func fillErr(results []error, from int, err error) {
	for i := from; i < len(results); i++ {
		if results[i] == nil {
			results[i] = err
		}
	}
}

// StatMany checks ids on one pooled connection (gated like StatPriority),
// pipelining when the session supports it.
func (p *PooledSource) StatMany(ctx context.Context, ids []string, priority stream.FetchPriority) []error {
	results := make([]error, len(ids))
	if p == nil || p.factory == nil {
		fillErr(results, 0, errors.New("pooled source unavailable"))
		return results
	}
	releaseGate, err := p.acquireGate(ctx, priority)
	if err != nil {
		fillErr(results, 0, err)
		return results
	}
	defer releaseGate()
	session, err := p.acquire(ctx)
	if err != nil {
		fillErr(results, 0, err)
		return results
	}
	if bs, ok := session.(batchSession); ok {
		var healthy bool
		results, healthy = bs.statMany(ctx, ids)
		if healthy {
			p.release(session)
		} else {
			p.discard(session)
		}
		return results
	}
	for i, id := range ids { // sessions without pipelining (test fakes)
		results[i] = session.Stat(ctx, id)
		if results[i] != nil && !errors.Is(results[i], ErrArticleMissing) {
			p.discard(session)
			fillErr(results, i+1, results[i])
			return results
		}
	}
	p.release(session)
	return results
}

// StatMany asks the first available provider for the whole batch, then
// re-asks the remaining providers only about the articles it reported
// missing or could not check -- the same per-article fallback StatPriority
// does, without one round trip per article.
func (s *FallbackSource) StatMany(ctx context.Context, ids []string, priority stream.FetchPriority) []error {
	results := make([]error, len(ids))
	fillErr(results, 0, errors.New("fallback source unavailable"))
	pending := make([]int, len(ids))
	for i := range pending {
		pending[i] = i
	}
	for _, source := range s.sources {
		if len(pending) == 0 || ctx.Err() != nil {
			break
		}
		name := sourceName(source)
		if !s.breaker.Allow(name) {
			for _, i := range pending {
				results[i] = fmt.Errorf("%s: %w", name, ErrProviderCircuitOpen)
			}
			continue
		}
		batch := make([]string, len(pending))
		for j, i := range pending {
			batch[j] = ids[i]
		}
		var got []error
		if bs, ok := source.Source.(BatchStatter); ok {
			got = bs.StatMany(ctx, batch, priority)
		} else {
			got = make([]error, len(batch))
			for j, id := range batch {
				got[j] = statArticle(ctx, source.Source, id, priority)
			}
		}
		var next []int
		failures := 0
		for j, i := range pending {
			results[i] = got[j]
			if got[j] != nil {
				next = append(next, i)
				if !errors.Is(got[j], ErrArticleMissing) {
					failures++
				}
			}
		}
		if ctx.Err() != nil {
			// Cancelled by the caller: the failures are ours, not the
			// provider's (see FallbackSource.BodyPriority).
		} else if failures > 0 {
			s.breaker.RecordFailure(name, got[firstNonMissing(got)])
		} else {
			s.breaker.RecordSuccess(name)
		}
		pending = next
	}
	return results
}

func firstNonMissing(errs []error) int {
	for i, err := range errs {
		if err != nil && !errors.Is(err, ErrArticleMissing) {
			return i
		}
	}
	return 0
}

// StatMany serves confirmed and provisional cached misses from the cache
// (unless ctx is a WithFreshCheck), batches the rest, and records new
// misses exactly as StatPriority does.
func (s *CachedFallbackSource) StatMany(ctx context.Context, ids []string, priority stream.FetchPriority) []error {
	results := make([]error, len(ids))
	fresh := isFreshCheck(ctx)
	var askIdx []int
	var ask []string
	provisional := map[int]bool{}
	for i, id := range ids {
		hit, confirmed := s.isMissing(id)
		if hit && (!fresh || confirmed) {
			results[i] = cachedMissError(id, confirmed)
			continue
		}
		if hit {
			provisional[i] = true
		}
		askIdx = append(askIdx, i)
		ask = append(ask, id)
	}
	if len(ask) == 0 {
		return results
	}
	got := s.inner.StatMany(ctx, ask, priority)
	for j, i := range askIdx {
		err := got[j]
		results[i] = err
		id := ids[i]
		if err == nil {
			if provisional[i] {
				s.clearMissing(id)
			}
			continue
		}
		if ttl, ok := classifyCacheableError(err); ok {
			if provisional[i] && ttl == missingArticleTTL {
				s.markMissing(id, missingArticleTTL)
			} else {
				s.markAndMaybeConfirm(id, priority, ttl)
			}
		}
	}
	return results
}

// StatMany passes batches straight to the inner source when it can batch;
// a batch holds one connection, gated by the pool's priority reservation.
func (s *ScheduledSource) StatMany(ctx context.Context, ids []string, priority stream.FetchPriority) []error {
	if bs, ok := s.source.(BatchStatter); ok {
		return bs.StatMany(ctx, ids, priority)
	}
	return statOneByOne(ctx, s, ids, priority)
}

// StatMany answers disk-cache hits locally (a cached decoded body proves
// the article exists) and batches the rest.
func (s *DiskCachedDecodedSource) StatMany(ctx context.Context, ids []string, priority stream.FetchPriority) []error {
	results := make([]error, len(ids))
	var askIdx []int
	var ask []string
	for i, id := range ids {
		if _, ok, err := s.cachedGet(id); err == nil && ok {
			continue
		}
		askIdx = append(askIdx, i)
		ask = append(ask, id)
	}
	if len(ask) == 0 {
		return results
	}
	var got []error
	if bs, ok := s.source.(BatchStatter); ok {
		got = bs.StatMany(ctx, ask, priority)
	} else {
		got = statOneByOne(ctx, s.source, ask, priority)
	}
	for j, i := range askIdx {
		results[i] = got[j]
	}
	return results
}

// StatMany answers in-memory hits locally and batches the rest.
func (s *CachedDecodedSource) StatMany(ctx context.Context, ids []string, priority stream.FetchPriority) []error {
	results := make([]error, len(ids))
	var askIdx []int
	var ask []string
	for i, id := range ids {
		if _, ok := s.cache.Get(id); ok {
			continue
		}
		askIdx = append(askIdx, i)
		ask = append(ask, id)
	}
	if len(ask) == 0 {
		return results
	}
	var got []error
	if bs, ok := s.source.(BatchStatter); ok {
		got = bs.StatMany(ctx, ask, priority)
	} else {
		got = statOneByOne(ctx, s.source, ask, priority)
	}
	for j, i := range askIdx {
		results[i] = got[j]
	}
	return results
}

// statArticle checks one article through whichever stat method src has.
func statArticle(ctx context.Context, src any, id string, priority stream.FetchPriority) error {
	switch v := src.(type) {
	case PriorityStatSource:
		return v.StatPriority(ctx, id, priority)
	case StatSource:
		return v.Stat(ctx, id)
	case ArticleSource:
		return fetchArticleStat(ctx, v, id, priority)
	default:
		return errors.New("source cannot check articles")
	}
}

func statOneByOne(ctx context.Context, src any, ids []string, priority stream.FetchPriority) []error {
	results := make([]error, len(ids))
	for i, id := range ids {
		results[i] = statArticle(ctx, src, id, priority)
	}
	return results
}
