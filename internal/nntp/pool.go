package nntp

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/drakkar-media/drakkar/internal/observability"
	"github.com/drakkar-media/drakkar/internal/stream"
)

// ErrArticleMissing is returned by Stat on a 430 status. Note that some
// providers (including this one) also return 430 for a transient
// connection/transfer-limit throttle, not just a genuinely absent article —
// callers must not treat this as a definitive permanent-failure signal.
var ErrArticleMissing = errors.New("article missing")

// BodySession represents a single, already-authenticated NNTP connection.
//
// Implementations are not safe for concurrent use -- a session must only be
// used by whichever caller currently holds it (e.g. the pool serializes
// access by handing out one session per acquire() and requiring release()
// or discard() before it can be reused).
type BodySession interface {
	Body(ctx context.Context, messageID string) ([]byte, error)
	// Stat checks article existence without downloading the body.
	// Returns ErrArticleMissing when the server responds 430.
	Stat(ctx context.Context, messageID string) error
	Close() error
}

// SessionFactory dials and authenticates a new BodySession, typically
// ArticleClient.NewSession. PooledSource calls it whenever it needs to grow
// past its currently-open connection count.
type SessionFactory func(ctx context.Context) (BodySession, error)

// idleTimeout: close NNTP connections that have been idle for 30 seconds.
// This frees server-side resources when no playback is active and the
// background queue is quiet.
const idleTimeout = 30 * time.Second

// minWarmConns is how many connections keepWarm proactively redials in the
// background as soon as the sweep closes them, instead of leaving the pool
// at zero until the next real request pays for a fresh TCP+TLS handshake
// synchronously. Confirmed live (2026-07-25) as the dominant cause of "video
// takes a while to start again after a pause": any pause over idleTimeout
// (very easy to hit -- answering the door, a bathroom break) closed every
// connection, so resuming playback was never actually a warm resume, it was
// a full cold start every time. Deliberately small and independent of
// maxOpen/provider.MaxConnections -- this isn't about download throughput
// (that's still governed by the scheduler's foreground lane), just about
// having a couple of connections already sitting ready so the *first* read
// after a pause doesn't have to wait on a handshake. Keeping only a couple
// idle, instead of raising idleTimeout itself, preserves the original
// provider-friendly intent of the 30s sweep for the bulk of connections.
const minWarmConns = 2

// keepWarmInterval matches the sweep cadence so a connection closed by one
// sweep tick is typically replaced before the next.
const keepWarmInterval = idleTimeout / 2

type pooledSession struct {
	session   BodySession
	idleSince time.Time
}

// PooledSource maintains a bounded pool of NNTP connections to a single
// provider, reusing idle sessions across calls and dialing new ones
// on demand up to maxOpen. It owns two background goroutines for the
// lifetime of the pool (sweepLoop and keepWarmLoop) which must be stopped
// via Close when the pool is no longer needed.
//
// Safe for concurrent use.
type PooledSource struct {
	factory SessionFactory
	maxOpen int

	mu   sync.Mutex
	open int
	idle chan pooledSession
	// freed wakes a goroutine parked in acquire's wait-select when a slot is
	// closed out (discard, or a stale idle session reaped) rather than
	// handed off via idle -- acquire otherwise only wakes on idle or
	// ctx.Done(), so that capacity would go unnoticed until happenstance
	// (some other release) drained the select. Without this, a discarded
	// connection can leave an already-parked waiter blocked forever on a
	// request context that has no deadline (e.g. a FUSE/WebDAV read).
	freed chan struct{}

	// lowGate hard-caps how many connections priority < PriorityInteractive
	// callers (read-ahead, background calibration/health-check) can hold at
	// once, to maxOpen-reserved -- nil when reserved <= 0 (no gating, the
	// original flat/unweighted behaviour). See acquireGate. Mirrors
	// nzbdav-rs's prioritized_semaphore.rs low_gate: a sub-semaphore that
	// low-priority work must pass through before the shared pool, giving a
	// hard mathematical guarantee rather than merely preferential release
	// ordering (which is all the existing scheduler lanes provide -- lane
	// isolation only decides which goroutine picks up a request, not whether
	// the underlying connection it then blocks on is available).
	lowGate chan struct{}

	// hedges counts in-flight hedge requests (guarded by mu); latency feeds
	// the hedge delay (see hedge.go).
	hedges  int
	latency latencyWindow

	closed atomic.Bool

	cancel context.CancelFunc
}

