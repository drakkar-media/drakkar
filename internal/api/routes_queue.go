package api

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"path"

	"github.com/drakkar-media/drakkar/internal/nzb"
	"github.com/drakkar-media/drakkar/internal/observability"
	"github.com/drakkar-media/drakkar/internal/workflow"
	"github.com/go-chi/chi/v5"
)

// mountQueueRoutes registers the queue API routes.
func (d *routerDeps) mountQueueRoutes(r chi.Router) {
	queue := d.queue
	workflowSvc := d.workflowSvc
	publishMutation := d.publishMutation
	r.Get("/api/queue", func(w http.ResponseWriter, r *http.Request) {
		items, err := queue.ListQueue(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		workQueue := workflow.WorkQueueStatus{}
		if workflowSvc != nil {
			workQueue, err = workflowSvc.WorkQueueStatus(r.Context())
			if err != nil {
				respondError(w, http.StatusInternalServerError, err)
				return
			}
		}
		respondJSON(w, http.StatusOK, map[string]any{"items": items, "workQueue": workQueue})
	})
	r.Post("/api/queue/pause", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		result, err := workflowSvc.PauseWorkQueue(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("queue.pause", map[string]any{"paused": result.Paused, "depth": result.Depth})
		respondJSON(w, http.StatusAccepted, result)
	}))
	r.Post("/api/queue/resume", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		result, err := workflowSvc.ResumeWorkQueue(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("queue.resume", map[string]any{"paused": result.Paused, "depth": result.Depth})
		respondJSON(w, http.StatusAccepted, result)
	}))
	r.Post("/api/queue/{id}/retry", func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		id, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		result, err := workflowSvc.RetryQueueItem(workflow.WithAsyncDownload(r.Context()), id)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("queue.retry", map[string]any{"queueItemId": id, "action": result.Action})
		respondJSON(w, http.StatusAccepted, result)
	})
	r.Post("/api/queue/{id}/pause", func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		id, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		if err := workflowSvc.PauseQueueItem(r.Context(), id); err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("queue.pause", map[string]any{"queueItemId": id})
		respondJSON(w, http.StatusAccepted, map[string]bool{"paused": true})
	})
	r.Post("/api/queue/{id}/resume", func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		id, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		if err := workflowSvc.ResumeQueueItem(r.Context(), id); err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("queue.resume", map[string]any{"queueItemId": id})
		respondJSON(w, http.StatusAccepted, map[string]bool{"paused": false})
	})
	r.Post("/api/queue/retry-failed", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		// Backgrounded: this can issue up to 100 sequential synchronous
		// NZBHydra2 searches (see maxHydraCalls in RetryFailedQueue), which ran
		// long enough inline to risk a reverse-proxy timeout on a large failed
		// queue. Reports the real result via the "queue.retry_failed" SSE event.
		go func() {
			defer observability.Recover("queue-retry-failed")
			result, err := workflowSvc.RetryFailedQueue(workflow.WithAsyncDownload(context.Background()))
			if err != nil {
				slog.Error("retry failed queue background", "err", err)
				return
			}
			publishMutation("queue.retry_failed", map[string]any{"processed": result.Processed, "retried": result.Retried, "failed": result.Failed})
		}()
		respondJSON(w, http.StatusAccepted, map[string]any{"queued": true})
	}))
	r.Post("/api/queue/{id}/action", func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		id, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		var body struct {
			Action string `json:"action"`
		}
		if err := decodeJSONBody(r, &body); err != nil {
			respondError(w, http.StatusBadRequest, err)
			return
		}
		result, err := workflowSvc.ManageQueueItem(workflow.WithAsyncDownload(r.Context()), id, body.Action)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("queue.action", map[string]any{"queueItemId": id, "action": result.Action})
		respondJSON(w, http.StatusAccepted, result)
	})
	r.Post("/api/queue/bulk-action", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		var body struct {
			QueueItemIDs []int64 `json:"queueItemIds"`
			Action       string  `json:"action"`
		}
		if err := decodeJSONBody(r, &body); err != nil {
			respondError(w, http.StatusBadRequest, err)
			return
		}
		if len(body.QueueItemIDs) == 0 {
			respondError(w, http.StatusBadRequest, errors.New("queueItemIds required"))
			return
		}
		result, err := workflowSvc.ManageQueueItems(workflow.WithAsyncDownload(r.Context()), body.QueueItemIDs, body.Action)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("queue.bulk_action", map[string]any{"queueItemIds": body.QueueItemIDs, "action": body.Action, "processed": result.Processed, "retried": result.Retried, "failed": result.Failed})
		respondJSON(w, http.StatusAccepted, result)
	}))
	r.Post("/api/queue/failed/action", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		var body struct {
			Action string `json:"action"`
		}
		if err := decodeJSONBody(r, &body); err != nil {
			respondError(w, http.StatusBadRequest, err)
			return
		}
		// Backgrounded: ManageFailedQueue loads every failed queue_items row
		// with no limit (unlike RetryFailedQueue's 500-row/100-search caps) and,
		// for remove_blocklist_and_search, issues one synchronous NZBHydra2
		// search per row — ran long enough inline to risk a reverse-proxy
		// timeout. Reports the real result via the "queue.failed_action" event.
		action := body.Action
		go func() {
			defer observability.Recover("queue-failed-action")
			result, err := workflowSvc.ManageFailedQueue(workflow.WithAsyncDownload(context.Background()), action)
			if err != nil {
				slog.Error("manage failed queue background", "action", action, "err", err)
				return
			}
			publishMutation("queue.failed_action", map[string]any{"action": action, "processed": result.Processed, "retried": result.Retried, "failed": result.Failed})
		}()
		respondJSON(w, http.StatusAccepted, map[string]any{"queued": true, "action": action})
	}))
	r.Post("/api/queue/clear-failed", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusServiceUnavailable, errors.New("workflow service unavailable"))
			return
		}
		n, err := workflowSvc.ClearFailedQueue(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("queue.clear_failed", map[string]any{"cleared": n})
		respondJSON(w, http.StatusOK, map[string]any{"cleared": n})
	}))
	r.Post("/api/nzbs/import", func(w http.ResponseWriter, r *http.Request) {
		item, err := importNZBRequest(r, queue)
		if err != nil {
			switch {
			case errors.Is(err, nzb.ErrUploadTooLarge):
				respondError(w, http.StatusRequestEntityTooLarge, err)
			case errors.Is(err, nzb.ErrEmptyDocument):
				respondError(w, http.StatusBadRequest, err)
			default:
				respondError(w, http.StatusBadRequest, err)
			}
			return
		}
		publishMutation("nzb.import", map[string]any{"queueItemId": item.QueueItemID, "libraryItemId": item.LibraryItemID})
		respondJSON(w, http.StatusCreated, item)
	})
	r.Post("/api/nzbs/import-url", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			URL      string `json:"url"`
			Password string `json:"password"`
		}
		if err := decodeJSONBody(r, &body); err != nil {
			if isRequestBodyTooLarge(err) {
				respondError(w, http.StatusBadRequest, err)
			} else {
				respondError(w, http.StatusBadRequest, errors.New("url required"))
			}
			return
		}
		if body.URL == "" {
			respondError(w, http.StatusBadRequest, errors.New("url required"))
			return
		}
		// Same atomic per-URL fetch-dedup guard as every other real NZB
		// fetch in the app (see Service.ClaimURLForFetch) -- this manual
		// import endpoint was the one caller of fetchRemoteURL that never
		// went through it, so a double form-submit, a second browser tab,
		// or a client-side retry of the same pasted URL could each trigger
		// their own live duplicate fetch from the indexer.
		if workflowSvc != nil && workflowSvc.ClaimURLForFetch(r.Context(), body.URL) {
			respondError(w, http.StatusBadRequest, errors.New("recently added, skipping duplicate fetch"))
			return
		}
		content, err := fetchRemoteURL(r.Context(), body.URL)
		if err != nil {
			respondError(w, http.StatusBadRequest, err)
			return
		}
		fileName := path.Base(body.URL)
		if fileName == "" || fileName == "." {
			fileName = "import.nzb"
		}
		if fileName, err = nzb.NameWithPassword(fileName, body.Password); err != nil {
			respondError(w, http.StatusBadRequest, err)
			return
		}
		item, err := queue.ImportNZB(r.Context(), fileName, bytes.NewReader(content))
		if err != nil {
			switch {
			case errors.Is(err, nzb.ErrUploadTooLarge):
				respondError(w, http.StatusRequestEntityTooLarge, err)
			case errors.Is(err, nzb.ErrEmptyDocument):
				respondError(w, http.StatusBadRequest, err)
			default:
				respondError(w, http.StatusBadRequest, err)
			}
			return
		}
		publishMutation("nzb.import", map[string]any{"queueItemId": item.QueueItemID, "libraryItemId": item.LibraryItemID})
		respondJSON(w, http.StatusCreated, item)
	})
}
