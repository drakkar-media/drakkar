package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"os"

	"github.com/drakkar-media/drakkar/internal/auth"
	"github.com/drakkar-media/drakkar/internal/cache"
	"github.com/drakkar-media/drakkar/internal/catalog"
	"github.com/drakkar-media/drakkar/internal/config"
	"github.com/drakkar-media/drakkar/internal/database"
	"github.com/drakkar-media/drakkar/internal/frontend"
	"github.com/drakkar-media/drakkar/internal/jellyfin"
	"github.com/drakkar-media/drakkar/internal/library"
	"github.com/drakkar-media/drakkar/internal/maintenance"
	"github.com/drakkar-media/drakkar/internal/metrics"
	"github.com/drakkar-media/drakkar/internal/nzb"
	"github.com/drakkar-media/drakkar/internal/plex"
	"github.com/drakkar-media/drakkar/internal/policy"
	"github.com/drakkar-media/drakkar/internal/privacy"
	"github.com/drakkar-media/drakkar/internal/probe"
	"github.com/drakkar-media/drakkar/internal/stream"
	intsub "github.com/drakkar-media/drakkar/internal/subtitles"
	"github.com/drakkar-media/drakkar/internal/version"
	"github.com/drakkar-media/drakkar/internal/workflow"
	"github.com/go-chi/chi/v5"
)

// StatusService defines the operation the router uses to report the
// service's overall runtime status (health, version, active integrations).
type StatusService interface {
	Status() Status
}

// MetricsProvider defines the operations required to expose a snapshot of
// runtime metrics. Router accepts zero or more, so metrics collection is
// optional in deployments/tests that don't wire one up.
type MetricsProvider interface {
	Collect() metrics.Snapshot
}

// StreamsProvider defines the operations required to inspect and terminate
// active media streaming sessions from the API/dashboard.
type StreamsProvider interface {
	ActiveSessions() []stream.SessionSnapshot
	Stop(sessionID string)
}

// SpeedTestService defines the operation required to run an on-demand
// Usenet provider speed test.
type SpeedTestService interface {
	RunSpeedTest(ctx context.Context) (database.SpeedTestResult, error)
}

// HealthRepository defines the read/write operations the router needs for
// the health and consistency-check dashboards.
type HealthRepository interface {
	HealthSummary(ctx context.Context) (database.HealthSummary, error)
	ListHealthEntries(ctx context.Context) ([]database.HealthEntry, error)
	ListHealthEntriesPage(ctx context.Context, filter string, limit, offset int) (database.HealthEntriesPage, error)
	ListConsistencyIssues(ctx context.Context) ([]database.ConsistencyIssue, error)
	RecordHealthCheck(ctx context.Context, publicationID int64, ok bool) error
}

// ProfilesRepository defines the persistence operations backing quality
// profiles/definitions, custom formats, release block rules, indexer
// policies, subtitle profiles, and the SABnzbd-compatible queue/history
// views. It is the single dependency shared by handlers_profiles.go and
// sabnzbd_handlers.go.
type ProfilesRepository interface {
	ListQualityProfiles(ctx context.Context) ([]database.QualityProfile, error)
	UpsertQualityProfile(ctx context.Context, p database.QualityProfile) (database.QualityProfile, error)
	DeleteQualityProfile(ctx context.Context, id int64) error
	ListQualityDefinitions(ctx context.Context) ([]database.QualityDefinition, error)
	UpdateQualityDefinition(ctx context.Context, d database.QualityDefinition) (database.QualityDefinition, error)
	GetLibraryItemQualityProfile(ctx context.Context, libraryItemID int64) (*database.QualityProfile, error)
	SetLibraryItemQualityProfile(ctx context.Context, libraryItemID int64, profileID *int64) error
	SetMediaRequestQualityProfile(ctx context.Context, requestID int64, profileID *int64) (int64, error)
	GetGrabHistory(ctx context.Context, libraryItemID int64) ([]database.GrabHistoryEntry, error)
	ListCustomFormats(ctx context.Context) ([]database.CustomFormat, error)
	UpdateCustomFormat(ctx context.Context, f database.CustomFormat) (database.CustomFormat, error)
	DeleteCustomFormat(ctx context.Context, id int64) error
	UpsertCustomFormat(ctx context.Context, f database.CustomFormat) (database.CustomFormat, error)
	UpsertCustomFormatByName(ctx context.Context, f database.CustomFormat) (database.CustomFormat, error)
	ListReleaseBlockRules(ctx context.Context) ([]database.ReleaseBlockRule, error)
	UpsertReleaseBlockRule(ctx context.Context, r database.ReleaseBlockRule) (database.ReleaseBlockRule, error)
	UpdateReleaseBlockRule(ctx context.Context, r database.ReleaseBlockRule) (database.ReleaseBlockRule, error)
	DeleteReleaseBlockRule(ctx context.Context, id int64) error
	ListIndexerPolicies(ctx context.Context) ([]database.IndexerPolicy, error)
	UpsertIndexerPolicy(ctx context.Context, p database.IndexerPolicy) (database.IndexerPolicy, error)
	UpdateIndexerPolicy(ctx context.Context, p database.IndexerPolicy) (database.IndexerPolicy, error)
	DeleteIndexerPolicy(ctx context.Context, id int64) error
	ListSubtitleProfiles(ctx context.Context) ([]database.SubtitleProfile, error)
	CreateSubtitleProfile(ctx context.Context, p database.SubtitleProfile) (database.SubtitleProfile, error)
	UpdateSubtitleProfile(ctx context.Context, p database.SubtitleProfile) (database.SubtitleProfile, error)
	DeleteSubtitleProfile(ctx context.Context, id int64) error
	SetTVShowMonitoringMode(ctx context.Context, tvShowID int64, mode string) error
	ListSabQueueItems(ctx context.Context, category string, start, limit int) ([]database.SabQueueItem, int, error)
	ListSabHistoryItems(ctx context.Context, category string, start, limit int, ids []int64) ([]database.SabHistoryItem, int, error)
	DismissSabItems(ctx context.Context, libraryItemIDs []int64) error
}

