package nntp

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/drakkar-media/drakkar/internal/cache"
	"github.com/drakkar-media/drakkar/internal/stream"
)

// missingArticleTTL matches the reference implementation's 24-hour cache for
// genuinely absent articles.
const missingArticleTTL = 24 * time.Hour

// throttleTTL is used for NNTP 430 responses. This provider (and others)
// returns status 430 both for "no such article" and for a transient
// connection/transfer-limit throttle — this project has hit that ambiguity
// and fixed it multiple times on the queue/download path (see policy.go's
// KeyNNTPThrottled). A short TTL means a throttled article is retried again
// soon instead of being blacklisted from streaming for a full day.
const throttleTTL = 30 * time.Second

// confirmMissingDelay spaces the single extra confirmation check
// confirmMissing performs before a 430/423 response is trusted enough to
// cache for missingArticleTTL (24h) and, via classifyCacheableError's
// callers (preflight, calibration, health checks), before it's treated as
// grounds to blocklist a release forever. Mirrors calibrate.go's
// confirmPermanentCRCMismatch, which needed the identical treatment after
// two confirmed live false positives for CRC on this same provider — this
// file's own classifyCacheableError doc comment records that 430's meaning
// has already been reversed once (ambiguous -> always-definitive) based on
// a misread pattern, so a second, independent, delayed sample is cheap
// insurance against the same class of mistake recurring here.
var confirmMissingDelay = 10 * time.Second

// confirmMissingBudget bounds confirmMissing's own detached re-check fetch.
// Generous relative to clientSession's own 30s internal timeout (client.go)
// so it never truncates a legitimate in-flight confirmation, while still
// giving this fire-and-forget goroutine its own explicit ceiling rather
// than running unbounded on context.Background().
const confirmMissingBudget = 45 * time.Second

// maxPendingConfirmations caps how many confirmMissing goroutines (sleeping
// or re-checking) may exist at once. Each background 430 used to spawn one
// unconditionally, so a burst of dead segments (e.g. preflighting a gutted
// release) created goroutines and re-fetches without bound. A dropped
// confirmation is harmless: the provisional throttleTTL mark expires and the
// next 430 for that article tries again.
const maxPendingConfirmations = 16

// CachedFallbackSource wraps FallbackSource and caches message IDs that
// recently failed, so repeated fetches for the same dead/throttled article
// are short-circuited without hitting NNTP every time.
type CachedFallbackSource struct {
	inner *FallbackSource

	mu      sync.Mutex
	missing map[string]missEntry // messageID → cached miss

	// statFlight/bodyFlight coalesce concurrent Stat/BodyPriority calls for
	// the same messageID that all miss the missing-article cache at once.
	// Without this, isMissing()+markMissing() being two separate critical
	// sections left a window where two concurrent callers (e.g. earlyChecker
	// calls from several download-worker-pool goroutines importing the same
	// selected release) could both see isMissing()==false and both issue a
	// real duplicate fetch/STAT against the NNTP provider for a
	// never-before-cached, currently-dead/throttled article. Kept as two
	// separate SingleFlight instances (rather than one shared by key) so a
	// concurrent Stat and BodyPriority for the same messageID never share a
	// flight — they call different inner methods and BodyPriority callers
	// need the actual bytes back, not a Stat-shaped (nil, err) result.
	statFlight *cache.SingleFlight
	bodyFlight *cache.SingleFlight

	// confirmPending (guarded by mu) dedups confirmMissing per messageID and,
	// via its size, enforces maxPendingConfirmations.
	confirmPending map[string]struct{}
}

// NewCachedFallbackSource wraps inner with an empty missing-article cache and
// its own statFlight/bodyFlight SingleFlight pairs.
func NewCachedFallbackSource(inner *FallbackSource) *CachedFallbackSource {
	return &CachedFallbackSource{
		inner:          inner,
		missing:        make(map[string]missEntry),
		statFlight:     cache.NewSingleFlight(),
		bodyFlight:     cache.NewSingleFlight(),
		confirmPending: make(map[string]struct{}),
	}
}

// Body fetches messageID at interactive priority; see BodyPriority.
func (s *CachedFallbackSource) Body(ctx context.Context, messageID string) ([]byte, error) {
	return s.BodyPriority(ctx, messageID, stream.PriorityInteractive)
}

