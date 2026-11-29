package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/drakkar-media/drakkar/internal/catalog"
	"github.com/drakkar-media/drakkar/internal/database"
	"github.com/drakkar-media/drakkar/internal/nzb"
	"github.com/drakkar-media/drakkar/internal/observability"
	"github.com/drakkar-media/drakkar/internal/workflow"
	"github.com/go-chi/chi/v5"
)

// mountLibraryRoutes registers the library API routes.
func (d *routerDeps) mountLibraryRoutes(r chi.Router) {
	queue := d.queue
	workflowSvc := d.workflowSvc
	publication := d.publication
	catalogSvc := d.catalogSvc
	healthRepo := d.healthRepo
	profilesRepo := d.profilesRepo
	publishMutation := d.publishMutation
	filterLibraryCards := d.filterLibraryCards
	r.Get("/api/library/search", func(w http.ResponseWriter, r *http.Request) {
		if catalogSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("catalog unavailable"))
			return
		}
		query := strings.TrimSpace(r.URL.Query().Get("q"))
		if query == "" {
			respondJSON(w, http.StatusOK, map[string]any{"items": []catalog.MediaCard{}})
			return
		}
		items, err := catalogSvc.SearchLibraryCards(r.Context(), query)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"items": items})
	})
	r.Get("/api/library", func(w http.ResponseWriter, r *http.Request) {
		if catalogSvc != nil {
			items, err := catalogSvc.ListLibraryCards(r.Context())
			if err != nil {
				respondError(w, http.StatusInternalServerError, err)
				return
			}
			// Compute aggregate counts from full unfiltered list for the metric band.
			activeStateSet := map[string]struct{}{
				"searching": {}, "ranking": {}, "selected": {}, "fetching_nzb": {},
				"indexing": {}, "preflight": {}, "publishing": {}, "downloading": {},
			}
			var sumAvailable, sumMissing, countActive int
			for _, item := range items {
				if item.AvailableCount > 0 {
					sumAvailable += item.AvailableCount
				} else if item.Available {
					sumAvailable++
				}
				sumMissing += item.MissingCount
				if _, isActive := activeStateSet[strings.ToLower(item.QueueState)]; isActive {
					countActive++
				}
			}
			q := r.URL.Query()
			filtered := filterLibraryCards(items, q.Get("kind"), q.Get("state"), q.Get("q"))
			sortLibraryCards(filtered, q.Get("sort"))
			page, _ := strconv.Atoi(q.Get("page"))
			pageSize, _ := strconv.Atoi(q.Get("pageSize"))
			if page < 1 {
				page = 1
			}
			if pageSize <= 0 {
				pageSize = 40
			}
			if pageSize > 200 {
				pageSize = 200
			}
			total := len(filtered)
			totalPages := 1
			if total > 0 {
				totalPages = (total + pageSize - 1) / pageSize
			}
			if page > totalPages {
				page = totalPages
			}
			start := (page - 1) * pageSize
			if start < 0 {
				start = 0
			}
			end := start + pageSize
			if end > total {
				end = total
			}
			if start > end {
				start = end
			}
			respondJSON(w, http.StatusOK, libraryPageResponse{
				Items:          filtered[start:end],
				Page:           page,
				PageSize:       pageSize,
				Total:          total,
				TotalPages:     totalPages,
				TotalMonitored: len(items),
				SumAvailable:   sumAvailable,
				SumMissing:     sumMissing,
				CountActive:    countActive,
			})
			return
		}
		items, err := queue.ListLibraryItems(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"items": items, "page": 1, "pageSize": len(items), "total": len(items), "totalPages": 1})
	})
	r.Get("/api/library/{id}/details", func(w http.ResponseWriter, r *http.Request) {
		if catalogSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("catalog unavailable"))
			return
		}
		libraryItemID, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		item, err := catalogSvc.LibraryDetail(r.Context(), libraryItemID)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, item)
	})
	// On-demand current-file lookup for a single library item (e.g. one TV
	// episode's own file, fetched only when its info modal is opened) --
	// distinct from /details, which eagerly loads the whole show/movie.
	r.Get("/api/library/{id}/current-file", func(w http.ResponseWriter, r *http.Request) {
		if catalogSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("catalog unavailable"))
			return
		}
		libraryItemID, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		current, err := catalogSvc.GetCurrentFile(r.Context(), libraryItemID)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"currentFile": current})
	})
	r.Post("/api/library/search-upgrades", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		go func() {
			defer observability.Recover("search-upgrades")
			result, err := workflowSvc.SearchUpgrades(context.Background())
			if err != nil {
				slog.Error("search upgrades background", "err", err)
				return
			}
			publishMutation("library.search_upgrades", map[string]any{"checked": result.Checked, "upgraded": result.Upgraded, "failed": result.Failed})
		}()
		respondJSON(w, http.StatusAccepted, map[string]any{"queued": true})
	}))

	r.Post("/api/library/{id}/replacements", func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		libraryItemID, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		// Start search in background; return existing candidates immediately so the
		// release picker opens without waiting for the full NZB search round-trip.
		go func() {
			defer observability.Recover("library-replacements-search")
			search, searchErr := workflowSvc.SearchLibrary(workflow.WithForceSearch(context.Background()), libraryItemID)
			if searchErr != nil {
				slog.Warn("search replacements background", "library_item_id", libraryItemID, "err", searchErr)
			}
			items, err := queue.ListReleaseSummaries(context.Background(), libraryItemID)
			if err != nil {
				slog.Error("replacements list background", "library_item_id", libraryItemID, "err", err)
				return
			}
			publishMutation("library.replacements", map[string]any{"libraryItemId": libraryItemID, "candidateCount": len(items), "selectedReleaseId": search.SelectedReleaseID})
		}()
		items, err := queue.ListReleaseSummaries(r.Context(), libraryItemID)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusAccepted, map[string]any{
			"libraryItemId":  libraryItemID,
			"candidateCount": len(items),
			"items":          items,
			"searching":      true,
		})
	})
	r.Get("/api/releases/{libraryItemId}", func(w http.ResponseWriter, r *http.Request) {
		libraryItemID, ok := parseInt64URLParam(w, r, "libraryItemId")
		if !ok {
			return
		}
		items, err := queue.ListReleaseSummaries(r.Context(), libraryItemID)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"items": items})
	})
	r.Post("/api/library/search-pending", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		go func() {
			defer observability.Recover("search-pending-library")
			result, err := workflowSvc.SearchPendingLibrary(context.Background())
			if err != nil {
				slog.Error("search pending background", "err", err)
				return
			}
			publishMutation("library.search_pending", map[string]any{"processed": result.Processed, "searched": result.Searched, "selected": result.Selected, "failed": result.Failed})
		}()
		respondJSON(w, http.StatusAccepted, map[string]any{"queued": true})
	}))
	r.Post("/api/library/{id}/search", func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		id, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		go func() {
			defer observability.Recover("search-library")
			result, err := workflowSvc.SearchLibrary(workflow.WithForceSearch(context.Background()), id)
			if err != nil {
				slog.Warn("search library background", "library_item_id", id, "err", err)
				return
			}
			publishMutation("library.search", map[string]any{"libraryItemId": id, "candidateCount": result.CandidateCount, "selectedReleaseId": result.SelectedReleaseID})
		}()
		respondJSON(w, http.StatusAccepted, map[string]any{"queued": true})
	})
	r.Post("/api/tv-shows/{id}/prioritize-missing", func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		id, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		// Backgrounded: loops every season of the show making a synchronous
		// TMDB call each (its sibling /search handler above is already
		// backgrounded the same way). Reports the real result via SSE.
		go func() {
			defer observability.Recover("tv-prioritize-missing")
			result, err := workflowSvc.PrioritizeTVShowMissing(context.Background(), id)
			if err != nil {
				slog.Error("prioritize tv show missing background", "tv_show_id", id, "err", err)
				return
			}
			publishMutation("tv.prioritize_missing", map[string]any{"tvShowId": id, "queued": result.Queued, "itemsCreated": result.ItemsCreated})
		}()
		respondJSON(w, http.StatusAccepted, map[string]any{"queued": true})
	})
	r.Post("/api/library/{id}/reset", func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		id, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		if err := workflowSvc.ResetLibraryItem(r.Context(), id); err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("library.reset", map[string]any{"libraryItemId": id})
		respondJSON(w, http.StatusOK, map[string]any{"libraryItemId": id})
	})
	r.Delete("/api/library/{id}", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow service not configured"))
			return
		}
		id, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		result, err := workflowSvc.DeleteMedia(r.Context(), id)
		if errors.Is(err, sql.ErrNoRows) {
			respondError(w, http.StatusNotFound, err)
			return
		}
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("library.media_deleted", map[string]any{
			"libraryItemId": id,
			"mediaType":     result.MediaType,
			"title":         result.Title,
		})
		respondJSON(w, http.StatusOK, result)
	}))
	r.Post("/api/releases/{id}/select", func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		id, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		result, err := workflowSvc.SelectRelease(workflow.WithAsyncDownload(r.Context()), id)
		if err != nil {
			if errors.Is(err, workflow.ErrReleaseCandidateGone) {
				respondError(w, http.StatusGone, errors.New("release candidate no longer available — please refresh and try again"))
				return
			}
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("release.select", map[string]any{"releaseCandidateId": id, "selectedReleaseId": result.SelectedReleaseID})
		respondJSON(w, http.StatusAccepted, result)
	})
	r.Post("/api/releases/{id}/reject", func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		id, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		var payload struct {
			Reason string `json:"reason"`
		}
		if err := decodeOptionalJSONBody(r, &payload); err != nil {
			respondError(w, http.StatusBadRequest, err)
			return
		}
		result, err := workflowSvc.RejectRelease(workflow.WithAsyncDownload(r.Context()), id, payload.Reason)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("release.reject", map[string]any{"releaseCandidateId": id, "selectedReleaseId": result.SelectedReleaseID})
		respondJSON(w, http.StatusAccepted, result)
	})
	r.Post("/api/releases/{id}/restore", func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		id, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		result, err := workflowSvc.RestoreRelease(r.Context(), id)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("release.restore", map[string]any{"releaseCandidateId": id})
		respondJSON(w, http.StatusAccepted, result)
	})
	r.Post("/api/releases/{id}/skip", func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		id, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		result, err := workflowSvc.SkipRelease(workflow.WithAsyncDownload(r.Context()), id)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("release.skip", map[string]any{"releaseCandidateId": id, "selectedReleaseId": result.SelectedReleaseID})
		respondJSON(w, http.StatusAccepted, result)
	})
	r.Post("/api/library/{id}/republish", func(w http.ResponseWriter, r *http.Request) {
		if publication == nil {
			respondError(w, http.StatusNotImplemented, errors.New("publication unavailable"))
			return
		}
		id, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		if err := publication.RepublishLibraryItem(r.Context(), id); err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("library.republish", map[string]any{"libraryItemId": id})
		respondJSON(w, http.StatusAccepted, map[string]any{"status": "republished", "libraryItemId": id})
	})
	r.Post("/api/library/{id}/restore-rejected", func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		id, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		result, err := workflowSvc.RestoreRejectedReleases(r.Context(), id)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("library.restore_rejected", map[string]any{"libraryItemId": id, "restored": result.Restored})
		respondJSON(w, http.StatusAccepted, result)
	})
	r.Post("/api/library/republish-pending", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if publication == nil {
			respondError(w, http.StatusNotImplemented, errors.New("publication unavailable"))
			return
		}
		go func() {
			defer observability.Recover("republish-pending-library")
			result, err := publication.RepublishPendingLibrary(context.Background())
			if err != nil {
				slog.Error("republish pending background", "err", err)
				return
			}
			publishMutation("library.republish_pending", map[string]any{"processed": result.Processed, "republished": result.Republished, "failed": result.Failed})
		}()
		respondJSON(w, http.StatusAccepted, map[string]any{"queued": true})
	}))
	r.Post("/api/library/reset-orphaned-available", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		go func() {
			defer observability.Recover("reset-orphaned-available")
			result, err := workflowSvc.ResetOrphanedAvailableItems(context.Background())
			if err != nil {
				slog.Error("reset orphaned available background", "err", err)
				return
			}
			publishMutation("library.reset_orphaned", map[string]any{"found": result.Found, "reset": result.Reset, "failed": result.Failed})
		}()
		respondJSON(w, http.StatusAccepted, map[string]any{"queued": true})
	}))
	r.Post("/api/library/backfill-metadata", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		go func() {
			defer observability.Recover("backfill-metadata")
			result, err := workflowSvc.BackfillMetadata(context.Background())
			if err != nil {
				slog.Error("backfill metadata background", "err", err)
				return
			}
			publishMutation("library.backfill_metadata", map[string]any{"processedMovies": result.ProcessedMovies, "processedShows": result.ProcessedShows, "enriched": result.Enriched, "failed": result.Failed, "skipped": result.Skipped})
		}()
		respondJSON(w, http.StatusAccepted, map[string]any{"queued": true})
	}))
	r.Post("/api/library/fill-missing-episodes", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		go func() {
			defer observability.Recover("fill-missing-episodes")
			result, err := workflowSvc.FillMissingEpisodes(context.Background())
			if err != nil {
				slog.Error("fill missing episodes background", "err", err)
				return
			}
			publishMutation("library.fill_missing_episodes", map[string]any{"showsProcessed": result.ShowsProcessed, "episodesFound": result.EpisodesFound, "itemsCreated": result.ItemsCreated})
		}()
		respondJSON(w, http.StatusAccepted, map[string]any{"queued": true})
	}))
	r.Post("/api/library/{id}/manual-import", func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		libraryItemID, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		var payload struct {
			Title       string `json:"title"`
			ExternalURL string `json:"externalUrl"`
			IndexerName string `json:"indexerName"`
			Resolution  string `json:"resolution"`
			SizeBytes   int64  `json:"sizeBytes"`
			Score       int    `json:"score"`
		}
		if err := decodeJSONBody(r, &payload); err != nil {
			if isRequestBodyTooLarge(err) {
				respondError(w, http.StatusBadRequest, err)
			} else {
				respondError(w, http.StatusBadRequest, errors.New("invalid request body"))
			}
			return
		}
		result, err := workflowSvc.ManualImport(r.Context(), libraryItemID, payload.Title, payload.ExternalURL, payload.IndexerName, payload.Resolution, payload.SizeBytes, payload.Score)
		if err != nil {
			if errors.Is(err, workflow.ErrReleaseCandidateGone) {
				// A concurrent automatic search replaced every candidate for this
				// item (including the one just inserted) before it could be
				// selected. Tell the client to retry — the manual result no
				// longer exists to import.
				respondError(w, http.StatusGone, errors.New("release candidate no longer available — please search again"))
				return
			}
			respondError(w, http.StatusBadRequest, err)
			return
		}
		publishMutation("library.manual_import", map[string]any{"libraryItemId": libraryItemID, "selectedReleaseId": result.SelectedReleaseID})
		respondJSON(w, http.StatusAccepted, result)
	})
	r.Post("/api/library/{id}/manual-import/upload", func(w http.ResponseWriter, r *http.Request) {
		libraryItemID, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		if err := r.ParseMultipartForm(2 << 20); err != nil {
			respondError(w, http.StatusBadRequest, err)
			return
		}
		defer r.MultipartForm.RemoveAll()
		file, header, err := r.FormFile("file")
		if err != nil {
			respondError(w, http.StatusBadRequest, err)
			return
		}
		defer file.Close()
		item, err := queue.ImportNZBForLibraryItem(r.Context(), libraryItemID, multipartFileName(header), file)
		if err != nil {
			if errors.Is(err, nzb.ErrUploadTooLarge) {
				respondError(w, http.StatusRequestEntityTooLarge, err)
			} else {
				respondError(w, http.StatusBadRequest, err)
			}
			return
		}
		publishMutation("library.manual_import", map[string]any{"libraryItemId": libraryItemID, "selectedReleaseId": item.SelectedRelease})
		respondJSON(w, http.StatusAccepted, item)
	})

	// Per-library-item quality profile override.
	r.Get("/api/library/{id}/profile", func(w http.ResponseWriter, r *http.Request) {
		libraryItemID, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		p, err := profilesRepo.GetLibraryItemQualityProfile(r.Context(), libraryItemID)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"profile": p})
	})
	r.Put("/api/library/{id}/profile", func(w http.ResponseWriter, r *http.Request) {
		libraryItemID, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		var body struct {
			ProfileID *int64 `json:"profileId"` // null = clear override
		}
		if err := decodeJSONBody(r, &body); err != nil {
			respondError(w, http.StatusBadRequest, err)
			return
		}
		if err := profilesRepo.SetLibraryItemQualityProfile(r.Context(), libraryItemID, body.ProfileID); err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"libraryItemId": libraryItemID, "profileId": body.ProfileID})
	})
	r.Get("/api/library/{id}/nzb", func(w http.ResponseWriter, r *http.Request) {
		src, ok := healthRepo.(interface {
			StoredNZBForLibraryItem(ctx context.Context, libraryItemID int64) (string, []byte, error)
		})
		if !ok {
			respondError(w, http.StatusNotImplemented, errors.New("nzb download unavailable"))
			return
		}
		id, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		name, xml, err := src.StoredNZBForLibraryItem(r.Context(), id)
		if errors.Is(err, sql.ErrNoRows) {
			respondError(w, http.StatusNotFound, errors.New("no stored NZB for this item"))
			return
		}
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		if !strings.HasSuffix(strings.ToLower(name), ".nzb") {
			name += ".nzb"
		}
		w.Header().Set("Content-Type", "application/x-nzb")
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(name)}))
		_, _ = w.Write(xml)
	})
	r.Get("/api/library/{id}/grab-history", func(w http.ResponseWriter, r *http.Request) {
		if profilesRepo == nil {
			respondJSON(w, http.StatusOK, map[string]any{"items": []any{}})
			return
		}
		id, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		entries, err := profilesRepo.GetGrabHistory(r.Context(), id)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		if entries == nil {
			entries = []database.GrabHistoryEntry{}
		}
		respondJSON(w, http.StatusOK, map[string]any{"items": entries})
	})
	// ── TV show monitoring mode ──────────────────────────────────────────────────
	r.Put("/api/tv-shows/{id}/monitoring", func(w http.ResponseWriter, r *http.Request) {
		if profilesRepo == nil {
			respondError(w, http.StatusNotImplemented, errors.New("profiles unavailable"))
			return
		}
		id, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		var body struct {
			Mode string `json:"mode"`
		}
		if err := decodeJSONBody(r, &body); err != nil {
			respondError(w, http.StatusBadRequest, err)
			return
		}
		validModes := map[string]bool{"all": true, "future": true, "missing": true, "recent": true, "pilot": true, "none": true}
		if !validModes[body.Mode] {
			respondError(w, http.StatusBadRequest, fmt.Errorf("invalid monitoring mode: %q", body.Mode))
			return
		}
		if err := profilesRepo.SetTVShowMonitoringMode(r.Context(), id, body.Mode); err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("tv_show.monitoring_mode", map[string]any{"tvShowId": id, "mode": body.Mode})
		respondJSON(w, http.StatusOK, map[string]any{"tvShowId": id, "mode": body.Mode})
	})
}

// sortLibraryCards orders the library grid. "status" (default) puts items
// that need attention first; "title", "added" (newest first) and "year"
// (newest first) are plain orderings with title as the tie-breaker.
func sortLibraryCards(cards []catalog.MediaCard, mode string) {
	title := func(i, j int) bool { return strings.ToLower(cards[i].Title) < strings.ToLower(cards[j].Title) }
	sort.SliceStable(cards, func(i, j int) bool {
		switch mode {
		case "title":
			return title(i, j)
		case "added":
			if !cards[i].RequestedAt.Equal(cards[j].RequestedAt) {
				return cards[i].RequestedAt.After(cards[j].RequestedAt)
			}
		case "year":
			if cards[i].Year != cards[j].Year {
				return cards[i].Year > cards[j].Year
			}
		default:
			if pi, pj := libStatusPriority(cards[i]), libStatusPriority(cards[j]); pi != pj {
				return pi < pj
			}
		}
		return title(i, j)
	})
}
