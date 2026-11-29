package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/drakkar-media/drakkar/internal/frontend"
	"github.com/drakkar-media/drakkar/internal/metrics"
	"github.com/go-chi/chi/v5"
)

// mountSystemRoutes registers the system API routes.
func (d *routerDeps) mountSystemRoutes(r chi.Router) {
	status := d.status
	broker := d.broker
	speedTestSvc := d.speedTestSvc
	metricsProvider := d.metricsProvider

	r.Get("/health", func(w http.ResponseWriter, r *http.Request) {
		// Browsers request text/html — let the SvelteKit health page handle those.
		// Health checkers (wget, curl, Docker) send no Accept or */*, get JSON.
		if strings.Contains(r.Header.Get("Accept"), "text/html") {
			frontend.Handler().ServeHTTP(w, r)
			return
		}
		// A real readiness answer: 503 when a hard dependency (Postgres,
		// Valkey) failed its last probe, so the container healthcheck and
		// depends_on: service_healthy mean something. It used to be a
		// constant 200 that only proved the HTTP server was up.
		st := status.Status()
		code := http.StatusOK
		if !st.Healthy {
			code = http.StatusServiceUnavailable
			w.Header().Set("Retry-After", "15")
		}
		respondJSON(w, code, map[string]any{"service": "drakkar", "healthy": st.Healthy, "components": st.Components})
	})
	// Whether a newer release is published (cached 6h, notification only).
	r.Get("/api/system/update", func(w http.ResponseWriter, r *http.Request) {
		respondJSON(w, http.StatusOK, updateChecker.Check(r.Context()))
	})
	r.Get("/api/status", func(w http.ResponseWriter, r *http.Request) {
		respondJSON(w, http.StatusOK, status.Status())
	})
	r.Get("/api/events", broker.ServeHTTP)
	r.Get("/api/metrics", func(w http.ResponseWriter, r *http.Request) {
		var snap metrics.Snapshot
		if len(metricsProvider) > 0 && metricsProvider[0] != nil {
			snap = metricsProvider[0].Collect()
		} else {
			snap = metrics.M.Collect(metrics.NNTPStats{}, metrics.CacheStats{}, metrics.QueueStats{})
		}
		respondJSON(w, http.StatusOK, snap)
	})

	// Streams the largest already-downloaded file through the real playback
	// read path for a fixed window and reports throughput/CPU -- a one-click
	// backend operation for finding the best Max Download Connections value,
	// instead of a manual wget-based tuning procedure. Runs synchronously
	// for ~8s; the frontend shows a busy state while it waits.
	r.Post("/api/speedtest", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if speedTestSvc == nil {
			respondError(w, http.StatusServiceUnavailable, errors.New("speed test unavailable"))
			return
		}
		result, err := speedTestSvc.RunSpeedTest(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, result)
	}))
}