// NewPooledSource creates a pool bounded at maxOpen connections (coerced to
// 1 if given <= 0) and starts its background sweep and keep-warm goroutines,
// scoped to ctx. Callers must call Close when the pool is no longer needed
// to stop those goroutines. No capacity is reserved for interactive
// priority -- equivalent to NewPooledSourceReserved with reserved=0.
func NewPooledSource(ctx context.Context, factory SessionFactory, maxOpen int) *PooledSource {
	return NewPooledSourceReserved(ctx, factory, maxOpen, 0)
}

// NewPooledSourceReserved is NewPooledSource but additionally reserves
// `reserved` connections exclusively for priority >= PriorityInteractive
// fetches: BodyPriority/StatPriority calls below that priority must first
// pass through lowGate, which never admits more than maxOpen-reserved
// concurrent holders. reserved is coerced into [0, maxOpen-1] so interactive
// traffic always keeps at least one connection and low-priority traffic is
// never starved to zero.
func NewPooledSourceReserved(ctx context.Context, factory SessionFactory, maxOpen, reserved int) *PooledSource {
	if maxOpen <= 0 {
		maxOpen = 1
	}
	if reserved < 0 {
		reserved = 0
	}
	if reserved > maxOpen-1 {
		reserved = maxOpen - 1
	}
	poolCtx, cancel := context.WithCancel(ctx)
	p := &PooledSource{
		factory: factory,
		maxOpen: maxOpen,
		// Buffer beyond maxOpen: sweepOnce drains the channel into a local
		// slice before deciding what to keep, which briefly frees slots that
		// concurrent release() calls can fill; without slack, pushing the
		// kept (non-stale) sessions back can spuriously overflow and close
		// perfectly healthy connections. See sweepOnce.
		idle:   make(chan pooledSession, maxOpen*2),
		freed:  make(chan struct{}, maxOpen),
		cancel: cancel,
	}
	if reserved > 0 {
		p.lowGate = make(chan struct{}, maxOpen-reserved)
	}
	go p.sweepLoop(poolCtx)
	go p.keepWarmLoop(poolCtx)
	return p
}

// Close permanently decommissions the pool: stops the sweep/keep-warm
// background goroutines and closes every currently idle session. Used when
// a provider is removed or replaced at runtime (e.g. a Usenet settings
// change) so the old pool's goroutines/connections don't linger forever.
// Sessions already checked out via acquire() are unaffected -- they're
// simply discarded by whichever caller currently holds them via their own
// normal release/discard path.
func (p *PooledSource) Close() {
	p.closed.Store(true)
	p.cancel()
	p.DrainIdle()
}

// DrainIdle closes every currently idle session without stopping the pool
// itself -- new acquires immediately redial. Used after a routing change
// (Direct/SOCKS5/WireGuard) so old-route connections don't linger; unlike
// Close, the pool keeps running (sweep/keep-warm continue).
func (p *PooledSource) DrainIdle() {
	for {
		select {
		case s := <-p.idle:
			_ = s.session.Close()
			p.mu.Lock()
			p.open--
			p.mu.Unlock()
			p.notifyFreed()
		default:
			return
		}
	}
}

// keepWarmLoop proactively redials up to minWarmConns connections whenever
// the pool has fewer than that open, so a real request never has to pay for
// the handshake itself. Runs independently of sweepLoop (though on a
// matching cadence) and ticks once immediately on startup rather than
// waiting a full interval, so a freshly-started process has warm connections
// ready before the first request rather than after keepWarmInterval elapses.
func (p *PooledSource) keepWarmLoop(ctx context.Context) {
	warm := minWarmConns
	if warm > p.maxOpen {
		warm = p.maxOpen
	}
	if warm <= 0 {
		return
	}
	p.keepWarmOnceProtected(ctx, warm)
	ticker := time.NewTicker(keepWarmInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.keepWarmOnceProtected(ctx, warm)
		}
	}
}

func (p *PooledSource) keepWarmOnceProtected(ctx context.Context, warm int) {
	defer observability.Recover("nntp-pool-keepwarm")
	p.keepWarmOnce(ctx, warm)
}

