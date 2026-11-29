package api

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/drakkar-media/drakkar/internal/config"
	"github.com/drakkar-media/drakkar/internal/stream"
	"github.com/go-chi/chi/v5"
)

// mountStreamsRoutes registers the streams API routes.
func (d *routerDeps) mountStreamsRoutes(r chi.Router) {
	status := d.status
	streamsProvider := d.streamsProvider
	r.Get("/api/streams", func(w http.ResponseWriter, r *http.Request) {
		var sessions []stream.SessionSnapshot
		if streamsProvider != nil {
			sessions = streamsProvider.ActiveSessions()
		}
		if sessions == nil {
			sessions = []stream.SessionSnapshot{}
		}
		respondJSON(w, http.StatusOK, map[string]any{"items": sessions})
	})

	r.Post("/api/streams/{sessionId}/stop", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if streamsProvider == nil {
			respondError(w, http.StatusNotImplemented, errors.New("streams unavailable"))
			return
		}
		sessionID := chi.URLParam(r, "sessionId")
		streamsProvider.Stop(sessionID)
		respondJSON(w, http.StatusOK, map[string]any{"stopped": true})
	}))

	// VFS browser — returns empty; content is served via HTTP at /content/{id}/{filename}.
	r.Get("/api/vfs", func(w http.ResponseWriter, r *http.Request) {
		base := status.Status().FuseMountPath
		if base == "" {
			base = config.DefaultFuseMountPath
		}
		reqPath := strings.TrimSpace(r.URL.Query().Get("path"))
		if reqPath == "" {
			reqPath = "/"
		}
		// Prevent directory traversal: filepath.Clean normalises ".." sequences,
		// then we assert the result stays inside base.
		clean := filepath.Clean("/" + reqPath)
		cleanBase := filepath.Clean(base)
		fullPath := filepath.Join(base, clean)
		if fullPath != cleanBase && !strings.HasPrefix(fullPath, cleanBase+"/") {
			respondError(w, http.StatusBadRequest, errors.New("invalid path"))
			return
		}
		entries, err := os.ReadDir(fullPath)
		if err != nil {
			if os.IsNotExist(err) {
				respondJSON(w, http.StatusOK, map[string]any{"path": clean, "entries": []any{}})
				return
			}
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		type VFSEntry struct {
			Name  string `json:"name"`
			Path  string `json:"path"`
			IsDir bool   `json:"isDir"`
			Size  int64  `json:"size"`
		}
		result := make([]VFSEntry, 0, len(entries))
		for _, e := range entries {
			entryPath := clean
			if entryPath == "/" {
				entryPath = "/" + e.Name()
			} else {
				entryPath = entryPath + "/" + e.Name()
			}
			size := int64(0)
			if !e.IsDir() {
				if info, err := e.Info(); err == nil {
					size = info.Size()
				}
			}
			result = append(result, VFSEntry{Name: e.Name(), Path: entryPath, IsDir: e.IsDir(), Size: size})
		}
		respondJSON(w, http.StatusOK, map[string]any{"path": clean, "entries": result})
	})
}
