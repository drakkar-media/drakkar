package nntp

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"
)

// Hedged playback fetches. A demand read waiting on one slow article stalls
// playback for the whole tail of that connection's latency (seconds, while
// the median is a few hundred ms). If no answer has arrived after
// hedgeDelay, the same article is requested once more on a second
// connection and the first answer wins; the loser is cancelled.
const (
	hedgeMinDelay      = 400 * time.Millisecond
	hedgeMaxConcurrent = 2  // extra connections per pool used for hedges at once
	hedgeSamples       = 32 // latency window for the median
)

type latencyWindow struct {
	mu      sync.Mutex
	samples [hedgeSamples]time.Duration
	n, next int
}

func (w *latencyWindow) add(d time.Duration) {
	w.mu.Lock()
	w.samples[w.next] = d
	w.next = (w.next + 1) % hedgeSamples
	if w.n < hedgeSamples {
		w.n++
	}
	w.mu.Unlock()
}

// delay is max(hedgeMinDelay, 2 x median of recent playback fetches).
func (w *latencyWindow) delay() time.Duration {
	w.mu.Lock()
	if w.n < 4 {
		w.mu.Unlock()
		return 2 * hedgeMinDelay
	}
	s := append([]time.Duration(nil), w.samples[:w.n]...)
	w.mu.Unlock()
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return max(hedgeMinDelay, 2*s[len(s)/2])
}

type hedgeResult struct {
	body []byte
	err  error
}

func (p *PooledSource) hedgedBody(ctx context.Context, messageID string) ([]byte, error) {
	start := time.Now()
	results := make(chan hedgeResult, 2)
	primaryCtx, cancelPrimary := context.WithCancel(ctx)
	defer cancelPrimary()
	go func() {
		session, err := p.acquire(primaryCtx)
		if err != nil {
			results <- hedgeResult{err: err}
			return
		}
		body, err := p.bodyOn(primaryCtx, session, messageID)
		results <- hedgeResult{body, err}
	}()

	timer := time.NewTimer(p.latency.delay())
	defer timer.Stop()
	hedgeCtx, cancelHedge := context.WithCancel(ctx)
	defer cancelHedge()
	hedged := false
	pending := 1
	var firstErr error
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case r := <-results:
			pending--
			if r.err == nil {
				p.latency.add(time.Since(start))
				return r.body, nil
			}
			if firstErr == nil && !errors.Is(r.err, errNoHedge) {
				firstErr = r.err
			}
			if pending == 0 {
				return nil, firstErr
			}
		case <-timer.C:
			if hedged {
				continue
			}
			hedged = true
			pending++
			// Acquiring may dial a new connection; do it off this loop so
			// the primary's answer is never held up behind a handshake.
			go func() {
				session := p.tryAcquireForHedge()
				if session == nil {
					results <- hedgeResult{err: errNoHedge}
					return
				}
				defer p.endHedge()
				body, err := p.bodyOn(hedgeCtx, session, messageID)
				results <- hedgeResult{body, err}
			}()
		}
	}
}

// errNoHedge marks a hedge that could not start (pool busy); it is not a
// fetch failure.
var errNoHedge = errors.New("hedge not started")

// tryAcquireForHedge returns an idle or newly opened session without
// waiting, or nil when the pool is busy or the hedge budget is used up --
// a hedge must never queue behind real work.
func (p *PooledSource) tryAcquireForHedge() BodySession {
	p.mu.Lock()
	if p.hedges >= hedgeMaxConcurrent {
		p.mu.Unlock()
		return nil
	}
	p.hedges++
	p.mu.Unlock()
	select {
	case s := <-p.idle:
		if time.Since(s.idleSince) <= idleTimeout {
			return s.session
		}
		_ = s.session.Close()
		p.mu.Lock()
		p.open--
		p.mu.Unlock()
		p.notifyFreed()
	default:
	}
	p.mu.Lock()
	if p.open >= p.maxOpen {
		p.hedges--
		p.mu.Unlock()
		return nil
	}
	p.open++
	p.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	session, err := p.factory(ctx)
	if err != nil {
		p.mu.Lock()
		p.open--
		p.hedges--
		p.mu.Unlock()
		p.notifyFreed()
		return nil
	}
	return session
}

func (p *PooledSource) endHedge() {
	p.mu.Lock()
	p.hedges--
	p.mu.Unlock()
}