// QueueService defines the operations required to list, import, and cancel
// download-queue items.
type QueueService interface {
	ListQueue(ctx context.Context) ([]database.QueueSnapshot, error)
	ListLibraryItems(ctx context.Context) ([]database.LibraryItemSummary, error)
	ListReleaseSummaries(ctx context.Context, libraryItemID int64) ([]database.ReleaseSummary, error)
	ImportNZB(ctx context.Context, fileName string, src io.Reader) (database.QueueSnapshot, error)
	ImportNZBForLibraryItem(ctx context.Context, libraryItemID int64, fileName string, src io.Reader) (database.QueueSnapshot, error)
	CancelNZB(ctx context.Context, nzbDocumentID int64) error
}

// CatalogService defines the read operations backing the dashboard, library
// browsing/search, discover (TMDB/TVDB lookup), and release-calendar views.
type CatalogService interface {
	Dashboard(ctx context.Context) (catalog.DashboardHome, error)
	ListLibraryCards(ctx context.Context) ([]catalog.MediaCard, error)
	SearchLibraryCards(ctx context.Context, query string) ([]catalog.MediaCard, error)
	DiscoverSearch(ctx context.Context, query string) (catalog.DiscoverSearchResult, error)
	DiscoverList(ctx context.Context, mediaType string, page int) (catalog.DiscoverListResult, error)
	DiscoverDetails(ctx context.Context, lookup catalog.DiscoverLookup) (catalog.DiscoverDetails, error)
	LibraryDetail(ctx context.Context, libraryItemID int64) (catalog.LibraryDetail, error)
	GetCurrentFile(ctx context.Context, libraryItemID int64) (*catalog.CurrentFile, error)
	ReleaseCalendar(ctx context.Context, month string) ([]catalog.CalendarEntry, error)
}

// IndexerLister lists the indexer names currently enabled in the upstream
// search provider (NZBHydra2), so the UI can offer a selectable list (e.g.
// Privacy Routing's per-indexer exclusion list) instead of requiring names
// to be typed by hand.
type IndexerLister interface {
	Indexers(ctx context.Context) ([]string, error)
}

// WorkflowService defines the operations that drive the media acquisition
// pipeline end to end: syncing requests from Seerr, searching indexers,
// selecting/rejecting/retrying release candidates, managing the work queue,
// backfilling metadata, and importing NZBs pushed from external clients
// (e.g. the SABnzbd-compatible shim). It is the largest and most central
// dependency of Router.
type WorkflowService interface {
	ListRequests(ctx context.Context) ([]database.MediaRequestSummary, error)
	SyncRequests(ctx context.Context) (workflow.SyncResult, error)
	CreateSeerrRequest(ctx context.Context, mediaType string, tmdbID int64) (workflow.SyncResult, error)
	CreateSeerrSeasonRequest(ctx context.Context, tmdbID int64, seasons []int) (workflow.SyncResult, error)
	SearchPendingLibrary(ctx context.Context) (workflow.BulkSearchResult, error)
	WorkQueueStatus(ctx context.Context) (workflow.WorkQueueStatus, error)
	PauseWorkQueue(ctx context.Context) (workflow.WorkQueueStatus, error)
	ResumeWorkQueue(ctx context.Context) (workflow.WorkQueueStatus, error)
	RetryFailedQueue(ctx context.Context) (workflow.BulkQueueRetryResult, error)
	ClearFailedQueue(ctx context.Context) (int, error)
	SearchLibrary(ctx context.Context, libraryItemID int64) (workflow.SearchResult, error)
	SelectRelease(ctx context.Context, releaseCandidateID int64) (workflow.ReleaseActionResult, error)
	RejectRelease(ctx context.Context, releaseCandidateID int64, reason string) (workflow.ReleaseActionResult, error)
	RestoreRelease(ctx context.Context, releaseCandidateID int64) (workflow.ReleaseActionResult, error)
	RestoreRejectedReleases(ctx context.Context, libraryItemID int64) (database.RejectedReleaseRestoreResult, error)
	SkipRelease(ctx context.Context, releaseCandidateID int64) (workflow.ReleaseActionResult, error)
	RetryQueueItem(ctx context.Context, queueItemID int64) (workflow.QueueRetryResult, error)
	PauseQueueItem(ctx context.Context, queueItemID int64) error
	ResumeQueueItem(ctx context.Context, queueItemID int64) error
	ManageQueueItem(ctx context.Context, queueItemID int64, action string) (workflow.QueueManageResult, error)
	ManageQueueItems(ctx context.Context, queueItemIDs []int64, action string) (workflow.BulkQueueRetryResult, error)
	ManageFailedQueue(ctx context.Context, action string) (workflow.BulkQueueRetryResult, error)
	BackfillMetadata(ctx context.Context) (workflow.BackfillMetadataResult, error)
	FillMissingEpisodes(ctx context.Context) (workflow.FillMissingEpisodesResult, error)
	PrioritizeTVShowMissing(ctx context.Context, tvShowID int64) (workflow.PrioritizeTVShowResult, error)
	SearchUpgrades(ctx context.Context) (workflow.UpgradeSearchResult, error)
	ManualSearch(ctx context.Context, query string, opts workflow.ManualSearchOptions) (workflow.ManualSearchResult, error)
	ManualImport(ctx context.Context, libraryItemID int64, title, externalURL, indexerName, resolution string, sizeBytes int64, score int) (workflow.ReleaseActionResult, error)
	ImportNZBFromPush(ctx context.Context, content io.Reader, filename, mediaType string) (string, error)
	ResetLibraryItem(ctx context.Context, libraryItemID int64) error
	DeleteMedia(ctx context.Context, libraryItemID int64) (workflow.MediaDeletionResult, error)
	ResetOrphanedAvailableItems(ctx context.Context) (workflow.ResetOrphanedAvailableItemsResult, error)
	PushMissingLibraryItemsToSeerr(ctx context.Context) (workflow.PushMissingToSeerrResult, error)
	SyncPlexDetectedShows(ctx context.Context) (workflow.SyncPlexDetectedResult, error)
	// ClaimURLForFetch atomically claims rawURL for a live fetch, returning
	// true if another caller already holds the claim (and this caller must
	// skip its own fetch to avoid a duplicate download from the indexer).
	// Backed by Postgres so the claim survives a process restart, unlike an
	// in-memory-only dedup guard.
	ClaimURLForFetch(ctx context.Context, rawURL string) bool
}

