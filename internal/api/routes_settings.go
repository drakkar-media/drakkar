package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/drakkar-media/drakkar/internal/config"
	"github.com/drakkar-media/drakkar/internal/database"
	"github.com/drakkar-media/drakkar/internal/privacy"
	"github.com/go-chi/chi/v5"
)

// mountSettingsRoutes registers the settings API routes.
func (d *routerDeps) mountSettingsRoutes(r chi.Router) {
	healthRepo := d.healthRepo
	settingsSvc := d.settingsSvc
	privacyMgr := d.privacyMgr
	indexerLister := d.indexerLister
	publishMutation := d.publishMutation
	r.Get("/api/settings", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if settingsSvc == nil {
			respondError(w, http.StatusServiceUnavailable, errors.New("settings service unavailable"))
			return
		}
		cfg, err := settingsSvc.GetSettings(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, redactedSettingsResponse(cfg))
	}))
	r.Put("/api/settings", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if settingsSvc == nil {
			respondError(w, http.StatusServiceUnavailable, errors.New("settings service unavailable"))
			return
		}
		var input config.Settings
		if err := decodeJSONBody(r, &input); err != nil {
			respondError(w, http.StatusBadRequest, fmt.Errorf("invalid body: %w", err))
			return
		}
		cfg, err := settingsSvc.UpdateSettings(r.Context(), input)
		if err != nil {
			respondError(w, http.StatusBadRequest, err)
			return
		}
		publishMutation("settings.update", map[string]any{})
		respondJSON(w, http.StatusOK, redactedSettingsResponse(cfg))
	}))
	r.Get("/api/settings/privacy/status", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if privacyMgr == nil {
			respondError(w, http.StatusServiceUnavailable, errors.New("privacy routing unavailable"))
			return
		}
		respondJSON(w, http.StatusOK, privacyMgr.Status())
	}))
	r.Post("/api/settings/privacy/test", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if privacyMgr == nil {
			respondError(w, http.StatusServiceUnavailable, errors.New("privacy routing unavailable"))
			return
		}
		var body struct {
			Mode       string                        `json:"mode"`
			SOCKS5     config.PrivacySOCKS5Config    `json:"socks5"`
			WireGuard  config.PrivacyWireGuardConfig `json:"wireguard"`
			TargetAddr string                        `json:"targetAddr"`
		}
		if err := decodeJSONBody(r, &body); err != nil {
			respondError(w, http.StatusBadRequest, fmt.Errorf("invalid body: %w", err))
			return
		}
		target := strings.TrimSpace(body.TargetAddr)
		if target == "" {
			// Default probe target: a well-known, always-reachable HTTPS host.
			// Good enough to prove the route itself works without depending on
			// any Drakkar-specific service being configured.
			target = "1.1.1.1:443"
		}
		mode := privacy.Mode(body.Mode)
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()

		// Secrets (WireGuard's whole config text, SOCKS5's password) are
		// never round-tripped to the browser once saved -- GET /api/settings
		// always returns them blank. If the caller is testing the mode
		// that's already active and didn't supply a fresh secret, they mean
		// "test what's currently running", not "test this blank candidate"
		// (which would otherwise fail to even parse). Probe the live active
		// route instead of building a new one from incomplete data.
		// The UI never receives saved secrets, so a blank one means "the
		// saved one". WireGuard without new config text tests the active
		// tunnel. SOCKS5 tests the submitted host/port/user with the saved
		// password -- probing the active route instead reported the OLD
		// proxy as reachable after the host or user had been changed.
		testingActiveModeWithoutFreshSecret := mode == privacyMgr.Mode() && mode == privacy.ModeWireGuard && strings.TrimSpace(body.WireGuard.ConfigText) == ""
		if mode == privacy.ModeSOCKS5 && strings.TrimSpace(body.SOCKS5.Password) == "" && strings.TrimSpace(body.SOCKS5.Username) != "" {
			body.SOCKS5.Password = privacyMgr.CurrentConfig().SOCKS5.Password
		}

		var testErr error
		if testingActiveModeWithoutFreshSecret {
			testErr = privacyMgr.Probe(ctx)
		} else {
			testCfg := privacy.Config{
				Mode: mode,
				SOCKS5: privacy.SOCKS5Config{
					Host:           body.SOCKS5.Host,
					Port:           body.SOCKS5.Port,
					Username:       body.SOCKS5.Username,
					Password:       body.SOCKS5.Password,
					TimeoutSeconds: body.SOCKS5.TimeoutSeconds,
				},
				WireGuardConfigText:     body.WireGuard.ConfigText,
				WireGuardTimeoutSeconds: body.WireGuard.TimeoutSeconds,
			}
			testErr = privacyMgr.Test(ctx, testCfg, target)
		}
		if testErr != nil {
			respondJSON(w, http.StatusOK, map[string]any{"ok": false, "error": testErr.Error()})
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"ok": true})
	}))
	r.Get("/api/indexers/names", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if indexerLister == nil {
			respondJSON(w, http.StatusOK, map[string]any{"names": []string{}})
			return
		}
		names, err := indexerLister.Indexers(r.Context())
		if err != nil {
			// Not fatal -- the frontend falls back to manual entry when this
			// list is unavailable (e.g. NZBHydra2 not configured/reachable).
			respondJSON(w, http.StatusOK, map[string]any{"names": []string{}, "error": err.Error()})
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"names": names})
	}))

	// Recent structured log lines from the application log file.
	r.Get("/api/logs", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		pageSize := 200
		if n, err := strconv.Atoi(r.URL.Query().Get("pageSize")); err == nil && n > 0 && n <= 2000 {
			pageSize = n
		} else if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 && n <= 2000 {
			// Back-compat with the old single-page `limit` param.
			pageSize = n
		}
		page := 1
		if n, err := strconv.Atoi(r.URL.Query().Get("page")); err == nil && n > 0 {
			page = n
		}
		levelFilter := strings.ToLower(r.URL.Query().Get("level"))
		// q: case-insensitive text match over the whole line (message,
		// service, request ids...), applied before paging.
		textFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
		logFile := config.DefaultLogsPath + "/drakkar.log"
		data, err := readRecentLogTail(logFile, logTailScanBytes)
		if err != nil {
			respondJSON(w, http.StatusOK, map[string]any{"lines": []any{}, "page": page, "pageSize": pageSize, "total": 0})
			return
		}
		rawLines := strings.Split(strings.TrimSpace(string(data)), "\n")
		// Collect every matching line, newest first, then slice out the
		// requested page -- avoids the old behavior of only ever being able
		// to see the most recent `limit` lines with no way to page further
		// back, which forced the frontend to render everything at once.
		type LogLine struct {
			Raw string `json:"raw"`
		}
		var matched []LogLine
		for i := len(rawLines) - 1; i >= 0; i-- {
			line := rawLines[i]
			if line == "" {
				continue
			}
			lower := strings.ToLower(line)
			if levelFilter != "" && !strings.Contains(lower, `"level":"`+levelFilter+`"`) {
				continue
			}
			if textFilter != "" && !strings.Contains(lower, textFilter) {
				continue
			}
			matched = append(matched, LogLine{Raw: line})
		}
		total := len(matched)
		start := (page - 1) * pageSize
		if start > total {
			start = total
		}
		end := start + pageSize
		if end > total {
			end = total
		}
		respondJSON(w, http.StatusOK, map[string]any{"lines": matched[start:end], "page": page, "pageSize": pageSize, "total": total})
	}))

	// ── Grab history ────────────────────────────────────────────────────────────
	// Download the NZB behind a library item's current release (backup,
	// debugging, handing a release to another tool).
	// Per-indexer grab/failure totals (last ?days=30). Failing indexers are
	// also ranked down automatically.
	r.Get("/api/indexer-stats", func(w http.ResponseWriter, r *http.Request) {
		src, ok := healthRepo.(interface {
			ListIndexerStats(ctx context.Context, days int) ([]database.IndexerStat, error)
		})
		if !ok {
			respondJSON(w, http.StatusOK, map[string]any{"items": []any{}})
			return
		}
		days, _ := strconv.Atoi(r.URL.Query().Get("days"))
		items, err := src.ListIndexerStats(r.Context(), days)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		if items == nil {
			items = []database.IndexerStat{}
		}
		respondJSON(w, http.StatusOK, map[string]any{"items": items})
	})
}

// settingsResponse is the redacted settings plus which secrets are stored.
type settingsResponse struct {
	config.Settings
	SecretsSet map[string]bool `json:"secretsSet"`
}

func redactedSettingsResponse(cfg config.Settings) settingsResponse {
	return settingsResponse{Settings: config.RedactSecrets(cfg), SecretsSet: config.SecretsSet(cfg)}
}