// BodyPriority returns messageID's body, short-circuiting with a cached
// not-found error (without contacting inner) if it was recently classified
// as missing/throttled. Otherwise it fetches through bodyFlight so
// concurrent callers for the same messageID share one inner fetch and one
// missing-cache update.
func (s *CachedFallbackSource) BodyPriority(ctx context.Context, messageID string, priority stream.FetchPriority) ([]byte, error) {
	if hit, confirmed := s.isMissing(messageID); hit {
		return nil, cachedMissError(messageID, confirmed)
	}
	return s.bodyFlight.Do(ctx, messageID, func(ctx context.Context) ([]byte, error) {
		body, err := s.inner.BodyPriority(ctx, messageID, priority)
		if err != nil {
			if ttl, ok := classifyCacheableError(err); ok {
				s.markAndMaybeConfirm(messageID, priority, ttl)
			}
		}
		return body, err
	})
}

// Stat mirrors Stat at the default interactive priority. Equivalent to
// StatPriority with stream.PriorityInteractive.
func (s *CachedFallbackSource) Stat(ctx context.Context, messageID string) error {
	return s.StatPriority(ctx, messageID, stream.PriorityInteractive)
}

// StatPriority mirrors BodyPriority's missing-cache short-circuit and
// coalescing, but for an existence check instead of a body fetch.
//
// A ctx from WithFreshCheck skips the cached-miss short-circuit and asks the
// provider again. A fresh 430 on top of an existing provisional mark is an
// independent second sample, so it is upgraded to a confirmed miss; a fresh
// success clears the mark.
func (s *CachedFallbackSource) StatPriority(ctx context.Context, messageID string, priority stream.FetchPriority) error {
	fresh := isFreshCheck(ctx)
	hit, confirmed := s.isMissing(messageID)
	if hit && (!fresh || confirmed) {
		return cachedMissError(messageID, confirmed)
	}
	flightKey := messageID
	if fresh {
		flightKey = "fresh:" + messageID
	}
	_, err := s.statFlight.Do(ctx, flightKey, func(ctx context.Context) ([]byte, error) {
		err := s.inner.StatPriority(ctx, messageID, priority)
		switch {
		case err == nil:
			if hit {
				s.clearMissing(messageID)
			}
		default:
			if ttl, ok := classifyCacheableError(err); ok {
				if hit && ttl == missingArticleTTL {
					s.markMissing(messageID, missingArticleTTL)
				} else {
					s.markAndMaybeConfirm(messageID, priority, ttl)
				}
			}
		}
		return nil, err
	})
	return err
}

type freshCheckKey struct{}

// WithFreshCheck marks ctx so Stat calls through CachedFallbackSource
// bypass a provisional cached miss and re-ask the provider. Health checks
// use it for their independent confirmation sample.
func WithFreshCheck(ctx context.Context) context.Context {
	return context.WithValue(ctx, freshCheckKey{}, true)
}

func isFreshCheck(ctx context.Context) bool {
	v, _ := ctx.Value(freshCheckKey{}).(bool)
	return v
}

// markAndMaybeConfirm caches messageID as missing for ttl, immediately and
// synchronously, EXCEPT for the missingArticleTTL (24h, "confirmed gone")
// classification at below-interactive priority: there, a single 430/423
// sample is not trusted enough on its own to cache for a full day (and, via
// every caller downstream, to justify blocklisting a release forever) --
// see confirmMissingDelay's doc comment. This caches a short, provisional
// throttleTTL right away and hands off to confirmMissing, running in a
// detached background goroutine, to independently re-check and upgrade the
// cache entry to the full 24h TTL if confirmed.
//
// Previously the delayed re-check ran synchronously, inside the
// bodyFlight/statFlight singleflight critical section, before this
// function's caller (BodyPriority/StatPriority) could return at all.
// bodyFlight/statFlight coalesce every concurrent caller for the same
// messageID onto ONE shared call regardless of priority, so a low-priority
// caller (a background health check or read-ahead prefetch) that happened
// to be first through the door held every OTHER caller for that same
// messageID -- including a concurrent INTERACTIVE playback read -- for the
// full confirmMissingDelay plus a live re-fetch (10-40s). That defeated the
// "interactive reads fail fast" guarantee this function's own doc comment
// already promised, but only for whichever caller happened to start the
// flight; every rider on the same flight paid the delay regardless of its
// own priority. Confirmed live 2026-08-20: this is the same mechanism
// documented as a possible cause of unexplained multi-second playback
// stalls with no error anywhere in the chain.
//
// The confirmation step only ever refines how long the cached NEGATIVE
// result is trusted for -- it never changes what's returned to the caller
// that triggered it, since that value was already read from inner before
// this function is even called. Moving it out of the critical section
// therefore changes nothing about the eventual cached outcome, only
// removes the blocking.
//
// This used to skip confirmation for interactive (playback) reads and cache
// their first 430 for the full 24h straight away. One transient provider
// desync during playback then made the file unreadable for a day, and the
// read-failure health re-check (health_read_feedback.go) was answered from
// that same cache entry -- so the false positive "confirmed" itself and
// pushed the release toward blocklisting. Interactive reads still fail fast
// (the provisional mark short-circuits repeats for throttleTTL); they just
// no longer skip the independent confirmation. The confirmation STAT itself
// runs at background priority so it never competes with playback.
func (s *CachedFallbackSource) markAndMaybeConfirm(messageID string, priority stream.FetchPriority, ttl time.Duration) {
	if ttl != missingArticleTTL {
		s.markMissing(messageID, ttl)
		return
	}
	s.markMissing(messageID, throttleTTL) // provisional, until confirmed
	if !s.reserveConfirm(messageID) {
		return
	}
	if priority > stream.PriorityBackground {
		priority = stream.PriorityBackground
	}
	go s.runConfirm(messageID, priority)
}

