package observability

import (
	"sync"
	"time"
)

// Throttle limits how often a repeated log line is emitted per key. During
// an outage the same failure is otherwise logged once per item per pass
// (one indexer outage produced 650k identical lines), and with size-capped
// rotation that pushes everything useful out of the log within hours.
// Safe for concurrent use.
type Throttle struct {
	every time.Duration
	now   func() time.Time

	mu   sync.Mutex
	seen map[string]*throttleEntry
}

type throttleEntry struct {
	last       time.Time
	suppressed int
}

// maxThrottleKeys bounds the key map; past it, stale keys are pruned.
const maxThrottleKeys = 1024

// NewThrottle returns a Throttle that allows one line per key per every.
func NewThrottle(every time.Duration) *Throttle {
	return &Throttle{every: every, now: time.Now, seen: make(map[string]*throttleEntry)}
}

// Allow reports whether a line for key should be logged now, and how many
// lines for key were suppressed since the last allowed one (to include in
// that line as a count).
func (t *Throttle) Allow(key string) (ok bool, suppressed int) {
	if t == nil {
		return true, 0
	}
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	e, found := t.seen[key]
	if !found {
		if len(t.seen) >= maxThrottleKeys {
			for k, v := range t.seen {
				if now.Sub(v.last) >= t.every {
					delete(t.seen, k)
				}
			}
		}
		t.seen[key] = &throttleEntry{last: now}
		return true, 0
	}
	if now.Sub(e.last) < t.every {
		e.suppressed++
		return false, 0
	}
	suppressed = e.suppressed
	e.last, e.suppressed = now, 0
	return true, suppressed
}
