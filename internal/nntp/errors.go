package nntp

import (
	"errors"
	"strings"
)

// IsArticleMissing reports whether err means an article is gone (NNTP
// 430/423), whether answered live or served from the miss cache, confirmed
// or not. It is the one place callers should classify this instead of
// matching error text themselves.
//
// The text fallback covers errors that lost their wrapping on the way here
// (formatted with %v instead of %w, or rebuilt from a stored reason).
func IsArticleMissing(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrArticleMissing) || errors.Is(err, ErrArticleMissingUnconfirmed) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "article missing") ||
		strings.Contains(msg, "article not found") ||
		strings.Contains(msg, "status 430") ||
		strings.Contains(msg, "status 423")
}

// IsArticleMissingUnconfirmed reports whether err is a cached miss that was
// never independently confirmed (see CachedFallbackSource), which callers
// that blocklist should treat as "retry later" rather than proof.
func IsArticleMissingUnconfirmed(err error) bool {
	return errors.Is(err, ErrArticleMissingUnconfirmed) ||
		(err != nil && strings.Contains(err.Error(), "(cached, unconfirmed)"))
}