// reserveConfirm claims a confirmation slot for messageID, refusing if one
// is already pending for it or maxPendingConfirmations is reached.
func (s *CachedFallbackSource) reserveConfirm(messageID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.confirmPending[messageID]; ok {
		return false
	}
	if len(s.confirmPending) >= maxPendingConfirmations {
		slog.Debug("article cache: confirmation capacity reached, keeping provisional mark", "messageID", messageID)
		return false
	}
	s.confirmPending[messageID] = struct{}{}
	return true
}

// runConfirm runs confirmMissing in a slot claimed by reserveConfirm and
// releases it afterwards.
func (s *CachedFallbackSource) runConfirm(messageID string, priority stream.FetchPriority) {
	defer func() {
		s.mu.Lock()
		delete(s.confirmPending, messageID)
		s.mu.Unlock()
		if confirmMissingDone != nil {
			confirmMissingDone()
		}
	}()
	s.confirmMissing(messageID, priority)
}

// confirmMissing waits confirmMissingDelay, then independently re-checks
// messageID via s.inner directly (bypassing this cache) and upgrades its
// cached TTL to the full missingArticleTTL if the recheck agrees it's
// genuinely gone -- otherwise leaves the provisional throttleTTL mark
// already in place. Runs detached from any caller's context (the caller
// that triggered this has already returned by the time this executes) with
// its own bounded budget, matching the pattern every other fire-and-forget
// goroutine in this codebase uses.
//
// The re-check is a STAT even for a BODY miss: a 430 on STAT implies the body
// is gone too, and it avoids re-downloading ~768KB just to confirm. If a
// provider answers STAT but not BODY, the confirmation disagrees and the
// entry simply stays at the conservative provisional TTL.
func (s *CachedFallbackSource) confirmMissing(messageID string, priority stream.FetchPriority) {
	timer := time.NewTimer(confirmMissingDelay)
	defer timer.Stop()
	<-timer.C
	ctx, cancel := context.WithTimeout(context.Background(), confirmMissingBudget)
	defer cancel()
	confirmErr := s.inner.StatPriority(ctx, messageID, priority)
	if confirmErr == nil {
		s.clearMissing(messageID) // The first 430 was transient -- serve it again right away.
		return
	}
	if confirmTTL, ok := classifyCacheableError(confirmErr); ok && confirmTTL == missingArticleTTL {
		s.markMissing(messageID, missingArticleTTL) // Independently confirmed -- trust it for the full day.
	}
}

// confirmMissingDone, when non-nil, is called synchronously at the very end
// of every detached confirmation (runConfirm), after its slot is released. Test-only hook: since confirmMissing
// runs detached in its own goroutine by design (see markAndMaybeConfirm),
// tests need a deterministic way to wait for it to fully finish before
// asserting on its effects or restoring shared package state like
// confirmMissingDelay -- polling a side effect (e.g. a stub's call count)
// does not establish a happens-before edge for OTHER memory the goroutine
// touches, and the race detector correctly flags that as unsynchronized.
var confirmMissingDone func()

// missEntry is one cached miss. confirmed is true only for a full-TTL
// (missingArticleTTL) mark, which is written exclusively after an
// independent confirmation; everything else is provisional.
type missEntry struct {
	expiry    time.Time
	confirmed bool
}

// isMissing reports whether messageID is currently cached as missing and
// whether that miss was independently confirmed, lazily evicting the entry
// first if its TTL has already expired.
func (s *CachedFallbackSource) isMissing(messageID string) (hit, confirmed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.missing[messageID]
	if !ok {
		return false, false
	}
	if time.Now().After(e.expiry) {
		delete(s.missing, messageID)
		return false, false
	}
	return true, e.confirmed
}

