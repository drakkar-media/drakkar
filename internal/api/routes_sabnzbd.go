package api

import (
	"context"

	"github.com/drakkar-media/drakkar/internal/auth"
	"github.com/drakkar-media/drakkar/internal/config"
	"github.com/go-chi/chi/v5"
)

// mountSABnzbdRoutes registers the sabnzbd API routes.
func (d *routerDeps) mountSABnzbdRoutes(r chi.Router) {
	status := d.status
	workflowSvc := d.workflowSvc
	profilesRepo := d.profilesRepo
	userRepo := d.userRepo
	// Keep SAB protocol routes registered so existing clients receive a clear
	// disabled response while Servarr ownership semantics remain unresolved.
	if workflowSvc != nil {
		var authenticateSABToken func(context.Context, string) bool
		if userRepo != nil {
			authenticateSABToken = func(ctx context.Context, rawToken string) bool {
				_, ok := auth.AuthenticateAPIToken(ctx, userRepo, rawToken)
				return ok
			}
		}
		sabH := &sabHandler{
			importFn:          workflowSvc.ImportNZBFromPush,
			repo:              profilesRepo,
			enabled:           false,
			authenticateToken: authenticateSABToken,
			fuseMountPath: func() string {
				mp := status.Status().FuseMountPath
				if mp == "" {
					mp = config.DefaultFuseMountPath
				}
				return mp
			}(),
			claimURLForFetch: workflowSvc.ClaimURLForFetch,
		}
		r.HandleFunc("/sabnzbd/api", sabH.ServeHTTP)
		r.HandleFunc("/api/sabnzbd/api", sabH.ServeHTTP)
		r.HandleFunc("/dav/api", sabH.ServeHTTP)
	}
}
