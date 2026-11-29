package app

import (
	"context"
	"time"

	"github.com/rs/zerolog"

	"github.com/drakkar-media/drakkar/internal/privacy"
)

// runPrivacyRetry re-tries a failed privacy route with backoff (30s up to
// 10 min) until it comes up; traffic stays blocked meanwhile.
func runPrivacyRetry(ctx context.Context, mgr *privacy.Manager, logger zerolog.Logger) {
	delay := 30 * time.Second
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		if !mgr.Failed() {
			delay = 30 * time.Second
			continue
		}
		if err := mgr.ReloadFailClosed(ctx, mgr.CurrentConfig()); err != nil {
			logger.Warn().Err(err).Dur("nextAttempt", delay).Msg("privacy: route still unavailable; protected traffic stays blocked")
			delay = min(2*delay, 10*time.Minute)
			continue
		}
		logger.Info().Str("mode", string(mgr.Mode())).Msg("privacy: route is up")
		delay = 30 * time.Second
	}
}