// PublicationService defines the operations required to (re)publish library
// items to the media server (Plex/Jellyfin) after their files change.
type PublicationService interface {
	RepublishLibraryItem(ctx context.Context, libraryItemID int64) error
	RepublishPendingLibrary(ctx context.Context) (library.BulkRepublishResult, error)
}

// MaintenanceService defines reservation of the shared deep-health worker.
// Implementations must reject overlapping scheduled, regular, and manual runs;
// an acquired run must release its reservation on every exit path.
type MaintenanceService interface {
	TryStartDeepNZBHealthCheck() (func(context.Context) (maintenance.Result, error), bool)
	// RepairArchiveRangeForRelease immediately re-inspects and repairs one
	// specific release's archive_ranges/virtual_files, without waiting for
	// the gradual background sweep to reach it. started=false means the
	// shared repair worker was already busy (scheduled sweep or another
	// manual call) and nothing was attempted.
	RepairArchiveRangeForRelease(ctx context.Context, selectedReleaseID int64) (changed bool, started bool, err error)
}

// CacheService defines the operation required to prune the on-disk segment
// cache.
type CacheService interface {
	Prune(ctx context.Context) (cache.PruneResult, error)
}

// SubtitleService defines the operations required to list, search for,
// download, and manage subtitles for library items.
type SubtitleService interface {
	ListSubtitles(ctx context.Context, libraryItemID int64) ([]database.SubtitleFileSummary, error)
	ListCandidates(ctx context.Context, libraryItemID int64) ([]database.SubtitleCandidateSummary, error)
	SearchCandidates(ctx context.Context, libraryItemID int64, languages []string) (intsub.SearchResult, error)
	DownloadCandidate(ctx context.Context, candidateID int64) (intsub.UploadResult, error)
	UploadSubtitle(ctx context.Context, libraryItemID int64, language, fileName string, src io.Reader) (intsub.UploadResult, error)
	DeleteSubtitle(ctx context.Context, subtitleID int64) error
	DeleteAllForItem(ctx context.Context, libraryItemID int64) error
	ListLibraryState(ctx context.Context, filter database.SubtitleLibraryFilter) (database.SubtitleLibraryPage, error)
}

// BlocklistService defines the operations required to list, create, update,
// and clear blocklist entries that prevent specific releases from being
// re-selected.
type BlocklistService interface {
	List(ctx context.Context) ([]database.BlocklistItemSummary, error)
	ListPaged(ctx context.Context, f database.BlocklistFilter) (database.BlocklistPage, error)
	Stats(ctx context.Context) (database.BlocklistStats, error)
	Create(ctx context.Context, item database.BlocklistMutation) (database.BlocklistItemSummary, error)
	Update(ctx context.Context, id int64, item database.BlocklistMutation) (database.BlocklistItemSummary, error)
	Clear(ctx context.Context, id int64) error
	ClearAll(ctx context.Context) (database.BlocklistClearResult, error)
	ClearByReason(ctx context.Context, reason string) (database.BlocklistClearResult, error)
}

// IntegrationProbeService defines the operation required to actively probe
// configured external integrations (indexer, metadata providers, media
// servers) and report their reachability.
type IntegrationProbeService interface {
	Probe(ctx context.Context) (probe.Report, error)
}

// TaskSchedule describes one recurring background task for the
// tasks/schedules dashboard: its display grouping, configured interval, and
// most recent run outcome.
type TaskSchedule struct {
	ID           string     `json:"id"`
	Label        string     `json:"label"`
	Group        string     `json:"group"`
	Interval     string     `json:"interval"`
	Automated    bool       `json:"automated"`
	LastRunAt    *time.Time `json:"lastRunAt,omitempty"`
	LastRunState string     `json:"lastRunState"`
}

// TaskScheduleProvider defines the operation required to enumerate the
// scheduled background tasks and their last-run status.
type TaskScheduleProvider interface {
	ListTaskSchedules(ctx context.Context) ([]TaskSchedule, error)
}

// PolicyService defines the operations required to read and update
// ranking/selection policy settings (e.g. scoring weights, tie-break rules).
type PolicyService interface {
	Settings(ctx context.Context) (policy.Settings, error)
	Update(ctx context.Context, input policy.Settings) (policy.Settings, error)
}

// SettingsService defines the operations required to read and update the
// application's runtime configuration.
type SettingsService interface {
	GetSettings(ctx context.Context) (config.Settings, error)
	UpdateSettings(ctx context.Context, cfg config.Settings) (config.Settings, error)
}

type libraryPageResponse struct {
	Items          []catalog.MediaCard `json:"items"`
	Page           int                 `json:"page"`
	PageSize       int                 `json:"pageSize"`
	Total          int                 `json:"total"`
	TotalPages     int                 `json:"totalPages"`
	TotalMonitored int                 `json:"totalMonitored"`
	SumAvailable   int                 `json:"sumAvailable"`
	SumMissing     int                 `json:"sumMissing"`
	CountActive    int                 `json:"countActive"`
}

// EventBroker fans out server-sent events (SSE) to every connected client,
// used by the frontend to receive live updates (queue mutations, release
// actions) without polling.
//
// EventBroker is safe for concurrent use. A nil *EventBroker is valid and
// Publish becomes a no-op, so the broker is optional wherever it's threaded
// through.
type EventBroker struct {
	mu      sync.Mutex
	clients map[chan []byte]struct{}
}