// markMissing records messageID as missing until ttl elapses.
func (s *CachedFallbackSource) markMissing(messageID string, ttl time.Duration) {
	slog.Debug("article cache: marking missing", "messageID", messageID, "ttl", ttl)
	s.mu.Lock()
	s.missing[messageID] = missEntry{expiry: time.Now().Add(ttl), confirmed: ttl == missingArticleTTL}
	s.mu.Unlock()
}

// clearMissing drops any cached miss for messageID.
func (s *CachedFallbackSource) clearMissing(messageID string) {
	s.mu.Lock()
	delete(s.missing, messageID)
	s.mu.Unlock()
}

// Evict removes expired entries. Call periodically to avoid unbounded growth.
func (s *CachedFallbackSource) Evict() {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, e := range s.missing {
		if now.After(e.expiry) {
			delete(s.missing, id)
		}
	}
}

// MissingCount returns the number of currently cached missing article IDs.
func (s *CachedFallbackSource) MissingCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.missing)
}

// cachedMissError returns the error for a missing-cache hit: a confirmed
// miss is indistinguishable from a fresh 430 (ErrArticleMissing), a
// provisional one is ErrArticleMissingUnconfirmed so permanent-vs-transient
// classifiers (database.isArticlePermanentlyMissing) retry it later instead
// of treating a single unconfirmed 430 as proof.
func cachedMissError(messageID string, confirmed bool) error {
	if confirmed {
		return articleNotFoundError(messageID)
	}
	return provisionalMissError(messageID)
}

// ErrArticleMissingUnconfirmed marks a cached, not yet independently
// confirmed article miss.
var ErrArticleMissingUnconfirmed = errors.New("article missing (unconfirmed)")

type provisionalMissError string

func (e provisionalMissError) Error() string {
	return "article not found (cached, unconfirmed): " + string(e)
}

func (e provisionalMissError) Is(target error) bool {
	return target == ErrArticleMissingUnconfirmed
}

// articleNotFoundError is the sentinel error type for a missing-cache hit;
// see its Is method for why it masquerades as ErrArticleMissing.
type articleNotFoundError string

func (e articleNotFoundError) Error() string {
	return "article not found (cached): " + string(e)
}

// Is reports this as ErrArticleMissing to errors.Is, so a cache HIT for an
// already-confirmed-missing article is indistinguishable from a fresh 430
// STAT response to any caller that classifies errors this way (e.g.
// database.isArticlePermanentlyMissing). Without this, calibrate.go's
// permanent-vs-transient check called Exists() again, got this cached
// error back instead of the original ErrArticleMissing, and misclassified
// an already-confirmed-permanently-missing article as "transient, retry
// later" -- causing the exact same segments to be retried forever, every
// health-check pass, instead of being marked calibrated_at once and never
// touched again.
func (e articleNotFoundError) Is(target error) bool {
	return target == ErrArticleMissing
}

// classifyCacheableError decides whether an error is worth short-circuiting
// on repeat fetches, and for how long. Status 430 (like 423) IS treated as a
// definitive "article missing" signal: per RFC 3977 and Newshosting's own
// support docs, both codes mean the specific article is gone (past
// retention or removed) — a property of that article, not the provider.
// An earlier version of this code treated 430 as ambiguous/transient based
// on a misread pattern (see isThrottleLikeErr in circuit_breaker.go for the
// full explanation); that caused genuinely-dead articles to be retried
// instead of cached as missing.
func classifyCacheableError(err error) (time.Duration, bool) {
	if err == nil {
		return 0, false
	}
	// A tripped breaker means the provider was never asked, so it says
	// nothing about this article. The breaker itself already short-circuits
	// for its own (seconds-long) cooldown; caching it here as a 30s "miss"
	// kept the article unreadable long after the breaker had recovered and
	// answered every playback retry with "article not found".
	if errors.Is(err, ErrProviderCircuitOpen) {
		return 0, false
	}
	if errors.Is(err, ErrArticleMissing) {
		return missingArticleTTL, true
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "status 430"), // no such article
		strings.Contains(msg, "status 423"), // no such article/group
		strings.Contains(msg, "article not found"),
		strings.Contains(msg, "article missing"): // ErrArticleMissing's message, e.g. from client.go's Stat() on a 430 STAT response
		return missingArticleTTL, true
	default:
		return 0, false
	}
}
