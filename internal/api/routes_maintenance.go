package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/drakkar-media/drakkar/internal/database"
	"github.com/drakkar-media/drakkar/internal/observability"
	"github.com/go-chi/chi/v5"
)

// mountMaintenanceRoutes registers the maintenance API routes.
func (d *routerDeps) mountMaintenanceRoutes(r chi.Router) {
	maintenance := d.maintenance
	cacheSvc := d.cacheSvc
	blocklistSvc := d.blocklistSvc
	taskSchedules := d.taskSchedules
	publishMutation := d.publishMutation
	r.Get("/api/blocklist", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if blocklistSvc == nil {
			respondJSON(w, http.StatusOK, database.BlocklistPage{Items: []database.BlocklistItemSummary{}, Page: 1, PageSize: 50, Total: 0, TotalPages: 1})
			return
		}
		q := r.URL.Query()
		page, _ := strconv.Atoi(q.Get("page"))
		pageSize, _ := strconv.Atoi(q.Get("pageSize"))
		result, err := blocklistSvc.ListPaged(r.Context(), database.BlocklistFilter{
			Q:        q.Get("q"),
			Reason:   q.Get("reason"),
			Page:     page,
			PageSize: pageSize,
			Sort:     q.Get("sort"),
			Dir:      q.Get("dir"),
		})
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, result)
	}))
	r.Get("/api/blocklist/stats", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if blocklistSvc == nil {
			respondJSON(w, http.StatusOK, database.BlocklistStats{ByReason: map[string]int{}})
			return
		}
		stats, err := blocklistSvc.Stats(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, stats)
	}))
	r.Post("/api/blocklist/manual", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if blocklistSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("blocklist unavailable"))
			return
		}
		item, err := parseManualBlocklistMutation(r)
		if err != nil {
			respondError(w, http.StatusBadRequest, err)
			return
		}
		created, err := blocklistSvc.Create(r.Context(), item)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("blocklist.create", map[string]any{"blocklistItemId": created.ID, "reason": created.Reason})
		respondJSON(w, http.StatusCreated, created)
	}))
	r.Put("/api/blocklist/{id}", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if blocklistSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("blocklist unavailable"))
			return
		}
		id, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		item, err := parseManualBlocklistMutation(r)
		if err != nil {
			respondError(w, http.StatusBadRequest, err)
			return
		}
		updated, err := blocklistSvc.Update(r.Context(), id, item)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("blocklist.update", map[string]any{"blocklistItemId": updated.ID, "reason": updated.Reason})
		respondJSON(w, http.StatusOK, updated)
	}))
	r.Delete("/api/blocklist/{id}", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if blocklistSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("blocklist unavailable"))
			return
		}
		id, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		if err := blocklistSvc.Clear(r.Context(), id); err != nil {
			respondError(w, http.StatusNotFound, err)
			return
		}
		publishMutation("blocklist.clear", map[string]any{"blocklistItemId": id})
		respondJSON(w, http.StatusOK, map[string]any{"status": "cleared", "blocklistItemId": id})
	}))
	r.Delete("/api/blocklist", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if blocklistSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("blocklist unavailable"))
			return
		}
		if reason := r.URL.Query().Get("reason"); reason != "" {
			result, err := blocklistSvc.ClearByReason(r.Context(), reason)
			if err != nil {
				respondError(w, http.StatusInternalServerError, err)
				return
			}
			publishMutation("blocklist.clear_reason", map[string]any{"reason": reason, "cleared": result.Cleared})
			respondJSON(w, http.StatusOK, result)
			return
		}
		result, err := blocklistSvc.ClearAll(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("blocklist.clear_all", map[string]any{"cleared": result.Cleared})
		respondJSON(w, http.StatusOK, result)
	}))
	r.Post("/api/cache/prune", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if cacheSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("cache pruning unavailable"))
			return
		}
		go func() {
			defer observability.Recover("cache-prune")
			result, err := cacheSvc.Prune(context.Background())
			if err != nil {
				slog.Error("cache prune background", "err", err)
				return
			}
			publishMutation("cache.prune", map[string]any{
				"root":         result.Root,
				"filesBefore":  result.FilesBefore,
				"filesAfter":   result.FilesAfter,
				"bytesBefore":  result.BytesBefore,
				"bytesAfter":   result.BytesAfter,
				"deletedFiles": result.DeletedFiles,
				"deletedBytes": result.DeletedBytes,
				"limitBytes":   result.LimitBytes,
			})
		}()
		respondJSON(w, http.StatusAccepted, map[string]any{"queued": true})
	}))
	r.Post("/api/maintenance/nzb-health-check", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if maintenance == nil {
			respondError(w, http.StatusNotImplemented, errors.New("maintenance unavailable"))
			return
		}
		run, started := maintenance.TryStartDeepNZBHealthCheck()
		if !started {
			respondJSON(w, http.StatusConflict, map[string]any{"queued": false, "running": true})
			return
		}
		go func() {
			defer observability.Recover("nzb-health-check")
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
			defer cancel()
			result, err := run(ctx)
			if err != nil {
				slog.Error("nzb health check background", "err", err)
				return
			}
			publishMutation("maintenance.nzb_health_check", map[string]any{"scannedRows": result.ScannedRows, "resetItems": result.ResetItems})
		}()
		respondJSON(w, http.StatusAccepted, map[string]any{"queued": true})
	}))
	r.Post("/api/maintenance/archive-range-repair", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if maintenance == nil {
			respondError(w, http.StatusNotImplemented, errors.New("maintenance unavailable"))
			return
		}
		var body struct {
			SelectedReleaseID int64 `json:"selectedReleaseId"`
		}
		if err := decodeJSONBody(r, &body); err != nil {
			respondError(w, http.StatusBadRequest, err)
			return
		}
		if body.SelectedReleaseID <= 0 {
			respondError(w, http.StatusBadRequest, errors.New("selectedReleaseId required"))
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		changed, started, err := maintenance.RepairArchiveRangeForRelease(ctx, body.SelectedReleaseID)
		if !started {
			respondJSON(w, http.StatusConflict, map[string]any{"queued": false, "running": true})
			return
		}
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("maintenance.archive_range_repair", map[string]any{"selectedReleaseId": body.SelectedReleaseID, "changed": changed})
		respondJSON(w, http.StatusOK, map[string]any{"changed": changed})
	}))
	r.Get("/api/tasks/schedules", func(w http.ResponseWriter, r *http.Request) {
		if taskSchedules == nil {
			respondJSON(w, http.StatusOK, map[string]any{"items": []TaskSchedule{}})
			return
		}
		items, err := taskSchedules.ListTaskSchedules(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		if items == nil {
			items = []TaskSchedule{}
		}
		respondJSON(w, http.StatusOK, map[string]any{"items": items})
	})
}