// Status reports the service's overall runtime state: version, health,
// active integrations, and the runtime configuration relevant to the
// frontend (cache/read-ahead limits, FUSE mount path).
type Status struct {
	Service              string         `json:"service"`
	Version              string         `json:"version"`
	Healthy              bool           `json:"healthy"`
	StartedAt            time.Time      `json:"startedAt"`
	Settings             map[string]any `json:"settings"`
	Integrations         Integrations   `json:"integrations"`
	FuseMountPath        string         `json:"fuseMountPath"`
	DiskCacheLimitBytes  int64          `json:"diskCacheLimitBytes"`
	ReadAheadLimitBytes  int64          `json:"readAheadLimitBytes"`
	MemoryHotCacheBytes  int64          `json:"memoryHotCacheBytes"`
	NZBUploadLimitBytes  int64          `json:"nzbUploadLimitBytes"`
	BackgroundQueueDepth int            `json:"backgroundQueueDepth"`
	// Components holds the latest readiness probe per dependency
	// ("database", "valkey"); empty until the first probe has run.
	Components      map[string]ComponentHealth `json:"components,omitempty"`
	requestSecurity auth.RequestSecurityConfig
}

// ComponentHealth is one dependency's latest readiness probe result.
type ComponentHealth struct {
	OK        bool      `json:"ok"`
	Error     string    `json:"error,omitempty"`
	LatencyMs int64     `json:"latencyMs"`
	CheckedAt time.Time `json:"checkedAt"`
}

// Integrations reports the enabled/configured state of every external
// integration the service can use.
type Integrations struct {
	Seerr             IntegrationStatus            `json:"seerr"`
	NZBHydra2         IntegrationStatus            `json:"nzbhydra2"`
	Usenet            IntegrationStatus            `json:"usenet"`
	TMDB              IntegrationStatus            `json:"tmdb"`
	TVDB              IntegrationStatus            `json:"tvdb"`
	Subtitles         IntegrationStatus            `json:"subtitles"`
	SubtitleProviders map[string]IntegrationStatus `json:"subtitleProviders"`
}

// IntegrationStatus reports whether a single external integration is
// enabled and fully configured (e.g. has the credentials it needs to
// function), with a human-readable Detail explaining the current state.
type IntegrationStatus struct {
	Enabled    bool   `json:"enabled"`
	Configured bool   `json:"configured"`
	Detail     string `json:"detail,omitempty"`
	Count      int    `json:"count,omitempty"`
}

// NewEventBroker creates an EventBroker with no connected clients.
func NewEventBroker() *EventBroker {
	return &EventBroker{clients: make(map[chan []byte]struct{})}
}

// Publish encodes event as JSON and delivers it to every currently
// connected SSE client. Delivery is best-effort and never blocks the
// publisher: for a client whose buffer is full, the OLDEST queued event is
// dropped to make room, since the newest event reflects the current state
// (it used to drop the newest, leaving a slow client acting on stale
// events). Safe to call on a nil broker.
func (b *EventBroker) Publish(event map[string]any) {
	if b == nil {
		return
	}
	raw, _ := json.Marshal(event)
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch := range b.clients {
		select {
		case ch <- raw:
			continue
		default:
		}
		select {
		case <-ch:
		default:
		}
		select {
		case ch <- raw:
		default:
		}
	}
}

// Router builds and returns the complete HTTP router for the service.
//
// It wires every dependency (queue, workflow, catalog, subtitles,
// blocklist, health, profiles, settings, auth, etc.) to its corresponding
// route group and registers session/API-key auth and CORS middleware. Most
// service dependencies are interfaces so callers (production wiring and
// tests) can supply partial or nil implementations; individual handlers
// respond 501/503 when a required dependency is nil rather than panicking,
// except where noted at the specific handler. metricsProvider is variadic
// so metrics collection remains entirely optional.
//
// The returned chi.Router is safe to mount directly as an http.Handler.
// updateChecker is shared by every router instance (one cache per process).
var updateChecker = &version.UpdateChecker{}

