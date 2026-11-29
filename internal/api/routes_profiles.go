package api

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/drakkar-media/drakkar/internal/database"
	"github.com/drakkar-media/drakkar/internal/policy"
	"github.com/go-chi/chi/v5"
)

// mountProfilesRoutes registers the profiles API routes.
func (d *routerDeps) mountProfilesRoutes(r chi.Router) {
	profilesRepo := d.profilesRepo
	policySvc := d.policySvc
	publishMutation := d.publishMutation
	r.Get("/api/policies", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if policySvc == nil {
			respondJSON(w, http.StatusOK, policy.DefaultSettings())
			return
		}
		settings, err := policySvc.Settings(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, settings)
	}))
	r.Put("/api/policies", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if policySvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("policy service unavailable"))
			return
		}
		var input policy.Settings
		if err := decodeJSONBody(r, &input); err != nil {
			respondError(w, http.StatusBadRequest, err)
			return
		}
		settings, err := policySvc.Update(r.Context(), input)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("policies.update", map[string]any{})
		respondJSON(w, http.StatusOK, settings)
	}))
	// Quality profiles — CRUD for user-configurable release ranking preferences.
	r.Get("/api/profiles", func(w http.ResponseWriter, r *http.Request) {
		if profilesRepo == nil {
			respondJSON(w, http.StatusOK, map[string]any{"profiles": []any{}})
			return
		}
		profiles, err := profilesRepo.ListQualityProfiles(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		if profiles == nil {
			profiles = []database.QualityProfile{}
		}
		respondJSON(w, http.StatusOK, map[string]any{"profiles": profiles})
	})
	r.Post("/api/profiles", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if profilesRepo == nil {
			respondError(w, http.StatusNotImplemented, errors.New("profiles unavailable"))
			return
		}
		var p database.QualityProfile
		if err := decodeJSONBody(r, &p); err != nil {
			respondError(w, http.StatusBadRequest, err)
			return
		}
		saved, err := profilesRepo.UpsertQualityProfile(r.Context(), p)
		if err != nil {
			if database.IsUniqueViolation(err) {
				respondError(w, http.StatusConflict, fmt.Errorf("a profile named %q already exists", p.Name))
				return
			}
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, saved)
	}))
	r.Delete("/api/profiles/{id}", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if profilesRepo == nil {
			respondError(w, http.StatusNotImplemented, errors.New("profiles unavailable"))
			return
		}
		id, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		if err := profilesRepo.DeleteQualityProfile(r.Context(), id); err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"deleted": id})
	}))
	r.Get("/api/quality-definitions", func(w http.ResponseWriter, r *http.Request) {
		if profilesRepo == nil {
			respondError(w, http.StatusNotImplemented, errors.New("profiles unavailable"))
			return
		}
		defs, err := profilesRepo.ListQualityDefinitions(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"definitions": defs})
	})
	r.Put("/api/quality-definitions/{id}", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if profilesRepo == nil {
			respondError(w, http.StatusNotImplemented, errors.New("profiles unavailable"))
			return
		}
		id, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		var d database.QualityDefinition
		if err := decodeJSONBody(r, &d); err != nil {
			respondError(w, http.StatusBadRequest, err)
			return
		}
		d.ID = id
		updated, err := profilesRepo.UpdateQualityDefinition(r.Context(), d)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, updated)
	}))
}