// keepWarmOnce reserves a slot per missing warm connection up front (under
// p.mu, mirroring acquire's own accounting) before dialing, so a burst of
// real acquire() calls racing this can't be starved past maxOpen, and a
// dial failure cleanly gives the slot back.
func (p *PooledSource) keepWarmOnce(ctx context.Context, warm int) {
	for {
		p.mu.Lock()
		if p.open >= warm || p.open >= p.maxOpen {
			p.mu.Unlock()
			return
		}
		p.open++
		p.mu.Unlock()

		session, err := p.factory(ctx)
		if err != nil {
			p.mu.Lock()
			p.open--
			p.mu.Unlock()
			// Provider unreachable or refusing connections -- don't spin;
			// the next keepWarmInterval tick will retry.
			return
		}
		p.release(session)
	}
}

// notifyFreed wakes a parked acquire() waiter after p.open is decremented
// without a session to hand off. Non-blocking: if no one is waiting (or the
// buffer is momentarily full), the signal is simply not needed right now --
// acquire() re-checks p.open < p.maxOpen every time it loops.
func (p *PooledSource) notifyFreed() {
	select {
	case p.freed <- struct{}{}:
	default:
	}
}

// sweepLoop closes connections idle longer than idleTimeout, on a period of
// idleTimeout/2. Exits when ctx is cancelled (process shutdown) instead of
// running forever, and recovers a
// panic from each individual sweep so one bad tick can't silently end the
// loop and leak idle connections for the rest of the process lifetime.
func (p *PooledSource) sweepLoop(ctx context.Context) {
	ticker := time.NewTicker(idleTimeout / 2)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.sweepOnceProtected()
		}
	}
}

func (p *PooledSource) sweepOnceProtected() {
	defer observability.Recover("nntp-pool-sweep")
	p.sweepOnce()
}

func (p *PooledSource) sweepOnce() {
	cutoff := time.Now().Add(-idleTimeout)
	var keep []pooledSession
	for {
		select {
		case s := <-p.idle:
			if s.idleSince.Before(cutoff) {
				_ = s.session.Close()
				p.mu.Lock()
				p.open--
				p.mu.Unlock()
				p.notifyFreed()
			} else {
				keep = append(keep, s)
			}
		default:
			goto done
		}
	}
done:
	for _, s := range keep {
		select {
		case p.idle <- s:
		default:
			_ = s.session.Close()
			p.mu.Lock()
			p.open--
			p.mu.Unlock()
			p.notifyFreed()
		}
	}
}

// Body acquires a pooled session at PriorityInteractive (unrestricted -- see
// BodyPriority), fetches the article body, and returns the session to the
// pool on success or discards it (closing the underlying connection) on any
// error, since an error leaves the connection's protocol state unknown.
func (p *PooledSource) Body(ctx context.Context, messageID string) ([]byte, error) {
	return p.BodyPriority(ctx, messageID, stream.PriorityInteractive)
}

// BodyPriority is Body, but priority < PriorityInteractive (read-ahead,
// background) must first pass through the pool's lowGate (see
// NewPooledSourceReserved), so such traffic can never consume more than
// maxOpen-reserved connections -- guaranteeing an interactive fetch always
// has an immediate path to a connection regardless of background load.
func (p *PooledSource) BodyPriority(ctx context.Context, messageID string, priority stream.FetchPriority) ([]byte, error) {
	if p == nil || p.factory == nil {
		return nil, errors.New("pooled source unavailable")
	}
	releaseGate, err := p.acquireGate(ctx, priority)
	if err != nil {
		return nil, err
	}
	defer releaseGate()
	if priority >= stream.PriorityInteractive {
		return p.hedgedBody(ctx, messageID)
	}
	session, err := p.acquire(ctx)
	if err != nil {
		return nil, err
	}
	return p.bodyOn(ctx, session, messageID)
}

// bodyOn fetches messageID on session and returns the session to the pool
// (or discards it when the connection can no longer be trusted).
func (p *PooledSource) bodyOn(ctx context.Context, session BodySession, messageID string) ([]byte, error) {
	body, err := session.Body(ctx, messageID)
	if err != nil {
		// A 430/423 is answered on a connection that is still in sync;
		// discarding it cost a fresh TCP+TLS+AUTHINFO handshake for every
		// missing article during playback, calibration and health checks.
		if errors.Is(err, ErrArticleMissing) && ctx.Err() == nil {
			p.release(session)
		} else {
			p.discard(session)
		}
		return nil, err
	}
	p.release(session)
	return body, nil
}

// Stat acquires a pooled session at PriorityInteractive (unrestricted -- see
// StatPriority) and checks article existence. Unlike Body, an
// ErrArticleMissing result still releases the session back to the pool
// rather than discarding it -- see the inline comment below for why.
func (p *PooledSource) Stat(ctx context.Context, messageID string) error {
	return p.StatPriority(ctx, messageID, stream.PriorityInteractive)
}