func Router(status StatusService, queue QueueService, workflowSvc WorkflowService, publication PublicationService, maintenance MaintenanceService, cacheSvc CacheService, subtitleSvc SubtitleService, blocklistSvc BlocklistService, probeSvc IntegrationProbeService, catalogSvc CatalogService, broker *EventBroker, healthRepo HealthRepository, streamsProvider StreamsProvider, profilesRepo ProfilesRepository, taskSchedules TaskScheduleProvider, policySvc PolicyService, plexClient *plex.Client, jellyfinClient *jellyfin.Client, settingsSvc SettingsService, privacyMgr *privacy.Manager, indexerLister IndexerLister, userRepo UserRepository, speedTestSvc SpeedTestService, metricsProvider ...MetricsProvider) chi.Router {
	r := chi.NewRouter()
	if privacyMgr != nil {
		dial := privacyMgr.DialContext
		protectedDial.Store(&dial)
	}
	requestSecurity := auth.RequestSecurityConfig{}
	if status != nil {
		requestSecurity = status.Status().requestSecurity
	}
	r.Use(corsMiddleware)
	r.Use(authMiddlewareFor(userRepo, requestSecurity))
	r.Use(requestBodyLimitMiddleware(status))
	publishMutation := func(kind string, fields map[string]any) {
		if broker == nil {
			return
		}
		event := map[string]any{"kind": kind, "at": time.Now().UTC()}
		for key, value := range fields {
			event[key] = value
		}
		broker.Publish(event)
	}
	filterLibraryCards := func(items []catalog.MediaCard, kind, state, query string) []catalog.MediaCard {
		kind = strings.TrimSpace(strings.ToLower(kind))
		state = strings.TrimSpace(strings.ToLower(state))
		query = strings.TrimSpace(strings.ToLower(query))
		activeStates := map[string]struct{}{
			"searching": {}, "ranking": {}, "selected": {}, "fetching_nzb": {},
			"indexing": {}, "preflight": {}, "publishing": {}, "downloading": {},
		}
		filtered := make([]catalog.MediaCard, 0, len(items))
		for _, item := range items {
			mappedType := item.MediaType
			if mappedType == "episode" {
				mappedType = "tv"
			}
			if kind != "" && kind != "all" && mappedType != kind {
				continue
			}
			_, isActive := activeStates[strings.ToLower(item.QueueState)]
			switch state {
			case "", "all":
			case "available":
				if !item.Available {
					continue
				}
			case "active":
				if !isActive {
					continue
				}
			case "failed":
				if item.QueueState != "failed" {
					continue
				}
			case "missing":
				if item.Available || isActive {
					continue
				}
			}
			if query != "" {
				hay := strings.ToLower(item.Title)
				if item.Year > 0 {
					hay += " " + strconv.Itoa(item.Year)
				}
				if !strings.Contains(hay, query) {
					continue
				}
			}
			filtered = append(filtered, item)
		}
		return filtered
	}

	d := &routerDeps{
		status:             status,
		queue:              queue,
		workflowSvc:        workflowSvc,
		publication:        publication,
		maintenance:        maintenance,
		cacheSvc:           cacheSvc,
		subtitleSvc:        subtitleSvc,
		blocklistSvc:       blocklistSvc,
		probeSvc:           probeSvc,
		catalogSvc:         catalogSvc,
		broker:             broker,
		healthRepo:         healthRepo,
		streamsProvider:    streamsProvider,
		profilesRepo:       profilesRepo,
		taskSchedules:      taskSchedules,
		policySvc:          policySvc,
		plexClient:         plexClient,
		jellyfinClient:     jellyfinClient,
		settingsSvc:        settingsSvc,
		privacyMgr:         privacyMgr,
		indexerLister:      indexerLister,
		userRepo:           userRepo,
		speedTestSvc:       speedTestSvc,
		metricsProvider:    metricsProvider,
		requestSecurity:    requestSecurity,
		publishMutation:    publishMutation,
		filterLibraryCards: filterLibraryCards,
	}
	d.mountSABnzbdRoutes(r)
	d.mountSystemRoutes(r)
	d.mountIntegrationsRoutes(r)
	d.mountQueueRoutes(r)
	d.mountCatalogRoutes(r)
	d.mountLibraryRoutes(r)
	d.mountSubtitlesRoutes(r)
	d.mountMaintenanceRoutes(r)
	d.mountStreamsRoutes(r)
	d.mountHealthRoutes(r)
	d.mountProfilesRoutes(r)
	d.mountSettingsRoutes(r)

	// ── Custom formats, release block rules, indexer policies, subtitle profiles ──
	registerProfileRoutes(r, profilesRepo)
	if backupService, ok := settingsSvc.(SystemBackupService); ok {
		registerSystemBackupRoutes(r, backupService)
	}

	// ── Auth, setup and user management ─────────────────────────────────────────
	mountSetupRoutes(r, userRepo, requestSecurity)
	mountAuthRoutes(r, userRepo, requestSecurity)
	mountUserRoutes(r, userRepo)

	// OpenAPI spec and Scalar docs UI (public).
	r.Get("/openapi.json", serveOpenAPISpec)
	r.Get("/docs", serveScalarDocs)

	// Model Context Protocol endpoint for AI assistants; tools replay REST
	// calls through this same router (see mcp.go).
	r.Handle(mcpPath, newMCPHandler(r))

	// Serve the embedded SvelteKit SPA for all non-API routes, with SPA fallback.
	r.Mount("/", frontend.Handler())
	return r
}

// authMiddlewareFor builds the auth middleware using the user repo.
// Public prefixes (setup, login/logout, webhooks, sabnzbd) pass through unauthenticated.
// When repo is nil (e.g. in tests) all requests pass through unauthenticated.
func authMiddlewareFor(repo UserRepository, security auth.RequestSecurityConfig) func(http.Handler) http.Handler {
	if repo == nil {
		return func(next http.Handler) http.Handler { return next }
	}
	exempt := []string{
		"/api/setup/",
		"/api/auth/login",
		"/api/auth/logout",
		"/api/webhooks/",
		"/dav/api",
		"/api/sabnzbd/",
		"/sabnzbd/",
		"/openapi.json",
		"/docs",
	}
	return auth.Middleware(repo, exempt, security)
}

// ServeHTTP streams events to a single SSE client for the lifetime of the
// connection: an initial "ready" event, then a "message" event for every
// published event and a "heartbeat" every 20s to keep the connection alive
// through intermediate proxies. Returns once the request context is
// canceled (client disconnect).
func (b *EventBroker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "stream unsupported", http.StatusInternalServerError)
		return
	}
	headers := w.Header()
	headers.Set("Content-Type", "text/event-stream")
	headers.Set("Cache-Control", "no-cache")
	headers.Set("Connection", "keep-alive")

	ch := make(chan []byte, 64)
	b.mu.Lock()
	b.clients[ch] = struct{}{}
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.clients, ch)
		b.mu.Unlock()
	}()

	fmt.Fprintf(w, "event: ready\ndata: {\"service\":\"drakkar\"}\n\n")
	flusher.Flush()
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case msg := <-ch:
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", msg)
			flusher.Flush()
		case <-ticker.C:
			fmt.Fprintf(w, "event: heartbeat\ndata: {}\n\n")
			flusher.Flush()
		}
	}
}

// corsMiddleware allows cross-origin requests (needed when the frontend is
// served from a different host/port than the API, e.g. local dev) while
// only granting credentialed (cookie-bearing) access to requests whose
// Origin matches the request's own Host.
func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			// Only send the session cookie for genuinely same-host requests
			// (e.g. a different scheme/port on the same box). The frontend
			// is served from the same origin as the API, so this never
			// affects normal use — it only stops an arbitrary third-party
			// origin from making credentialed (cookie-bearing) requests.
			if originHost(origin) == r.Host {
				w.Header().Set("Access-Control-Allow-Credentials", "true")
			}
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Api-Key, X-API-KEY")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// originHost extracts the host:port portion of an Origin header value for
// comparison against http.Request.Host.
func originHost(origin string) string {
	u, err := url.Parse(origin)
	if err != nil {
		return ""
	}
	return u.Host
}

