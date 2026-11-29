package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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

// softProbes are reported but never make the service unhealthy. The rclone
// mount is one: the rclone container waits for Drakkar to be healthy, so
// failing /health on a dead mount would stop rclone from ever coming back.
var softProbes = map[string]bool{"mount": true}

// runReadinessProbe pings every dependency on interval and publishes the
// result for /health. A failing hard probe makes the service unhealthy.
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
			if !softProbes[name] {
				healthy = false
			}
		}
		results[name] = r
	}
	sink.SetHealth(healthy, results)
}

// mountProbe checks that the rclone FUSE mount answers: a dead mount
// returns "transport endpoint is not connected" or hangs, which used to go
// unnoticed while every published symlink silently broke. The stat runs in
// its own goroutine so a hung FUSE call cannot block the probe loop.
func mountProbe(mountRoot string) func(context.Context) error {
	return func(ctx context.Context) error {
		done := make(chan error, 1)
		go func() {
			_, err := os.Stat(filepath.Join(mountRoot, "content"))
			done <- err
		}()
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			return fmt.Errorf("mount not responding: %w", ctx.Err())
		}
	}
}
