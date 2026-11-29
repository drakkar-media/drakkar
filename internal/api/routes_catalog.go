package api

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/drakkar-media/drakkar/internal/catalog"
	"github.com/drakkar-media/drakkar/internal/observability"
	"github.com/drakkar-media/drakkar/internal/workflow"
	"github.com/go-chi/chi/v5"
)

// mountCatalogRoutes registers the catalog API routes.
func (d *routerDeps) mountCatalogRoutes(r chi.Router) {
	workflowSvc := d.workflowSvc
	catalogSvc := d.catalogSvc
	profilesRepo := d.profilesRepo
	publishMutation := d.publishMutation
	r.Get("/api/dashboard/home", func(w http.ResponseWriter, r *http.Request) {
		if catalogSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("catalog unavailable"))
			return
		}
		result, err := catalogSvc.Dashboard(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, result)
	})
	r.Get("/api/discover/search", func(w http.ResponseWriter, r *http.Request) {
		if catalogSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("catalog unavailable"))
			return
		}
		query := strings.TrimSpace(r.URL.Query().Get("query"))
		if query == "" {
			respondJSON(w, http.StatusOK, catalog.DiscoverSearchResult{})
			return
		}
		result, err := catalogSvc.DiscoverSearch(r.Context(), query)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, result)
	})
	r.Get("/api/discover/{mediaType}", func(w http.ResponseWriter, r *http.Request) {
		if catalogSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("catalog unavailable"))
			return
		}
		mediaType := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "mediaType")))
		page, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("page")))
		result, err := catalogSvc.DiscoverList(r.Context(), mediaType, page)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, result)
	})
	r.Get("/api/discover/details/{mediaType}", func(w http.ResponseWriter, r *http.Request) {
		if catalogSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("catalog unavailable"))
			return
		}
		mediaType := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "mediaType")))
		title := strings.TrimSpace(r.URL.Query().Get("title"))
		year, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("year")))
		tmdbID, _ := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("tmdbId")), 10, 64)
		result, err := catalogSvc.DiscoverDetails(r.Context(), catalog.DiscoverLookup{
			MediaType: mediaType,
			Title:     title,
			Year:      year,
			TMDBID:    tmdbID,
			IMDbID:    strings.TrimSpace(r.URL.Query().Get("imdbId")),
		})
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, result)
	})
	r.Get("/api/requests", func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondJSON(w, http.StatusOK, map[string]any{"requests": []any{}})
			return
		}
		items, err := workflowSvc.ListRequests(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"requests": items})
	})
	r.Put("/api/requests/{id}/profile", func(w http.ResponseWriter, r *http.Request) {
		if profilesRepo == nil {
			respondError(w, http.StatusNotImplemented, errors.New("profiles unavailable"))
			return
		}
		requestID, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		var body struct {
			ProfileID *int64 `json:"profileId"`
		}
		if err := decodeJSONBody(r, &body); err != nil {
			respondError(w, http.StatusBadRequest, err)
			return
		}
		libraryItemID, err := profilesRepo.SetMediaRequestQualityProfile(r.Context(), requestID, body.ProfileID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				respondError(w, http.StatusNotFound, errors.New("request is not linked to a library item"))
				return
			}
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("request.profile", map[string]any{"requestId": requestID, "libraryItemId": libraryItemID, "profileId": body.ProfileID})
		respondJSON(w, http.StatusOK, map[string]any{"requestId": requestID, "libraryItemId": libraryItemID, "profileId": body.ProfileID})
	})
	r.Post("/api/requests/sync", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		// Backgrounded: for every season-type Seerr request, SyncRequests makes
		// synchronous TMDB calls per season with no dedup against
		// already-imported seasons — the identical call is already backgrounded
		// from the Seerr webhook handler above ("Trigger a sync in the
		// background so this request returns fast"); the manual "sync now"
		// route was left synchronous. Reports the real result via SSE.
		go func() {
			defer observability.Recover("requests-sync")
			result, err := workflowSvc.SyncRequests(context.Background())
			if err != nil {
				slog.Error("sync requests background", "err", err)
				return
			}
			publishMutation("requests.sync", map[string]any{"seen": result.Seen, "created": result.Created})
		}()
		respondJSON(w, http.StatusAccepted, map[string]any{"queued": true})
	}))
	r.Post("/api/requests/push-library", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		go func() {
			defer observability.Recover("push-missing-to-seerr")
			result, err := workflowSvc.PushMissingLibraryItemsToSeerr(context.Background())
			if err != nil {
				slog.Error("push missing to seerr background", "err", err)
				return
			}
			publishMutation("library.push_library", map[string]any{"moviesPushed": result.MoviesPushed, "showsPushed": result.ShowsPushed, "moviesSkipped": result.MoviesSkipped, "showsSkipped": result.ShowsSkipped})
		}()
		respondJSON(w, http.StatusAccepted, map[string]any{"queued": true})
	}))
	r.Post("/api/discover/request", func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		var body struct {
			MediaType string `json:"mediaType"`
			TmdbID    int64  `json:"tmdbId"`
			Seasons   []int  `json:"seasons"`
		}
		if err := decodeJSONBody(r, &body); err != nil {
			if isRequestBodyTooLarge(err) {
				respondError(w, http.StatusBadRequest, err)
			} else {
				respondError(w, http.StatusBadRequest, errors.New("tmdbId and mediaType required"))
			}
			return
		}
		if body.TmdbID == 0 {
			respondError(w, http.StatusBadRequest, errors.New("tmdbId and mediaType required"))
			return
		}
		var (
			result workflow.SyncResult
			err    error
		)
		if body.MediaType == "tv" && len(body.Seasons) > 0 {
			result, err = workflowSvc.CreateSeerrSeasonRequest(r.Context(), body.TmdbID, body.Seasons)
		} else {
			result, err = workflowSvc.CreateSeerrRequest(r.Context(), body.MediaType, body.TmdbID)
		}
		if errors.Is(err, workflow.ErrSeerrSyncPending) {
			// The Seerr request itself was created successfully; reconciling it
			// into a library item didn't finish within its internal budget
			// (CreateSeerrRequest/CreateSeerrSeasonRequest scale with Seerr's
			// entire non-declined request history). Finish the sync in the
			// background and report the real result via the same
			// "requests.sync" SSE event the fast path publishes below.
			go func() {
				defer observability.Recover("discover-request-sync-continuation")
				bgResult, bgErr := workflowSvc.SyncRequests(context.Background())
				if bgErr != nil {
					slog.Error("discover request sync continuation", "err", bgErr)
					return
				}
				publishMutation("requests.sync", map[string]any{"seen": bgResult.Seen, "created": bgResult.Created})
			}()
			respondJSON(w, http.StatusAccepted, map[string]any{"queued": true})
			return
		}
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("requests.sync", map[string]any{"seen": result.Seen, "created": result.Created})
		respondJSON(w, http.StatusAccepted, result)
	})
	// Manual search — proxy a free-text Hydra query and return scored candidates.
	r.Get("/api/search/manual", func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		q := strings.TrimSpace(r.URL.Query().Get("q"))
		if q == "" {
			respondJSON(w, http.StatusOK, map[string]any{"items": []any{}})
			return
		}
		// Unlike the other search endpoints (SearchLibrary, SearchUpgrades,
		// etc., all fixed to run in the background) manual search must stay
		// synchronous -- the user is waiting on the actual results to pick
		// one. A broad query can page through NZBHydra2 up to searchMaxPages
		// times at up to 30s per page, so bound it well under a typical
		// reverse-proxy timeout and fail fast with a clear error instead of
		// hanging until the proxy kills the connection with an opaque 524.
		searchCtx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
		defer cancel()
		opts := workflow.ManualSearchOptions{Kind: r.URL.Query().Get("kind")}
		if v := r.URL.Query().Get("profileId"); v != "" {
			id, err := strconv.ParseInt(v, 10, 64)
			if err != nil || id < 0 {
				respondError(w, http.StatusBadRequest, errors.New("invalid profileId"))
				return
			}
			opts.ProfileID = id
		}
		if v := r.URL.Query().Get("libraryItemId"); v != "" {
			id, err := strconv.ParseInt(v, 10, 64)
			if err != nil || id < 0 {
				respondError(w, http.StatusBadRequest, errors.New("invalid libraryItemId"))
				return
			}
			opts.LibraryItemID = id
		}
		result, err := workflowSvc.ManualSearch(workflow.WithForceSearch(searchCtx), q, opts)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				respondError(w, http.StatusGatewayTimeout, errors.New("manual search timed out — try a narrower query"))
				return
			}
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, result)
	})

	// Release calendar — upcoming releases from TMDB.
	r.Get("/api/release-calendar", func(w http.ResponseWriter, r *http.Request) {
		if catalogSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("catalog unavailable"))
			return
		}
		month := r.URL.Query().Get("month") // "YYYY-MM", defaults to current
		entries, err := catalogSvc.ReleaseCalendar(r.Context(), month)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"entries": entries})
	})
}