// libStatusPriority mirrors the frontend itemStatus/STATUS_ORDER for server-side sort:
// 0=available, 1=partial, 2=active/unreleased, 3=missing/failed.
func libStatusPriority(item catalog.MediaCard) int {
	switch strings.ToLower(item.QueueState) {
	case "searching", "ranking", "selected", "fetching_nzb", "indexing", "preflight", "publishing", "downloading":
		return 2
	case "failed":
		return 3
	case "requested":
		return 2
	}
	if item.Available {
		if (item.MediaType == "tv" || item.MediaType == "episode") && item.MissingCount > 0 {
			return 1
		}
		return 0
	}
	if item.MissingCount > 0 && item.AvailableCount > 0 {
		return 1
	}
	return 3
}

// logTailScanBytes bounds how much of the log file /api/logs ever reads.
// The log file has no rotation and grows unbounded (confirmed live
// 2026-08-10 at 978MB after ~2 months) -- reading and splitting the whole
// thing into lines on every single request, regardless of the page
// requested, made the Settings > Logs tab take many seconds to load. 32MB
// covers a very large number of recent lines for any reasonable paging
// depth; older history is still available via the full-log download link.
const logTailScanBytes = 32 * 1024 * 1024

// readRecentLogTail reads at most maxBytes from the end of path, dropping
// any partial first line left over from seeking into the middle of a line.
func readRecentLogTail(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}

	size := info.Size()
	start := int64(0)
	if size > maxBytes {
		start = size - maxBytes
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	if start > 0 {
		// Drop the partial line left over from seeking mid-line.
		if idx := bytes.IndexByte(data, '\n'); idx >= 0 {
			data = data[idx+1:]
		}
	}
	return data, nil
}

// respondJSON writes payload as a JSON response body with the given status
// code, used by every handler in this package as the standard success
// response shape.
func respondJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// respondError writes err as the standard {"error": "..."} JSON error body
// with the given status code.
func respondError(w http.ResponseWriter, status int, err error) {
	if isRequestBodyTooLarge(err) {
		status = http.StatusRequestEntityTooLarge
		err = errRequestBodyTooLarge
	}
	respondJSON(w, status, map[string]any{
		"error": err.Error(),
	})
}

// parseInt64URLParam parses the named chi URL param as an int64. On failure it
// writes the standard respondError 400 JSON body (using the underlying
// strconv.ParseInt error as the message, matching every existing call site's
// behavior) and returns ok=false so the caller can just `return`.
func parseInt64URLParam(w http.ResponseWriter, r *http.Request, paramName string) (int64, bool) {
	value, err := strconv.ParseInt(chi.URLParam(r, paramName), 10, 64)
	if err != nil {
		respondError(w, http.StatusBadRequest, err)
		return 0, false
	}
	return value, true
}

// requireAdmin wraps a handler so only an authenticated admin can reach it.
// Settings, policies, and the blocklist expose credentials and system-wide
// behavior — a non-admin "user" account (creatable via handleCreateUser)
// must not be able to read or mutate them. The same applies to destructive
// or system-wide actions (bulk queue/library operations, maintenance, cache
// prune, stream stop, media-server integration, ranking/profile config and
// logs). Ordinary per-item actions (requesting media, searching/grabbing
// from the release picker, per-item queue actions, resetting/republishing
// or deleting a subtitle on one item, own account, playback) stay ungated; see
// TestAdminGatedRoutes / TestOrdinaryUserRoutesNotAdminGated.
func requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		claims, ok := auth.FromContext(r.Context())
		if !ok || claims.Role != "admin" {
			respondError(w, http.StatusForbidden, errors.New("admin role required"))
			return
		}
		next(w, r)
	}
}

// StatusFromConfig builds the Status reported via /api/status from the
// current runtime configuration. Settings are redacted (secrets stripped)
// before being embedded, since Status is served over the API.
func StatusFromConfig(rt config.Runtime, cfg config.Settings, startedAt time.Time, healthy bool) Status {
	return Status{
		Service:             "drakkar",
		Version:             version.Version,
		Healthy:             healthy,
		StartedAt:           startedAt,
		Settings:            config.RedactedSettings(cfg),
		Integrations:        integrationStatusFromConfig(cfg),
		FuseMountPath:       rt.FuseMountPath,
		DiskCacheLimitBytes: rt.DiskCacheLimitBytes,
		ReadAheadLimitBytes: rt.ReadAheadLimitBytes,
		MemoryHotCacheBytes: rt.MemoryHotCacheMaxBytes,
		NZBUploadLimitBytes: rt.NZBUploadLimitBytes,
		requestSecurity: auth.RequestSecurityConfig{
			ForceSecureCookies: rt.AuthCookieSecure,
			TrustProxyHeaders:  rt.AuthTrustProxyHeaders,
		},
	}
}

