package api

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/drakkar-media/drakkar/internal/database"
	"github.com/drakkar-media/drakkar/internal/observability"
	"github.com/go-chi/chi/v5"
)

// mountHealthRoutes registers the health API routes.
func (d *routerDeps) mountHealthRoutes(r chi.Router) {
	healthRepo := d.healthRepo
	publishMutation := d.publishMutation
	r.Get("/api/health/summary", func(w http.ResponseWriter, r *http.Request) {
		if healthRepo == nil {
			respondJSON(w, http.StatusOK, database.HealthSummary{})
			return
		}
		summary, err := healthRepo.HealthSummary(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, summary)
	})
	// NZB storage conversion progress (legacy xml+message_ids rows to
	// single-copy stores). Optional on the repository so test stubs and
	// other implementations need not provide it.
	r.Get("/api/health/nzb-storage", func(w http.ResponseWriter, r *http.Request) {
		src, ok := healthRepo.(interface {
			NZBStoreMigrationStatus(ctx context.Context) (database.NZBStoreMigrationStatus, error)
		})
		if !ok {
			respondJSON(w, http.StatusOK, database.NZBStoreMigrationStatus{})
			return
		}
		st, err := src.NZBStoreMigrationStatus(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, st)
	})
	r.Get("/api/health/entries", func(w http.ResponseWriter, r *http.Request) {
		if healthRepo == nil {
			respondJSON(w, http.StatusOK, database.HealthEntriesPage{Items: []database.HealthEntry{}})
			return
		}
		filter := r.URL.Query().Get("filter") // "all" | "broken" | "unchecked"
		limit := 100
		offset := 0
		if v := r.URL.Query().Get("limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 500 {
				limit = n
			}
		}
		if v := r.URL.Query().Get("offset"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				offset = n
			}
		}
		page, err := healthRepo.ListHealthEntriesPage(r.Context(), filter, limit, offset)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, page)
	})
	r.Post("/api/health/check", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if healthRepo == nil {
			respondJSON(w, http.StatusOK, map[string]any{"queued": true})
			return
		}
		// Runs in the background and reports back via the "health.check" SSE
		// event: a full scan is one filesystem check per published symlink
		// (11,000+ on a large library), which synchronously held the HTTP
		// response open long enough to exceed the Cloudflare proxy's request
		// timeout (524) for this specific button, even though the identical
		// scheduled background scan never had that problem.
		go func() {
			defer observability.Recover("health-check")
			ctx := context.Background()
			entries, err := healthRepo.ListHealthEntries(ctx)
			if err != nil {
				slog.Error("health check background", "err", err)
				return
			}
			var checked, healthy int
			for _, e := range entries {
				isOK := database.CheckSymlinkHealth(e.LibraryPath, e.TargetPath)
				_ = healthRepo.RecordHealthCheck(ctx, e.ID, isOK)
				checked++
				if isOK {
					healthy++
				}
			}
			publishMutation("health.check", map[string]any{"checked": checked, "healthy": healthy})
		}()
		respondJSON(w, http.StatusOK, map[string]any{"queued": true})
	}))
	r.Get("/api/health/consistency", func(w http.ResponseWriter, r *http.Request) {
		if healthRepo == nil {
			respondJSON(w, http.StatusOK, map[string]any{"items": []any{}})
			return
		}
		issues, err := healthRepo.ListConsistencyIssues(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		if issues == nil {
			issues = []database.ConsistencyIssue{}
		}
		respondJSON(w, http.StatusOK, map[string]any{"items": issues})
	})
}
