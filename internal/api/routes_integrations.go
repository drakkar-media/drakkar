package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/drakkar-media/drakkar/internal/auth"
	"github.com/drakkar-media/drakkar/internal/observability"
	"github.com/drakkar-media/drakkar/internal/plex"
	"github.com/drakkar-media/drakkar/internal/seerr"
	"github.com/go-chi/chi/v5"
)

// mountIntegrationsRoutes registers the integrations API routes.
func (d *routerDeps) mountIntegrationsRoutes(r chi.Router) {
	workflowSvc := d.workflowSvc
	probeSvc := d.probeSvc
	plexClient := d.plexClient
	jellyfinClient := d.jellyfinClient
	userRepo := d.userRepo
	publishMutation := d.publishMutation
	r.Post("/api/integrations/probe", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if probeSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("integration probe unavailable"))
			return
		}
		report, err := probeSvc.Probe(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusAccepted, report)
	}))
	// Seerr webhook — Seerr calls this URL when a request is approved/available.
	// Configure in Seerr → Settings → Notifications → Webhook with URL:
	//   http://<drakkar-host>:8080/api/webhooks/seerr
	r.Post("/api/webhooks/seerr", func(w http.ResponseWriter, r *http.Request) {
		// This endpoint is in the auth middleware's public-path exemption list
		// (Seerr can't send a session cookie or the normal Bearer token flow),
		// so it enforces its own auth here: a valid API token is required on
		// every call, matching the shared-token flow in Settings → Seerr →
		// Webhook setup. Without this, anyone who can reach this URL
		// could forge a webhook call and trigger a sync.
		if userRepo != nil {
			authz := strings.TrimSpace(r.Header.Get("Authorization"))
			if authz == "" {
				respondError(w, http.StatusUnauthorized, errors.New("missing webhook token"))
				return
			}
			parts := strings.Fields(authz)
			if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
				respondError(w, http.StatusUnauthorized, errors.New("invalid webhook token"))
				return
			}
			if _, ok := auth.AuthenticateAPIToken(r.Context(), userRepo, parts[1]); !ok {
				respondError(w, http.StatusUnauthorized, errors.New("invalid webhook token"))
				return
			}
		}
		var payload seerr.WebhookPayload
		if err := decodeJSONBody(r, &payload); err != nil {
			respondError(w, http.StatusBadRequest, err)
			return
		}
		// Acknowledge immediately — never let Seerr time out waiting.
		respondJSON(w, http.StatusOK, map[string]any{"received": true})
		slog.Info("seerr webhook received", "notification", payload.NotificationType, "subject", payload.Subject)
		if !payload.IsActionable() {
			return
		}
		if workflowSvc == nil {
			return
		}
		// Trigger a sync in the background so this request returns fast.
		go func() {
			defer observability.Recover("seerr-webhook-sync")
			bgCtx := context.Background()
			result, err := workflowSvc.SyncRequests(bgCtx)
			if err != nil {
				slog.Error("seerr webhook: SyncRequests failed", "error", err)
				return
			}
			publishMutation("requests.sync_webhook", map[string]any{
				"notification": payload.NotificationType,
				"seen":         result.Seen,
				"created":      result.Created,
			})
			// SyncRequests' lifecycle-owned enrichment batch dispatches created
			// items at priority 0 once metadata is safe for title verification.
		}()
	})
	// Plex integration
	r.Post("/api/plex/test", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if plexClient == nil || !plexClient.Enabled() {
			respondJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "plex not configured"})
			return
		}
		result := plexClient.Test(r.Context())
		respondJSON(w, http.StatusOK, result)
	}))
	r.Post("/api/plex/refresh", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if plexClient == nil || !plexClient.Enabled() {
			respondError(w, http.StatusNotImplemented, errors.New("plex not configured"))
			return
		}
		// Backgrounded: refreshes every Plex library section sequentially, one
		// synchronous HTTP call each (15s client timeout) -- the automated
		// post-publish pipeline already runs this identical call in its own
		// goroutine with a bounded timeout for the same reason (a slow/flaky
		// Plex server shouldn't block the caller).
		go func() {
			defer observability.Recover("plex-refresh")
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := plexClient.RefreshSection(ctx, ""); err != nil {
				slog.Warn("plex refresh background", "err", err)
			}
		}()
		respondJSON(w, http.StatusAccepted, map[string]any{"queued": true})
	}))
	r.Get("/api/plex/libraries", func(w http.ResponseWriter, r *http.Request) {
		if plexClient == nil || !plexClient.Enabled() {
			respondJSON(w, http.StatusOK, map[string]any{"libraries": []any{}})
			return
		}
		libs, err := plexClient.Libraries(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"libraries": libs})
	})
	// Plex OAuth PIN flow
	r.Post("/api/plex/oauth/start", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		pin, err := plex.StartOAuth(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, pin)
	}))
	r.Post("/api/plex/oauth/poll", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			PinID int64 `json:"pinId"`
		}
		if err := decodeJSONBody(r, &body); err != nil {
			if isRequestBodyTooLarge(err) {
				respondError(w, http.StatusBadRequest, err)
			} else {
				respondError(w, http.StatusBadRequest, errors.New("pinId required"))
			}
			return
		}
		if body.PinID <= 0 {
			respondError(w, http.StatusBadRequest, errors.New("pinId required"))
			return
		}
		result, err := plex.PollOAuth(r.Context(), body.PinID)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, result)
	}))

	// Jellyfin integration
	r.Post("/api/jellyfin/test", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if jellyfinClient == nil || !jellyfinClient.Enabled() {
			respondJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "jellyfin not configured"})
			return
		}
		result := jellyfinClient.Test(r.Context())
		respondJSON(w, http.StatusOK, result)
	}))
	r.Post("/api/jellyfin/refresh", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if jellyfinClient == nil || !jellyfinClient.Enabled() {
			respondError(w, http.StatusNotImplemented, errors.New("jellyfin not configured"))
			return
		}
		if err := jellyfinClient.RefreshLibraries(r.Context()); err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"status": "refreshed"})
	}))
}