// integrationStatusFromConfig derives the enabled/configured state of every
// external integration from the current configuration, without making any
// network calls (unlike IntegrationProbeService.Probe, which actively
// checks reachability).
func integrationStatusFromConfig(cfg config.Settings) Integrations {
	subtitleProviders := make(map[string]IntegrationStatus, len(cfg.Subtitles.Providers))
	configuredSubtitleProviders := 0
	enabledSubtitleProviders := 0
	for name, provider := range cfg.Subtitles.Providers {
		status := subtitleProviderStatus(provider)
		subtitleProviders[name] = status
		if status.Enabled {
			enabledSubtitleProviders++
		}
		if status.Configured {
			configuredSubtitleProviders++
		}
	}

	usenetEnabled := 0
	usenetConfigured := 0
	for _, provider := range cfg.Usenet.Providers {
		if provider.Enabled {
			usenetEnabled++
		}
		if provider.Enabled && provider.Host != "" && provider.Username != "" && provider.Password != "" {
			usenetConfigured++
		}
	}

	subtitles := IntegrationStatus{
		Enabled:    cfg.Subtitles.Enabled,
		Configured: cfg.Subtitles.Enabled && len(cfg.Subtitles.Languages) > 0 && configuredSubtitleProviders > 0,
		Count:      configuredSubtitleProviders,
	}
	switch {
	case !cfg.Subtitles.Enabled:
		subtitles.Detail = "disabled"
	case len(cfg.Subtitles.Languages) == 0:
		subtitles.Detail = "no subtitle languages configured"
	case enabledSubtitleProviders == 0:
		subtitles.Detail = "no subtitle providers enabled"
	case configuredSubtitleProviders == 0:
		subtitles.Detail = "subtitle providers enabled but credentials missing"
	default:
		subtitles.Detail = fmt.Sprintf("%d subtitle provider(s) configured", configuredSubtitleProviders)
	}

	return Integrations{
		Seerr: integrationStatus(
			cfg.Seerr.URL != "",
			cfg.Seerr.URL != "" && cfg.Seerr.APIKey != "",
			"URL and API key required",
			"configured",
		),
		NZBHydra2: integrationStatus(
			cfg.NZBHydra2.URL != "",
			cfg.NZBHydra2.URL != "" && cfg.NZBHydra2.APIKey != "",
			"URL and API key required",
			"configured",
		),
		Usenet: IntegrationStatus{
			Enabled:    usenetEnabled > 0,
			Configured: usenetConfigured > 0,
			Count:      usenetConfigured,
			Detail:     usenetDetail(usenetEnabled, usenetConfigured),
		},
		TMDB: integrationStatus(
			true,
			cfg.Metadata.TMDB.APIKey != "",
			"API key required",
			"configured",
		),
		TVDB: integrationStatus(
			true,
			cfg.Metadata.TVDB.APIKey != "",
			"API key required",
			"configured",
		),
		Subtitles:         subtitles,
		SubtitleProviders: subtitleProviders,
	}
}

// integrationStatus builds an IntegrationStatus, choosing configuredDetail
// or missingDetail as the human-readable Detail depending on configured.
func integrationStatus(enabled, configured bool, missingDetail, configuredDetail string) IntegrationStatus {
	status := IntegrationStatus{
		Enabled:    enabled,
		Configured: configured,
	}
	if configured {
		status.Detail = configuredDetail
	} else {
		status.Detail = missingDetail
	}
	return status
}

// subtitleProviderStatus classifies a single subtitle provider's
// credentials, distinguishing a missing API key from an incomplete
// username/password pair so the status detail points at the specific
// missing field.
func subtitleProviderStatus(provider config.SubtitleAuth) IntegrationStatus {
	switch {
	case !provider.Enabled:
		return IntegrationStatus{Enabled: false, Configured: false, Detail: "disabled"}
	case provider.APIKey == "":
		return IntegrationStatus{Enabled: true, Configured: false, Detail: "API key required"}
	case provider.Username == "" && provider.Password != "":
		return IntegrationStatus{Enabled: true, Configured: false, Detail: "username required"}
	case provider.Username != "" && provider.Password == "":
		return IntegrationStatus{Enabled: true, Configured: false, Detail: "password required"}
	default:
		return IntegrationStatus{Enabled: true, Configured: true, Detail: "configured"}
	}
}

// usenetDetail builds the human-readable detail string for the Usenet
// integration status from provider counts.
func usenetDetail(enabled, configured int) string {
	switch {
	case enabled == 0:
		return "no enabled providers"
	case configured == 0:
		return "enabled providers missing host or credentials"
	default:
		return fmt.Sprintf("%d provider(s) configured", configured)
	}
}

// importNZBRequest imports an NZB from the request body, dispatching to the
// multipart form path when the client uploaded it as multipart/form-data
// and otherwise treating the entire body as the raw NZB document.
func importNZBRequest(r *http.Request, queue QueueService) (database.QueueSnapshot, error) {
	if isMultipartRequest(r) {
		return importMultipartNZB(r, queue)
	}
	fileName, err := nzb.NameWithPassword(nzb.ImportRawBodyName(r.Header.Get("Content-Disposition")), r.URL.Query().Get("password"))
	if err != nil {
		return database.QueueSnapshot{}, err
	}
	return queue.ImportNZB(r.Context(), fileName, r.Body)
}

// importMultipartNZB imports the NZB uploaded under the "file" form field of
// a multipart/form-data request.
func importMultipartNZB(r *http.Request, queue QueueService) (database.QueueSnapshot, error) {
	if err := r.ParseMultipartForm(2 << 20); err != nil {
		return database.QueueSnapshot{}, err
	}
	defer r.MultipartForm.RemoveAll()
	file, header, err := r.FormFile("file")
	if err != nil {
		return database.QueueSnapshot{}, err
	}
	defer file.Close()
	fileName, err := nzb.NameWithPassword(multipartFileName(header), r.FormValue("password"))
	if err != nil {
		return database.QueueSnapshot{}, err
	}
	return queue.ImportNZB(r.Context(), fileName, file)
}

// multipartFileName resolves the uploaded file's name, falling back to a
// generic name when header is nil (no file part present).
func multipartFileName(header *multipart.FileHeader) string {
	if header == nil {
		return "imported.nzb"
	}
	return nzb.ImportHTTPFileName(header.Filename)
}

// uploadSubtitleRequest uploads a subtitle for libraryItemID from either a
// multipart/form-data body (file + language field) or, for simple clients,
// a raw body with language/fileName supplied as query parameters.
func uploadSubtitleRequest(r *http.Request, subtitles SubtitleService, libraryItemID int64) (intsub.UploadResult, error) {
	if isMultipartRequest(r) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			return intsub.UploadResult{}, err
		}
		defer r.MultipartForm.RemoveAll()
		language := r.FormValue("language")
		file, header, err := r.FormFile("file")
		if err != nil {
			return intsub.UploadResult{}, err
		}
		defer file.Close()
		return subtitles.UploadSubtitle(r.Context(), libraryItemID, language, multipartFileName(header), file)
	}
	language := r.URL.Query().Get("language")
	fileName := r.URL.Query().Get("fileName")
	if fileName == "" {
		fileName = "subtitle.srt"
	}
	return subtitles.UploadSubtitle(r.Context(), libraryItemID, language, fileName, r.Body)
}

