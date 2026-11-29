package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"sort"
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
	"github.com/drakkar-media/drakkar/internal/observability"
	"github.com/drakkar-media/drakkar/internal/plex"
	"github.com/drakkar-media/drakkar/internal/policy"
	"github.com/drakkar-media/drakkar/internal/privacy"
	"github.com/drakkar-media/drakkar/internal/probe"
	"github.com/drakkar-media/drakkar/internal/seerr"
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

	r.Get("/health", func(w http.ResponseWriter, r *http.Request) {
		// Browsers request text/html — let the SvelteKit health page handle those.
		// Health checkers (wget, curl, Docker) send no Accept or */*, get JSON.
		if strings.Contains(r.Header.Get("Accept"), "text/html") {
			frontend.Handler().ServeHTTP(w, r)
			return
		}
		// A real readiness answer: 503 when a hard dependency (Postgres,
		// Valkey) failed its last probe, so the container healthcheck and
		// depends_on: service_healthy mean something. It used to be a
		// constant 200 that only proved the HTTP server was up.
		st := status.Status()
		code := http.StatusOK
		if !st.Healthy {
			code = http.StatusServiceUnavailable
			w.Header().Set("Retry-After", "15")
		}
		respondJSON(w, code, map[string]any{"service": "drakkar", "healthy": st.Healthy, "components": st.Components})
	})
	// Whether a newer release is published (cached 6h, notification only).
	r.Get("/api/system/update", func(w http.ResponseWriter, r *http.Request) {
		respondJSON(w, http.StatusOK, updateChecker.Check(r.Context()))
	})
	r.Get("/api/status", func(w http.ResponseWriter, r *http.Request) {
		respondJSON(w, http.StatusOK, status.Status())
	})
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
	r.Get("/api/dashboard/home", func(w http.ResponseWriter, r *http.Request) {
		if catalogSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("catalog unavailable"))
			return
		}
		result, err := catalogSvc.Dashboard(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, result)
	})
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
	r.Get("/api/discover/search", func(w http.ResponseWriter, r *http.Request) {
		if catalogSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("catalog unavailable"))
			return
		}
		query := strings.TrimSpace(r.URL.Query().Get("query"))
		if query == "" {
			respondJSON(w, http.StatusOK, catalog.DiscoverSearchResult{})
			return
		}
		result, err := catalogSvc.DiscoverSearch(r.Context(), query)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, result)
	})
	r.Get("/api/discover/{mediaType}", func(w http.ResponseWriter, r *http.Request) {
		if catalogSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("catalog unavailable"))
			return
		}
		mediaType := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "mediaType")))
		page, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("page")))
		result, err := catalogSvc.DiscoverList(r.Context(), mediaType, page)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, result)
	})
	r.Get("/api/discover/details/{mediaType}", func(w http.ResponseWriter, r *http.Request) {
		if catalogSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("catalog unavailable"))
			return
		}
		mediaType := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "mediaType")))
		title := strings.TrimSpace(r.URL.Query().Get("title"))
		year, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("year")))
		tmdbID, _ := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("tmdbId")), 10, 64)
		result, err := catalogSvc.DiscoverDetails(r.Context(), catalog.DiscoverLookup{
			MediaType: mediaType,
			Title:     title,
			Year:      year,
			TMDBID:    tmdbID,
			IMDbID:    strings.TrimSpace(r.URL.Query().Get("imdbId")),
		})
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, result)
	})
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
	r.Get("/api/requests", func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondJSON(w, http.StatusOK, map[string]any{"requests": []any{}})
			return
		}
		items, err := workflowSvc.ListRequests(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"requests": items})
	})
	r.Put("/api/requests/{id}/profile", func(w http.ResponseWriter, r *http.Request) {
		if profilesRepo == nil {
			respondError(w, http.StatusNotImplemented, errors.New("profiles unavailable"))
			return
		}
		requestID, ok := parseInt64URLParam(w, r, "id")
		if !ok {
			return
		}
		var body struct {
			ProfileID *int64 `json:"profileId"`
		}
		if err := decodeJSONBody(r, &body); err != nil {
			respondError(w, http.StatusBadRequest, err)
			return
		}
		libraryItemID, err := profilesRepo.SetMediaRequestQualityProfile(r.Context(), requestID, body.ProfileID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				respondError(w, http.StatusNotFound, errors.New("request is not linked to a library item"))
				return
			}
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("request.profile", map[string]any{"requestId": requestID, "libraryItemId": libraryItemID, "profileId": body.ProfileID})
		respondJSON(w, http.StatusOK, map[string]any{"requestId": requestID, "libraryItemId": libraryItemID, "profileId": body.ProfileID})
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
			sort.SliceStable(filtered, func(i, j int) bool {
				pi, pj := libStatusPriority(filtered[i]), libStatusPriority(filtered[j])
				if pi != pj {
					return pi < pj
				}
				return strings.ToLower(filtered[i].Title) < strings.ToLower(filtered[j].Title)
			})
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
	r.Post("/api/requests/sync", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		// Backgrounded: for every season-type Seerr request, SyncRequests makes
		// synchronous TMDB calls per season with no dedup against
		// already-imported seasons — the identical call is already backgrounded
		// from the Seerr webhook handler above ("Trigger a sync in the
		// background so this request returns fast"); the manual "sync now"
		// route was left synchronous. Reports the real result via SSE.
		go func() {
			defer observability.Recover("requests-sync")
			result, err := workflowSvc.SyncRequests(context.Background())
			if err != nil {
				slog.Error("sync requests background", "err", err)
				return
			}
			publishMutation("requests.sync", map[string]any{"seen": result.Seen, "created": result.Created})
		}()
		respondJSON(w, http.StatusAccepted, map[string]any{"queued": true})
	}))
	r.Post("/api/requests/push-library", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		go func() {
			defer observability.Recover("push-missing-to-seerr")
			result, err := workflowSvc.PushMissingLibraryItemsToSeerr(context.Background())
			if err != nil {
				slog.Error("push missing to seerr background", "err", err)
				return
			}
			publishMutation("library.push_library", map[string]any{"moviesPushed": result.MoviesPushed, "showsPushed": result.ShowsPushed, "moviesSkipped": result.MoviesSkipped, "showsSkipped": result.ShowsSkipped})
		}()
		respondJSON(w, http.StatusAccepted, map[string]any{"queued": true})
	}))
	r.Post("/api/discover/request", func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		var body struct {
			MediaType string `json:"mediaType"`
			TmdbID    int64  `json:"tmdbId"`
			Seasons   []int  `json:"seasons"`
		}
		if err := decodeJSONBody(r, &body); err != nil {
			if isRequestBodyTooLarge(err) {
				respondError(w, http.StatusBadRequest, err)
			} else {
				respondError(w, http.StatusBadRequest, errors.New("tmdbId and mediaType required"))
			}
			return
		}
		if body.TmdbID == 0 {
			respondError(w, http.StatusBadRequest, errors.New("tmdbId and mediaType required"))
			return
		}
		var (
			result workflow.SyncResult
			err    error
		)
		if body.MediaType == "tv" && len(body.Seasons) > 0 {
			result, err = workflowSvc.CreateSeerrSeasonRequest(r.Context(), body.TmdbID, body.Seasons)
		} else {
			result, err = workflowSvc.CreateSeerrRequest(r.Context(), body.MediaType, body.TmdbID)
		}
		if errors.Is(err, workflow.ErrSeerrSyncPending) {
			// The Seerr request itself was created successfully; reconciling it
			// into a library item didn't finish within its internal budget
			// (CreateSeerrRequest/CreateSeerrSeasonRequest scale with Seerr's
			// entire non-declined request history). Finish the sync in the
			// background and report the real result via the same
			// "requests.sync" SSE event the fast path publishes below.
			go func() {
				defer observability.Recover("discover-request-sync-continuation")
				bgResult, bgErr := workflowSvc.SyncRequests(context.Background())
				if bgErr != nil {
					slog.Error("discover request sync continuation", "err", bgErr)
					return
				}
				publishMutation("requests.sync", map[string]any{"seen": bgResult.Seen, "created": bgResult.Created})
			}()
			respondJSON(w, http.StatusAccepted, map[string]any{"queued": true})
			return
		}
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		publishMutation("requests.sync", map[string]any{"seen": result.Seen, "created": result.Created})
		respondJSON(w, http.StatusAccepted, result)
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
	r.Get("/api/events", broker.ServeHTTP)
	r.Get("/api/health/summary", func(w http.ResponseWriter, r *http.Request) {
		if healthRepo == nil {
			respondJSON(w, http.StatusOK, database.HealthSummary{})
			return
		}
		summary, err := healthRepo.HealthSummary(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, summary)
	})
	// NZB storage conversion progress (legacy xml+message_ids rows to
	// single-copy stores). Optional on the repository so test stubs and
	// other implementations need not provide it.
	r.Get("/api/health/nzb-storage", func(w http.ResponseWriter, r *http.Request) {
		src, ok := healthRepo.(interface {
			NZBStoreMigrationStatus(ctx context.Context) (database.NZBStoreMigrationStatus, error)
		})
		if !ok {
			respondJSON(w, http.StatusOK, database.NZBStoreMigrationStatus{})
			return
		}
		st, err := src.NZBStoreMigrationStatus(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, st)
	})
	r.Get("/api/health/entries", func(w http.ResponseWriter, r *http.Request) {
		if healthRepo == nil {
			respondJSON(w, http.StatusOK, database.HealthEntriesPage{Items: []database.HealthEntry{}})
			return
		}
		filter := r.URL.Query().Get("filter") // "all" | "broken" | "unchecked"
		limit := 100
		offset := 0
		if v := r.URL.Query().Get("limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 500 {
				limit = n
			}
		}
		if v := r.URL.Query().Get("offset"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				offset = n
			}
		}
		page, err := healthRepo.ListHealthEntriesPage(r.Context(), filter, limit, offset)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, page)
	})
	r.Post("/api/health/check", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if healthRepo == nil {
			respondJSON(w, http.StatusOK, map[string]any{"queued": true})
			return
		}
		// Runs in the background and reports back via the "health.check" SSE
		// event: a full scan is one filesystem check per published symlink
		// (11,000+ on a large library), which synchronously held the HTTP
		// response open long enough to exceed the Cloudflare proxy's request
		// timeout (524) for this specific button, even though the identical
		// scheduled background scan never had that problem.
		go func() {
			defer observability.Recover("health-check")
			ctx := context.Background()
			entries, err := healthRepo.ListHealthEntries(ctx)
			if err != nil {
				slog.Error("health check background", "err", err)
				return
			}
			var checked, healthy int
			for _, e := range entries {
				isOK := database.CheckSymlinkHealth(e.LibraryPath, e.TargetPath)
				_ = healthRepo.RecordHealthCheck(ctx, e.ID, isOK)
				checked++
				if isOK {
					healthy++
				}
			}
			publishMutation("health.check", map[string]any{"checked": checked, "healthy": healthy})
		}()
		respondJSON(w, http.StatusOK, map[string]any{"queued": true})
	}))
	r.Get("/api/health/consistency", func(w http.ResponseWriter, r *http.Request) {
		if healthRepo == nil {
			respondJSON(w, http.StatusOK, map[string]any{"items": []any{}})
			return
		}
		issues, err := healthRepo.ListConsistencyIssues(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		if issues == nil {
			issues = []database.ConsistencyIssue{}
		}
		respondJSON(w, http.StatusOK, map[string]any{"items": issues})
	})
	r.Get("/api/metrics", func(w http.ResponseWriter, r *http.Request) {
		var snap metrics.Snapshot
		if len(metricsProvider) > 0 && metricsProvider[0] != nil {
			snap = metricsProvider[0].Collect()
		} else {
			snap = metrics.M.Collect(metrics.NNTPStats{}, metrics.CacheStats{}, metrics.QueueStats{})
		}
		respondJSON(w, http.StatusOK, snap)
	})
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
		respondJSON(w, http.StatusOK, config.RedactSecrets(cfg))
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
		respondJSON(w, http.StatusOK, config.RedactSecrets(cfg))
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

	// Streams the largest already-downloaded file through the real playback
	// read path for a fixed window and reports throughput/CPU -- a one-click
	// backend operation for finding the best Max Download Connections value,
	// instead of a manual wget-based tuning procedure. Runs synchronously
	// for ~8s; the frontend shows a busy state while it waits.
	r.Post("/api/speedtest", requireAdmin(func(w http.ResponseWriter, r *http.Request) {
		if speedTestSvc == nil {
			respondError(w, http.StatusServiceUnavailable, errors.New("speed test unavailable"))
			return
		}
		result, err := speedTestSvc.RunSpeedTest(r.Context())
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, result)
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
			if levelFilter != "" && !strings.Contains(strings.ToLower(line), `"level":"`+levelFilter+`"`) {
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
	// Manual search — proxy a free-text Hydra query and return scored candidates.
	r.Get("/api/search/manual", func(w http.ResponseWriter, r *http.Request) {
		if workflowSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("workflow unavailable"))
			return
		}
		q := strings.TrimSpace(r.URL.Query().Get("q"))
		if q == "" {
			respondJSON(w, http.StatusOK, map[string]any{"items": []any{}})
			return
		}
		// Unlike the other search endpoints (SearchLibrary, SearchUpgrades,
		// etc., all fixed to run in the background) manual search must stay
		// synchronous -- the user is waiting on the actual results to pick
		// one. A broad query can page through NZBHydra2 up to searchMaxPages
		// times at up to 30s per page, so bound it well under a typical
		// reverse-proxy timeout and fail fast with a clear error instead of
		// hanging until the proxy kills the connection with an opaque 524.
		searchCtx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
		defer cancel()
		opts := workflow.ManualSearchOptions{Kind: r.URL.Query().Get("kind")}
		if v := r.URL.Query().Get("profileId"); v != "" {
			id, err := strconv.ParseInt(v, 10, 64)
			if err != nil || id < 0 {
				respondError(w, http.StatusBadRequest, errors.New("invalid profileId"))
				return
			}
			opts.ProfileID = id
		}
		if v := r.URL.Query().Get("libraryItemId"); v != "" {
			id, err := strconv.ParseInt(v, 10, 64)
			if err != nil || id < 0 {
				respondError(w, http.StatusBadRequest, errors.New("invalid libraryItemId"))
				return
			}
			opts.LibraryItemID = id
		}
		result, err := workflowSvc.ManualSearch(workflow.WithForceSearch(searchCtx), q, opts)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				respondError(w, http.StatusGatewayTimeout, errors.New("manual search timed out — try a narrower query"))
				return
			}
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, result)
	})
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

	// Release calendar — upcoming releases from TMDB.
	r.Get("/api/release-calendar", func(w http.ResponseWriter, r *http.Request) {
		if catalogSvc == nil {
			respondError(w, http.StatusNotImplemented, errors.New("catalog unavailable"))
			return
		}
		month := r.URL.Query().Get("month") // "YYYY-MM", defaults to current
		entries, err := catalogSvc.ReleaseCalendar(r.Context(), month)
		if err != nil {
			respondError(w, http.StatusInternalServerError, err)
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"entries": entries})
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

	// ── Custom formats, release block rules, indexer policies, subtitle profiles ──
	registerProfileRoutes(r, profilesRepo)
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
