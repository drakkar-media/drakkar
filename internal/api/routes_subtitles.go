package api

import (
	"context"
	"errors"
	"fmt"
	intsub "github.com/drakkar-media/drakkar/internal/subtitles"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/drakkar-media/drakkar/internal/database"
	"github.com/drakkar-media/drakkar/internal/observability"
	"github.com/go-chi/chi/v5"
)

// mountSubtitlesRoutes registers the subtitles API routes.
func (d *routerDeps) mountSubtitlesRoutes(r chi.Router) {
	subtitleSvc := d.subtitleSvc
	publishMutation := d.publishMutation
	r.Get("/api/subtitles", func(w http.ResponseWriter, r *http.Request) {
		if subtitleSvc == nil {
			respondJSON(w, http.StatusOK, database.SubtitleLibraryPage{Items: []database.SubtitleLibraryRow{}, Page: 1, PageSize: 50, Total: 0, TotalPages: 1})
			return
		}
		q := r.URL.Query()
		page, _ := strconv.Atoi(q.Get("page"))
		pageSize, _ := strconv.Atoi(q.Get("pageSize"))
		result, err := subtitleSvc.ListLibraryState(r.Context(), database.SubtitleLibraryFilter{
			MediaType:   q.Get("mediaType"),
			Search:      q.Get("q"),
			MissingOnly: q.Get("missingOnly") == "true",
			Page:        page,
			PageSize:    pageSize,
		})
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, result)
	})
	r.Post("/api/subtitles/bulk", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if subtitleSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("subtitles unavailable"))
			return
		}
		var payload struct {
			Action         string   `json:"action"`
			LibraryItemIDs []int64  `json:"libraryItemIds"`
			Languages      []string `json:"languages"`
		}
		if err := decodeJSONBody(r, &payload); err != nil {
			if isRequestBodyTooLarge(err) {
				respondError(w, http.StatusBadRequest, err)
			} else {
				respondError(w, http.StatusBadRequest, errors.New("invalid request body"))
			}
			return
		}
		if len(payload.LibraryItemIDs) == 0 {
			respondError(w, http.StatusBadRequest, errors.New("libraryItemIds required"))
			return
		}
		switch payload.Action {
		case "search":
			ids := payload.LibraryItemIDs
			languages := payload.Languages
			go func() {
				defer observability.Recover("subtitles-bulk-search")
				for _, id := range ids {
					if _, err := subtitleSvc.SearchCandidates(context.Background(), id, languages); err != nil {
						slog.Warn("bulk subtitle search", "library_item_id", id, "err", err)
					}
				}
				publishMutation("subtitle.search", map[string]any{"libraryItemIds": ids})
			}()
			respondJSON(w, http.StatusAccepted, map[string]any{"queued": true, "action": "search", "count": len(ids)})
		case "delete":
			ids := payload.LibraryItemIDs
			go func() {
				defer observability.Recover("subtitles-bulk-delete")
				var failed []int64
				for _, id := range ids {
					if err := subtitleSvc.DeleteAllForItem(context.Background(), id); err != nil {
						slog.Warn("bulk subtitle delete", "library_item_id", id, "err", err)
						failed = append(failed, id)
					}
				}
				publishMutation("subtitle.delete", map[string]any{"libraryItemIds": ids, "count": len(ids) - len(failed), "failed": failed})
			}()
			respondJSON(w, http.StatusAccepted, map[string]any{"queued": true, "action": "delete", "count": len(ids)})
		default:
			respondError(w, http.StatusBadRequest, fmt.Errorf("unknown action %q", payload.Action))
		}
	}))
	r.Get("/api/subtitles/{libraryItemId}", func(w http.ResponseWriter, r *http.Request) {
		if subtitleSvc == nil {
			respondJSON(w, http.StatusOK, map[string]any{"items": []any{}})
			return
		}
		libraryItemID, ok := parseInt64URLParam(w, r, "libraryItemId")
		if !ok {
			return
		}
		items, err := subtitleSvc.ListSubtitles(r.Context(), libraryItemID)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"items": items})
	})
	r.Get("/api/subtitle-candidates/{libraryItemId}", func(w http.ResponseWriter, r *http.Request) {
		if subtitleSvc == nil {
			respondJSON(w, http.StatusOK, map[string]any{"items": []any{}})
			return
		}
		libraryItemID, ok := parseInt64URLParam(w, r, "libraryItemId")
		if !ok {
			return
		}
		items, err := subtitleSvc.ListCandidates(r.Context(), libraryItemID)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"items": items})
	})
	r.Post("/api/subtitles/{libraryItemId}/search", func(w http.ResponseWriter, r *http.Request) {
		if subtitleSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("subtitles unavailable"))
			return
		}
		libraryItemID, ok := parseInt64URLParam(w, r, "libraryItemId")
		if !ok {
			return
		}
		var payload struct {
			Languages []string `json:"languages"`
		}
		if err := decodeOptionalJSONBody(r, &payload); err != nil {
			respondError(w, http.StatusBadRequest, err)
			return
		}
		languages := payload.Languages
		go func() {
			defer observability.Recover("subtitle-search")
			result, err := subtitleSvc.SearchCandidates(context.Background(), libraryItemID, languages)
			if err != nil {
				slog.Warn("subtitle search background", "library_item_id", libraryItemID, "err", err)
				return
			}
			publishMutation("subtitle.search", map[string]any{"libraryItemId": libraryItemID, "candidateCount": result.CandidateCount})
		}()
		respondJSON(w, http.StatusAccepted, map[string]any{"queued": true, "libraryItemId": libraryItemID})
	})
	r.Post("/api/subtitles/{libraryItemId}/upload", func(w http.ResponseWriter, r *http.Request) {
		if subtitleSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("subtitles unavailable"))
			return
		}
		libraryItemID, ok := parseInt64URLParam(w, r, "libraryItemId")
		if !ok {
			return
		}
		result, err := uploadSubtitleRequest(r, subtitleSvc, libraryItemID)
		if err != nil {
			if errors.Is(err, intsub.ErrSubtitleTooLarge) {
				respondError(w, http.StatusRequestEntityTooLarge, err)
			} else {
				respondError(w, http.StatusBadRequest, err)
			}
			return
		}
		publishMutation("subtitle.upload", map[string]any{"libraryItemId": libraryItemID, "language": result.Language, "provider": result.Provider})
		respondJSON(w, http.StatusCreated, result)
	})
	r.Post("/api/subtitle-candidates/{id}/download", func(w http.ResponseWriter, r *http.Request) {
		if subtitleSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("subtitles unavailable"))
			return
		}
		id, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		result, err := subtitleSvc.DownloadCandidate(r.Context(), id)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("subtitle.download", map[string]any{"libraryItemId": result.LibraryItemID, "language": result.Language, "provider": result.Provider})
		respondJSON(w, http.StatusCreated, result)
	})
	r.Delete("/api/subtitle-files/{id}", func(w http.ResponseWriter, r *http.Request) {
		if subtitleSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("subtitles unavailable"))
			return
		}
		id, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		if err := subtitleSvc.DeleteSubtitle(r.Context(), id); err != nil {
			respondError(w, http.StatusNotFound, err)
			return
		}
		publishMutation("subtitle.delete", map[string]any{"subtitleFileId": id})
		respondJSON(w, http.StatusOK, map[string]any{"status": "deleted", "subtitleFileId": id})
	})
}
