package app

import (
	"context"
	"time"

	"github.com/drakkar-media/drakkar/internal/api"
)

const (
	readinessProbeInterval = 15 * time.Second
	readinessProbeTimeout  = 2 * time.Second
)

type healthSink interface {
	SetHealth(healthy bool, components map[string]api.ComponentHealth)
}

// runReadinessProbe pings every hard dependency on interval and publishes
// the result for /health. Any failing probe makes the service unhealthy.
func runReadinessProbe(ctx context.Context, sink healthSink, probes map[string]func(context.Context) error, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		probeOnce(ctx, sink, probes)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func probeOnce(ctx context.Context, sink healthSink, probes map[string]func(context.Context) error) {
	healthy := true
	results := make(map[string]api.ComponentHealth, len(probes))
	for name, probe := range probes {
		pctx, cancel := context.WithTimeout(ctx, readinessProbeTimeout)
		start := time.Now()
		err := probe(pctx)
		cancel()
		if ctx.Err() != nil {
			return // shutting down: don't publish a spurious failure
		}
		r := api.ComponentHealth{OK: err == nil, LatencyMs: time.Since(start).Milliseconds(), CheckedAt: time.Now().UTC()}
		if err != nil {
			r.Error = err.Error()
			healthy = false
		}
		results[name] = r
	}
	sink.SetHealth(healthy, results)
}