// parseManualBlocklistMutation decodes a manual blocklist create/update
// request body and derives the entry's dedup key via manualBlocklistKey.
func parseManualBlocklistMutation(r *http.Request) (database.BlocklistMutation, error) {
	var body struct {
		Key          string     `json:"key"`
		KeyType      string     `json:"keyType"`
		ExternalURL  string     `json:"externalUrl"`
		ReleaseTitle string     `json:"releaseTitle"`
		IndexerName  string     `json:"indexerName"`
		SizeMB       int64      `json:"sizeMb"`
		PostedDate   string     `json:"postedDate"`
		Reason       string     `json:"reason"`
		ExpiresAt    *time.Time `json:"expiresAt"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		return database.BlocklistMutation{}, err
	}
	key, err := manualBlocklistKey(body.KeyType, body.Key, body.ExternalURL, body.ReleaseTitle, body.IndexerName, body.SizeMB, body.PostedDate)
	if err != nil {
		return database.BlocklistMutation{}, err
	}
	return database.BlocklistMutation{
		Key:       key,
		Reason:    strings.TrimSpace(body.Reason),
		ExpiresAt: body.ExpiresAt,
	}, nil
}

// manualBlocklistKey builds the blocklist dedup key for a manually created
// entry. Supported keyTypes are "raw" (caller-supplied literal key),
// "external_url" (keyed on the release's URL), and "release_signature"
// (keyed on a normalized title/indexer/size-bucket/date-bucket tuple, so
// near-duplicate re-postings of the same release still collide on the same
// key). An unrecognized keyType is rejected rather than silently falling
// back to "raw".
func manualBlocklistKey(keyType, rawKey, externalURL, releaseTitle, indexerName string, sizeMB int64, postedDate string) (string, error) {
	switch strings.TrimSpace(keyType) {
	case "", "raw":
		key := strings.TrimSpace(rawKey)
		if key == "" {
			return "", errors.New("key is required")
		}
		return key, nil
	case "external_url":
		if strings.TrimSpace(externalURL) == "" {
			return "", errors.New("externalUrl is required")
		}
		return "external_url:" + strings.TrimSpace(externalURL), nil
	case "release_signature":
		titleKey := database.NormalizeReleaseTitle(strings.TrimSpace(releaseTitle))
		if titleKey == "" {
			return "", errors.New("releaseTitle is required")
		}
		indexerKey := database.NormalizeReleaseTitle(strings.TrimSpace(indexerName))
		sizeBucket := "0"
		if sizeMB > 0 {
			sizeBucket = strconv.FormatInt(sizeMB, 10)
		}
		dateBucket := "none"
		if strings.TrimSpace(postedDate) != "" {
			value, err := time.Parse("2006-01-02", strings.TrimSpace(postedDate))
			if err != nil {
				return "", fmt.Errorf("invalid postedDate: %w", err)
			}
			dateBucket = value.UTC().Format("2006-01-02")
		}
		return "release_signature:" + strings.Join([]string{titleKey, indexerKey, sizeBucket, dateBucket}, "|"), nil
	default:
		return "", fmt.Errorf("unsupported keyType %q", keyType)
	}
}

// validateReleaseBlockRule validates a release block rule's type, media
// type, action, and pattern before it is persisted. Pattern is required for
// every type except "missing_release_group" (which matches releases that
// have no group at all, so no pattern applies), and a "regex" type's
// pattern must compile.
func validateReleaseBlockRule(r database.ReleaseBlockRule) error {
	validTypes := map[string]bool{"release_group": true, "title_pattern": true, "regex": true, "missing_release_group": true}
	if !validTypes[r.Type] {
		return fmt.Errorf("type must be one of: release_group, title_pattern, regex, missing_release_group")
	}
	validMediaTypes := map[string]bool{"movie": true, "tv": true, "both": true}
	if !validMediaTypes[r.MediaType] {
		return fmt.Errorf("mediaType must be one of: movie, tv, both")
	}
	validActions := map[string]bool{"block": true, "penalty": true}
	if !validActions[r.Action] {
		return fmt.Errorf("action must be one of: block, penalty")
	}
	if r.ScorePenalty < 0 {
		return fmt.Errorf("scorePenalty must be >= 0")
	}
	if r.Type != "missing_release_group" && strings.TrimSpace(r.Pattern) == "" {
		return fmt.Errorf("pattern is required for type %q", r.Type)
	}
	if r.Type == "regex" {
		if _, err := regexp.Compile(r.Pattern); err != nil {
			return fmt.Errorf("invalid regex pattern: %w", err)
		}
	}
	return nil
}

// routerDeps carries Router's dependencies to the per-area route files
// (routes_*.go), which register their handlers through mount*Routes.
type routerDeps struct {
	status             StatusService
	queue              QueueService
	workflowSvc        WorkflowService
	publication        PublicationService
	maintenance        MaintenanceService
	cacheSvc           CacheService
	subtitleSvc        SubtitleService
	blocklistSvc       BlocklistService
	probeSvc           IntegrationProbeService
	catalogSvc         CatalogService
	broker             *EventBroker
	healthRepo         HealthRepository
	streamsProvider    StreamsProvider
	profilesRepo       ProfilesRepository
	taskSchedules      TaskScheduleProvider
	policySvc          PolicyService
	plexClient         *plex.Client
	jellyfinClient     *jellyfin.Client
	settingsSvc        SettingsService
	privacyMgr         *privacy.Manager
	indexerLister      IndexerLister
	userRepo           UserRepository
	speedTestSvc       SpeedTestService
	metricsProvider    []MetricsProvider
	requestSecurity    auth.RequestSecurityConfig
	publishMutation    func(kind string, fields map[string]any)
	filterLibraryCards func(items []catalog.MediaCard, kind, state, query string) []catalog.MediaCard
}