// StatPriority is Stat, gated identically to BodyPriority.
func (p *PooledSource) StatPriority(ctx context.Context, messageID string, priority stream.FetchPriority) error {
	if p == nil || p.factory == nil {
		return errors.New("pooled source unavailable")
	}
	releaseGate, err := p.acquireGate(ctx, priority)
	if err != nil {
		return err
	}
	defer releaseGate()
	session, err := p.acquire(ctx)
	if err != nil {
		return err
	}
	err = session.Stat(ctx, messageID)
	if err != nil {
		// ErrArticleMissing (430) means the article doesn't exist but the
		// connection itself is still valid — release rather than discard so we
		// don't create a new TCP+TLS handshake for every missing segment.
		if errors.Is(err, ErrArticleMissing) {
			p.release(session)
		} else {
			p.discard(session)
		}
		return err
	}
	p.release(session)
	return nil
}

// acquireGate blocks until a low-priority slot is available when priority is
// below PriorityInteractive and the pool reserves capacity (lowGate !=
// nil); interactive-priority callers always bypass the gate entirely -- the
// whole point of the reservation. Returns a release func that must be
// called exactly once, regardless of outcome.
func (p *PooledSource) acquireGate(ctx context.Context, priority stream.FetchPriority) (func(), error) {
	if p.lowGate == nil || priority >= stream.PriorityInteractive {
		return func() {}, nil
	}
	select {
	case p.lowGate <- struct{}{}:
		return func() { <-p.lowGate }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// acquire returns an idle session if one is fresh, dials a new one if the
// pool has spare capacity, or blocks until a session is released/freed or
// ctx is cancelled. Every returned session must eventually be passed to
// release or discard.
func (p *PooledSource) acquire(ctx context.Context) (BodySession, error) {
	// Check ctx before borrowing — cancelled read-ahead must not steal
	// a pooled session from an interactive reader.
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	for {
		// Drain stale idle sessions, take first fresh one.
		for {
			select {
			case s := <-p.idle:
				if time.Since(s.idleSince) > idleTimeout {
					_ = s.session.Close()
					p.mu.Lock()
					p.open--
					p.mu.Unlock()
					p.notifyFreed()
					continue
				}
				return s.session, nil
			default:
				goto noIdle
			}
		}
	noIdle:
		p.mu.Lock()
		if p.open < p.maxOpen {
			p.open++
			p.mu.Unlock()
			session, err := p.factory(ctx)
			if err != nil {
				p.mu.Lock()
				p.open--
				p.mu.Unlock()
				return nil, err
			}
			return session, nil
		}
		p.mu.Unlock()

		// All connections in use — wait for one to be returned.
		select {
		case s := <-p.idle:
			if time.Since(s.idleSince) > idleTimeout {
				_ = s.session.Close()
				p.mu.Lock()
				p.open--
				p.mu.Unlock()
				p.notifyFreed()
				// loop back: open slot freed, retry immediately
			} else {
				return s.session, nil
			}
		case <-p.freed:
			// A slot closed out elsewhere (discard, or another waiter's
			// stale reap) without a session to hand off -- loop back and
			// recheck p.open < p.maxOpen to open a fresh connection.
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// release returns session to the idle pool for reuse, or discards it if the
// idle buffer is momentarily full (the buffer is sized with slack for
// sweepOnce, so this should be rare in steady state).
func (p *PooledSource) release(session BodySession) {
	// A pool closed while this session was checked out (pipeline rebuild
	// after a settings or route change) must not take it back: nobody
	// drains the closed pool again, so it stayed connected on the old route
	// and counted against the provider's connection limit.
	if p.closed.Load() {
		p.discard(session)
		return
	}
	select {
	case p.idle <- pooledSession{session: session, idleSince: time.Now()}:
	default:
		p.discard(session)
	}
}

// discard closes session and frees its pool slot, waking any parked acquire
// waiter via notifyFreed. Used whenever a session's protocol state can no
// longer be trusted for reuse.
func (p *PooledSource) discard(session BodySession) {
	_ = session.Close()
	p.mu.Lock()
	p.open--
	p.mu.Unlock()
	p.notifyFreed()
}

// Stats returns current active and idle connection counts.
func (p *PooledSource) Stats() (active, idle int) {
	p.mu.Lock()
	active = p.open
	idle = len(p.idle)
	p.mu.Unlock()
	return
}
