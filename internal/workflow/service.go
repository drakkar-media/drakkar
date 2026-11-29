package workflow

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"database/sql"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/rs/zerolog"

	"github.com/drakkar-media/drakkar/internal/config"
	"github.com/drakkar-media/drakkar/internal/database"
	"github.com/drakkar-media/drakkar/internal/hydra"
	"github.com/drakkar-media/drakkar/internal/library"
	"github.com/drakkar-media/drakkar/internal/metrics"
	"github.com/drakkar-media/drakkar/internal/nntp"
	"github.com/drakkar-media/drakkar/internal/nzb"
	"github.com/drakkar-media/drakkar/internal/observability"
	"github.com/drakkar-media/drakkar/internal/policy"
	"github.com/drakkar-media/drakkar/internal/ranking"
	"github.com/drakkar-media/drakkar/internal/seerr"
	"github.com/drakkar-media/drakkar/internal/tmdb"
	"github.com/drakkar-media/drakkar/internal/tvdb"
)

var searchTitleSeparators = strings.NewReplacer(
	".", " ", "_", " ", "-", " ", "[", " ", "]", " ", "(", " ", ")", " ",
)

// Repository is the persistence contract the workflow Service depends on for
// every library, queue, search-candidate, and release-selection operation.
// Implemented by internal/database against Postgres.
type Repository interface {
	ListMediaRequests(ctx context.Context) ([]database.MediaRequestSummary, error)
	UpsertMovieRequest(ctx context.Context, externalID string, tmdbID int64, title string, year int) (int64, bool, error)
	UpsertEpisodeRequest(ctx context.Context, externalID string, tvdbID, tmdbID int64, show string, year, season, episode int, episodeTitle string) (int64, bool, error)
	EnrichMovieMetadata(ctx context.Context, libraryItemID, tmdbID int64, title string, year int, imdbID string) error
	EnrichMovieFull(ctx context.Context, libraryItemID int64, e database.MovieEnrichment) error
	EnrichEpisodeMetadata(ctx context.Context, libraryItemID, tmdbID int64, show string, year int, imdbID, episodeTitle string) error
	EnrichTVFull(ctx context.Context, libraryItemID int64, episodeTitle string, e database.TVShowEnrichment) error
	DetectMovieSearchConflict(ctx context.Context, libraryItemID int64) (string, error)
	GetDefaultQualityProfile(ctx context.Context) (database.QualityProfile, error)
	GetQualityProfileByName(ctx context.Context, name string) (database.QualityProfile, error)
	GetQualityProfileByID(ctx context.Context, id int64) (database.QualityProfile, error)
	GetLibraryItemQualityProfile(ctx context.Context, libraryItemID int64) (*database.QualityProfile, error)
	ListQualityDefinitions(ctx context.Context) ([]database.QualityDefinition, error)
	GetLibrarySearchInput(ctx context.Context, libraryItemID int64) (database.LibrarySearchInput, error)
	LookupCandidateHistory(ctx context.Context, libraryItemID int64) (map[string]database.CandidateHistory, error)
	ListPendingLibrarySearchTargets(ctx context.Context, releaseGraceHours int) ([]database.PendingLibrarySearchTarget, error)
	RecordDispatchAttempt(ctx context.Context, libraryItemID int64, newCount int, backoffUntil time.Time) error
	ClearDispatchBackoff(ctx context.Context, libraryItemID int64) error
	CountActiveSearchBacklog(ctx context.Context) (int, error)
	CountSelectedQueueBacklog(ctx context.Context) (int, error)
	GetShowWithMissingEpisodes(ctx context.Context, tvShowID int64) (*database.ShowWithMissingEpisodes, error)
	ListPendingTVShowLibraryItemIDs(ctx context.Context, tvShowID int64) ([]int64, error)
	ListFailedQueueRetryTargets(ctx context.Context, limit int, releaseGraceHours int) ([]database.FailedQueueRetryTarget, error)
	ListSelectedQueueRetryTargets(ctx context.Context, limit int) ([]database.SelectedQueueRetryTarget, error)
	ListUpgradableLibraryItems(ctx context.Context) ([]int64, error)
	ClearFailedQueueItems(ctx context.Context) (int, error)
	GetQueueRetryTarget(ctx context.Context, queueItemID int64) (database.QueueRetryTarget, error)
	BlocklistQueueSelectedRelease(ctx context.Context, queueItemID int64, reason string, ttlDays int) error
	ClearQueueSelectedRelease(ctx context.Context, queueItemID int64) error
	PauseQueueItem(ctx context.Context, queueItemID int64) (int64, error)
	ResumeQueueItem(ctx context.Context, queueItemID int64) error
	RequeueSelectedRelease(ctx context.Context, queueItemID int64) error
	ReplaceSearchCandidates(ctx context.Context, libraryItemID int64, candidates []database.SearchCandidateRecord, upgradeSearch bool) (*int64, error)
	PromoteExistingCandidate(ctx context.Context, libraryItemID int64) (*int64, error)
	InsertManualReleaseCandidate(ctx context.Context, libraryItemID int64, title, externalURL, indexerName, resolution string, sizeBytes int64, score int) (int64, error)
	MarkLibrarySearchFailed(ctx context.Context, libraryItemID int64, reason string) error
	GetSelectedReleaseSummary(ctx context.Context, selectedReleaseID int64) (database.ReleaseSummary, error)
	GetLatestSelectedReleaseSummaryByLibraryItem(ctx context.Context, libraryItemID int64) (*database.ReleaseSummary, error)
	GetStoredNZBDocument(ctx context.Context, selectedReleaseID int64) (database.StoredNZBDocument, error)
	PromoteBestRetryCandidate(ctx context.Context, libraryItemID int64) (*database.ReleaseSummary, error)
	PromoteAlternativeRetryCandidate(ctx context.Context, libraryItemID int64, excludeReleaseCandidateID int64) (*database.ReleaseSummary, error)
	SelectReleaseCandidate(ctx context.Context, releaseCandidateID int64) (*database.ReleaseSummary, error)
	RejectReleaseCandidate(ctx context.Context, releaseCandidateID int64, reason string) (*database.ReleaseSummary, error)
	RestoreReleaseCandidate(ctx context.Context, releaseCandidateID int64) error
	RestoreRejectedReleaseCandidates(ctx context.Context, libraryItemID int64) (database.RejectedReleaseRestoreResult, error)
	SkipReleaseCandidate(ctx context.Context, releaseCandidateID int64) (*database.ReleaseSummary, error)
	MarkSelectedReleaseFetching(ctx context.Context, selectedReleaseID int64) error
	ClaimURLDispatchPersisted(ctx context.Context, rawURL string, cooldown time.Duration) (bool, error)
	StoreRawNZBDocument(ctx context.Context, selectedReleaseID int64, fileName string, xml []byte, externalURL string) error
	ImportSelectedReleaseNZB(ctx context.Context, selectedReleaseID int64, imported database.ImportedNZB) (database.QueueSnapshot, error)
	CalibrateNZBOffsets(ctx context.Context, nzbDocumentID int64) error
	SetImportedNZBIndexed(ctx context.Context, queueItemID int64) error
	FailSelectedReleaseAndPromoteNext(ctx context.Context, selectedReleaseID int64, reason string) (*database.ReleaseSummary, error)
	ShouldAttemptSeasonPack(ctx context.Context, tvShowID int64, season int) (bool, error)
	RecordSeasonPackAttempt(ctx context.Context, tvShowID int64, season int, outcome string) error
	ListMetadataBackfillTargets(ctx context.Context) ([]database.MetadataBackfillTarget, error)
	RecordMetadataRefreshOutcome(ctx context.Context, libraryItemID int64, mediaType string, status database.MetadataRefreshStatus, detail string) error
	ListShowsWithMissingEpisodes(ctx context.Context) ([]database.ShowWithMissingEpisodes, error)
	EnsureEpisodeLibraryItem(ctx context.Context, tvShowID int64, showTitle string, seasonNum, episodeNum int, episodeTitle, airDate string) (created bool, err error)
	ListCustomFormats(ctx context.Context) ([]database.CustomFormat, error)
	ListReleaseBlockRules(ctx context.Context) ([]database.ReleaseBlockRule, error)
	LoadIndexerPolicyMap(ctx context.Context) (map[string]int, error)
	CreateImportedNZB(ctx context.Context, imported database.ImportedNZB) (database.QueueSnapshot, error)
	ListSabQueueItems(ctx context.Context, category string, start, limit int) ([]database.SabQueueItem, int, error)
	ListSabHistoryItems(ctx context.Context, category string, start, limit int, ids []int64) ([]database.SabHistoryItem, int, error)
	DismissSabItems(ctx context.Context, libraryItemIDs []int64) error
	DeleteSymlinkPublicationsForLibraryItem(ctx context.Context, libraryItemID int64) ([]string, error)
	ResetLibraryItemState(ctx context.Context, libraryItemID int64) error
	ListUnrecoverableLibraryItems(ctx context.Context) ([]int64, error)
	ListMovieTmdbIDs(ctx context.Context) ([]int64, error)
	ListTVShowTmdbIDsWithSeasons(ctx context.Context) ([]database.TVShowSeerrInfo, error)
	ListPublishedDirectNzbSegments(ctx context.Context) ([]database.PublishedDirectNzbSegment, error)
	TouchQueueItemSearched(ctx context.Context, libraryItemID int64) error
	DeleteMediaByLibraryItem(ctx context.Context, libraryItemID int64) (database.MediaDeletionRecord, error)
	ListPendingMediaCleanupJobs(ctx context.Context, limit int) ([]database.MediaCleanupJob, error)
	RecordMediaCleanupAttempt(ctx context.Context, jobID int64, cleanupErr error) error
}

// SeerrClient is the subset of Seerr/Overseerr operations the workflow
// Service needs to sync and create media requests.
type SeerrClient interface {
	PendingRequests(ctx context.Context) ([]seerr.Request, error)
	CreateRequest(ctx context.Context, mediaType string, tmdbID int64) error
	CreateTVSeasonRequest(ctx context.Context, tmdbID int64, seasons []int) error
	CreateTVSeasonRequestNoWait(ctx context.Context, tmdbID int64, seasons []int) error
	PartialTVItems(ctx context.Context) ([]seerr.PartialTVItem, error)
}

type seerrMediaRemover interface {
	Enabled() bool
	RemoveMedia(ctx context.Context, mediaType string, tmdbID int64, externalIDs []string) (seerr.RemoveMediaResult, error)
}

// PlexMediaClient defines account-watchlist removal and server-library refresh
// operations used after a destructive Drakkar media deletion.
type PlexMediaClient interface {
	Enabled() bool
	RemoveFromWatchlist(ctx context.Context, mediaType string, tmdbID int64) (bool, error)
	RefreshPathAuto(ctx context.Context, preferredSectionKey, filePath string) error
}

// JellyfinMediaClient defines the library refresh needed after Drakkar removes
// media symlinks. Jellyfin has no native watchlist equivalent to clear.
type JellyfinMediaClient interface {
	Enabled() bool
	RefreshLibraries(ctx context.Context) error
}

// HydraClient is the subset of NZBHydra2 search operations the workflow
// Service needs to find candidate releases.
type HydraClient interface {
	Search(ctx context.Context, request hydra.SearchRequest) ([]hydra.SearchResult, error)
	SearchRecent(ctx context.Context, mediaType string) ([]hydra.SearchResult, error)
}

// IndexerLimits bundles the indexer-wide search and candidate-filtering
// constraints sourced from config.IndexerConfig.
type IndexerLimits struct {
	MinimumAgeMinutes int
	RetentionDays     int
	MaximumSizeMB     int
	// ReleaseGraceHours: don't search for a movie/episode until this many
	// hours after its release_date/air_date. See config.IndexerConfig's field
	// of the same name for the full rationale.
	ReleaseGraceHours int
}

// Service implements Drakkar's core workflow: syncing requests from Seerr,
// searching NZBHydra2 for matching releases, ranking and selecting
// candidates, fetching and importing the winning NZB, and dispatching the
// download/publish pipeline. A single Service instance is shared across HTTP
// handlers, BullMQ workers, and background schedulers, so its methods must be
// safe for concurrent use.
type Service struct {
	repo             Repository
	seerr            SeerrClient
	hydra            HydraClient
	tmdb             TMDBClient
	tvdb             TVDBClient
	fetcher          NZBFetcher
	postImportHook   func(context.Context, database.QueueSnapshot) error
	preflightChecker func(context.Context, database.QueueSnapshot) error
	// earlyChecker is called with a single message ID immediately after NZB parsing,
	// before archive inspection and DB import. A non-nil error rejects the candidate
	// fast, avoiding expensive segment downloads for expired releases.
	earlyChecker     func(context.Context, string) error
	articleChecker   func(ctx context.Context, messageID string) error
	queuePolicy      QueuePolicyProvider
	indexerLimits    IndexerLimits
	logger           zerolog.Logger
	plexMedia        PlexMediaClient
	jellyfinMedia    JellyfinMediaClient
	movieLibraryRoot string
	tvLibraryRoot    string
	// WorkQueue accepts individual library item IDs for immediate dispatch.
	// Push items here from webhooks or sync to bypass the 30-min tick.
	WorkQueue WorkQueuer

	// default profile names per media type (set from config at startup).
	movieProfileName string
	tvProfileName    string

	// profileCacheMu guards the cached quality profiles (keyed by media type).
	profileCacheMu     sync.Mutex
	profileCacheAt     map[string]time.Time
	profileCachedPrefs map[string]ranking.Preferences

	// importSem is kept for ImportNZBFromPush (SABnzbd push path) only.
	// The main download path uses downloader instead.
	importSem          chan struct{}
	pushNZBUploadLimit int64

	// downloader is a priority download queue processed by dedicated workers
	// (started in app.go). Replaces the importSem lottery so downloads execute
	// in priority/FIFO order — like SABnzbd's sequential download queue.
	// Priority 0 = fast-lane (HTTP retry, BullMQ workers), 1 = normal.
	downloader *downloadDispatcher

	// dispatchC is a buffered wake signal for the pending-dispatch loop in app.go.
	// Send a value (non-blocking) after creating new library items so the loop
	// re-scans and pushes them to BullMQ immediately instead of waiting for the
	// next scheduled tick.
	dispatchC chan struct{}

	// searchInflight deduplicates concurrent SearchLibrary calls for the same
	// library item ID (O-05). Keyed by int64 library item ID.
	searchInflight    sync.Map
	calibrateInflight sync.Map
	cleanupInflight   sync.Map
	recentURLMu       sync.Mutex
	recentURLHits     map[string]time.Time
	searchAttemptMu   sync.Mutex
	searchAttempts    map[string]searchAttemptRecord
	searchCooldown    time.Duration

	// TTL caches for policy data, guarded by profileCacheMu (O-04).
	// These are loaded from the DB at most once per 5 minutes.
	customFormatsCache   []ranking.CustomFormat
	customFormatsCacheAt time.Time
	blockRulesCache      []ranking.BlockRule
	blockRulesCacheAt    time.Time
	indexerPolicyCache   map[string]int
	indexerPolicyCacheAt time.Time
	tierSizeCache        map[string]map[string][2]int
	tierSizeCacheAt      map[string]time.Time

	// calibrateSem bounds background NZB offset calibration so imports never
	// wait on it and the DB still avoids an unbounded fan-out.
	calibrateSem chan struct{}

	// tmdbEnrichSem bounds provider calls across request-enrichment batches.
	tmdbEnrichSem chan struct{}

	// backgroundMu coordinates lifecycle-owned enrichment work. Close prevents
	// new batches, cancels active provider calls, and waits before the repository
	// can be closed by the application.
	backgroundMu      sync.Mutex
	backgroundCtx     context.Context
	backgroundCancel  context.CancelFunc
	backgroundWG      sync.WaitGroup
	backgroundStarted bool
	backgroundClosed  bool

	// requestSyncMu guards activeRequestSync. Overlapping scheduler, webhook,
	// and API syncs share one reconciliation pass instead of repeating Seerr,
	// database, and detached enrichment work.
	requestSyncMu     sync.Mutex
	activeRequestSync *requestSyncCall

	// mediaMutationMu serializes Seerr reconciliation, automated request
	// creation, and destructive cleanup so no pass can apply a stale upstream
	// snapshot after deletion.
	mediaMutationMu sync.Mutex
}

// WorkQueueStatus reports whether the BullMQ work queue is paused and how
// many jobs are waiting (see (*Service).WorkQueueStatus).
type WorkQueueStatus struct {
	Paused bool  `json:"paused"`
	Depth  int64 `json:"depth"`
}

// QueuePolicyProvider supplies the user-configured queue failure-handling
// policy (policy.Settings) used by RetryFailedQueue and ManageQueueItem.
type QueuePolicyProvider interface {
	Settings(ctx context.Context) (policy.Settings, error)
}

// TMDBClient is the subset of TMDB lookups the workflow Service uses to
// enrich movies/shows and expand season requests into individual episodes.
type TMDBClient interface {
	Enabled() bool
	MovieDetails(ctx context.Context, tmdbID int64) (tmdb.MovieDetails, error)
	TVDetails(ctx context.Context, tmdbID int64) (tmdb.TVDetails, error)
	TVSeasonNumbers(ctx context.Context, tmdbID int64) ([]int, error)
	TVSeason(ctx context.Context, tmdbID int64, seasonNumber int) (tmdb.TVSeason, error)
}

// TVDBClient is the fallback metadata source used to enrich TV episodes when
// TMDB is unavailable or disabled.
type TVDBClient interface {
	Enabled() bool
	SeriesDetails(ctx context.Context, tvdbID int64) (tvdb.SeriesDetails, error)
}

// NZBFetcher downloads a single NZB document's raw bytes from its indexer URL.
type NZBFetcher interface {
	Fetch(ctx context.Context, rawURL, indexerName string) (string, []byte, error)
}

// SyncResult reports how many Seerr requests were seen and how many new
// library items were created by a sync operation (SyncRequests,
// CreateSeerrRequest, CreateSeerrSeasonRequest).
type SyncResult struct {
	Seen                  int     `json:"seen"`
	Created               int     `json:"created"`
	CreatedLibraryItemIDs []int64 `json:"createdLibraryItemIds,omitempty"`
}

// requestSyncCall holds the immutable result published to callers waiting on
// one in-flight request reconciliation.
type requestSyncCall struct {
	done   chan struct{}
	result SyncResult
	err    error
}

type requestMovieEnrichment struct {
	libraryItemID int64
	tmdbID        int64
}

type requestShowEnrichmentKey struct {
	provider string
	id       int64
}

type requestShowEnrichment struct {
	libraryItemID int64
	tmdbID        int64
	tvdbID        int64
	episodeTitle  string
	details       *tmdb.TVDetails
}

// requestEnrichmentBatch collects first-sighting metadata work while Seerr
// requests are upserted. Provider identities are map keys so many new episodes
// from one show share one lookup and one show-level repository update.
type requestEnrichmentBatch struct {
	movies                map[int64]requestMovieEnrichment
	shows                 map[requestShowEnrichmentKey]requestShowEnrichment
	tvDetail              map[int64]tvDetailResult
	createdLibraryItemIDs []int64
}

type tvDetailResult struct {
	details tmdb.TVDetails
	err     error
}

// SearchResult reports the outcome of a single library item's search: the
// query used, how many candidates were found, and which release (if any)
// ended up selected.
type SearchResult struct {
	LibraryItemID     int64  `json:"libraryItemId"`
	Query             string `json:"query"`
	CandidateCount    int    `json:"candidateCount"`
	SelectedReleaseID *int64 `json:"selectedReleaseId,omitempty"`
}

// BulkSearchResult aggregates per-item outcomes across a batch search pass
// (SearchPendingLibrary, DispatchAutomaticPending, SearchRecentPending).
type BulkSearchResult struct {
	Processed      int     `json:"processed"`
	Searched       int     `json:"searched"`
	Selected       int     `json:"selected"`
	Failed         int     `json:"failed"`
	ProcessedItems []int64 `json:"processedItems,omitempty"`
	FailedItems    []int64 `json:"failedItems,omitempty"`
}

// BulkQueueRetryResult aggregates per-item outcomes across RetryFailedQueue's
// batch retry pass.
type BulkQueueRetryResult struct {
	Processed       int     `json:"processed"`
	Retried         int     `json:"retried"`
	Failed          int     `json:"failed"`
	ProcessedQueues []int64 `json:"processedQueues,omitempty"`
	FailedQueues    []int64 `json:"failedQueues,omitempty"`
}

// ReleaseActionResult reports the outcome of a single manual release-candidate
// action (select/reject/restore/skip).
type ReleaseActionResult struct {
	ReleaseCandidateID int64  `json:"releaseCandidateId"`
	Action             string `json:"action"`
	SelectedReleaseID  *int64 `json:"selectedReleaseId,omitempty"`
}

// QueueRetryResult reports the outcome of retrying a single failed queue item
// (RetryQueueItem).
type QueueRetryResult struct {
	QueueItemID        int64  `json:"queueItemId"`
	Action             string `json:"action"`
	SelectedReleaseID  *int64 `json:"selectedReleaseId,omitempty"`
	SearchCandidateCnt int    `json:"searchCandidateCount,omitempty"`
}

// QueueManageResult reports the outcome of a manual queue-item management
// action (ManageQueueItem).
type QueueManageResult struct {
	QueueItemID        int64  `json:"queueItemId"`
	Action             string `json:"action"`
	SelectedReleaseID  *int64 `json:"selectedReleaseId,omitempty"`
	SearchCandidateCnt int    `json:"searchCandidateCount,omitempty"`
}

// pendingQueueBatchSize caps how many missing items get a fresh Hydra search
// per 15-minute backlog tick. Each item can issue up to 2 Hydra searches
// (tier1 + tier2), and NZBHydra2 fans each one out to every configured
// indexer -- after the per-season dedup was removed so every missing episode
// gets searched instead of one representative per season, this cap was the
// only thing still bounding total query volume, and 1000 was high enough to
// exhaust a real indexer's (NZB Finder) hourly/daily API quota within a few
// cycles, triggering repeated 429s. 250 restores roughly the same per-cycle
// volume as before that fix. This still rotates fairly through every missing
// item over time (ListPendingLibrarySearchTargets orders oldest-updated
// first), so nothing is permanently starved the way the old per-season
// representative was -- it just bounds how much gets searched per tick.
const pendingQueueBatchSize = 250

const (
	// defaultInlineFallbackDepth and busyInlineFallbackDepth bound how many levels of the recursive
	// candidate-promotion fallback chain run inline/synchronously before
	// deferring the rest to the next queue pass; busyQueueDepthThreshold is
	// the backlog size past which the shallower "busy" depth applies instead
	// of the default. See maxInlineFallbackDepth.
	defaultInlineFallbackDepth   = 3
	busyInlineFallbackDepth      = 1
	busyQueueDepthThreshold      = 150
	selectedURLCooldown          = 5 * time.Minute
	defaultSearchRequestCooldown = 20 * time.Minute
	asyncCalibrateBudget         = 2 * time.Minute
	asyncCalibrateWorkers        = 2
	tmdbEnrichWorkers            = 5
	requestEnrichmentBudget      = 10 * time.Minute
	// perItemRetryBudget bounds a single target's worth of work in a batch
	// loop over independent queue items (DB updates plus, for
	// Hydra-eligible actions, a real SearchLibrary call: indexer round-trip
	// + ranking against however many candidates come back -- one item in
	// production carried 2,759). Each target gets its OWN timeout, detached
	// from the batch-level context, rather than sharing one deadline across
	// the whole batch -- shared by RetryFailedQueue and ManageQueueItems,
	// which do the same shape of per-item work.
	perItemRetryBudget = 2 * time.Minute
	// maxCandidateFailuresBeforeGiveUp bounds how many real NZB fetch
	// attempts a single release_candidate gets before it's force-blocklisted
	// as "too_many_failures", regardless of whether its specific failure
	// reason is independently classified as a hard reject. Was 5 until
	// 2026-07-17: with a lenient value here, a candidate whose failure
	// reason isn't (yet) recognized as permanent (see
	// isPermanentArchiveRejectReason in workflow_repository.go) gets
	// re-selected and re-fetched from the indexer up to 5 times before this
	// safety net finally kicks in -- confirmed live as the direct cause of a
	// second NZB Finder account-termination warning (91 duplicate
	// downloads, 23 releases, avg 4x each) on the exact same day this
	// session's earlier duplicate-download fixes shipped: every repeated
	// title in NZBHydra2's download history traced back to a
	// release_candidates row stuck retrying under this threshold. Lowered
	// to 1 so a candidate gets exactly one real fetch attempt -- if it
	// fails for any reason, the next time it's selected this check
	// intercepts it before a second network fetch. ranking.go has a
	// matching constant (maxCandidateFailuresBeforeExclude) that must stay
	// in sync with this one.
	maxCandidateFailuresBeforeGiveUp = 1
)

type searchAttemptRecord struct {
	at        time.Time
	outcome   string
	queryText string
}

// asyncDownloadKey marks a context as HTTP-initiated: fetchAndImportSelectedRelease
// submits the job and returns immediately, keeping HTTP handlers responsive regardless
// of queue depth.  Use WithAsyncDownload in router call sites; background workers omit it.
type asyncDownloadKey struct{}

// WithAsyncDownload returns ctx marked for non-blocking download submission.
func WithAsyncDownload(ctx context.Context) context.Context {
	return context.WithValue(ctx, asyncDownloadKey{}, true)
}

func isAsyncDownload(ctx context.Context) bool {
	v, _ := ctx.Value(asyncDownloadKey{}).(bool)
	return v
}

// downloadJob is a unit of work submitted to the download dispatcher.
type downloadJob struct {
	ctx               context.Context
	selectedReleaseID int64
	priority          int // 0 = highest (fast-lane), 1 = normal
	enqueuedAt        time.Time
	resultCh          chan downloadJobResult
}

// downloadJobResult carries the outcome back to the caller.
type downloadJobResult struct {
	selectedReleaseID *int64
	err               error
}

// downloadDispatcher is a priority queue processed by N dedicated worker goroutines.
// Items with lower priority value execute first; within a priority, oldest first.
// This replaces the importSem goroutine lottery — callers submit a job and block
// until the worker completes it, just like SABnzbd's sequential download queue.
// When workerCount==0 (e.g. in unit tests), callers fall back to inline execution.
//
// inFlight deduplicates by selectedReleaseID: if the same release is already
// queued or being processed, a second submit is a no-op. This prevents the
// duplicate-download race when BullMQ jobs complete quickly (due to WithAsyncDownload)
// and the same selected item is re-pushed before the download worker changes its state.
type downloadDispatcher struct {
	mu          sync.Mutex
	queue       []downloadJob
	signal      chan struct{} // non-blocking notify: item added
	workerCount int
	// inFlight tracks selectedReleaseIDs that are queued or in progress. The
	// cancel func aborts that job's fetch immediately (used by PauseQueueItem);
	// it is a no-op for jobs claimed via claimInFlight, which run inline on
	// the caller's own goroutine rather than through submit()/next().
	inFlight map[int64]context.CancelFunc
}

func newDownloadDispatcher() *downloadDispatcher {
	return &downloadDispatcher{
		signal:   make(chan struct{}, 1),
		inFlight: make(map[int64]context.CancelFunc),
	}
}

// downloadPriorityAgingThreshold bounds how long a lower-priority job can be
// starved by a steady stream of higher-priority submissions. Once a job has
// waited this long it sorts as if it were priority 0, guaranteeing forward
// progress for bulk imports even under continuous user-triggered traffic.
const downloadPriorityAgingThreshold = 5 * time.Minute

// effectiveDownloadPriority returns job's priority for ordering purposes,
// promoting it to the highest priority once it has aged past the threshold.
func effectiveDownloadPriority(job downloadJob, now time.Time) int {
	if job.priority > 0 && now.Sub(job.enqueuedAt) > downloadPriorityAgingThreshold {
		return 0
	}
	return job.priority
}

// submit enqueues a download job. Returns false (no-op) if the same
// selectedReleaseID is already queued or being processed by a worker.
func (d *downloadDispatcher) submit(job downloadJob) bool {
	d.mu.Lock()
	if _, ok := d.inFlight[job.selectedReleaseID]; ok {
		d.mu.Unlock()
		return false
	}
	jobCtx, cancel := context.WithCancel(job.ctx)
	job.ctx = jobCtx
	d.inFlight[job.selectedReleaseID] = cancel
	d.queue = append(d.queue, job)
	now := time.Now()
	sort.SliceStable(d.queue, func(i, j int) bool {
		pi, pj := effectiveDownloadPriority(d.queue[i], now), effectiveDownloadPriority(d.queue[j], now)
		if pi != pj {
			return pi < pj
		}
		return d.queue[i].enqueuedAt.Before(d.queue[j].enqueuedAt)
	})
	d.mu.Unlock()
	select {
	case d.signal <- struct{}{}:
	default:
	}
	return true
}

// markDone removes a selectedReleaseID from the in-flight set so a future
// submit for the same release is accepted again.
func (d *downloadDispatcher) markDone(selectedReleaseID int64) {
	d.mu.Lock()
	cancel := d.inFlight[selectedReleaseID]
	delete(d.inFlight, selectedReleaseID)
	d.mu.Unlock()
	if cancel != nil {
		cancel() // release context.WithCancel's resources now that the job is done
	}
}

// claimInFlight marks selectedReleaseID as in-flight if it isn't already,
// for callers that process a release inline/recursively rather than through
// submit()/next() -- specifically promoteNextAfterFailureDepth's fallback-
// chain continuation, which (unlike every other path to a real fetch) used
// to call fetchAndImportSelectedReleaseDepth directly without ever
// registering the newly-promoted selectedReleaseID here. Found 2026-07-18:
// that gap let a second, fully independent dispatch (most concretely
// DispatchAutomaticPending's 30s passive sweep, which polls for any
// state='selected' item with no grace period) submit() the SAME
// selectedReleaseID to a second worker while this inline chain was still
// working on it, with only the (now-fixed) URL-level claim in
// ClaimURLForFetch standing between that and an actual duplicate fetch.
// Returns false if already in-flight -- the caller must gracefully no-op
// rather than race a second in-process attempt.
func (d *downloadDispatcher) claimInFlight(selectedReleaseID int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.inFlight[selectedReleaseID]; ok {
		return false
	}
	d.inFlight[selectedReleaseID] = func() {} // no live job ctx to cancel; runs inline
	return true
}

// cancel aborts the in-flight fetch for selectedReleaseID, if any, by
// cancelling its job context. Returns false if nothing is in flight for it.
func (d *downloadDispatcher) cancel(selectedReleaseID int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	cancel, ok := d.inFlight[selectedReleaseID]
	if !ok {
		return false
	}
	cancel()
	return true
}

func (d *downloadDispatcher) next(ctx context.Context) (downloadJob, bool) {
	for {
		d.mu.Lock()
		if len(d.queue) > 0 {
			job := d.queue[0]
			d.queue = d.queue[1:]
			d.mu.Unlock()
			return job, true
		}
		d.mu.Unlock()
		select {
		case <-d.signal:
		case <-ctx.Done():
			return downloadJob{}, false
		}
	}
}

func (d *downloadDispatcher) incWorker() { d.mu.Lock(); d.workerCount++; d.mu.Unlock() }
func (d *downloadDispatcher) decWorker() { d.mu.Lock(); d.workerCount--; d.mu.Unlock() }
func (d *downloadDispatcher) hasWorkers() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.workerCount > 0
}

// NewService creates a Service wired to the given repository, Seerr client,
// and Hydra client. Optional dependencies (TMDB/TVDB clients, NZB fetcher,
// hooks, logger) are configured afterward via the Set* methods; the zero
// values are safe defaults suitable for tests.
func NewService(repo Repository, seerr SeerrClient, hydra HydraClient) *Service {
	backgroundCtx, backgroundCancel := context.WithCancel(context.Background())
	return &Service{
		repo:               repo,
		seerr:              seerr,
		hydra:              hydra,
		fetcher:            NewHTTPNZBFetcher(nil, nil),
		importSem:          make(chan struct{}, 2), // kept for ImportNZBFromPush only
		pushNZBUploadLimit: config.DefaultNZBUploadLimitBytes,
		downloader:         newDownloadDispatcher(),
		dispatchC:          make(chan struct{}, 1),
		calibrateSem:       make(chan struct{}, asyncCalibrateWorkers),
		tmdbEnrichSem:      make(chan struct{}, tmdbEnrichWorkers),
		backgroundCtx:      backgroundCtx,
		backgroundCancel:   backgroundCancel,
		recentURLHits:      make(map[string]time.Time),
		searchAttempts:     make(map[string]searchAttemptRecord),
		searchCooldown:     defaultSearchRequestCooldown,
	}
}

// BindLifecycleContext binds future background enrichment batches to parent.
//
// Callers must bind before request synchronization starts. Close remains the
// final ownership barrier and waits for work that observed parent cancellation.
func (s *Service) BindLifecycleContext(parent context.Context) {
	if s == nil {
		return
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	s.backgroundMu.Lock()
	if s.backgroundStarted || s.backgroundClosed {
		s.backgroundMu.Unlock()
		cancel()
		return
	}
	previousCancel := s.backgroundCancel
	s.backgroundCtx = ctx
	s.backgroundCancel = cancel
	s.backgroundMu.Unlock()
	if previousCancel != nil {
		previousCancel()
	}
}

// Close cancels lifecycle-owned enrichment and waits for every active batch.
//
// No new background batch can start after Close begins, so repository owners
// may safely close database connections after this method returns.
func (s *Service) Close() {
	if s == nil {
		return
	}
	s.backgroundMu.Lock()
	if !s.backgroundClosed {
		s.backgroundClosed = true
		if s.backgroundCancel != nil {
			s.backgroundCancel()
		}
	}
	s.backgroundMu.Unlock()
	s.backgroundWG.Wait()
}

func (s *Service) startBackground(name string, work func(context.Context)) bool {
	if s == nil || work == nil {
		return false
	}
	s.backgroundMu.Lock()
	if s.backgroundClosed {
		s.backgroundMu.Unlock()
		return false
	}
	s.backgroundStarted = true
	ctx := s.backgroundCtx
	s.backgroundWG.Add(1)
	s.backgroundMu.Unlock()

	go func() {
		defer s.backgroundWG.Done()
		defer observability.Recover(name)
		work(ctx)
	}()
	return true
}

// wakeDispatch sends a non-blocking signal to the pending-dispatch loop so it
// re-scans and pushes new items immediately instead of waiting for the next tick.
func (s *Service) wakeDispatch() {
	select {
	case s.dispatchC <- struct{}{}:
	default:
	}
}

// DispatchWakeCh returns the channel that app.go should select on to wake the
// pending-dispatch loop as soon as new library items are created.
func (s *Service) DispatchWakeCh() <-chan struct{} {
	return s.dispatchC
}

// SetIndexerLimits configures the indexer-wide search and candidate-filtering
// constraints (age, retention, size, release grace period) used by search and
// candidate ranking.
func (s *Service) SetIndexerLimits(limits IndexerLimits) {
	s.indexerLimits = limits
}

// SetSearchCacheTTL configures the workflow's same-request search dedupe so it
// never suppresses a Hydra search after the Hydra result cache has expired.
func (s *Service) SetSearchCacheTTL(ttl time.Duration) {
	if s == nil {
		return
	}
	cooldown := defaultSearchRequestCooldown
	if ttl <= 0 {
		cooldown = 0
	} else if ttl < cooldown {
		cooldown = ttl
	}
	s.searchAttemptMu.Lock()
	if s.searchCooldown != cooldown {
		s.searchAttempts = make(map[string]searchAttemptRecord)
	}
	s.searchCooldown = cooldown
	s.searchAttemptMu.Unlock()
}

// SetNZBFetcher overrides the default (unrouted) fetcher -- used to inject
// a privacy-routing-aware *HTTPNZBFetcher at startup.
func (s *Service) SetNZBFetcher(f NZBFetcher) {
	s.fetcher = f
}

// SetTMDBClient injects the TMDB client used for movie/show metadata
// enrichment and season expansion.
func (s *Service) SetTMDBClient(client TMDBClient) {
	s.tmdb = client
}

// SetTVDBClient injects the TVDB client used as a fallback metadata source
// when TMDB is unavailable or disabled.
func (s *Service) SetTVDBClient(client TVDBClient) {
	s.tvdb = client
}

// SetMediaRemovalClients configures optional media-server cleanup clients and
// the owned library roots used to bound destructive filesystem removal.
func (s *Service) SetMediaRemovalClients(plexClient PlexMediaClient, jellyfinClient JellyfinMediaClient, movieLibraryRoot, tvLibraryRoot string) {
	s.plexMedia = plexClient
	s.jellyfinMedia = jellyfinClient
	s.movieLibraryRoot = filepath.Clean(movieLibraryRoot)
	s.tvLibraryRoot = filepath.Clean(tvLibraryRoot)
}

// SetPostImportHook registers a callback invoked after a selected release's
// NZB has been imported and the queue item created, letting callers trigger
// downstream processing (e.g. download dispatch) without this package
// depending on those subsystems directly.
func (s *Service) SetPostImportHook(fn func(context.Context, database.QueueSnapshot) error) {
	s.postImportHook = fn
}

// SetPreflightChecker registers a callback run against a queue snapshot
// before dispatch is allowed to proceed; a returned error blocks dispatch.
func (s *Service) SetPreflightChecker(fn func(context.Context, database.QueueSnapshot) error) {
	s.preflightChecker = fn
}

// SetImportConcurrency resizes the semaphore bounding concurrent
// ImportNZBFromPush operations (the SABnzbd push path only; the main
// download path uses the priority downloader instead). Values below 1 are
// clamped to 1.
func (s *Service) SetImportConcurrency(workers int) {
	if s == nil {
		return
	}
	if workers < 1 {
		workers = 1
	}
	s.importSem = make(chan struct{}, workers)
}

// SetPushNZBUploadLimit sets the maximum SABnzbd addfile payload accepted
// before parsing. Values below one restore the application default.
func (s *Service) SetPushNZBUploadLimit(limit int64) {
	if limit <= 0 {
		limit = config.DefaultNZBUploadLimitBytes
	}
	s.pushNZBUploadLimit = limit
}

// SetEarlyChecker registers a callback run against a single message ID
// immediately after NZB parsing, before archive inspection and DB import. A
// non-nil error rejects the candidate before the expensive segment download
// and import work, allowing fast rejection of already-expired releases.
func (s *Service) SetEarlyChecker(fn func(context.Context, string) error) {
	s.earlyChecker = fn
}

// SetArticleChecker registers the callback ValidatePublishedArticles uses to
// probe whether a given NNTP message ID is still retrievable.
func (s *Service) SetArticleChecker(fn func(ctx context.Context, messageID string) error) {
	s.articleChecker = fn
}

// ValidatePublishedArticles checks the first NNTP segment of every published
// direct_nzb library item. Items whose segment returns 430 (No Such Article)
// are reset so Drakkar can search for a working replacement. Returns the number
// of items reset.
func (s *Service) ValidatePublishedArticles(ctx context.Context) (int, error) {
	if s.articleChecker == nil {
		return 0, nil
	}
	segments, err := s.repo.ListPublishedDirectNzbSegments(ctx)
	if err != nil {
		return 0, err
	}
	reset := 0
	for _, seg := range segments {
		if ctx.Err() != nil {
			break
		}
		if seg.FirstMsgID == "" {
			continue
		}
		checkErr := s.articleChecker(ctx, seg.FirstMsgID)
		if checkErr == nil {
			continue
		}
		if !nntp.IsArticleMissing(checkErr) || nntp.IsArticleMissingUnconfirmed(checkErr) {
			continue
		}
		s.logger.Warn().Int64("libraryItemId", seg.LibraryItemID).Str("msgID", seg.FirstMsgID).Err(checkErr).Msg("article health check: first segment unavailable — blocklisting release")
		// Suffix carries msgID through to the eventual blocklist_items row
		// (see database.splitMessageIDSuffix) so a wrong verdict can be
		// independently re-checked later instead of being unrecoverable.
		reason := fmt.Sprintf("article health check: %s [msgid:%s]", checkErr, seg.FirstMsgID)
		if seg.SelectedReleaseID > 0 {
			if blockErr := s.FailAndBlocklistRelease(ctx, seg.SelectedReleaseID, reason); blockErr != nil {
				s.logger.Warn().Int64("libraryItemId", seg.LibraryItemID).Err(blockErr).Msg("article health check: blocklist failed")
				continue
			}
		} else {
			if resetErr := s.ResetLibraryItem(ctx, seg.LibraryItemID); resetErr != nil {
				s.logger.Warn().Int64("libraryItemId", seg.LibraryItemID).Err(resetErr).Msg("article health check: reset failed")
				continue
			}
		}
		reset++
	}
	return reset, nil
}

// SetQueuePolicyProvider injects the source of user-configured queue
// failure-handling policy used by RetryFailedQueue and ManageQueueItem.
func (s *Service) SetQueuePolicyProvider(provider QueuePolicyProvider) {
	s.queuePolicy = provider
}

// SetLogger overrides the Service's logger.
func (s *Service) SetLogger(l zerolog.Logger) {
	s.logger = l
}

// calibrateImportedDocumentBestEffort kicks off yEnc offset calibration for a
// freshly imported NZB document in a background goroutine and returns
// immediately; it is fire-and-forget and never surfaces an error to the
// caller. Concurrent calls for the same document are deduplicated via
// calibrateInflight so a burst of triggers only calibrates once, and
// calibrateSem (when configured) bounds how many calibrations run at a time.
// The background work is capped by asyncCalibrateBudget and treats the
// document having already been deleted (sql.ErrNoRows) as benign -- the
// owning release_candidate may have been abandoned or blocklisted while
// calibration was in flight.
func (s *Service) calibrateImportedDocumentBestEffort(nzbDocumentID int64) {
	if s == nil || nzbDocumentID <= 0 {
		return
	}
	if _, loaded := s.calibrateInflight.LoadOrStore(nzbDocumentID, struct{}{}); loaded {
		return
	}
	go func() {
		defer s.calibrateInflight.Delete(nzbDocumentID)
		if s.calibrateSem != nil {
			s.calibrateSem <- struct{}{}
			defer func() { <-s.calibrateSem }()
		}
		calCtx, cancel := context.WithTimeout(context.Background(), asyncCalibrateBudget)
		defer cancel()
		if calErr := s.repo.CalibrateNZBOffsets(calCtx, nzbDocumentID); calErr != nil {
			if errors.Is(calErr, sql.ErrNoRows) {
				// Benign race: the candidate this document belonged to was
				// abandoned (blocklisted/reset) and its nzb_files cascade-deleted
				// out from under this best-effort background calibration.
				// Nothing to repair for a release nobody is using anymore.
				s.logger.Debug().Int64("nzbDocumentID", nzbDocumentID).Msg("calibrate: document deleted before background repair finished (release abandoned) — skipping")
			} else {
				s.logger.Warn().Err(calErr).Int64("nzbDocumentID", nzbDocumentID).Msg("calibrate: yEnc offset background repair failed")
			}
		}
	}()
}

// ListRequests returns a summary of all known media requests.
func (s *Service) ListRequests(ctx context.Context) ([]database.MediaRequestSummary, error) {
	return s.repo.ListMediaRequests(ctx)
}

// SyncRequests pulls pending requests from Seerr and upserts a library item
// for each. Season-level TV requests are expanded into per-episode library
// items via TMDB (syncSeasonRequest); movie and single-episode requests map
// to one item each. Newly created items are collected into one lifecycle-owned
// enrichment batch with fixed workers and one provider lookup per movie/show.
// That batch dispatches created items after metadata work completes, preventing
// titleless Seerr payloads from racing the search title-safety guard.
// Concurrent callers share the active pass; a waiting caller can cancel its
// own wait without canceling the pass owned by the initiating caller.
func (s *Service) SyncRequests(ctx context.Context) (result SyncResult, err error) {
	if s == nil || s.seerr == nil {
		return SyncResult{}, fmt.Errorf("seerr client unavailable")
	}

	s.requestSyncMu.Lock()
	if active := s.activeRequestSync; active != nil {
		s.requestSyncMu.Unlock()
		select {
		case <-active.done:
			return cloneSyncResult(active.result), active.err
		default:
		}
		select {
		case <-active.done:
			return cloneSyncResult(active.result), active.err
		case <-ctx.Done():
			return SyncResult{}, ctx.Err()
		}
	}
	active := &requestSyncCall{done: make(chan struct{})}
	s.activeRequestSync = active
	s.requestSyncMu.Unlock()

	defer func() {
		recovered := recover()
		s.requestSyncMu.Lock()
		active.result = cloneSyncResult(result)
		active.err = err
		if recovered != nil {
			active.err = fmt.Errorf("request sync panic: %v", recovered)
		}
		if s.activeRequestSync == active {
			s.activeRequestSync = nil
		}
		close(active.done)
		s.requestSyncMu.Unlock()
		if recovered != nil {
			panic(recovered)
		}
	}()

	s.mediaMutationMu.Lock()
	defer s.mediaMutationMu.Unlock()
	return s.syncRequests(ctx)
}

func cloneSyncResult(result SyncResult) SyncResult {
	result.CreatedLibraryItemIDs = append([]int64(nil), result.CreatedLibraryItemIDs...)
	return result
}

func newRequestEnrichmentBatch() *requestEnrichmentBatch {
	return &requestEnrichmentBatch{
		movies:   make(map[int64]requestMovieEnrichment),
		shows:    make(map[requestShowEnrichmentKey]requestShowEnrichment),
		tvDetail: make(map[int64]tvDetailResult),
	}
}

func (b *requestEnrichmentBatch) addMovie(libraryItemID, tmdbID int64) {
	if b == nil || libraryItemID <= 0 || tmdbID <= 0 {
		return
	}
	if _, exists := b.movies[tmdbID]; !exists {
		b.movies[tmdbID] = requestMovieEnrichment{libraryItemID: libraryItemID, tmdbID: tmdbID}
	}
}

func requestShowKey(tmdbID, tvdbID int64) (requestShowEnrichmentKey, bool) {
	if tmdbID > 0 {
		return requestShowEnrichmentKey{provider: "tmdb", id: tmdbID}, true
	}
	if tvdbID > 0 {
		return requestShowEnrichmentKey{provider: "tvdb", id: tvdbID}, true
	}
	return requestShowEnrichmentKey{}, false
}

func (b *requestEnrichmentBatch) addShow(libraryItemID, tmdbID, tvdbID int64, episodeTitle string, details *tmdb.TVDetails) {
	if b == nil || libraryItemID <= 0 {
		return
	}
	key, ok := requestShowKey(tmdbID, tvdbID)
	if !ok {
		return
	}
	task, exists := b.shows[key]
	if !exists {
		task = requestShowEnrichment{
			libraryItemID: libraryItemID,
			tmdbID:        tmdbID,
			tvdbID:        tvdbID,
			episodeTitle:  episodeTitle,
		}
	} else if task.episodeTitle == "" && strings.TrimSpace(episodeTitle) != "" {
		// Prefer a representative with an episode title so the same write can
		// fill that title while updating show-level metadata.
		task.libraryItemID = libraryItemID
		task.episodeTitle = episodeTitle
	}
	if task.details == nil && details != nil {
		copyDetails := *details
		task.details = &copyDetails
	}
	b.shows[key] = task
}

func (b *requestEnrichmentBatch) tvDetails(ctx context.Context, client TMDBClient, tmdbID int64) (tmdb.TVDetails, error) {
	if cached, ok := b.tvDetail[tmdbID]; ok {
		return cached.details, cached.err
	}
	details, err := client.TVDetails(ctx, tmdbID)
	b.tvDetail[tmdbID] = tvDetailResult{details: details, err: err}
	return details, err
}

func (b *requestEnrichmentBatch) empty() bool {
	return b == nil || (len(b.movies) == 0 && len(b.shows) == 0 && len(b.createdLibraryItemIDs) == 0)
}

func (b *requestEnrichmentBatch) addCreatedLibraryItems(ids ...int64) {
	if b == nil {
		return
	}
	for _, id := range ids {
		if id > 0 {
			b.createdLibraryItemIDs = append(b.createdLibraryItemIDs, id)
		}
	}
}

func (s *Service) syncRequests(ctx context.Context) (SyncResult, error) {
	requests, err := s.seerr.PendingRequests(ctx)
	if err != nil {
		return SyncResult{}, err
	}
	enrichment := newRequestEnrichmentBatch()
	defer s.startRequestEnrichmentBatch(enrichment)
	result := SyncResult{Seen: len(requests)}
	for _, request := range requests {
		switch strings.ToLower(request.Type) {
		case "movie":
			libraryItemID, created, err := s.repo.UpsertMovieRequest(ctx, fmt.Sprintf("%d", request.ID), request.TMDBID, request.MediaTitle, request.MediaYear)
			if err != nil {
				return result, err
			}
			if created {
				result.Created++
				result.CreatedLibraryItemIDs = append(result.CreatedLibraryItemIDs, libraryItemID)
				enrichment.addCreatedLibraryItems(libraryItemID)
				s.logger.Info().Str("title", request.MediaTitle).Int("year", request.MediaYear).Int64("libraryItemId", libraryItemID).Msg("request: new movie requested")
				enrichment.addMovie(libraryItemID, request.TMDBID)
			}
		case "tv":
			if len(request.Seasons) > 0 {
				// Season-level request: expand into per-episode library items via TMDB.
				created, ids, err := s.syncSeasonRequest(ctx, request, enrichment)
				if err != nil {
					s.logger.Warn().Err(err).Int64("seerrID", request.ID).Msg("seerr sync: season request expand failed")
					continue
				}
				result.Created += created
				result.CreatedLibraryItemIDs = append(result.CreatedLibraryItemIDs, ids...)
				enrichment.addCreatedLibraryItems(ids...)
				if created > 0 {
					s.logger.Info().Str("title", request.MediaTitle).Ints("seasons", request.Seasons).Int("episodesCreated", created).Msg("request: new season pack requested")
				}
				continue
			}
			libraryItemID, created, err := s.repo.UpsertEpisodeRequest(
				ctx,
				fmt.Sprintf("%d", request.ID),
				request.TVDBID,
				request.TMDBID,
				request.MediaTitle,
				request.MediaYear,
				request.SeasonNumber,
				request.EpisodeNumber,
				request.EpisodeTitle,
			)
			if err != nil {
				return result, err
			}
			if created {
				result.Created++
				result.CreatedLibraryItemIDs = append(result.CreatedLibraryItemIDs, libraryItemID)
				enrichment.addCreatedLibraryItems(libraryItemID)
				s.logger.Info().Str("title", request.MediaTitle).Int("season", request.SeasonNumber).Int("episode", request.EpisodeNumber).Int64("libraryItemId", libraryItemID).Msg("request: new episode requested")
				enrichment.addShow(libraryItemID, request.TMDBID, request.TVDBID, request.EpisodeTitle, nil)
			}
		}
	}
	return result, nil
}

// syncSeasonRequest expands a Seerr season-level TV request into per-episode library items.
// It fetches episode data from TMDB for each requested season and calls UpsertEpisodeRequest
// for each episode, which is idempotent so re-runs are safe.
func (s *Service) syncSeasonRequest(ctx context.Context, req seerr.Request, enrichment *requestEnrichmentBatch) (int, []int64, error) {
	if s.tmdb == nil {
		return 0, nil, fmt.Errorf("tmdb client unavailable")
	}
	details, err := enrichment.tvDetails(ctx, s.tmdb, req.TMDBID)
	if err != nil {
		return 0, nil, fmt.Errorf("tmdb lookup failed: %w", err)
	}
	title := strings.TrimSpace(details.Name)
	if title == "" {
		title = req.MediaTitle
	}
	year := req.MediaYear
	if year == 0 && len(details.FirstAirDate) >= 4 {
		if y, err2 := strconv.Atoi(details.FirstAirDate[:4]); err2 == nil {
			year = y
		}
	}
	var created int
	var ids []int64
	for _, seasonNum := range req.Seasons {
		season, err := s.tmdb.TVSeason(ctx, req.TMDBID, seasonNum)
		if err != nil {
			s.logger.Warn().Err(err).Int64("tmdbID", req.TMDBID).Int("season", seasonNum).Msg("seerr sync: tmdb season fetch failed")
			continue
		}
		for _, ep := range season.Episodes {
			if ep.EpisodeNumber <= 0 {
				continue
			}
			externalID := fmt.Sprintf("%d-s%de%d", req.ID, seasonNum, ep.EpisodeNumber)
			lid, wasCreated, upsertErr := s.repo.UpsertEpisodeRequest(
				ctx, externalID, req.TVDBID, req.TMDBID, title, year,
				seasonNum, ep.EpisodeNumber, ep.Name,
			)
			if upsertErr != nil {
				s.logger.Warn().Err(upsertErr).Str("externalID", externalID).Msg("seerr sync: episode upsert failed")
				continue
			}
			if wasCreated {
				created++
				ids = append(ids, lid)
				enrichment.addShow(lid, req.TMDBID, req.TVDBID, ep.Name, &details)
			}
		}
	}
	return created, ids, nil
}

type requestEnrichmentJob struct {
	mediaType string
	movie     requestMovieEnrichment
	show      requestShowEnrichment
}

func (b *requestEnrichmentBatch) jobs() []requestEnrichmentJob {
	jobs := make([]requestEnrichmentJob, 0, len(b.movies)+len(b.shows))
	movieIDs := make([]int64, 0, len(b.movies))
	for tmdbID := range b.movies {
		movieIDs = append(movieIDs, tmdbID)
	}
	sort.Slice(movieIDs, func(i, j int) bool { return movieIDs[i] < movieIDs[j] })
	for _, tmdbID := range movieIDs {
		jobs = append(jobs, requestEnrichmentJob{mediaType: "movie", movie: b.movies[tmdbID]})
	}

	showKeys := make([]requestShowEnrichmentKey, 0, len(b.shows))
	for key := range b.shows {
		showKeys = append(showKeys, key)
	}
	sort.Slice(showKeys, func(i, j int) bool {
		if showKeys[i].provider != showKeys[j].provider {
			return showKeys[i].provider < showKeys[j].provider
		}
		return showKeys[i].id < showKeys[j].id
	})
	for _, key := range showKeys {
		jobs = append(jobs, requestEnrichmentJob{mediaType: "episode", show: b.shows[key]})
	}
	return jobs
}

// startRequestEnrichmentBatch transfers one completed sync's metadata work to
// the Service lifecycle. Fixed workers consume the batch, avoiding one
// detached goroutine per newly created request.
func (s *Service) startRequestEnrichmentBatch(batch *requestEnrichmentBatch) bool {
	if batch.empty() {
		return false
	}
	jobs := batch.jobs()
	createdLibraryItemIDs := append([]int64(nil), batch.createdLibraryItemIDs...)
	return s.startBackground("request-enrichment-batch", func(lifecycleCtx context.Context) {
		ctx, cancel := context.WithTimeout(lifecycleCtx, requestEnrichmentBudget)
		defer cancel()
		s.runRequestEnrichmentJobs(ctx, jobs)
		if lifecycleCtx.Err() != nil {
			return
		}
		// Search must start after metadata work. Seerr can return an empty title
		// for a newly approved item; dispatching first lets the title-safety guard
		// mark that valid item failed milliseconds before enrichment persists it.
		s.PushLibraryItemsToQueue(createdLibraryItemIDs, 0)
		s.wakeDispatch()
	})
}

func (s *Service) runRequestEnrichmentJobs(ctx context.Context, jobs []requestEnrichmentJob) {
	workerCount := min(tmdbEnrichWorkers, len(jobs))
	if workerCount == 0 {
		return
	}
	jobCh := make(chan requestEnrichmentJob)
	var workers sync.WaitGroup
	workers.Add(workerCount)
	for range workerCount {
		go func() {
			defer workers.Done()
			for job := range jobCh {
				if ctx.Err() != nil {
					return
				}
				func() {
					defer observability.Recover("request-enrichment-worker")
					s.runRequestEnrichmentJob(ctx, job)
				}()
			}
		}()
	}

sendJobs:
	for _, job := range jobs {
		select {
		case jobCh <- job:
		case <-ctx.Done():
			break sendJobs
		}
	}
	close(jobCh)
	workers.Wait()
}

func (s *Service) runRequestEnrichmentJob(ctx context.Context, job requestEnrichmentJob) {
	if s.tmdbEnrichSem != nil {
		select {
		case s.tmdbEnrichSem <- struct{}{}:
			defer func() { <-s.tmdbEnrichSem }()
		case <-ctx.Done():
			return
		}
	}

	var (
		libraryItemID int64
		err           error
	)
	switch job.mediaType {
	case "movie":
		libraryItemID = job.movie.libraryItemID
		err = s.enrichMovieRequest(ctx, libraryItemID, job.movie.tmdbID)
	case "episode":
		libraryItemID = job.show.libraryItemID
		if job.show.details != nil {
			err = s.persistTVMetadata(ctx, libraryItemID, job.show.episodeTitle, tvShowEnrichmentFromTMDB(job.show.tmdbID, *job.show.details))
		} else {
			err = s.enrichEpisodeRequest(ctx, libraryItemID, job.show.tmdbID, job.show.tvdbID, job.show.episodeTitle)
		}
	}
	if err != nil {
		_ = s.recordMetadataRefreshIssue(ctx, libraryItemID, job.mediaType, err)
	}
}

func (s *Service) recordMetadataRefreshIssue(ctx context.Context, libraryItemID int64, mediaType string, enrichmentErr error) error {
	if enrichmentErr == nil || ctx.Err() != nil {
		return ctx.Err()
	}
	status := database.MetadataRefreshFailed
	if errors.Is(enrichmentErr, errMetadataProviderUnavailable) {
		status = database.MetadataRefreshSkipped
	}
	if err := s.repo.RecordMetadataRefreshOutcome(ctx, libraryItemID, mediaType, status, enrichmentErr.Error()); err != nil {
		s.logger.Warn().Err(err).Int64("libraryItemId", libraryItemID).Str("mediaType", mediaType).Msg("metadata enrichment: outcome persistence failed")
		return err
	}
	if status == database.MetadataRefreshSkipped {
		s.logger.Debug().Int64("libraryItemId", libraryItemID).Str("mediaType", mediaType).Msg("metadata enrichment skipped: provider unavailable")
		return nil
	}
	s.logger.Warn().Err(enrichmentErr).Int64("libraryItemId", libraryItemID).Str("mediaType", mediaType).Msg("metadata enrichment failed")
	return nil
}

// ErrSeerrSyncPending is returned by CreateSeerrRequest/CreateSeerrSeasonRequest
// when the Seerr request itself was created successfully but reconciling it
// into a library item didn't finish within seerrRequestSyncBudget. Callers
// should treat this as an accepted request, not a failure -- the caller is
// expected to trigger SyncRequests again (e.g. in the background) to finish
// the reconciliation; the periodic scheduled sync will also pick it up.
var ErrSeerrSyncPending = errors.New("seerr request created; library sync still in progress")

// seerrRequestSyncBudget bounds the reconcile-into-library-item step of
// CreateSeerrRequest/CreateSeerrSeasonRequest. SyncRequests scales with
// Seerr's entire non-declined request history (which only grows over an
// install's lifetime), so without a bound a request-creation call could block
// its caller for as long as that full reconciliation takes. This budget is
// independent of the caller's own context so it isn't affected by whatever
// deadline (if any) the HTTP handler's request context happens to carry.
const seerrRequestSyncBudget = 20 * time.Second

// CreateSeerrRequest creates a new Seerr request for the given media and
// reconciles it into a library item immediately, bounded by
// seerrRequestSyncBudget.
//
// Errors:
//   - ErrSeerrSyncPending: the Seerr request was created but reconciliation
//     did not finish within budget; the periodic sync will complete it.
func (s *Service) CreateSeerrRequest(ctx context.Context, mediaType string, tmdbID int64) (SyncResult, error) {
	if s == nil || s.seerr == nil {
		return SyncResult{}, fmt.Errorf("seerr client unavailable")
	}
	if err := s.seerr.CreateRequest(ctx, mediaType, tmdbID); err != nil {
		return SyncResult{}, err
	}
	return s.syncAfterSeerrRequest()
}

// CreateSeerrSeasonRequest creates a new Seerr season-pack request and
// reconciles it into per-episode library items immediately, bounded by
// seerrRequestSyncBudget. See CreateSeerrRequest for the ErrSeerrSyncPending
// contract.
func (s *Service) CreateSeerrSeasonRequest(ctx context.Context, tmdbID int64, seasons []int) (SyncResult, error) {
	if s == nil || s.seerr == nil {
		return SyncResult{}, fmt.Errorf("seerr client unavailable")
	}
	if len(seasons) == 0 {
		return SyncResult{}, fmt.Errorf("at least one season is required")
	}
	if err := s.seerr.CreateTVSeasonRequest(ctx, tmdbID, seasons); err != nil {
		return SyncResult{}, err
	}
	return s.syncAfterSeerrRequest()
}

// syncAfterSeerrRequest reconciles a just-created Seerr request into a
// library item, bounded by seerrRequestSyncBudget and detached from the
// caller's own context so an HTTP request deadline can't cut reconciliation
// short. A timeout here is not a failure: it is translated into
// ErrSeerrSyncPending so the caller treats the Seerr request as accepted.
func (s *Service) syncAfterSeerrRequest() (SyncResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), seerrRequestSyncBudget)
	defer cancel()
	result, err := s.syncRequestsWithRetry(ctx)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return SyncResult{}, ErrSeerrSyncPending
		}
		return SyncResult{}, err
	}
	return result, nil
}

// PushMissingToSeerrResult reports how many library items were pushed to
// Seerr as new requests versus skipped because Seerr already had them.
type PushMissingToSeerrResult struct {
	MoviesPushed  int `json:"moviesPushed"`
	ShowsPushed   int `json:"showsPushed"`
	MoviesSkipped int `json:"moviesSkipped"`
	ShowsSkipped  int `json:"showsSkipped"`
}

// PushMissingLibraryItemsToSeerr pushes any movie or TV show that is in Drakkar's
// library but absent from Seerr's current request list.
func (s *Service) PushMissingLibraryItemsToSeerr(ctx context.Context) (PushMissingToSeerrResult, error) {
	if s == nil || s.seerr == nil {
		return PushMissingToSeerrResult{}, fmt.Errorf("seerr client unavailable")
	}

	// Fetch what Seerr currently has.
	existing, err := s.seerr.PendingRequests(ctx)
	if err != nil {
		return PushMissingToSeerrResult{}, fmt.Errorf("fetch seerr requests: %w", err)
	}
	seerrMovies := make(map[int64]struct{}, len(existing))
	seerrTV := make(map[int64]struct{}, len(existing))
	for _, r := range existing {
		switch strings.ToLower(r.Type) {
		case "movie":
			seerrMovies[r.TMDBID] = struct{}{}
		case "tv":
			seerrTV[r.TMDBID] = struct{}{}
		}
	}

	var result PushMissingToSeerrResult

	// Push missing movies.
	movieIDs, err := s.repo.ListMovieTmdbIDs(ctx)
	if err != nil {
		return result, fmt.Errorf("list movie tmdb ids: %w", err)
	}
	for _, tmdbID := range movieIDs {
		if _, ok := seerrMovies[tmdbID]; ok {
			result.MoviesSkipped++
			continue
		}
		if err := s.seerr.CreateRequest(ctx, "movie", tmdbID); err != nil {
			s.logger.Warn().Err(err).Int64("tmdbID", tmdbID).Msg("push to seerr: movie create failed")
			result.MoviesSkipped++
			continue
		}
		result.MoviesPushed++
	}

	// Push missing TV shows.
	shows, err := s.repo.ListTVShowTmdbIDsWithSeasons(ctx)
	if err != nil {
		return result, fmt.Errorf("list tv show tmdb ids: %w", err)
	}
	for _, show := range shows {
		if _, ok := seerrTV[show.TMDBID]; ok {
			result.ShowsSkipped++
			continue
		}
		if err := s.seerr.CreateTVSeasonRequest(ctx, show.TMDBID, show.Seasons); err != nil {
			s.logger.Warn().Err(err).Int64("tmdbID", show.TMDBID).Msg("push to seerr: tv create failed")
			result.ShowsSkipped++
			continue
		}
		result.ShowsPushed++
	}

	return result, nil
}

// SyncPlexDetectedResult is returned by SyncPlexDetectedShows.
type SyncPlexDetectedResult struct {
	Found     int `json:"found"`
	Requested int `json:"requested"`
	Skipped   int `json:"skipped"`
}

// SyncPlexDetectedShows creates Seerr requests for TV shows that Seerr has
// detected via a Plex scan (status=PARTIAL) but that have no download request
// yet. Only seasons not already fully available in Plex are requested.
// After posting all requests it runs SyncRequests to immediately import them.
func (s *Service) SyncPlexDetectedShows(ctx context.Context) (SyncPlexDetectedResult, error) {
	if s == nil || s.seerr == nil {
		return SyncPlexDetectedResult{}, fmt.Errorf("seerr client unavailable")
	}
	s.mediaMutationMu.Lock()
	defer s.mediaMutationMu.Unlock()

	partialItems, err := s.seerr.PartialTVItems(ctx)
	if err != nil {
		return SyncPlexDetectedResult{}, fmt.Errorf("fetch partial tv items: %w", err)
	}

	existing, err := s.seerr.PendingRequests(ctx)
	if err != nil {
		return SyncPlexDetectedResult{}, fmt.Errorf("fetch seerr requests: %w", err)
	}
	requestedTMDB := make(map[int64]struct{}, len(existing))
	for _, r := range existing {
		if strings.EqualFold(r.Type, "tv") {
			requestedTMDB[r.TMDBID] = struct{}{}
		}
	}

	result := SyncPlexDetectedResult{Found: len(partialItems)}
	for _, item := range partialItems {
		if _, exists := requestedTMDB[item.TMDBID]; exists {
			result.Skipped++
			continue
		}
		if err := s.seerr.CreateTVSeasonRequestNoWait(ctx, item.TMDBID, item.PartialSeasons); err != nil {
			s.logger.Warn().Err(err).Int64("tmdbID", item.TMDBID).Msg("sync plex detected: season request failed")
			result.Skipped++
			continue
		}
		result.Requested++
	}

	// Import the newly created requests immediately.
	if result.Requested > 0 {
		if _, syncErr := s.syncRequests(ctx); syncErr != nil {
			s.logger.Warn().Err(syncErr).Msg("sync plex detected: SyncRequests after request creation failed")
		}
	}

	return result, nil
}

var errMetadataProviderUnavailable = errors.New("metadata provider unavailable")

// enrichMovieRequest fetches TMDB metadata for a movie and persists it against
// the library item. Provider and persistence failures are returned so callers
// can report and durably classify the attempt.
func (s *Service) enrichMovieRequest(ctx context.Context, libraryItemID, tmdbID int64) error {
	if s == nil || s.tmdb == nil || !s.tmdb.Enabled() || tmdbID <= 0 {
		return errMetadataProviderUnavailable
	}
	item, err := s.tmdb.MovieDetails(ctx, tmdbID)
	if err != nil {
		return fmt.Errorf("tmdb movie %d: %w", tmdbID, err)
	}
	if err := s.repo.EnrichMovieFull(ctx, libraryItemID, movieEnrichmentFromTMDB(tmdbID, item)); err != nil {
		return err
	}
	return s.recordMetadataRefreshSuccess(ctx, libraryItemID, "movie")
}

func movieEnrichmentFromTMDB(tmdbID int64, item tmdb.MovieDetails) database.MovieEnrichment {
	return database.MovieEnrichment{
		TMDBID:              tmdbID,
		Title:               item.Title,
		OriginalTitle:       item.OriginalTitle,
		Year:                item.Year,
		ReleaseDate:         item.ReleaseDate,
		IMDbID:              item.IMDbID,
		Overview:            item.Overview,
		Tagline:             item.Tagline,
		Status:              item.Status,
		ContentRating:       item.ContentRating,
		OriginalLanguage:    item.OriginalLanguage,
		RuntimeMinutes:      item.RuntimeMinutes,
		PosterURL:           item.PosterURL,
		BackdropURL:         item.BackdropURL,
		TrailerURL:          item.TrailerURL,
		Genres:              item.Genres,
		AlternativeTitles:   item.AlternativeTitles,
		ProductionCompanies: item.ProductionCompanies,
		Popularity:          item.Popularity,
		VoteAverage:         item.VoteAverage,
		VoteCount:           item.VoteCount,
		Budget:              item.Budget,
		Revenue:             item.Revenue,
	}
}

// enrichEpisodeRequest enriches an episode's library item metadata, preferring
// TMDB when enabled and available; it falls back to TVDB only when TMDB is
// disabled/unconfigured or its lookup fails.
func (s *Service) enrichEpisodeRequest(ctx context.Context, libraryItemID, tmdbID, tvdbID int64, episodeTitle string) error {
	var lookupErrors []error
	if s != nil && s.tmdb != nil && s.tmdb.Enabled() && tmdbID > 0 {
		item, err := s.tmdb.TVDetails(ctx, tmdbID)
		if err == nil {
			return s.persistTVMetadata(ctx, libraryItemID, episodeTitle, tvShowEnrichmentFromTMDB(tmdbID, item))
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		lookupErrors = append(lookupErrors, fmt.Errorf("tmdb show %d: %w", tmdbID, err))
	}
	if s != nil && s.tvdb != nil && s.tvdb.Enabled() && tvdbID > 0 {
		item, err := s.tvdb.SeriesDetails(ctx, tvdbID)
		if err == nil {
			if persistErr := s.repo.EnrichEpisodeMetadata(ctx, libraryItemID, tmdbID, item.Name, item.Year, item.IMDbID, episodeTitle); persistErr != nil {
				return persistErr
			}
			if len(lookupErrors) > 0 {
				return fmt.Errorf("TMDB rich metadata refresh failed; TVDB fallback applied: %w", errors.Join(lookupErrors...))
			}
			return fmt.Errorf("%w: TMDB rich metadata unavailable; TVDB fallback applied", errMetadataProviderUnavailable)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		lookupErrors = append(lookupErrors, fmt.Errorf("tvdb show %d: %w", tvdbID, err))
	}
	if len(lookupErrors) == 0 {
		return errMetadataProviderUnavailable
	}
	return errors.Join(lookupErrors...)
}

func (s *Service) persistTVMetadata(ctx context.Context, libraryItemID int64, episodeTitle string, enrichment database.TVShowEnrichment) error {
	if err := s.repo.EnrichTVFull(ctx, libraryItemID, episodeTitle, enrichment); err != nil {
		return err
	}
	return s.recordMetadataRefreshSuccess(ctx, libraryItemID, "episode")
}

func (s *Service) recordMetadataRefreshSuccess(ctx context.Context, libraryItemID int64, mediaType string) error {
	if err := s.repo.RecordMetadataRefreshOutcome(ctx, libraryItemID, mediaType, database.MetadataRefreshSucceeded, ""); err != nil {
		return fmt.Errorf("record metadata refresh success: %w", err)
	}
	return nil
}

func tvShowEnrichmentFromTMDB(tmdbID int64, item tmdb.TVDetails) database.TVShowEnrichment {
	return database.TVShowEnrichment{
		TMDBID:              tmdbID,
		ShowTitle:           item.Name,
		OriginalName:        item.OriginalName,
		Year:                item.Year,
		FirstAirDate:        item.FirstAirDate,
		LastAirDate:         item.LastAirDate,
		IMDbID:              item.IMDbID,
		Overview:            item.Overview,
		Tagline:             item.Tagline,
		Status:              item.Status,
		ContentRating:       item.ContentRating,
		OriginalLanguage:    item.OriginalLanguage,
		Network:             item.Network,
		EpisodeRunTime:      item.EpisodeRunTime,
		NumberOfSeasons:     item.NumberOfSeasons,
		NumberOfEpisodes:    item.NumberOfEpisodes,
		InProduction:        item.InProduction,
		PosterURL:           item.PosterURL,
		BackdropURL:         item.BackdropURL,
		TrailerURL:          item.TrailerURL,
		Genres:              item.Genres,
		AlternativeTitles:   item.AlternativeTitles,
		ProductionCompanies: item.ProductionCompanies,
		Popularity:          item.Popularity,
		VoteAverage:         item.VoteAverage,
		VoteCount:           item.VoteCount,
	}
}

// PushPendingToQueue fetches all pending library items and pushes them to the
// work queue. Items that already have a selected release always get priority 0
// (fast-lane) regardless of the caller-supplied priority; items needing a new
// search get the caller-supplied priority.
// Called from the webhook handler so newly approved requests are processed
// immediately with high priority.
func (s *Service) PushPendingToQueue(priority int) {
	if s.WorkQueue == nil {
		return
	}
	ctx := context.Background()
	targets, err := s.repo.ListPendingLibrarySearchTargets(ctx, s.indexerLimits.ReleaseGraceHours)
	if err != nil {
		s.logger.Error().Err(err).Msg("PushPendingToQueue: ListPendingLibrarySearchTargets failed")
		return
	}
	for _, target := range s.filterPendingSearchTargets(targets, time.Now()) {
		p := priority
		if target.Selected {
			p = 0 // already-selected items always jump ahead of new searches
		}
		s.WorkQueue.Push(ctx, target.LibraryItemID, p)
	}
}

// PushLibraryItemsToQueue pushes each distinct, positive library item ID to
// the work queue at the given priority, deduplicating the input slice.
func (s *Service) PushLibraryItemsToQueue(ids []int64, priority int) {
	if s == nil || s.WorkQueue == nil {
		return
	}
	ctx := context.Background()
	seen := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		s.WorkQueue.Push(ctx, id, priority)
	}
}

// SearchPendingLibrary drives one batch pass over pending library items
// (from the scheduled backlog tick or a manual trigger). Items that already
// have a selected release are dispatched directly to the download queue
// (bypassing BullMQ's lock latency for a near-instant async submit, subject
// to shouldDispatchSelectedTarget's URL cooldown); items still needing a
// Hydra search are pushed to BullMQ when it is available, or searched
// synchronously as a fallback when it is not.
func (s *Service) SearchPendingLibrary(ctx context.Context) (BulkSearchResult, error) {
	targets, err := s.repo.ListPendingLibrarySearchTargets(ctx, s.indexerLimits.ReleaseGraceHours)
	if err != nil {
		return BulkSearchResult{}, err
	}
	targets = s.filterPendingSearchTargets(targets, time.Now())
	result := BulkSearchResult{Processed: len(targets)}
	for _, target := range targets {
		result.ProcessedItems = append(result.ProcessedItems, target.LibraryItemID)
		// If the work queue is running, push items for concurrent processing
		// rather than searching sequentially.
		// Resume items (selected release already chosen) bypass BullMQ entirely:
		// submitting via BullMQ adds 30-min lock latency for a <1ms async dispatch.
		// Direct submission to the downloadDispatcher is idempotent — submit()
		// returns false if the release is already in-flight, so this is safe to
		// call every dispatch cycle.
		// Items needing a Hydra search get priority=10 (BullMQ lower-priority).
		if s.WorkQueue != nil {
			if target.SelectedReleaseID > 0 {
				// Cooldown only for requested+selected resume items. Newly promoted
				// selected candidates need to advance quickly under backlog; the
				// downloadDispatcher already deduplicates true in-flight duplicates.
				now := time.Now()
				if !s.shouldDispatchSelectedTarget(target, now) {
					continue
				}
				// Deliberately do NOT call markSelectedReleaseURLDispatched here --
				// see the long comment on that call being removed from
				// DispatchAutomaticPending below for why marking at submit time
				// (rather than at the actual fetch, inside
				// ClaimURLForFetch) silently defeats every dispatch
				// through this path.
				resultCh := make(chan downloadJobResult, 1)
				if s.downloader.submit(downloadJob{
					ctx:               context.Background(),
					selectedReleaseID: target.SelectedReleaseID,
					priority:          0,
					enqueuedAt:        time.Now(),
					resultCh:          resultCh,
				}) {
					go func() { <-resultCh }()
					newCount := target.DispatchAttemptCount + 1
					if err := s.repo.RecordDispatchAttempt(ctx, target.LibraryItemID, newCount, now.Add(dispatchBackoff(newCount))); err != nil {
						s.logger.Warn().Err(err).Int64("libraryItemId", target.LibraryItemID).Msg("search: failed to persist dispatch backoff state")
					}
				}
				result.Searched++
				continue
			}
			s.WorkQueue.Push(ctx, target.LibraryItemID, 10)
			result.Searched++
			continue
		}
		search, err := s.SearchLibrary(ctx, target.LibraryItemID)
		if err != nil {
			result.Failed++
			result.FailedItems = append(result.FailedItems, target.LibraryItemID)
			continue
		}
		result.Searched++
		if search.SelectedReleaseID != nil {
			result.Selected++
		}
	}
	return result, nil
}

// DispatchAutomaticPending is the passive-resume sweep: it re-submits the
// download job for every already-selected pending item, subject to
// shouldDispatchSelectedTarget's URL cooldown. It exists to advance items
// left in a selected-but-not-yet-fetched state by an interrupted prior
// dispatch (e.g. after a redeploy) without requiring a fresh Hydra search.
// It must never mark the URL as dispatched itself -- see the inline comment
// above the submit call for the 2026-07-17 incident this constraint fixes.
func (s *Service) DispatchAutomaticPending(ctx context.Context) (BulkSearchResult, error) {
	targets, err := s.repo.ListPendingLibrarySearchTargets(ctx, s.indexerLimits.ReleaseGraceHours)
	if err != nil {
		return BulkSearchResult{}, err
	}
	filtered := make([]database.PendingLibrarySearchTarget, 0, len(targets))
	for _, target := range targets {
		if target.SelectedReleaseID > 0 || target.Selected {
			filtered = append(filtered, target)
		}
	}
	result := BulkSearchResult{Processed: len(filtered)}
	for _, target := range filtered {
		result.ProcessedItems = append(result.ProcessedItems, target.LibraryItemID)
		now := time.Now()
		if !s.shouldDispatchSelectedTarget(target, now) {
			continue
		}
		// Real production bug found 2026-07-17 while investigating "the queue
		// never gets shorter": this used to call
		// s.markSelectedReleaseURLDispatched(target.ExternalURL, now) right
		// here, immediately after a successful submit() -- i.e. at the moment
		// the job was merely QUEUED, not when it was actually fetched. Since
		// submit() only enqueues the job (a worker goroutine picks it up
		// asynchronously, usually within milliseconds), the worker's own
		// fetchIndexAndRelease call would then check recentlyDispatchedURL
		// (via ClaimURLForFetch) mere moments later, see the mark
		// THIS code had just set, and silently no-op instead of ever calling
		// s.fetcher.Fetch -- every single time. submit()'s own inFlight map
		// already fully prevents resubmitting the same selectedReleaseID
		// while one copy is queued or in progress, so this mark served no
		// purpose beyond what inFlight already provides, while permanently
		// defeating every dispatch through this passive resume path. Items
		// that ended up here (e.g. via ResetStaleQueueItems ->
		// RetryFailedQueue's retryMatrixRestartRequeue -> RequeueSelectedRelease,
		// which requeues to state=Requested with no synchronous fetch of its
		// own) could NEVER complete a real download -- confirmed live: zero
		// nzb_documents rows were created system-wide for ~20 hours before
		// this fix, across many redeploys, because every redeploy funnels
		// interrupted items right back into this exact path. The correct mark
		// (right before the real network fetch) already exists inside
		// ClaimURLForFetch -- do not duplicate it here.
		resultCh := make(chan downloadJobResult, 1)
		if s.downloader.submit(downloadJob{
			ctx:               context.Background(),
			selectedReleaseID: target.SelectedReleaseID,
			priority:          0,
			enqueuedAt:        now,
			resultCh:          resultCh,
		}) {
			go func() { <-resultCh }()
			result.Searched++
			newCount := target.DispatchAttemptCount + 1
			if err := s.repo.RecordDispatchAttempt(ctx, target.LibraryItemID, newCount, now.Add(dispatchBackoff(newCount))); err != nil {
				s.logger.Warn().Err(err).Int64("libraryItemId", target.LibraryItemID).Msg("dispatch: failed to persist backoff state")
			}
		}
	}
	return result, nil
}

// filterPendingSearchTargets splits targets into already-selected items (always
// kept, dispatched rather than searched) and items still needing a search,
// capping the latter at pendingQueueBatchSize per call. now is accepted for
// interface symmetry with related helpers but is currently unused for
// filtering.
func (s *Service) filterPendingSearchTargets(targets []database.PendingLibrarySearchTarget, now time.Time) []database.PendingLibrarySearchTarget {
	if len(targets) == 0 {
		return nil
	}
	selectedTargets := make([]database.PendingLibrarySearchTarget, 0, len(targets))
	searchTargets := make([]database.PendingLibrarySearchTarget, 0, len(targets))
	// Every missing episode gets its own search turn each cycle (matches Sonarr's
	// EpisodeSearchService, which searches every missing episode/group, not a
	// rotating representative). An earlier version deduped to one episode per
	// show+season per cycle to avoid redundant season-pack queries, but that
	// starved every other episode in a season indefinitely — with e.g. 24
	// missing episodes in one season, 23 of them would never get an individual
	// search turn unless they happened to be picked as "the" representative.
	// Season-pack request de-duplication is already handled correctly and
	// independently by ShouldAttemptSeasonPack's own per-(show,season)
	// exponential-backoff cooldown (searchLibraryOnceWithMode -> trySeasonPack),
	// so this batch-level dedup was redundant for that purpose anyway.
	for _, target := range targets {
		if target.SelectedReleaseID > 0 || target.Selected {
			selectedTargets = append(selectedTargets, target)
			continue
		}
		searchTargets = append(searchTargets, target)
		if len(searchTargets) >= pendingQueueBatchSize {
			break
		}
	}
	return append(selectedTargets, searchTargets...)
}

// shouldDispatchSelectedTarget reports whether an already-selected pending
// target is eligible for (re-)dispatch to the download queue right now.
func (s *Service) shouldDispatchSelectedTarget(target database.PendingLibrarySearchTarget, now time.Time) bool {
	if target.SelectedReleaseID <= 0 {
		return false
	}
	// The cooldown below used to be skipped entirely for any state other
	// than QueueRequested -- meaning an item left in QueueSelected (exactly
	// where a candidate sits mid-fallback, after promoteNextAfterFailureDepth
	// hits its inline retry depth and defers the rest "to a later queue
	// pass") got NO cooldown at all. Since this function is invoked by the
	// pending-dispatch loop every 30s (and immediately again on every
	// DispatchWakeCh signal, app.go's runPendingDispatch), that resubmitted
	// an actual NZB download for the same release on every tick. Confirmed
	// live: this is what an indexer (NZB Finder) flagged as repeated
	// duplicate downloads of the same NZB files, with an account
	// termination warning -- one release's candidates were re-fetched
	// roughly every 60 seconds until the fallback chain exhausted. The
	// cooldown is keyed purely on target.ExternalURL, which is meaningful
	// regardless of state, so it must apply uniformly.
	if s.peekRecentlyDispatchedURL(target.ExternalURL, now) {
		return false
	}
	// Per-item backoff, separate from the per-URL cooldown above: that
	// cooldown only blocks re-fetching the SAME url, but promoteNextAfterFailure
	// gives a failing item a brand new selected_release_id (and therefore a
	// brand new, never-seen url) on every failure. For an item backed by a
	// large or continually-replenished (via the 15-minute backlog_search
	// pass) candidate pool, that let this 30-second sweep re-dispatch a real
	// NZB download for a *different* release every single tick, indefinitely
	// -- confirmed live 2026-08-10: "monitoring: pending dispatch complete"
	// logged dispatched=~222 pending=~238 on every 30s tick without the
	// pending count actually shrinking, visible as a sustained flood that
	// got 3 indexers auto-disabled by NZBHydra (IndexerUnreachableException:
	// 20s timeout) and very likely also starved a concurrent real playback
	// session of NNTP connections.
	//
	// queue_items.consecutive_failure_searches looked like the right signal
	// to escalate on but isn't: ReplaceSearchCandidates resets it to 0 on
	// every successful *selection*, including a promotion mid-fallback
	// cascade, so it never actually accumulates across the repeated
	// dispatch-and-fail cycle this backoff exists to slow down (confirmed:
	// shipping that version did not reduce the observed dispatch count at
	// all). dispatch_attempt_count/dispatch_backoff_until are separate,
	// dedicated columns only this sweep writes, so they don't get reset out
	// from under it by an unrelated write -- and, being DB-persisted rather
	// than the in-memory map this replaced, they also survive a restart.
	return !peekDispatchBackoff(target, now)
}

// peekRecentlyDispatchedURL reports whether rawURL has an in-memory dispatch
// record within the cooldown, WITHOUT claiming/marking it. Read-only
// pre-filter for shouldDispatchSelectedTarget, which only decides whether a
// job is even worth submitting -- submitting is not the same as fetching
// (downloadDispatcher.submit just queues the job for a worker), so this
// must not itself claim the URL. The actual, load-bearing claim happens
// later and atomically, in ClaimURLForFetch, immediately before the real
// network fetch inside the worker. Marking here (as an earlier, buggy
// version of this dispatch path once did) would let this pre-filter
// silently defeat the real fetch's own check -- see the v0.2.30 incident
// writeup on DispatchAutomaticPending/SearchPendingLibrary for exactly that
// failure mode.
func (s *Service) peekRecentlyDispatchedURL(rawURL string, now time.Time) bool {
	if s == nil {
		return false
	}
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return false
	}
	s.recentURLMu.Lock()
	defer s.recentURLMu.Unlock()
	lastAt, ok := s.recentURLHits[rawURL]
	return ok && now.Sub(lastAt) < selectedURLCooldown
}

// dispatchBackoff returns the minimum interval required between consecutive
// passive-resume dispatch attempts for an item that has been dispatched
// attempts times already without succeeding (leaving the pending set).
//
// Persisted to queue_items.dispatch_backoff_until (see RecordDispatchAttempt)
// rather than kept in memory -- confirmed live 2026-08-11: a small cluster of
// library items with hundreds of rejected release_candidates (Alien: Earth
// 689/797, Chicago P.D. S03E22 433/434) kept getting re-dispatched every
// ~1-2 minutes indefinitely, flooding the indexer's download history,
// because this session's own repeated same-day redeploys kept resetting the
// previous in-memory-only counter before it could climb past its first
// couple of tiers. The two longer tiers below (12/24+) are new, specifically
// for that class of item: hundreds of already-rejected candidates with zero
// success is a strong signal this item cannot be satisfied by anything
// currently indexed, so back off hard rather than retrying at a cadence
// that assumes the next candidate might just be the right one.
func dispatchBackoff(attempts int) time.Duration {
	switch {
	case attempts >= 24:
		return 24 * time.Hour
	case attempts >= 12:
		return 6 * time.Hour
	case attempts >= 6:
		return time.Hour
	case attempts >= 3:
		return 15 * time.Minute
	case attempts >= 1:
		return 2 * time.Minute
	default:
		return 0
	}
}

// peekDispatchBackoff reports whether target is currently inside its
// escalating per-item dispatch backoff (see dispatchBackoff), read straight
// from the DB-persisted state ListPendingLibrarySearchTargets already
// fetched -- read-only pre-filter for shouldDispatchSelectedTarget, mirroring
// peekRecentlyDispatchedURL. The actual attempt is recorded separately, by
// RecordDispatchAttempt, only once DispatchAutomaticPending has actually
// submitted the job.
func peekDispatchBackoff(target database.PendingLibrarySearchTarget, now time.Time) bool {
	return target.DispatchBackoffUntil != nil && now.Before(*target.DispatchBackoffUntil)
}

// claimURLInMemory atomically checks-and-sets rawURL's in-memory dispatch
// timestamp under a single lock: if rawURL was NOT dispatched within the
// cooldown, this claims it now (recording now) and returns false (caller
// may proceed); if it WAS, this leaves the existing timestamp untouched and
// returns true (caller must skip). The check and the set happen under one
// critical section, unlike the two-function (check-then-separately-mark)
// design this replaced, which left a real window between them for a
// concurrent goroutine to also observe "not recently dispatched."
func (s *Service) claimURLInMemory(rawURL string, now time.Time) bool {
	if s == nil {
		return false
	}
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return false
	}
	s.recentURLMu.Lock()
	defer s.recentURLMu.Unlock()
	lastAt, ok := s.recentURLHits[rawURL]
	hit := ok && now.Sub(lastAt) < selectedURLCooldown
	if !hit {
		s.recentURLHits[rawURL] = now
	}
	// Drop stale URL entries opportunistically to keep the map bounded.
	for url, hitAt := range s.recentURLHits {
		if now.Sub(hitAt) >= selectedURLCooldown {
			delete(s.recentURLHits, url)
		}
	}
	return hit
}

func (s *Service) markURLDispatchedInMemory(rawURL string, now time.Time) {
	if s == nil {
		return
	}
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return
	}
	s.recentURLMu.Lock()
	defer s.recentURLMu.Unlock()
	s.recentURLHits[rawURL] = now
	for url, hitAt := range s.recentURLHits {
		if now.Sub(hitAt) >= selectedURLCooldown {
			delete(s.recentURLHits, url)
		}
	}
}

// ClaimURLForFetch is the single choke point every NZB fetch call site (in
// this package or outside it, e.g. the SABnzbd-compatible addurl endpoint)
// must go through immediately before issuing the real network fetch. It
// atomically claims rawURL against both the in-memory per-process cooldown
// (recentURLHits, cleared on every process restart) and a Postgres-persisted
// equivalent (recent_url_fetches, which survives a restart), returning true
// if the caller must SKIP the fetch (someone already holds a live claim) or
// false if the caller has now claimed the URL itself and may proceed.
//
// Both claims are atomic check-and-set operations (a single mutex-protected
// map write in-memory; a single INSERT ... ON CONFLICT ... WHERE ...
// RETURNING statement in Postgres), not a separate check then a later,
// independent mark. Found 2026-07-18: an earlier version of this function
// (then named shouldSkipDuplicateURLFetch) checked and marked each layer in
// two separate steps, leaving a real TOCTOU window between them. That
// window was concretely reachable: release_candidates has no uniqueness
// constraint on external_url, and season-pack search (trySeasonPack)
// legitimately creates one selected_releases row per missing episode, all
// referencing the identical season-pack URL -- so up to 8 concurrent
// download workers could pick up several of those rows at once, all pass
// the old check before any of them committed its mark, and all issue a real
// duplicate fetch to the indexer. This project has now shipped a fix for
// one fetch call site and missed a near-duplicate one three times running
// (v0.2.22, v0.2.28, and this exact function's own prior non-atomic
// version) -- every current and future real-fetch call site must go
// through this single, atomic function, with no parallel/simplified copy
// anywhere else (see the SABnzbd handler wiring in router.go, which used to
// have its own, in-memory-only, equally non-atomic pair of calls).
func (s *Service) ClaimURLForFetch(ctx context.Context, rawURL string) bool {
	now := time.Now()
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return false
	}
	if s.peekRecentlyDispatchedURL(rawURL, now) {
		return true
	}
	claimed, err := s.repo.ClaimURLDispatchPersisted(ctx, rawURL, selectedURLCooldown)
	if err != nil {
		s.logger.Warn().Err(err).Str("url", observability.RedactURL(rawURL)).Msg("persisted URL-dispatch claim failed — falling back to in-memory cooldown only")
		return s.claimURLInMemory(rawURL, now)
	}
	if !claimed {
		return true
	}
	s.markURLDispatchedInMemory(rawURL, now)
	return false
}

// searchRequestFingerprint builds a stable dedup key for a single library
// item + Hydra search request, used to key the in-memory searchAttempts
// cooldown cache in shouldSkipSearchRequest/rememberSearchRequest.
func searchRequestFingerprint(libraryItemID int64, request hydra.SearchRequest) string {
	query := normalizeSearchText(request.Query)
	return fmt.Sprintf("%d|%s|%s|%d|%s|%d|%d", libraryItemID,
		strings.ToLower(strings.TrimSpace(request.MediaType)),
		query,
		request.TMDBID,
		strings.ToLower(strings.TrimSpace(request.IMDbID)),
		request.TVDBID,
		request.SeasonNumber*1000+request.EpisodeNumber,
	)
}

// shouldSkipSearchRequest reports whether an identical search (same library
// item, media type, query, and season/episode) was already attempted within
// searchRequestCooldown and produced a conclusive outcome ("selected",
// "usable", "rejected_only", or "empty"). This throttles the automated
// backlog scheduler from re-issuing the same Hydra query every cycle; it is
// bypassed entirely for contexts marked via WithForceSearch (manual/
// interactive search endpoints).
func (s *Service) shouldSkipSearchRequest(ctx context.Context, libraryItemID int64, request hydra.SearchRequest, now time.Time) bool {
	if s == nil {
		return false
	}
	if isForceSearch(ctx) {
		return false
	}
	key := searchRequestFingerprint(libraryItemID, request)
	s.searchAttemptMu.Lock()
	defer s.searchAttemptMu.Unlock()
	cooldown := s.searchCooldown
	if cooldown <= 0 {
		clear(s.searchAttempts)
		return false
	}
	for attemptKey, record := range s.searchAttempts {
		if now.Sub(record.at) >= cooldown {
			delete(s.searchAttempts, attemptKey)
		}
	}
	record, ok := s.searchAttempts[key]
	if !ok {
		return false
	}
	switch record.outcome {
	case "selected", "usable", "rejected_only", "empty":
		return now.Sub(record.at) < cooldown
	default:
		return false
	}
}

// rememberSearchRequest records the outcome of a completed search under its
// fingerprint so a later shouldSkipSearchRequest call within the configured
// workflow cooldown can short-circuit an identical request.
func (s *Service) rememberSearchRequest(libraryItemID int64, request hydra.SearchRequest, outcome string, now time.Time) {
	if s == nil {
		return
	}
	key := searchRequestFingerprint(libraryItemID, request)
	s.searchAttemptMu.Lock()
	s.searchAttempts[key] = searchAttemptRecord{
		at:        now,
		outcome:   outcome,
		queryText: searchRequestLabel(request),
	}
	s.searchAttemptMu.Unlock()
}

// searchCandidateOutcome classifies a search pass's result for the
// searchAttempts cooldown cache: "selected" when a release was chosen,
// "empty" when Hydra returned nothing, "usable" when at least one candidate
// survived ranking, or "rejected_only" when every candidate was filtered out.
func searchCandidateOutcome(candidates []database.SearchCandidateRecord, selectedReleaseID *int64) string {
	if selectedReleaseID != nil {
		return "selected"
	}
	if len(candidates) == 0 {
		return "empty"
	}
	if hasNonRejectedCandidate(candidates) {
		return "usable"
	}
	return "rejected_only"
}

type forceSearchKey struct{}

// withForceSearch marks a context so shouldSkipSearchRequest never applies the
// in-memory dedup cooldown. Used by user-initiated "Search Again"/"Search Now"
// endpoints: that cache exists to stop the automated backlog scheduler from
// hammering Hydra with identical requests, but a user clicking a search
// button expects it to actually search, not silently no-op because the same
// item happened to be touched by the backlog (or a previous click) minutes
// earlier -- Sonarr/Radarr never gate manual/interactive searches this way.
func withForceSearch(ctx context.Context) context.Context {
	return context.WithValue(ctx, forceSearchKey{}, true)
}

// WithForceSearch marks a context so a subsequent SearchLibrary call bypasses
// the in-memory search-request dedup cooldown. Callers: user-initiated manual
// search endpoints only (see withForceSearch for why).
func WithForceSearch(ctx context.Context) context.Context {
	// Also mark it a priority Hydra call so the user's search is not queued
	// behind the background workers' throttle slots.
	return hydra.WithPriority(withForceSearch(ctx))
}

func isForceSearch(ctx context.Context) bool {
	value, _ := ctx.Value(forceSearchKey{}).(bool)
	return value
}

// ProcessLibraryItem handles a queue-dispatched library item.
// If the item already has a selected release, submit to the download queue
// asynchronously and return — blocking the BullMQ worker on the download
// would starve the other search workers.
// For items needing a search, the search runs synchronously (BullMQ workers
// are search workers) but the resulting download is kicked off asynchronously.
func (s *Service) ProcessLibraryItem(ctx context.Context, libraryItemID int64) error {
	if s == nil {
		return nil
	}
	current, err := s.repo.GetLatestSelectedReleaseSummaryByLibraryItem(ctx, libraryItemID)
	if err != nil {
		return err
	}
	if current != nil && current.SelectedReleaseID != 0 {
		_, err := s.fetchAndImportSelectedRelease(WithAsyncDownload(ctx), current.SelectedReleaseID)
		return err
	}
	_, err = s.SearchLibrary(WithAsyncDownload(ctx), libraryItemID)
	// Record search time regardless of outcome so the backlog scheduler skips
	// this item until the per-item cooldown expires (matches Sonarr's LastSearchTime).
	_ = s.repo.TouchQueueItemSearched(ctx, libraryItemID)
	return err
}

// WorkQueueStatus reports whether the BullMQ work queue is paused and its
// current waiting-job depth. Returns the zero value with no error if the
// work queue is not configured.
func (s *Service) WorkQueueStatus(ctx context.Context) (WorkQueueStatus, error) {
	if s == nil || s.WorkQueue == nil {
		return WorkQueueStatus{}, nil
	}
	paused, err := s.WorkQueue.IsPaused(ctx)
	if err != nil {
		return WorkQueueStatus{}, err
	}
	return WorkQueueStatus{
		Paused: paused,
		Depth:  s.WorkQueue.Depth(ctx),
	}, nil
}

// PauseWorkQueue pauses the BullMQ work queue so it stops handing out new
// search jobs, then returns the resulting status.
func (s *Service) PauseWorkQueue(ctx context.Context) (WorkQueueStatus, error) {
	if s == nil || s.WorkQueue == nil {
		return WorkQueueStatus{}, errors.New("work queue unavailable")
	}
	if err := s.WorkQueue.Pause(ctx); err != nil {
		return WorkQueueStatus{}, err
	}
	return s.WorkQueueStatus(ctx)
}

// ResumeWorkQueue reverses a prior PauseWorkQueue and returns the resulting
// status.
func (s *Service) ResumeWorkQueue(ctx context.Context) (WorkQueueStatus, error) {
	if s == nil || s.WorkQueue == nil {
		return WorkQueueStatus{}, errors.New("work queue unavailable")
	}
	if err := s.WorkQueue.Resume(ctx); err != nil {
		return WorkQueueStatus{}, err
	}
	return s.WorkQueueStatus(ctx)
}

// SearchRecentPending matches pending library items against NZBHydra2's
// recent/RSS feed for the given media type, instead of issuing a per-item
// Hydra search. Items are skipped when a search conflict is detected, when
// their media type doesn't match, or when the recent feed yields no
// candidate matching the item's title (a rejected_only result silently
// overwrites nothing, preserving any existing valid candidates). Guarded per
// item by searchInflight (O-05) so this recent-feed pass cannot race a
// concurrent manual search or retry pass into selecting/fetching different
// candidates for the same item.
func (s *Service) SearchRecentPending(ctx context.Context, mediaType string) (BulkSearchResult, error) {
	if s == nil || s.hydra == nil {
		return BulkSearchResult{}, fmt.Errorf("nzbhydra2 client unavailable")
	}
	recent, err := s.hydra.SearchRecent(ctx, mediaType)
	if err != nil {
		return BulkSearchResult{}, err
	}
	targets, err := s.repo.ListPendingLibrarySearchTargets(ctx, s.indexerLimits.ReleaseGraceHours)
	if err != nil {
		return BulkSearchResult{}, err
	}
	// perRecentItemBudget bounds a single target's worth of work below: DB
	// reads/writes plus, once a candidate is selected, a full
	// fetchAndImportSelectedRelease chain (fetch, import, and possibly
	// preflight/publish) -- the same 10-minute ceiling already used
	// elsewhere in this file for that same chain. Each target gets its own
	// context, detached from ctx (see the loop comment below for why),
	// rather than sharing one deadline across the whole batch.
	const perRecentItemBudget = 10 * time.Minute

	result := BulkSearchResult{}
	for _, target := range targets {
		// Once the caller's ctx (e.g. a scheduled task's own batch-level
		// budget) is exhausted, stop STARTING new work -- remaining targets
		// are simply picked up on the next scheduled pass, same as
		// RetryFailedQueue's identical guard.
		if ctx.Err() != nil {
			break
		}
		func() {
			// Real production pattern already confirmed in RetryFailedQueue
			// (2026-08-12): sharing ctx across every target in a loop means
			// one slow/cancelled item (a season pack fetch+import can run
			// long) takes every sibling down with it the instant the shared
			// deadline lapses, each surfacing the same soft "context
			// canceled" failure that's never blocklisted -- so the same
			// candidate gets reselected and re-cancelled every cycle,
			// forever. Giving each target its own context, detached from
			// ctx, means a slow/cancelled item can only ever fail on its
			// own terms.
			itemCtx, cancel := context.WithTimeout(context.Background(), perRecentItemBudget)
			defer cancel()

			input, err := s.repo.GetLibrarySearchInput(itemCtx, target.LibraryItemID)
			if err != nil {
				return
			}
			if reason, err := s.repo.DetectMovieSearchConflict(itemCtx, target.LibraryItemID); err == nil && strings.TrimSpace(reason) != "" {
				_ = s.repo.MarkLibrarySearchFailed(itemCtx, target.LibraryItemID, reason)
				result.Failed++
				result.FailedItems = append(result.FailedItems, target.LibraryItemID)
				return
			} else if err != nil {
				result.Failed++
				result.FailedItems = append(result.FailedItems, target.LibraryItemID)
				return
			}
			if !matchesRecentMediaType(input, mediaType) {
				return
			}
			result.Processed++
			result.ProcessedItems = append(result.ProcessedItems, target.LibraryItemID)
			history, err := s.repo.LookupCandidateHistory(itemCtx, target.LibraryItemID)
			if err != nil {
				result.Failed++
				result.FailedItems = append(result.FailedItems, target.LibraryItemID)
				return
			}
			profilePrefs := s.profilePreferencesForItem(itemCtx, target.LibraryItemID, input.MediaType)
			candidates := buildSearchCandidates(recent, searchRequirements(input), history, profilePrefs, s.indexerLimits, s.loadIndexerPolicyMap(itemCtx))
			// Only store candidates when at least one matches this show's title.
			// If the recent feed has no match (all wrong_title), skip rather than
			// replacing existing valid candidates with a batch of rejections.
			if !hasNonRejectedCandidate(candidates) {
				return
			}
			// O-05: skip if another goroutine (a manual search, backlog_search,
			// or queue_housekeeping retry) is already searching/selecting for
			// this item -- the same per-item guard SearchLibrary uses. Without
			// it, this RSS-recent-feed cycle could race one of those, each
			// independently selecting and fetching a different candidate's URL
			// for the same library item.
			if _, loaded := s.searchInflight.LoadOrStore(target.LibraryItemID, struct{}{}); loaded {
				return
			}
			selectedReleaseID, err := s.repo.ReplaceSearchCandidates(itemCtx, target.LibraryItemID, candidates, false)
			if err != nil {
				s.searchInflight.Delete(target.LibraryItemID)
				result.Failed++
				result.FailedItems = append(result.FailedItems, target.LibraryItemID)
				return
			}
			result.Searched++
			if selectedReleaseID == nil {
				s.searchInflight.Delete(target.LibraryItemID)
				return
			}
			finalSelected, err := s.fetchAndImportSelectedRelease(itemCtx, *selectedReleaseID)
			s.searchInflight.Delete(target.LibraryItemID)
			if err != nil {
				result.Failed++
				result.FailedItems = append(result.FailedItems, target.LibraryItemID)
				return
			}
			if finalSelected != nil {
				result.Selected++
			}
		}()
	}
	return result, nil
}

// ClearFailedQueue resets all failed queue items back to 'requested' state,
// removing them from the history view and re-queuing them for the next search pass.
func (s *Service) ClearFailedQueue(ctx context.Context) (int, error) {
	return s.repo.ClearFailedQueueItems(ctx)
}

// retryQueueDecision names which recovery path RetryFailedQueue takes for a
// single failed queue item. It is decided purely from policy settings and
// the target's own fields (no I/O, no Hydra-call-budget bookkeeping), split
// out of RetryFailedQueue's loop so the tangled user-policy-vs-hardcoded-
// matrix branching is unit testable without a repo/Hydra stub. Execution —
// the actual Hydra/repo calls, per-run Hydra call budget, and result
// counters — stays in RetryFailedQueue itself: the two "blocklist and
// search" paths below (retryPolicyRemoveBlocklistAndSearch vs
// retryMatrixBlocklistAndSearch) have real, pre-existing differences in
// their execution (one clears the selected release before searching, the
// other doesn't; their success conditions differ too), so they are kept as
// distinct decisions rather than merged into one.
type retryQueueDecision int

const (
	retryPolicyRemoveBlocklistAndSearch retryQueueDecision = iota
	retryPolicyRemoveAndBlocklist
	retryPolicySearchAgain
	retryPolicyRemove
	retryPolicyDoNothing
	retryMatrixBlocklistAndSearch
	retryMatrixDoNothing
	retryMatrixRestartRequeue
	retryMatrixRetryQueueItem
)

// decideRetryQueueAction picks the recovery path for one failed queue item.
// A user-configured policy for the target's failure reason wins, except when
// the item's selected release hasn't actually failed yet (CandidateFailureCount
// == 0) -- that combination means the item is only in a failed state for some
// other reason (e.g. a restart interruption) and should be requeued rather
// than have the user's failure-reason policy (which assumes a bad candidate)
// applied to a candidate that never failed. Reasons with no configured policy
// fall back to the hardcoded recovery matrix (policy.DecideFromReason), which
// additionally escalates a retry-later verdict to blocklist+search once the
// same candidate has failed 3 times, to avoid an unbounded throttle-retry
// loop.
func decideRetryQueueAction(settings policy.Settings, target database.FailedQueueRetryTarget) retryQueueDecision {
	userAction := policy.ActionForReason(settings, target.FailureReason)
	if userAction != policy.QueueActionDoNothing &&
		!(target.HasSelectedRelease && target.CandidateFailureCount == 0) {
		switch userAction {
		case policy.QueueActionRemoveBlocklistAndSearch:
			return retryPolicyRemoveBlocklistAndSearch
		case policy.QueueActionRemoveAndBlocklist:
			return retryPolicyRemoveAndBlocklist
		case policy.QueueActionSearchAgain:
			return retryPolicySearchAgain
		case policy.QueueActionRemove:
			return retryPolicyRemove
		}
		return retryPolicyDoNothing
	}

	// Fall back to the hardcoded recovery matrix for failure reasons that
	// have no user-configured policy entry.
	action := policy.DecideFromReason(target.FailureReason)
	// Escalate ActionRetryLater to blocklist+search after 3 failures on the
	// same candidate, preventing an infinite throttle-retry loop.
	if action == policy.ActionRetryLater && target.CandidateFailureCount >= 3 {
		action = policy.ActionBlocklistAndSearch
	}
	switch action {
	case policy.ActionBlocklistAndSearch:
		return retryMatrixBlocklistAndSearch
	case policy.ActionDoNothing:
		return retryMatrixDoNothing
	}

	isRestartInterruption := strings.Contains(strings.ToLower(target.FailureReason), "interrupted_by_restart") ||
		strings.Contains(strings.ToLower(target.FailureReason), "stale_worker")
	if isRestartInterruption && target.HasSelectedRelease && target.CandidateFailureCount == 0 {
		return retryMatrixRestartRequeue
	}
	return retryMatrixRetryQueueItem
}

// RetryFailedQueue drives the scheduled bulk-retry pass over failed queue
// items. For each target it decides a recovery action via
// decideRetryQueueAction (user policy first, falling back to the hardcoded
// recovery matrix) and executes it. Hydra-dependent actions are capped at
// maxHydraCalls per run (restart-interrupted items requeue without calling
// Hydra and are processed first/faster, so a large restart backlog can still
// clear quickly even while the Hydra-call budget throttles fresh searches).
func (s *Service) RetryFailedQueue(ctx context.Context) (BulkQueueRetryResult, error) {
	// Fetch up to 500 items: restart-interrupted items (stale_worker, interrupted_by_restart)
	// don't call Hydra and are much faster to process. Hydra calls are capped at 100
	// per run so we don't flood the indexer while still clearing restart backlogs quickly.
	targets, err := s.repo.ListFailedQueueRetryTargets(ctx, 500, s.indexerLimits.ReleaseGraceHours)
	if err != nil {
		return BulkQueueRetryResult{}, err
	}

	// Load user-configured policy (same source as AutoManageFailedQueue).
	settings := policy.DefaultSettings()
	if s.queuePolicy != nil {
		if loaded, loadErr := s.queuePolicy.Settings(ctx); loadErr == nil {
			settings = loaded
		}
	}
	ttl := settings.BlocklistTTLDays

	const maxHydraCalls = 100
	hydraCallCount := 0

	result := BulkQueueRetryResult{Processed: len(targets)}
	for _, target := range targets {
		// Once the batch-level ctx (runQueueHousekeeping's shared 10-minute
		// budget) is used up, stop STARTING new work -- remaining targets
		// are simply picked up on the next housekeeping pass 10 minutes
		// later, same as before this fix.
		if ctx.Err() != nil {
			break
		}
		result.ProcessedQueues = append(result.ProcessedQueues, target.QueueItemID)

		// Real production incident (2026-08-12): every DB/search call below
		// used to share ctx -- the SAME context across every target in this
		// loop, all the way down through SearchLibrary's synchronous
		// select-then-fetch. Once that shared deadline lapsed mid-fetch for
		// one slow item (a season pack with a huge candidate pool is slow
		// to rank and fetch), every OTHER target still left in this loop
		// failed instantly afterward with "context canceled" -- and since
		// that's a soft/transient failure reason, it's never blocklisted,
		// so the exact same candidate got reselected and re-cancelled every
		// single housekeeping cycle, forever. Confirmed live: dozens of The
		// Big Bang Theory episodes stuck in this exact loop, missing count
		// climbing (411 -> 508) instead of shrinking. Giving each target
		// its own context, detached from ctx, means a slow/cancelled item
		// can only ever fail on its own terms -- it can no longer take any
		// sibling down with it.
		func() {
			itemCtx, cancel := context.WithTimeout(context.Background(), perItemRetryBudget)
			defer cancel()

			switch decideRetryQueueAction(settings, target) {
			case retryPolicyRemoveBlocklistAndSearch:
				if hydraCallCount >= maxHydraCalls {
					return // skip Hydra-dependent items when cap is reached
				}
				if err := s.repo.BlocklistQueueSelectedRelease(itemCtx, target.QueueItemID, target.FailureReason, ttl); err != nil {
					s.logger.Warn().Err(err).Int64("queueItemId", target.QueueItemID).Msg("retry: blocklist failed")
				}
				if err := s.repo.ClearQueueSelectedRelease(itemCtx, target.QueueItemID); err != nil {
					result.Failed++
					result.FailedQueues = append(result.FailedQueues, target.QueueItemID)
					return
				}
				hydraCallCount++
				_, err := s.SearchLibrary(itemCtx, target.LibraryItemID)
				_ = s.repo.TouchQueueItemSearched(itemCtx, target.LibraryItemID)
				if err == nil {
					result.Retried++
				} else {
					result.Failed++
					result.FailedQueues = append(result.FailedQueues, target.QueueItemID)
				}
			case retryPolicyRemoveAndBlocklist:
				if err := s.repo.BlocklistQueueSelectedRelease(itemCtx, target.QueueItemID, target.FailureReason, ttl); err != nil {
					s.logger.Warn().Err(err).Int64("queueItemId", target.QueueItemID).Msg("retry: blocklist failed")
				}
				if err := s.repo.ClearQueueSelectedRelease(itemCtx, target.QueueItemID); err != nil {
					result.Failed++
					result.FailedQueues = append(result.FailedQueues, target.QueueItemID)
				}
			case retryPolicySearchAgain:
				if hydraCallCount >= maxHydraCalls {
					return
				}
				hydraCallCount++
				_, err := s.SearchLibrary(itemCtx, target.LibraryItemID)
				_ = s.repo.TouchQueueItemSearched(itemCtx, target.LibraryItemID)
				if err == nil {
					result.Retried++
				} else {
					result.Failed++
					result.FailedQueues = append(result.FailedQueues, target.QueueItemID)
				}
			case retryPolicyRemove:
				if err := s.repo.ClearQueueSelectedRelease(itemCtx, target.QueueItemID); err != nil {
					result.Failed++
					result.FailedQueues = append(result.FailedQueues, target.QueueItemID)
				}
			case retryPolicyDoNothing:
				// no-op: policy explicitly says leave this item alone.
			case retryMatrixBlocklistAndSearch:
				if hydraCallCount >= maxHydraCalls {
					return
				}
				hydraCallCount++
				if err := s.repo.BlocklistQueueSelectedRelease(itemCtx, target.QueueItemID, target.FailureReason, ttl); err != nil {
					s.logger.Warn().Err(err).Int64("queueItemId", target.QueueItemID).Msg("bulk retry: blocklist failed")
				}
				sr, err := s.SearchLibrary(itemCtx, target.LibraryItemID)
				_ = s.repo.TouchQueueItemSearched(itemCtx, target.LibraryItemID)
				if err == nil && sr.SelectedReleaseID != nil {
					result.Retried++
				} else {
					result.Failed++
					result.FailedQueues = append(result.FailedQueues, target.QueueItemID)
				}
			case retryMatrixDoNothing:
				// no-op: hardcoded matrix says leave this item alone.
			case retryMatrixRestartRequeue:
				if err := s.repo.RequeueSelectedRelease(itemCtx, target.QueueItemID); err != nil {
					s.logger.Warn().Err(err).Int64("queueItemId", target.QueueItemID).Msg("retry: RequeueSelectedRelease failed")
					result.Failed++
					result.FailedQueues = append(result.FailedQueues, target.QueueItemID)
					return
				}
				result.Retried++
			case retryMatrixRetryQueueItem:
				if _, err := s.RetryQueueItem(itemCtx, target.QueueItemID); err != nil {
					s.logger.Warn().Err(err).Int64("queueItemId", target.QueueItemID).Msg("retry: RetryQueueItem failed")
					result.Failed++
					result.FailedQueues = append(result.FailedQueues, target.QueueItemID)
					return
				}
				result.Retried++
			}
		}()
	}
	return result, nil
}

// isDeadlock returns true when err is a PostgreSQL deadlock (SQLSTATE 40P01).
func isDeadlock(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.SQLState() == "40P01"
}

// SearchLibrary searches for and selects a release for a single library
// item. Concurrent calls for the same libraryItemID are deduplicated
// (searchInflight, O-05): a call that arrives while another is already in
// progress for the same item returns immediately as a no-op rather than
// racing it. The search is automatically treated as an upgrade search
// (upgradeSearch=true) whenever the item already has a selected release, so
// an existing working/published release is protected until a replacement is
// actually confirmed rather than being torn down the moment a new search
// runs. Transient Postgres deadlocks (SQLSTATE 40P01) are retried up to 3
// times with a short backoff before giving up.
func (s *Service) SearchLibrary(ctx context.Context, libraryItemID int64) (SearchResult, error) {
	// O-05: skip if another goroutine is already searching this item.
	if _, loaded := s.searchInflight.LoadOrStore(libraryItemID, struct{}{}); loaded {
		return SearchResult{LibraryItemID: libraryItemID}, nil
	}
	defer s.searchInflight.Delete(libraryItemID)

	// Treat this as an upgrade-style search whenever the item already has a
	// working, published release to protect. SearchLibrary is reachable both
	// for a brand-new item's very first search (nothing to protect, existing
	// is nil) and for the manual "Find Replacements"/"Manual Replace" flow
	// against an already-available item (internal/api/router.go's
	// POST /api/library/{id}/replacements) -- confirmed live that this
	// second path reused the exact bug SearchUpgrades' fix (9da7d13)
	// eliminated: ReplaceSearchCandidates destroyed the working release's
	// selected_releases/virtual_files/symlink_publications the moment this
	// search ran, before any replacement was ever confirmed, even if the
	// user never went on to pick anything from the resulting candidate list.
	existing, err := s.repo.GetLatestSelectedReleaseSummaryByLibraryItem(ctx, libraryItemID)
	if err != nil {
		return SearchResult{}, err
	}
	upgradeSearch := existing != nil

	const maxDeadlockRetries = 3
	for attempt := 0; attempt < maxDeadlockRetries; attempt++ {
		result, err := s.searchLibraryOnceWithMode(ctx, libraryItemID, upgradeSearch)
		if isDeadlock(err) {
			time.Sleep(time.Duration(50+attempt*50) * time.Millisecond)
			continue
		}
		return result, err
	}
	return SearchResult{}, fmt.Errorf("searchLibrary: too many deadlock retries for item %d", libraryItemID)
}

// searchLibraryOnceWithMode performs a single (non-deadlock-retried) search
// attempt for a library item: it validates the item is searchable (no
// conflict, has a title, not deleted mid-flight), tries a season pack first
// for TV episodes when the season-pack cooldown allows it, then runs tier 1
// (ID-based, trusted) and tier 2 (title-based, verified) Hydra queries,
// stopping early once a tier yields a usable selection. If a fresh search
// finds nothing at all, it falls back to promoting any existing unselected
// candidate before giving up, so an item is never stuck merely because an
// identical Hydra result failed to reappear. upgradeSearch gates candidates
// against currentSelected via applyUpgradeMinimums so an existing working
// release is only replaced by a genuine improvement.
func (s *Service) searchLibraryOnceWithMode(ctx context.Context, libraryItemID int64, upgradeSearch bool) (SearchResult, error) {
	if s == nil || s.hydra == nil {
		return SearchResult{}, fmt.Errorf("nzbhydra2 client unavailable")
	}
	if reason, err := s.repo.DetectMovieSearchConflict(ctx, libraryItemID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SearchResult{LibraryItemID: libraryItemID}, nil // item deleted or missing, skip
		}
		return SearchResult{}, err
	} else if strings.TrimSpace(reason) != "" {
		if markErr := s.repo.MarkLibrarySearchFailed(ctx, libraryItemID, reason); markErr != nil {
			return SearchResult{}, markErr
		}
		return SearchResult{LibraryItemID: libraryItemID}, nil
	}
	input, err := s.repo.GetLibrarySearchInput(ctx, libraryItemID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SearchResult{LibraryItemID: libraryItemID}, nil // item deleted between queue push and processing
		}
		return SearchResult{}, err
	}
	if upgradeSearch && !input.Available {
		upgradeSearch = false
	}
	// Refuse to search with no title to verify candidates against. Ranking's
	// title check (containsNormalized/titlesWordMatch) trivially accepts any
	// candidate when the required title tokenizes to zero words -- that's
	// intentional for ManualSearch's free-text path (ranking.Requirements{}),
	// but here it would mean an item whose show/episode metadata hasn't
	// finished populating yet (e.g. a just-added show) could have ANY Hydra
	// result, including a completely unrelated show's season pack, accepted
	// and selected. Confirmed in production: two shows each had another
	// unrelated show's season pack selected and fanned out across every
	// sibling episode via season-pack fulfillment.
	if strings.TrimSpace(input.Title) == "" && strings.TrimSpace(input.ShowTitle) == "" {
		reason := "no title available to verify search results against"
		if markErr := s.repo.MarkLibrarySearchFailed(ctx, libraryItemID, reason); markErr != nil {
			return SearchResult{}, markErr
		}
		s.logger.Warn().Int64("libraryItemId", libraryItemID).Msg("workqueue: skipping search — item has no title yet")
		return SearchResult{LibraryItemID: libraryItemID}, nil
	}
	// Unreleased content: leave the item pending for the scheduled backlog
	// search, which applies the same rule in SQL. Every other entry point
	// (new requests, Seerr sync, queue pushes) reaches the indexers through
	// here, and a search before release only finds same-named older content.
	// A user-initiated search still runs.
	if !isForceSearch(ctx) && notYetReleased(input, s.indexerLimits.ReleaseGraceHours, time.Now()) {
		s.logger.Debug().Int64("libraryItemId", libraryItemID).Time("releaseDate", input.ReleaseDate).Msg("workqueue: skipping search — not released yet")
		return SearchResult{LibraryItemID: libraryItemID}, nil
	}
	history, err := s.repo.LookupCandidateHistory(ctx, libraryItemID)
	if err != nil {
		return SearchResult{}, err
	}
	s.logger.Debug().Int64("libraryItemId", libraryItemID).Str("title", input.Title).Str("mediaType", input.MediaType).Msg("workqueue: searching item")
	profilePrefs := s.profilePreferencesForItem(ctx, libraryItemID, input.MediaType)
	var currentSelected *database.ReleaseSummary
	if upgradeSearch {
		currentSelected, err = s.repo.GetLatestSelectedReleaseSummaryByLibraryItem(ctx, libraryItemID)
		if err != nil {
			return SearchResult{}, err
		}
	}

	plan := buildSearchRequests(input)
	query := ""
	var (
		results            []hydra.SearchResult
		candidates         []database.SearchCandidateRecord
		combinedCandidates []database.SearchCandidateRecord
		selectedReleaseID  *int64
		lastSearchErr      error
	)

	// For TV episodes, try the full season pack first if the rate limit allows.
	// A season pack covers all episodes in the season and avoids many separate downloads.
	if isEpisodeSearch(input) && input.TVShowID > 0 && input.SeasonNumber > 0 {
		if ok, _ := s.repo.ShouldAttemptSeasonPack(ctx, input.TVShowID, input.SeasonNumber); ok {
			packResult, packSelected, packCandidates, packErr := s.trySeasonPack(ctx, input, history, libraryItemID, upgradeSearch, currentSelected)
			outcome := database.SeasonPackOutcomeFailed
			if packSelected != nil {
				outcome = database.SeasonPackOutcomeSelected
			}
			_ = s.repo.RecordSeasonPackAttempt(ctx, input.TVShowID, input.SeasonNumber, outcome)
			if packSelected != nil || packErr != nil {
				return packResult, packErr
			}
			// Pack found nothing usable — pre-seed combinedCandidates with any pack
			// results so they remain visible in the picker alongside episode candidates.
			combinedCandidates = packCandidates
		}
	}

	// searchTier runs all requests in a tier and returns true if the caller
	// should stop (selected a release or found good candidates).
	// trustSource=true for tier1 (ID-based): skips title check since indexer
	// guarantees correctness and NZB subjects may be obfuscated.
	searchTier := func(tierRequests []hydra.SearchRequest, trustSource bool) bool {
		req := searchRequirements(input)
		req.TrustSource = trustSource
		for _, candidateRequest := range tierRequests {
			if s.shouldSkipSearchRequest(ctx, libraryItemID, candidateRequest, time.Now()) {
				s.logger.Debug().
					Int64("libraryItemId", libraryItemID).
					Str("query", searchRequestLabel(candidateRequest)).
					Msg("workqueue: skipping recent identical Hydra request")
				continue
			}
			query = searchRequestLabel(candidateRequest)
			results, err = s.searchHydraWithRetry(ctx, candidateRequest)
			if err != nil {
				lastSearchErr = err
				err = nil // search errors don't exit early; only DB errors should
				continue
			}
			lastSearchErr = nil
			candidates = buildSearchCandidates(results, req, history, profilePrefs, s.indexerLimits, s.loadIndexerPolicyMap(ctx))
			if upgradeSearch {
				candidates = applyUpgradeMinimums(candidates, currentSelected, profilePrefs.MinimumUpgradeCustomFormatScore)
			}
			combinedCandidates = mergeSearchCandidates(combinedCandidates, candidates)
			selectedReleaseID, err = s.repo.ReplaceSearchCandidates(ctx, libraryItemID, combinedCandidates, upgradeSearch)
			if err != nil {
				return true // propagate error via outer err variable
			}
			s.rememberSearchRequest(libraryItemID, candidateRequest, searchCandidateOutcome(candidates, selectedReleaseID), time.Now())
			if selectedReleaseID != nil && !shouldContinueSearch(combinedCandidates, input) {
				return true
			}
		}
		return false
	}

	// Tier 1: ID-based queries (tmdbid / imdbid / tvdbid).
	// If these return a usable candidate we skip title queries entirely —
	// same logic as Radarr/Sonarr's IndexerPageableRequestChain.AddTier().
	tier1Done := searchTier(plan.Tier1, true) // ID-based: trust indexer
	if err != nil {
		return SearchResult{}, err
	}

	// Tier 2: title-based fallback — run unless tier 1 definitively stopped early
	// (i.e. found a good, non-failed candidate). Also runs when tier 1 found only
	// rejected candidates, or found a failure-history candidate that warrants
	// checking for a fresher alternative.
	if !tier1Done {
		searchTier(plan.Tier2, false) // title-based: verify title
		if err != nil {
			return SearchResult{}, err
		}
	}
	// A fresh search that finds nothing (every request skipped by dedup, indexer
	// hiccup, etc.) never calls ReplaceSearchCandidates, so it can leave a
	// perfectly good, unselected candidate from an earlier search — e.g. one
	// orphaned by a later reset/health-check rollback — sitting untouched
	// forever. Before giving up, try to promote that existing candidate rather
	// than requiring an identical fresh Hydra result to reappear.
	if selectedReleaseID == nil && len(combinedCandidates) == 0 {
		if promoted, promoteErr := s.repo.PromoteExistingCandidate(ctx, libraryItemID); promoteErr == nil && promoted != nil {
			s.logger.Info().Int64("libraryItemId", libraryItemID).Str("title", input.Title).Msg("workqueue: promoted existing unselected candidate")
			selectedReleaseID = promoted
		} else if promoteErr != nil {
			s.logger.Warn().Err(promoteErr).Int64("libraryItemId", libraryItemID).Msg("workqueue: promote existing candidate failed")
		}
	}
	if selectedReleaseID == nil && len(combinedCandidates) == 0 && lastSearchErr != nil {
		reason := classifySearchFailureReason(lastSearchErr)
		// One line per failure reason per window: during an indexer outage
		// this fired for every item on every pass (hundreds of thousands of
		// identical lines), rotating every useful line out of the log.
		if ok, suppressed := searchFailureLogThrottle.Allow(reason); ok {
			s.logger.Warn().
				Int64("libraryItemId", libraryItemID).
				Str("title", input.Title).
				Str("reason", reason).
				Int("suppressedSinceLast", suppressed).
				Err(lastSearchErr).
				Msg("workqueue: search failed — indexer unreachable, nothing to blocklist")
		}
		if markErr := s.repo.MarkLibrarySearchFailed(ctx, libraryItemID, reason); markErr != nil {
			return SearchResult{}, markErr
		}
		return SearchResult{}, lastSearchErr
	}
	if selectedReleaseID == nil && len(combinedCandidates) == 0 {
		s.logger.Info().Int64("libraryItemId", libraryItemID).Str("title", input.Title).Msg("workqueue: no matching releases found")
	} else if selectedReleaseID == nil {
		rejected := 0
		for _, c := range combinedCandidates {
			if c.Rejected {
				rejected++
			}
		}
		s.logger.Info().Int64("libraryItemId", libraryItemID).Str("title", input.Title).Int("candidates", len(combinedCandidates)).Int("rejected", rejected).Msg("workqueue: candidates found but none selected")
	}
	if selectedReleaseID != nil {
		finalSelected, err := s.fetchAndImportSelectedRelease(ctx, *selectedReleaseID)
		if err != nil {
			return SearchResult{}, err
		}
		selectedReleaseID = finalSelected
	}
	return SearchResult{
		LibraryItemID:     libraryItemID,
		Query:             query,
		CandidateCount:    len(combinedCandidates),
		SelectedReleaseID: selectedReleaseID,
	}, nil
}

func isEpisodeSearch(input database.LibrarySearchInput) bool {
	t := strings.ToLower(input.MediaType)
	return t == "episode" || t == "tv"
}

func matchesRecentMediaType(input database.LibrarySearchInput, mediaType string) bool {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "movie":
		return strings.EqualFold(input.MediaType, "movie")
	case "episode", "tv":
		return isEpisodeSearch(input)
	default:
		return true
	}
}

// trySeasonPack searches for the full season pack and selects it if found.
// Returns (result, selectedID, packCandidates, err). packCandidates contains
// any season-pack candidates found, filtered to exclude individual episodes —
// the caller should pre-seed its combinedCandidates with these so pack options
// remain visible in the picker even when the individual episode search runs.
// When selectedID is nil and err is nil, no usable pack was selected.
func (s *Service) trySeasonPack(ctx context.Context, input database.LibrarySearchInput, history map[string]database.CandidateHistory, libraryItemID int64, upgradeSearch bool, currentSelected *database.ReleaseSummary) (SearchResult, *int64, []database.SearchCandidateRecord, error) {
	packInput := input
	packInput.EpisodeNumber = 0 // season pack: no episode

	packRequests := buildSeasonPackRequests(packInput)
	var (
		combinedCandidates []database.SearchCandidateRecord
		selectedReleaseID  *int64
	)
	profilePrefs := s.profilePreferencesForItem(ctx, libraryItemID, "episode")
	for _, req := range packRequests {
		if s.shouldSkipSearchRequest(ctx, libraryItemID, req, time.Now()) {
			continue
		}
		results, err := s.searchHydraWithRetry(ctx, req)
		if err != nil || len(results) == 0 {
			if err == nil {
				s.rememberSearchRequest(libraryItemID, req, "empty", time.Now())
			}
			continue
		}
		candidates := buildSearchCandidates(results, searchRequirements(packInput), history, profilePrefs, s.indexerLimits, s.loadIndexerPolicyMap(ctx))
		// Filter to season-pack-only: drop individual episode results that
		// Hydra returns when querying by TVDB ID + season without an episode
		// number. Keeps season packs and obfuscated NZBs (no episode token).
		candidates = filterToPacksOnly(candidates, input.SeasonNumber)
		if upgradeSearch {
			// A season pack must clear the same "genuinely better than the
			// current release" bar as any other upgrade candidate -- without
			// this, a lateral or worse-scoring pack could still replace a
			// working release during an upgrade search, and an ungated pack
			// candidate pre-seeded into the caller's combinedCandidates could
			// even outrank a properly-gated tier1/2 candidate in the merged
			// selection.
			candidates = applyUpgradeMinimums(candidates, currentSelected, profilePrefs.MinimumUpgradeCustomFormatScore)
		}
		combinedCandidates = mergeSearchCandidates(combinedCandidates, candidates)
		selectedReleaseID, err = s.repo.ReplaceSearchCandidates(ctx, libraryItemID, combinedCandidates, upgradeSearch)
		if err != nil {
			return SearchResult{}, nil, nil, err
		}
		s.rememberSearchRequest(libraryItemID, req, searchCandidateOutcome(candidates, selectedReleaseID), time.Now())
		if selectedReleaseID != nil {
			break
		}
	}
	if selectedReleaseID == nil {
		// No pack selected — return candidates so the caller can pre-seed the
		// individual episode search and keep pack options visible in the picker.
		return SearchResult{}, nil, combinedCandidates, nil
	}
	final, err := s.fetchAndImportSelectedRelease(ctx, *selectedReleaseID)
	if err != nil {
		return SearchResult{}, nil, nil, err
	}
	return SearchResult{
		LibraryItemID:     libraryItemID,
		CandidateCount:    len(combinedCandidates),
		SelectedReleaseID: final,
	}, final, combinedCandidates, nil
}

// buildSeasonPackRequests produces Hydra queries for a full season (no episode number).
// Mirrors buildSearchRequests: Tier 1 is ID-based (no title), Tier 2 is title-only (no IDs).
func buildSeasonPackRequests(input database.LibrarySearchInput) []hydra.SearchRequest {
	show := input.ShowTitle
	if show == "" {
		show = input.Title
	}
	var requests []hydra.SearchRequest

	seen := func(req hydra.SearchRequest) bool {
		for _, ex := range requests {
			if sameSearchRequest(ex, req) {
				return true
			}
		}
		return false
	}

	// Tier 1: ID-based request (no query string) — consistent with buildSearchRequests.
	if input.ShowTMDBID > 0 || input.ShowTVDBID > 0 || input.ShowIMDbID != "" {
		req := hydra.SearchRequest{
			MediaType:    input.MediaType,
			TMDBID:       input.ShowTMDBID,
			IMDbID:       input.ShowIMDbID,
			TVDBID:       input.ShowTVDBID,
			SeasonNumber: input.SeasonNumber,
		}
		requests = append(requests, req)
	}

	// Tier 2: title-based fallbacks (no IDs) — EpisodeNumber 0 = season pack.
	addTitle := func(q string) {
		q = strings.TrimSpace(q)
		if q == "" {
			return
		}
		req := hydra.SearchRequest{
			MediaType:    input.MediaType,
			Query:        q,
			SeasonNumber: input.SeasonNumber,
		}
		if !seen(req) {
			requests = append(requests, req)
		}
	}
	if input.SeasonNumber > 0 {
		addTitle(fmt.Sprintf("%s S%02d", show, input.SeasonNumber))
		if input.ShowYear > 0 {
			addTitle(fmt.Sprintf("%s %d S%02d", show, input.ShowYear, input.SeasonNumber))
		}
	}
	addTitle(show)
	return requests
}

// searchHydraWithRetry issues a single Hydra search, retrying exactly once
// when the first attempt fails with a transient error (see
// isRetryableSearchFailure). Non-retryable failures and the retry's own
// result (success or error) are returned as-is.
func (s *Service) searchHydraWithRetry(ctx context.Context, request hydra.SearchRequest) ([]hydra.SearchResult, error) {
	results, err := s.hydra.Search(ctx, request)
	if err == nil {
		return results, nil
	}
	if !isRetryableSearchFailure(err) {
		return nil, err
	}
	return s.hydra.Search(ctx, request)
}

// syncRequestsWithRetry runs SyncRequests with up to two retries (0s, 1s, 2s
// backoff) for transient Seerr failures (see isRetryableSeerrSyncFailure).
// A non-retryable error or ctx cancellation returns immediately.
func (s *Service) syncRequestsWithRetry(ctx context.Context) (SyncResult, error) {
	backoff := []time.Duration{0, 1 * time.Second, 2 * time.Second}
	var lastResult SyncResult
	var lastErr error
	for _, delay := range backoff {
		if delay > 0 {
			select {
			case <-ctx.Done():
				return SyncResult{}, ctx.Err()
			case <-time.After(delay):
			}
		}
		lastResult, lastErr = s.SyncRequests(ctx)
		if lastErr == nil {
			return lastResult, nil
		}
		if !isRetryableSeerrSyncFailure(lastErr) {
			return SyncResult{}, lastErr
		}
	}
	if lastErr != nil {
		return SyncResult{}, lastErr
	}
	return lastResult, nil
}

// transientServerErrorSubstrings match 5xx-class server errors and
// connection-level failures that generally clear up on retry. Shared by
// classifySearchFailureReason's "search_unavailable" case (Hydra search
// failures) and isRetryableSeerrSyncFailure (Seerr sync failures) so the two
// retry classifiers can't silently drift apart on what counts as transient.
var transientServerErrorSubstrings = []string{
	"status 500", "status 502", "status 503", "status 504",
	"status 520", "status 521", "status 522", "status 523",
	"cloudflare unavailable", "connection refused", "no such host", "server misbehaving",
}

// transientGatewayTimeoutSubstrings match gateway/edge timeout-flavored
// errors, distinct from the plain "timeout"/"deadline exceeded" check every
// caller already does directly. Shared the same way as
// transientServerErrorSubstrings above.
var transientGatewayTimeoutSubstrings = []string{
	"status 524", "cloudflare timeout", "gateway timeout",
}

// containsAnySubstring reports whether message contains any of substrings.
// message is expected to already be lowercased/trimmed by the caller.
func containsAnySubstring(message string, substrings []string) bool {
	for _, substr := range substrings {
		if strings.Contains(message, substr) {
			return true
		}
	}
	return false
}

// classifySearchFailureReason maps a Hydra search error to one of a small
// set of stable reason codes (search_timeout, search_auth_error,
// search_rate_limited, search_unavailable, search_cancelled, search_error)
// used both for logging/metrics and to drive isRetryableSearchFailure.
func classifySearchFailureReason(err error) string {
	if err == nil {
		return "search_error"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "search_timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "search_cancelled"
	}
	message := strings.ToLower(strings.TrimSpace(err.Error()))
	switch {
	case strings.Contains(message, "deadline exceeded"),
		strings.Contains(message, "timeout"):
		return "search_timeout"
	case strings.Contains(message, "status 401"),
		strings.Contains(message, "status 403"),
		strings.Contains(message, "unauthorized"),
		strings.Contains(message, "forbidden"):
		return "search_auth_error"
	case strings.Contains(message, "status 429"),
		strings.Contains(message, "rate limit"):
		return "search_rate_limited"
	case containsAnySubstring(message, transientServerErrorSubstrings):
		return "search_unavailable"
	case containsAnySubstring(message, transientGatewayTimeoutSubstrings):
		return "search_timeout"
	default:
		return "search_error"
	}
}

// isRetryableSearchFailure reports whether err is transient enough to justify
// a single automatic retry (see searchHydraWithRetry) -- currently timeouts
// and 5xx/gateway-style unavailability, but not auth or rate-limit errors.
func isRetryableSearchFailure(err error) bool {
	switch classifySearchFailureReason(err) {
	case "search_timeout", "search_unavailable":
		return true
	default:
		return false
	}
}

// isRetryableSeerrSyncFailure decides whether a whole Seerr requests-sync
// operation should be treated as a transient failure. It first delegates to
// seerr.IsRetryableError -- the seerr package's own internal per-request
// retry classifier -- so the two don't independently maintain their own
// copies of the same "is this a timeout/5xx/gateway hiccup" substring list
// (they used to, and had already drifted: this package's list included
// "server misbehaving" and Cloudflare-specific substrings the seerr package
// didn't have, while lacking nothing seerr's had). Anything seerr's
// narrower per-request classifier doesn't catch falls through to this
// package's own broader lists, shared with classifySearchFailureReason so
// Hydra search failures and Seerr sync failures agree on what "transient"
// means.
func isRetryableSeerrSyncFailure(err error) bool {
	if err == nil {
		return false
	}
	if seerr.IsRetryableError(err) {
		return true
	}
	message := strings.ToLower(strings.TrimSpace(err.Error()))
	switch {
	case containsAnySubstring(message, transientServerErrorSubstrings),
		containsAnySubstring(message, transientGatewayTimeoutSubstrings):
		return true
	// Seerr's own client wraps some errors with wording Hydra's search errors
	// don't use — kept as extras here rather than folded into the shared
	// lists above, to avoid widening classifySearchFailureReason's
	// search_unavailable categorization, which is also shown to users.
	case strings.Contains(message, "cloudflare"),
		strings.Contains(message, "bad gateway"):
		return true
	default:
		return false
	}
}

// fetchAndImportSelectedRelease is the entry point for turning a selected
// release into a downloaded, imported, published queue item. When the
// download dispatcher has active workers, the job is submitted to it and
// this method either blocks for the result (synchronous callers) or returns
// immediately (context marked via WithAsyncDownload, in
// which case the result is drained in the background so the worker is never
// blocked). When no workers are running (e.g. unit tests), the fetch/import/
// publish steps run inline. Returns (nil, nil) when the job was already
// queued or in-flight for this selectedReleaseID -- the caller does not need
// to wait for a duplicate.
func (s *Service) fetchAndImportSelectedRelease(ctx context.Context, selectedReleaseID int64) (*int64, error) {
	// If no worker is running (e.g. in unit tests), execute inline — same as the
	// old importSem path but without semaphore contention.
	if !s.downloader.hasWorkers() {
		result, importedRelease, err := s.fetchIndexAndRelease(ctx, selectedReleaseID)
		if err != nil || importedRelease == nil {
			return result, err
		}
		return s.publishImportedRelease(ctx, *importedRelease)
	}
	// Priority 0 (fast-lane) for user-triggered and HTTP-initiated downloads.
	priority := 1
	if isAsyncDownload(ctx) {
		priority = 0
	}
	// HTTP-initiated downloads use a detached context so the download survives
	// when the HTTP request is cancelled or times out after we return.
	jobCtx := ctx
	if isAsyncDownload(ctx) {
		jobCtx = context.Background()
	}
	resultCh := make(chan downloadJobResult, 1)
	submitted := s.downloader.submit(downloadJob{
		ctx:               jobCtx,
		selectedReleaseID: selectedReleaseID,
		priority:          priority,
		enqueuedAt:        time.Now(),
		resultCh:          resultCh,
	})
	if isAsyncDownload(ctx) {
		if submitted {
			// Fire-and-forget: drain the result channel in the background so the
			// download worker is never blocked sending its result.
			go func() { <-resultCh }()
		}
		return nil, nil
	}
	if !submitted {
		// Already queued or in progress — caller doesn't need to wait.
		return nil, nil
	}
	select {
	case result := <-resultCh:
		return result.selectedReleaseID, result.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// RunDownloadWorker processes download jobs from the dispatcher sequentially.
// Start N goroutines running this in app.go to allow N concurrent downloads
// (each with ~10 dedicated NNTP connections), matching SABnzbd's queue model.
func (s *Service) RunDownloadWorker(ctx context.Context) {
	s.downloader.incWorker()
	defer s.downloader.decWorker()
	for {
		job, ok := s.downloader.next(ctx)
		if !ok {
			return
		}
		s.runDownloadJob(job)
	}
}

// runDownloadJob processes a single download job. Panic recovery is scoped
// per-job (not around the whole worker loop) so one bad job can't
// permanently kill this worker goroutine and silently shrink download
// concurrency for the process lifetime.
//
// If fetchIndexAndRelease/publishImportedRelease panics, resultSent lets the
// deferred RecoverWithCleanup know whether the normal path already sent a
// result and released the in-flight slot — without it, a panic would leave
// job.selectedReleaseID marked in-flight forever (un-resubmittable until
// process restart) and leave the caller blocked forever reading resultCh.
func (s *Service) runDownloadJob(job downloadJob) {
	resultSent := false
	defer observability.RecoverWithCleanup("download-worker", func(recovered any) {
		s.downloader.markDone(job.selectedReleaseID)
		if !resultSent {
			job.resultCh <- downloadJobResult{nil, fmt.Errorf("download worker panic: %v", recovered)}
		}
	})
	// Skip jobs whose caller context already expired while queued.
	select {
	case <-job.ctx.Done():
		s.downloader.markDone(job.selectedReleaseID)
		job.resultCh <- downloadJobResult{nil, job.ctx.Err()}
		resultSent = true
		return
	default:
	}
	result, importedRelease, err := s.fetchIndexAndRelease(job.ctx, job.selectedReleaseID)
	if err != nil || importedRelease == nil {
		s.downloader.markDone(job.selectedReleaseID)
		job.resultCh <- downloadJobResult{result, err}
		resultSent = true
		return
	}
	selectedReleaseID, pubErr := s.publishImportedRelease(job.ctx, *importedRelease)
	// Keep the job context alive through publish. markDone cancels the
	// dispatcher-owned context and must only run after post-import work has
	// either succeeded or failed.
	s.downloader.markDone(job.selectedReleaseID)
	job.resultCh <- downloadJobResult{selectedReleaseID, pubErr}
	resultSent = true
}

// pendingPublish holds data needed to publish an already-indexed release.
type pendingPublish struct {
	current database.ReleaseSummary
	item    database.QueueSnapshot
}

// fetchIndexAndRelease fetches the NZB, bulk-inserts segments, and returns the
// release ready for publishing. Runs under the import semaphore.
func (s *Service) fetchIndexAndRelease(ctx context.Context, selectedReleaseID int64) (*int64, *pendingPublish, error) {
	current, err := s.repo.GetSelectedReleaseSummary(ctx, selectedReleaseID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Concurrent worker already processed or deleted this release --
			// skip quietly, but leave a trace: this used to be fully silent,
			// which made a real production stall (a dispatched job vanishing
			// with no success, failure, or log of any kind) impossible to
			// diagnose after the fact.
			s.logger.Info().Int64("selectedReleaseId", selectedReleaseID).Msg("download job: release vanished before fetch — skipping")
			return nil, nil, nil
		}
		return nil, nil, err
	}
	if current.FailureCount >= maxCandidateFailuresBeforeGiveUp {
		result, err := s.promoteNextAfterFailureDepth(ctx, current, "too_many_failures", 0)
		return result, nil, err
	}
	if current.NZBDocumentID != nil {
		// Already indexed — skip straight to publish.
		return nil, &pendingPublish{current: current}, nil
	}
	result, imported, err := s.fetchAndBuildImportedNZB(ctx, current, 0)
	if err != nil || imported == nil {
		return result, nil, err
	}
	item, err := s.repo.ImportSelectedReleaseNZB(ctx, current.SelectedReleaseID, *imported)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// The row this UPDATE targeted no longer matched its WHERE
			// clause -- most likely another actor (e.g. a health-check
			// re-publish) changed the queue item's state concurrently. Log
			// so a stuck-with-no-nzb_documents-row case like this is
			// traceable instead of vanishing silently.
			s.logger.Info().Int64("selectedReleaseId", current.SelectedReleaseID).Int64("libraryItemId", current.LibraryItemID).Msg("download job: queue item state changed concurrently during NZB import — skipping")
			return nil, nil, nil
		}
		result, err := s.promoteNextAfterFailure(ctx, current, err.Error())
		return result, nil, err
	}
	if item.NZBDocumentID != nil {
		s.calibrateImportedDocumentBestEffort(*item.NZBDocumentID)
	}
	if !item.StagedUpgrade {
		if err := s.repo.SetImportedNZBIndexed(ctx, item.QueueItemID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, nil, nil
			}
			result, err := s.promoteNextAfterFailure(ctx, current, err.Error())
			return result, nil, err
		}
	}
	item.State = database.QueuePreflight
	if s.preflightChecker != nil {
		if err := s.preflightChecker(ctx, item); err != nil {
			if shouldIgnorePreflightFailure(err) {
				s.logger.Info().Err(err).Int64("srId", current.SelectedReleaseID).Msg("preflight advisory only; continuing publish")
			} else {
				result, err := s.promoteNextAfterFailureDepth(ctx, current, err.Error(), 0)
				return result, nil, err
			}
		}
	}
	return nil, &pendingPublish{current: current, item: item}, nil
}

// fetchAndBuildImportedNZB runs the steps shared by fetchIndexAndRelease
// (the primary async download-worker path) and
// fetchAndImportSelectedReleaseDepth (the synchronous recursive
// candidate-promotion fallback chain): claim the per-URL fetch cooldown,
// fetch the NZB, persist the raw bytes, parse them, and run the early NNTP
// preflight check. This is exactly the prefix that drifted out of sync
// once before -- the ClaimURLForFetch cooldown was added to one call site
// and missed on the other (v0.2.22, fixed v0.2.28) -- so it's now the one
// place either path can fetch from.
//
// The two callers diverge both before this (how they handle an
// already-indexed NZBDocumentID) and after it (fetchIndexAndRelease
// continues inline to build its own pendingPublish handoff for the
// publish-goroutine; fetchAndImportSelectedReleaseDepth delegates the rest
// to importSelectedRelease), so only this shared middle section is
// extracted.
//
// imported is nil whenever the caller should return immediately: either a
// graceful no-op (result and err both nil -- the cooldown already covers
// this URL, or a concurrent worker already claimed the row) or a
// promote-next-candidate outcome (result/err as returned by
// promoteNextAfterFailureDepth). imported is non-nil only on a successful
// fetch+parse, ready for the caller's own next step.
func (s *Service) fetchAndBuildImportedNZB(ctx context.Context, current database.ReleaseSummary, depth int) (*int64, *database.ImportedNZB, error) {
	if s.ClaimURLForFetch(ctx, current.ExternalURL) {
		// Already fetched this exact NZB within the cooldown window via some
		// other path (or a moment ago via this one) — skip quietly rather than
		// re-fetching or promoting to the next candidate; the current
		// selection is likely fine, we just don't need to hammer it again.
		// Debug level: this is the expected, common case for every retry
		// inside the short duplicate-fetch cooldown, not a fault.
		s.logger.Debug().Int64("selectedReleaseId", current.SelectedReleaseID).Str("url", observability.RedactURL(current.ExternalURL)).Msg("download job: URL already claimed within cooldown — skipping")
		return nil, nil, nil
	}
	if err := s.repo.MarkSelectedReleaseFetching(ctx, current.SelectedReleaseID); err != nil {
		return nil, nil, err
	}
	fileName, raw, err := s.fetcher.Fetch(ctx, current.ExternalURL, current.IndexerName)
	if err != nil {
		if errors.Is(err, ErrFetchRateLimitWaitCanceled) {
			// This candidate never got a turn at the global fetch rate-limit
			// gate before the caller's own context ran out -- nothing about
			// the candidate itself has been tested, so it must not be
			// promoted away like a real failure. Left marked "fetching";
			// ResetStaleQueueItems' existing stale-fetch sweep (10-minute
			// threshold) picks it back up for a clean retry rather than
			// this permanently burning through the candidate pool for a
			// pure scheduling/throughput reason, which is what made a
			// chronically-contended item (e.g. a large TV show backlog)
			// never able to land a release at all.
			s.logger.Info().Int64("selectedReleaseId", current.SelectedReleaseID).Str("release", current.Title).Msg("download job: gave up waiting for the fetch rate-limit slot — leaving candidate intact for retry")
			return nil, nil, nil
		}
		result, err := s.promoteNextAfterFailureDepth(ctx, current, err.Error(), depth)
		return result, nil, err
	}
	// Persist raw NZB bytes immediately after download so that a crash or restart
	// between here and ImportSelectedReleaseNZB does not cause a re-download.
	// A NZBDocumentID != nil check at the top of each caller will reuse the
	// stored bytes on the next attempt instead of calling NZBFinder again.
	if storeErr := s.repo.StoreRawNZBDocument(ctx, current.SelectedReleaseID, fileName, raw, current.ExternalURL); storeErr != nil {
		if database.IsFKViolation(storeErr) {
			// The selected_releases row this NZB belongs to was deleted
			// concurrently (e.g. superseded by a new selection) — skip
			// quietly, but log it: this used to be fully silent.
			s.logger.Info().Int64("selectedReleaseId", current.SelectedReleaseID).Msg("download job: selected release deleted concurrently before NZB store — skipping")
			return nil, nil, nil
		}
		s.logger.Warn().Err(storeErr).Int64("srId", current.SelectedReleaseID).Msg("early NZB store failed — will re-download on next attempt if restart occurs")
	}
	imported, err := nzb.BuildImportedNZB(fileName, raw, fmt.Sprintf("selected-release:%d", current.SelectedReleaseID), current.ExternalURL)
	if err != nil {
		result, err := s.promoteNextAfterFailureDepth(ctx, current, err.Error(), depth)
		return result, nil, err
	}
	// Quick NNTP STAT check before the expensive archive inspection + DB import.
	// Pick the first segment of the largest NZB file (proxy for the main content file).
	if s.earlyChecker != nil {
		if msgID := largestFileFirstSegment(imported.Files); msgID != "" {
			if err := s.earlyChecker(ctx, msgID); err != nil {
				if shouldIgnoreEarlyPreflightFailure(err) {
					s.logger.Info().Err(err).Int64("srId", current.SelectedReleaseID).Msg("early preflight advisory only; continuing import")
				} else {
					// Suffix carries msgID through to the eventual blocklist_items
					// row (see database.splitMessageIDSuffix) so a wrong verdict
					// can be independently re-checked later instead of being
					// unrecoverable.
					result, err := s.promoteNextAfterFailureDepth(ctx, current, fmt.Sprintf("early preflight: %s [msgid:%s]", err, msgID), depth)
					return result, nil, err
				}
			}
		}
	}
	return nil, &imported, nil
}

// zeroVirtualFilesReason returns the promote-reason for a release whose
// import produced no publishable files, preferring the recorded
// archive-reject detail (e.g. "archive_headers_invalid") when one was
// captured and otherwise falling back to "no_publishable_files" --
// isPermanentArchiveRejectReason recognizes both as permanent, hard-reject
// reasons. Every "did this release publish anything?" check must go
// through this so the outcome doesn't depend on which of the two
// near-duplicate fetch/publish paths (fetchIndexAndRelease's
// publishImportedRelease vs. the recursive fallback chain's
// importSelectedRelease) happened to run it.
func zeroVirtualFilesReason(archiveRejects string) string {
	reason := strings.TrimSpace(archiveRejects)
	if reason == "" {
		reason = "no_publishable_files"
	}
	return reason
}

// publishImportedRelease runs postImportHook (symlinks, episode items, Plex)
// without holding the import semaphore so other fetches can proceed in parallel.
func (s *Service) publishImportedRelease(ctx context.Context, p pendingPublish) (*int64, error) {
	if p.current.NZBDocumentID != nil && p.item.QueueItemID == 0 {
		// Already indexed in a previous run — re-import from stored NZB.
		return s.retrySelectedReleaseFromStoredNZB(ctx, p.current, 0)
	}
	updated, err := s.repo.GetSelectedReleaseSummary(ctx, p.current.SelectedReleaseID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err == nil && updated.VirtualFileCount == 0 {
		return s.promoteNextAfterFailure(ctx, p.current, zeroVirtualFilesReason(updated.ArchiveRejects))
	}
	if p.item.QueueItemID > 0 && !p.item.StagedUpgrade {
		if publisher, ok := s.repo.(interface {
			MarkQueueItemPublishing(context.Context, int64) error
		}); ok {
			if err := publisher.MarkQueueItemPublishing(ctx, p.item.QueueItemID); err != nil {
				return s.promoteNextAfterFailure(ctx, p.current, err.Error())
			}
			p.item.State = database.QueuePublishing
		}
	}
	if s.postImportHook != nil {
		if err := s.postImportHook(ctx, p.item); err != nil {
			failureReason := err.Error()
			if errors.Is(err, library.ErrNoVirtualFiles) {
				if updated, lookupErr := s.repo.GetSelectedReleaseSummary(ctx, p.current.SelectedReleaseID); lookupErr == nil {
					failureReason = zeroVirtualFilesReason(updated.ArchiveRejects)
				}
			}
			return s.promoteNextAfterFailure(ctx, p.current, failureReason)
		}
	}
	value := p.current.SelectedReleaseID
	return &value, nil
}

// fetchAndImportSelectedReleaseDepth drives one release through fetch,
// import, and (via importSelectedRelease) publish or promote-on-failure. depth
// tracks how many inline fallback hops (see promoteNextAfterFailureDepth) led
// here, bounding recursive candidate promotion. A release already at or past
// maxCandidateFailuresBeforeGiveUp is blocklisted and skipped without a fetch;
// a release with a previously downloaded NZB document is retried from that
// stored document (retrySelectedReleaseFromStoredNZB) instead of re-fetching,
// so a reset-after-preflight-failure never re-downloads from the indexer.
// Returns (nil, nil) when the underlying selected_releases row was concurrently
// processed or deleted by another worker.
func (s *Service) fetchAndImportSelectedReleaseDepth(ctx context.Context, selectedReleaseID int64, depth int) (*int64, error) {
	current, err := s.repo.GetSelectedReleaseSummary(ctx, selectedReleaseID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Concurrent worker already processed or deleted this release — skip quietly.
			return nil, nil
		}
		return nil, err
	}
	// Hard guard: if this release has already failed 5+ times, blocklist it
	// immediately and promote the next candidate. This prevents infinite retry
	// loops (e.g. 403 from NZBFinder causing 870 identical attempts).
	if current.FailureCount >= maxCandidateFailuresBeforeGiveUp {
		return s.promoteNextAfterFailureDepth(ctx, current, "too_many_failures", depth)
	}
	// If the NZB was already downloaded in a previous attempt (e.g. stuck in
	// preflight then reset), re-use the stored document instead of fetching again.
	// This prevents duplicate entries in NZBHydra's download history.
	if current.NZBDocumentID != nil {
		return s.retrySelectedReleaseFromStoredNZB(ctx, current, depth)
	}
	result, imported, err := s.fetchAndBuildImportedNZB(ctx, current, depth)
	if err != nil || imported == nil {
		return result, err
	}
	return s.importSelectedRelease(ctx, current, *imported, depth)
}

// largestFileFirstSegment returns the first segment message ID of the largest
// likely-payload file in the NZB, skipping files with no segments plus obvious
// support files such as PAR2/NFO/JPG and sample clips. If every file is a
// support file, it falls back to the largest file overall.
func largestFileFirstSegment(files []database.ImportedNZBFile) string {
	best := pickLargestEarlyProbeFile(files, false)
	if len(best.Segments) == 0 {
		best = pickLargestEarlyProbeFile(files, true)
		if len(best.Segments) == 0 {
			return ""
		}
	}
	return best.Segments[0].MessageID
}

func pickLargestEarlyProbeFile(files []database.ImportedNZBFile, includeSupport bool) database.ImportedNZBFile {
	var best database.ImportedNZBFile
	for _, f := range files {
		if len(f.Segments) == 0 {
			continue
		}
		if !includeSupport && isEarlyProbeSupportFile(f.FileName) {
			continue
		}
		if f.FileSizeBytes > best.FileSizeBytes {
			best = f
		}
	}
	return best
}

func isEarlyProbeSupportFile(name string) bool {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(name)))
	if base == "" {
		return false
	}
	switch filepath.Ext(base) {
	case ".par2", ".sfv", ".nfo", ".jpg", ".jpeg", ".png":
		return true
	}
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	return stem == "sample" ||
		strings.HasPrefix(stem, "sample-") ||
		strings.HasPrefix(stem, "sample_") ||
		strings.HasSuffix(stem, "-sample") ||
		strings.HasSuffix(stem, "_sample")
}

// shouldIgnoreEarlyPreflightFailure reports whether a preflight failure is
// ambiguous enough to continue the import anyway rather than reject this
// candidate outright. "Article missing"/status 430/423 are deliberately NOT
// included: per RFC 3977 and Newshosting's own support docs, those mean the
// specific article is confirmed gone (past retention or removed) — that's
// the clearest possible signal to reject this candidate and try the next
// one, not a reason to shrug and import anyway. An earlier version of this
// function treated 430 as ambiguous under the (incorrect) assumption that
// it could just be transient throttling; see isThrottleLikeErr in
// internal/nntp/circuit_breaker.go for the full explanation of why that
// assumption didn't hold up. Only genuine connection/timing issues, where
// we can't actually tell whether the article is there, get a pass here.
func shouldIgnoreEarlyPreflightFailure(err error) bool {
	if err == nil {
		return false
	}
	if nntp.IsArticleMissing(err) {
		return false
	}
	msg := strings.ToLower(strings.TrimSpace(err.Error()))
	return strings.Contains(msg, "i/o timeout") ||
		strings.Contains(msg, "deadline exceeded") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "provider circuit open")
}

// shouldIgnorePreflightFailure mirrors shouldIgnoreEarlyPreflightFailure for
// the later preflight checkpoint (see that function's comment for why 430
// is treated as definitive rather than ambiguous).
func shouldIgnorePreflightFailure(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(strings.TrimSpace(err.Error()))
	if !strings.HasPrefix(msg, "preflight:") {
		return false
	}
	if nntp.IsArticleMissing(err) {
		return false
	}
	return strings.Contains(msg, "i/o timeout") ||
		strings.Contains(msg, "deadline exceeded") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "provider circuit open")
}

// dedupeSearchResults removes true duplicates — the same release reported more
// than once by the same indexer. Results from different indexers for the same
// release are intentionally kept as separate candidates so that the fallback
// chain (FailSelectedReleaseAndPromoteNext) can try every available source
// before giving up. Within a (title, size, indexer) group the entry with the
// highest IndexerScore wins; Grabs breaks ties.
func dedupeSearchResults(results []hydra.SearchResult) []hydra.SearchResult {
	results = dedupeSearchResultsByLink(results)
	type seenKey struct {
		title   string
		indexer string
	}
	type sizeBucket struct {
		size int64
		best hydra.SearchResult
	}
	// Map by (normalized title, indexer) → slice of per-size buckets.
	// Different indexers for the same release are distinct candidates.
	seen := make(map[seenKey][]sizeBucket, len(results))
	for _, r := range results {
		key := seenKey{normReleaseTitle(r.Title), r.Indexer}
		matched := false
		for i := range seen[key] {
			if sizesClose(r.SizeBytes, seen[key][i].size) {
				if r.IndexerScore > seen[key][i].best.IndexerScore ||
					(r.IndexerScore == seen[key][i].best.IndexerScore && r.Grabs > seen[key][i].best.Grabs) {
					seen[key][i].best = r
				}
				matched = true
				break
			}
		}
		if !matched {
			seen[key] = append(seen[key], sizeBucket{size: r.SizeBytes, best: r})
		}
	}
	out := make([]hydra.SearchResult, 0, len(results))
	for _, buckets := range seen {
		for _, b := range buckets {
			out = append(out, b.best)
		}
	}
	return out
}

// dedupeSearchResultsByLink collapses entries that share the exact same Link
// (the getnzb GUID/URL) before the fuzzy title+size dedup above runs. Two
// entries with an identical Link are unambiguously the same underlying
// release regardless of any title-normalization mismatch between them (e.g.
// NZBHydra2 returning the same release twice across merged indexer/tier
// results with slightly different scene-tag formatting) -- normReleaseTitle
// wouldn't necessarily collapse those, but an exact Link match always
// should. Entries with an empty Link (shouldn't normally happen, but not
// asserted here) pass through unchanged and fall to the title+size dedup.
func dedupeSearchResultsByLink(results []hydra.SearchResult) []hydra.SearchResult {
	seen := make(map[string]int, len(results))
	out := make([]hydra.SearchResult, 0, len(results))
	for _, r := range results {
		if r.Link == "" {
			out = append(out, r)
			continue
		}
		if i, ok := seen[r.Link]; ok {
			if r.IndexerScore > out[i].IndexerScore ||
				(r.IndexerScore == out[i].IndexerScore && r.Grabs > out[i].Grabs) {
				out[i] = r
			}
			continue
		}
		seen[r.Link] = len(out)
		out = append(out, r)
	}
	return out
}

// normReleaseTitle lowercases a release title and collapses all separators
// (dots, dashes, underscores, brackets) to single spaces so that e.g.
// "Show.S01E01.1080p" and "Show S01E01 1080p" compare equal.
func normReleaseTitle(title string) string {
	return strings.Join(strings.Fields(strings.ToLower(searchTitleSeparators.Replace(title))), " ")
}

// sizesClose returns true when two sizes are within 5% of each other.
func sizesClose(a, b int64) bool {
	if a == 0 || b == 0 {
		return a == b
	}
	diff := a - b
	if diff < 0 {
		diff = -diff
	}
	max := a
	if b > a {
		max = b
	}
	return diff*20 <= max
}

// buildSearchCandidates turns raw Hydra results into ranked, deduplicated
// SearchCandidateRecords. Results are filtered in this order before ranking:
// passworded releases, indexer age/retention/size limits (IndexerLimits),
// episode-mismatch titles (wrong_episode), and URLs with a durable prior
// failure (see candidateFailurePenaltyProfile) -- each rejection is recorded
// as a zero-score rejected candidate rather than dropped silently, so the UI
// can still show why a release was excluded. Surviving results are scored via
// ranking.ScoreWithPreferences and the final slice is sorted non-rejected
// first, then by descending score.
func buildSearchCandidates(results []hydra.SearchResult, required ranking.Requirements, history map[string]database.CandidateHistory, prefs ranking.Preferences, limits IndexerLimits, indexerPolicies map[string]int) []database.SearchCandidateRecord {
	results = dedupeSearchResults(results)
	now := time.Now()
	candidates := make([]database.SearchCandidateRecord, 0, len(results))
	for _, result := range results {
		if result.Passworded {
			slog.Debug("search candidate filtered", "title", result.Title, "reason", "passworded")
			continue
		}
		// Minimum Age: skip releases posted too recently (Sonarr/Radarr behaviour).
		if limits.MinimumAgeMinutes > 0 && !result.PublishedAt.IsZero() {
			age := now.Sub(result.PublishedAt)
			if age < time.Duration(limits.MinimumAgeMinutes)*time.Minute {
				slog.Debug("search candidate filtered", "title", result.Title, "reason", "min_age", "ageMinutes", age.Minutes())
				continue
			}
		}
		// Retention: skip releases older than provider retention window.
		if limits.RetentionDays > 0 && !result.PublishedAt.IsZero() {
			cutoff := now.AddDate(0, 0, -limits.RetentionDays)
			if result.PublishedAt.Before(cutoff) {
				slog.Debug("search candidate filtered", "title", result.Title, "reason", "retention", "postedAt", result.PublishedAt)
				continue
			}
		}
		// Maximum Size: reject oversized releases.
		if limits.MaximumSizeMB > 0 && result.SizeBytes > int64(limits.MaximumSizeMB)*1024*1024 {
			slog.Debug("search candidate filtered", "title", result.Title, "reason", "max_size", "sizeBytes", result.SizeBytes)
			continue
		}
		// Episode mismatch: reject candidates belonging to a different episode.
		// Season-pack titles (no SxxEnn token) are allowed through.
		if required.EpisodeNumber > 0 && hasWrongEpisodeToken(strings.ToLower(result.Title), required.SeasonNumber, required.EpisodeNumber) {
			candidates = append(candidates, database.SearchCandidateRecord{
				Title:        result.Title,
				ExternalURL:  result.Link,
				IndexerName:  result.Indexer,
				SizeBytes:    result.SizeBytes,
				PostedAt:     result.PublishedAt,
				Score:        0,
				Rejected:     true,
				RejectReason: "wrong_episode",
			})
			continue
		}

		known := history[strings.TrimSpace(result.Link)]
		effectiveFailureCount, degraded, durableRejectThreshold := candidateFailurePenaltyProfile(known)
		// A prior failed download should penalize a candidate, not
		// immediately disqualify it. Only URLs that have failed
		// repeatedly for a non-transient reason are durably rejected up front.
		// Transient exceptions:
		//   - interrupted_by_restart / stale_worker: process died mid-download.
		//   - status 403: indexer quota exhausted temporarily.
		if known.FailureCount >= durableRejectThreshold {
			lr := strings.ToLower(known.LastFailureReason)
			isRestartInterruption := strings.Contains(lr, "interrupted_by_restart") || strings.Contains(lr, "stale_worker")
			isTemporaryQuota := strings.Contains(lr, "status 403")
			if !isRestartInterruption && !isTemporaryQuota {
				slog.Debug("search candidate durably rejected", "title", result.Title,
					"failureCount", known.FailureCount, "lastFailureReason", known.LastFailureReason)
				candidates = append(candidates, database.SearchCandidateRecord{
					Title:             result.Title,
					ExternalURL:       result.Link,
					IndexerName:       result.Indexer,
					SizeBytes:         result.SizeBytes,
					PostedAt:          result.PublishedAt,
					Score:             0,
					Explanations:      []string{"Rejected before ranking: this exact release URL previously failed and is durably blocked."},
					Rejected:          true,
					RejectReason:      "previously_failed",
					FailureCount:      known.FailureCount,
					LastFailureReason: known.LastFailureReason,
				})
				continue
			}
		}
		parsed := parseCandidate(result, known, effectiveFailureCount, degraded, indexerPolicies)
		score := ranking.ScoreWithPreferences(parsed, required, prefs)
		candidates = append(candidates, database.SearchCandidateRecord{
			Title:                 result.Title,
			ExternalURL:           result.Link,
			IndexerName:           result.Indexer,
			SizeBytes:             result.SizeBytes,
			PostedAt:              result.PublishedAt,
			Score:                 score.Score,
			CustomFormatScore:     score.CustomFormatScore,
			Explanations:          score.Explanations,
			CompatibilityWarnings: score.CompatibilityWarnings,
			Rejected:              score.Rejected,
			RejectReason:          score.RejectReason,
			FailureCount:          known.FailureCount,
			LastFailureReason:     known.LastFailureReason,
			Resolution:            parsed.Resolution,
		})
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].Rejected != candidates[j].Rejected {
			return !candidates[i].Rejected
		}
		return candidates[i].Score > candidates[j].Score
	})
	return candidates
}

// candidateFailurePenaltyProfile decides how a release URL's failure history
// affects its treatment in buildSearchCandidates. durableRejectThreshold is
// currently always 1 -- a single non-transient failure durably rejects the
// candidate outright, matching Sonarr's own first-failure-blocks behavior.
// This was deliberately hardened from an earlier, more lenient
// threshold-of-3-with-reduced-penalty policy for certain "maybe transient"
// failure reasons; that leniency let candidates be re-fetched from the
// indexer well past a reasonable retry budget and directly caused an indexer
// account-termination warning. The restart-interruption/temporary-quota
// exceptions (checked by the caller) remain untouched by this threshold,
// since those failures reflect Drakkar's own process restart or a transient
// indexer quota, not the release's quality.
func candidateFailurePenaltyProfile(history database.CandidateHistory) (effectiveFailureCount int, degraded bool, durableRejectThreshold int) {
	effectiveFailureCount = history.FailureCount
	degraded = history.FailureCount > 0
	// Sonarr blocks on first failure -- every reason durably rejects a
	// candidate on its first recurrence. Used to soften this to
	// threshold=3 (with a reduced effective failure count for ranking) for
	// reasons classified as "soft" -- archive_headers_invalid,
	// archive_video_not_found, no_publishable_files, and confirmed-missing
	// NNTP articles (status 430 / "article missing") among them -- on the
	// theory those might be transient. Removed 2026-07-17: confirmed live
	// that this leniency was the direct cause of a second NZB Finder
	// account-termination warning (91 duplicate downloads, 23 releases) --
	// candidates kept getting re-fetched well past this softened
	// threshold, and none of those reasons are actually transient (a
	// confirmed-430 article is permanently gone, an invalid archive header
	// is the same corrupt data on every retry). The restart/quota
	// exceptions below (isRestartInterruption/isTemporaryQuota) are
	// untouched -- those aren't about the release's own quality, they're
	// about not blaming a release for Drakkar's own process restart or a
	// temporary indexer quota.
	durableRejectThreshold = 1
	return effectiveFailureCount, degraded, durableRejectThreshold
}

func hasNonRejectedCandidate(candidates []database.SearchCandidateRecord) bool {
	for _, c := range candidates {
		if !c.Rejected {
			return true
		}
	}
	return false
}

// applyUpgradeMinimums rejects candidates that don't represent a genuine
// improvement over the currently-selected release during an upgrade search.
// Confirmed live (2026-07-19): without this, an upgrade search that found
// nothing actually better than the current release would still replace it,
// because ReplaceSearchCandidates always selects the top-scored candidate
// among today's fresh results — a lateral or even worse release (different
// indexer, minor re-encode) could win purely on being freshly re-ranked, with
// no requirement that it beat what's already downloaded and working. Always
// requires a strictly higher overall ranking score than the current release;
// when the profile also configures MinimumUpgradeCustomFormatScore, the
// stricter custom-format-specific increment is required on top of that.
func applyUpgradeMinimums(candidates []database.SearchCandidateRecord, current *database.ReleaseSummary, minimumCustomFormatIncrement int) []database.SearchCandidateRecord {
	if current == nil {
		return candidates
	}
	requiredCustomFormatScore := current.CustomFormatScore + minimumCustomFormatIncrement
	for i := range candidates {
		if candidates[i].Rejected {
			continue
		}
		if candidates[i].Score <= current.Score {
			candidates[i].Rejected = true
			candidates[i].RejectReason = "not_an_upgrade"
			continue
		}
		if minimumCustomFormatIncrement > 0 && candidates[i].CustomFormatScore < requiredCustomFormatScore {
			candidates[i].Rejected = true
			candidates[i].RejectReason = "upgrade_custom_format_score"
		}
	}
	return candidates
}

// searchRequirements maps a library search input into the ranking package's
// requirements shape. For a whole-show/season-level request, the media type
// is forced to "tv" and the title/year are taken from the show rather than
// any individual episode, since a season pack must be matched and scored
// against the show as a whole.
func searchRequirements(input database.LibrarySearchInput) ranking.Requirements {
	mediaType := input.MediaType
	if isWholeShowRequest(input) {
		mediaType = "tv"
	}
	required := ranking.Requirements{
		MediaType:       mediaType,
		Year:            input.MovieYear,
		SeasonNumber:    input.SeasonNumber,
		EpisodeNumber:   input.EpisodeNumber,
		Title:           input.Title,
		AlternateTitles: input.AlternateTitles,
		RuntimeMinutes:  input.RuntimeMinutes,
	}
	if input.ShowTitle != "" {
		required.Title = input.ShowTitle
		required.Year = input.ShowYear
		required.EpisodeYear = input.EpisodeYear
	}
	required.PostedNotBefore = postedNotBefore(input)
	return required
}

// Margins before the release/air date within which an upload is still
// accepted: regional premieres, early digital releases and screeners
// legitimately post before the (usually US) date TMDB lists. Anything older
// is a same-named older show/film or a differently numbered season --
// confirmed live: a revival's S01 season pack was matched by the original
// series' S01 posted months before the revival aired.
const (
	episodePostedMargin = 60 * 24 * time.Hour
	moviePostedMargin   = 180 * 24 * time.Hour
)

// postedNotBefore returns the earliest upload time a release for input can
// plausibly have, or zero when no release date is known. A season-pack
// search (EpisodeNumber 0) uses the season's first air date, since the pack
// can only exist once the season has started.
func postedNotBefore(input database.LibrarySearchInput) time.Time {
	switch {
	case input.MediaType == "movie":
		if input.ReleaseDate.IsZero() {
			return time.Time{}
		}
		return input.ReleaseDate.Add(-moviePostedMargin)
	case input.ShowTitle != "":
		date := input.ReleaseDate
		if input.EpisodeNumber == 0 || date.IsZero() {
			date = input.SeasonFirstAirDate
		}
		if date.IsZero() {
			return time.Time{}
		}
		return date.Add(-episodePostedMargin)
	}
	return time.Time{}
}

// notYetReleased reports whether input's content has not been released yet
// (release date + the configured grace period, measured from the end of the
// release day, still in the future) -- the same rule the pending-search SQL
// applies (ListPendingLibrarySearchTargets). Unknown dates count as
// released, and an episode of a show monitored as "future" opts into
// pre-air searching.
func notYetReleased(input database.LibrarySearchInput, graceHours int, now time.Time) bool {
	if input.ReleaseDate.IsZero() {
		return false
	}
	if input.MediaType != "movie" && input.MonitoringMode == "future" {
		return false
	}
	y, m, d := input.ReleaseDate.Date()
	endOfDay := time.Date(y, m, d, 0, 0, 0, 0, now.Location()).AddDate(0, 0, 1)
	return endOfDay.Add(time.Duration(graceHours) * time.Hour).After(now)
}

// mergeSearchCandidates merges an incoming batch of candidates into an
// existing set, grouping by (indexer, normalized title) and then by
// close size within each group -- the same signature dedupeSearchResults
// uses for a single Hydra response. This has to hold across tiers too:
// an indexer can mint a fresh external_url/GUID for the same underlying
// release each time it's queried (e.g. a tier1 ID search and a tier2
// title search both matching one posting), so keying purely on
// ExternalURL lets the "same" release survive into release_candidates as
// multiple rows. FailSelectedReleaseAndPromoteNext's fallback chain then
// cycles between those rows on failure, re-fetching the identical NZB
// under a different URL each time -- indistinguishable from a real
// duplicate download to the indexer, and exactly what tripped the
// NZB Finder abuse warning.
func mergeSearchCandidates(existing, incoming []database.SearchCandidateRecord) []database.SearchCandidateRecord {
	type groupKey struct {
		title   string
		indexer string
	}
	type group struct {
		key   groupKey
		items []database.SearchCandidateRecord
	}
	type urlLoc struct {
		key   groupKey
		index int
	}
	groups := make(map[groupKey]*group, len(existing)+len(incoming))
	order := make([]*group, 0, len(existing)+len(incoming))
	// urlSeen collapses exact-duplicate ExternalURLs across the whole merge,
	// even when two entries' titles don't normalize to the same groupKey
	// (e.g. a scene tag NZBHydra2 reports slightly differently across
	// merged indexer/tier results). An identical getnzb URL is unambiguously
	// the same underlying release, so this must win over the fuzzy
	// title+size grouping below rather than let both survive as separate
	// candidates -- otherwise the promotion chain could "fail over" to a
	// candidate that's secretly the same URL that just failed. Stores a
	// (groupKey, index) location rather than a pointer into g.items, since
	// appends to g.items can reallocate its backing array and invalidate a
	// cached pointer.
	urlSeen := make(map[string]urlLoc, len(existing)+len(incoming))

	add := func(candidate database.SearchCandidateRecord) {
		if candidate.ExternalURL != "" {
			if loc, ok := urlSeen[candidate.ExternalURL]; ok {
				g := groups[loc.key]
				if betterSearchCandidate(candidate, g.items[loc.index]) {
					g.items[loc.index] = candidate
				}
				return
			}
		}
		key := groupKey{normReleaseTitle(candidate.Title), strings.ToLower(strings.TrimSpace(candidate.IndexerName))}
		g, ok := groups[key]
		if !ok {
			g = &group{key: key}
			groups[key] = g
			order = append(order, g)
		}
		for i := range g.items {
			if sizesClose(candidate.SizeBytes, g.items[i].SizeBytes) {
				if betterSearchCandidate(candidate, g.items[i]) {
					g.items[i] = candidate
				}
				if candidate.ExternalURL != "" {
					urlSeen[candidate.ExternalURL] = urlLoc{key, i}
				}
				return
			}
		}
		g.items = append(g.items, candidate)
		if candidate.ExternalURL != "" {
			urlSeen[candidate.ExternalURL] = urlLoc{key, len(g.items) - 1}
		}
	}
	for _, candidate := range existing {
		add(candidate)
	}
	for _, candidate := range incoming {
		add(candidate)
	}

	out := make([]database.SearchCandidateRecord, 0, len(existing)+len(incoming))
	for _, g := range order {
		out = append(out, g.items...)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Rejected != out[j].Rejected {
			return !out[i].Rejected
		}
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		if out[i].FailureCount != out[j].FailureCount {
			return out[i].FailureCount < out[j].FailureCount
		}
		return out[i].PostedAt.After(out[j].PostedAt)
	})
	return out
}

// betterSearchCandidate reports whether left should win over right when both
// resolve to the same underlying release (same URL, or same indexer +
// normalized title + close size) during mergeSearchCandidates. Preference
// order: non-rejected beats rejected, then higher score, then fewer prior
// failures, then more recently posted.
func betterSearchCandidate(left, right database.SearchCandidateRecord) bool {
	if left.Rejected != right.Rejected {
		return !left.Rejected
	}
	if left.Score != right.Score {
		return left.Score > right.Score
	}
	if left.FailureCount != right.FailureCount {
		return left.FailureCount < right.FailureCount
	}
	if !left.PostedAt.Equal(right.PostedAt) {
		return left.PostedAt.After(right.PostedAt)
	}
	return false
}

// shouldContinueSearch reports whether searchLibraryOnceWithMode should keep
// issuing further search tiers after this batch of candidates. It returns
// false as soon as an untried, non-season-pack candidate is found (a good
// specific-episode match already exists, so further searching is wasted
// query volume); it returns true when every non-rejected candidate is either
// a season pack (an episode-specific release might still be out there) or has
// already failed before.
func shouldContinueSearch(candidates []database.SearchCandidateRecord, input database.LibrarySearchInput) bool {
	for _, candidate := range candidates {
		if candidate.Rejected {
			continue
		}
		if shouldKeepSearchingPastCandidate(candidate, input) {
			continue // season pack — keep scanning for a specific-episode candidate
		}
		if candidate.FailureCount == 0 {
			return false // untried, non-season-pack candidate exists
		}
	}
	return true // all non-rejected candidates are season packs or have failures
}

// shouldKeepSearchingPastCandidate reports whether candidate is a season-pack
// match for an episode-level request rather than a specific-episode release,
// meaning shouldContinueSearch should keep looking for a better, episode-exact
// candidate instead of settling for the pack. Always false for whole-show
// requests and non-TV media types, since a pack is exactly what those want.
func shouldKeepSearchingPastCandidate(candidate database.SearchCandidateRecord, input database.LibrarySearchInput) bool {
	if isWholeShowRequest(input) {
		return false
	}
	if !strings.EqualFold(input.MediaType, "episode") && !strings.EqualFold(input.MediaType, "tv") {
		return false
	}
	title := normalizeSearchText(candidate.Title)
	if hasExactEpisodeToken(title, input.SeasonNumber, input.EpisodeNumber) {
		return false
	}
	return hasSeasonPackToken(title, input.SeasonNumber)
}

// reSeasonToken matches a bare or episode-qualified season token (s02 or
// s02e01) anywhere in a lowercased release title.
var reSeasonToken = regexp.MustCompile(`s(\d{2})(?:e\d{1,3})?`)

// hasWrongSeasonToken reports whether titleLower contains an explicit season
// token for a season other than seasonNumber -- including a season-PACK
// title with no episode token at all (e.g. a bare "S02"). Unlike
// hasWrongEpisodeToken, which deliberately lets season-pack titles through
// untouched (see its own doc comment) since it only flags a wrong EPISODE
// within the RIGHT season, this flags any season token that isn't the
// requested one regardless of whether an episode number follows it.
// Confirmed live: "Lioness.2023.S02.1080p..." (a season-2 pack) scored as a
// good match for a season-1 episode-1 manual search, since nothing in the
// manual-search path checked the season token at all.
func hasWrongSeasonToken(titleLower string, seasonNumber int) bool {
	if seasonNumber <= 0 {
		return false
	}
	for _, m := range reSeasonToken.FindAllStringSubmatch(titleLower, -1) {
		season, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		if season != seasonNumber {
			return true
		}
	}
	return false
}

// hasWrongEpisodeToken returns true when the title contains an episode token for
// the right season but a different episode. Handles SxxEnn and NxMM formats.
// Season-pack titles (no episode token) return false so they pass through.
func hasWrongEpisodeToken(titleLower string, seasonNumber, episodeNumber int) bool {
	if seasonNumber <= 0 || episodeNumber <= 0 {
		return false
	}
	// SxxEnn format: e.g. s05e01
	prefix := fmt.Sprintf("s%02de", seasonNumber)
	if idx := strings.Index(titleLower, prefix); idx >= 0 {
		rest := titleLower[idx+len(prefix):]
		ep, digits := 0, 0
		for _, ch := range rest {
			if ch >= '0' && ch <= '9' {
				ep = ep*10 + int(ch-'0')
				digits++
			} else {
				break
			}
		}
		if digits > 0 && ep != episodeNumber {
			return true
		}
	}
	// NxMM format: e.g. 5x01
	for e := 1; e <= 99; e++ {
		if e == episodeNumber {
			continue
		}
		if strings.Contains(titleLower, fmt.Sprintf("%dx%02d", seasonNumber, e)) {
			return true
		}
	}
	return false
}

// filterToPacksOnly removes individual-episode candidates from a season-pack
// search result set. Keeps season packs and obfuscated NZBs (no episode token).
// This prevents Hydra's "TVDB ID + season" responses from polluting the picker
// with wrong-episode results when no episode number was sent in the request.
func filterToPacksOnly(candidates []database.SearchCandidateRecord, seasonNumber int) []database.SearchCandidateRecord {
	out := make([]database.SearchCandidateRecord, 0, len(candidates))
	for _, c := range candidates {
		titleLower := strings.ToLower(c.Title)
		if c.Rejected || hasSeasonPackToken(normalizeSearchText(titleLower), seasonNumber) || !hasAnyIndividualEpisodeToken(titleLower) {
			out = append(out, c)
		}
	}
	return out
}

// hasAnyIndividualEpisodeToken returns true when a title contains a SxxEnn or
// NxMM episode token for any season/episode (indicating a single-episode release).
func hasAnyIndividualEpisodeToken(titleLower string) bool {
	for s := 1; s <= 40; s++ {
		prefix := fmt.Sprintf("s%02de", s)
		if idx := strings.Index(titleLower, prefix); idx >= 0 {
			rest := titleLower[idx+len(prefix):]
			if len(rest) > 0 && rest[0] >= '0' && rest[0] <= '9' {
				return true
			}
		}
		for e := 1; e <= 99; e++ {
			if strings.Contains(titleLower, fmt.Sprintf("%dx%02d", s, e)) {
				return true
			}
		}
	}
	return false
}

func hasExactEpisodeToken(title string, seasonNumber, episodeNumber int) bool {
	if seasonNumber <= 0 || episodeNumber <= 0 {
		return false
	}
	for _, token := range []string{
		fmt.Sprintf("s%02de%02d", seasonNumber, episodeNumber),
		fmt.Sprintf("%dx%02d", seasonNumber, episodeNumber),
		fmt.Sprintf("%d x %02d", seasonNumber, episodeNumber),
	} {
		if strings.Contains(title, token) {
			return true
		}
	}
	return false
}

// hasSeasonPackToken reports whether title (already normalized/space-tokenized
// by the caller, e.g. via normalizeSearchText) names a full-season release for
// seasonNumber. Requires "pack"/"complete" as a standalone word -- a bare
// substring check previously matched "REPACK" (a routine "corrected
// re-release" tag with no relation to season packs), which caused ordinary
// single-episode REPACK releases to be misclassified as season packs and
// selected as the "pack" fulfillment for unrelated episodes of the same show.
func hasSeasonPackToken(title string, seasonNumber int) bool {
	if seasonNumber <= 0 {
		return false
	}
	hasPackWord := false
	for _, word := range strings.Fields(title) {
		if word == "pack" || word == "complete" {
			hasPackWord = true
			break
		}
	}
	if !hasPackWord {
		return false
	}
	for _, token := range []string{
		fmt.Sprintf("season %d", seasonNumber),
		fmt.Sprintf("s%02d", seasonNumber),
	} {
		if strings.Contains(title, token) {
			return true
		}
	}
	return false
}

// normalizeSearchText lowercases value and collapses common release-name
// punctuation (dots, underscores, hyphens, brackets) into single spaces so
// title/token matching is insensitive to scene-naming formatting differences.
func normalizeSearchText(value string) string {
	return strings.Join(strings.Fields(strings.ToLower(searchTitleSeparators.Replace(value))), " ")
}

// importSelectedRelease persists a fetched-and-parsed NZB against the
// selected release and continues the pipeline: on import failure the
// candidate is promoted past (see promoteNextAfterFailureDepth); on success,
// yEnc offset calibration is kicked off best-effort in the background before
// the queue item is marked indexed.
func (s *Service) importSelectedRelease(ctx context.Context, current database.ReleaseSummary, imported database.ImportedNZB, depth int) (*int64, error) {
	item, err := s.repo.ImportSelectedReleaseNZB(ctx, current.SelectedReleaseID, imported)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return s.promoteNextAfterFailureDepth(ctx, current, err.Error(), depth)
	}
	if item.NZBDocumentID != nil {
		s.calibrateImportedDocumentBestEffort(*item.NZBDocumentID)
	}
	if !item.StagedUpgrade {
		if err := s.repo.SetImportedNZBIndexed(ctx, item.QueueItemID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, nil
			}
			return s.promoteNextAfterFailureDepth(ctx, current, err.Error(), depth)
		}
	}
	item.State = database.QueuePreflight
	// Preflight: verify first segments are reachable on NNTP before publishing --
	// catches expired/incomplete NZBs early and falls back to the next search
	// candidate instead of publishing dead content.
	if s.preflightChecker != nil {
		if err := s.preflightChecker(ctx, item); err != nil {
			if shouldIgnorePreflightFailure(err) {
				s.logger.Info().Err(err).Int64("srId", current.SelectedReleaseID).Msg("preflight advisory only; continuing publish")
			} else {
				return s.promoteNextAfterFailureDepth(ctx, current, err.Error(), depth)
			}
		}
	}
	// Fast-fail: if no virtual files were created, skip publish immediately.
	// Don't call postImportHook (FUSE symlinks, subtitles, Plex) for an empty release.
	updated, err := s.repo.GetSelectedReleaseSummary(ctx, current.SelectedReleaseID)
	if err == nil && updated.VirtualFileCount == 0 {
		return s.promoteNextAfterFailureDepth(ctx, current, zeroVirtualFilesReason(updated.ArchiveRejects), depth)
	}
	if s.postImportHook != nil {
		if err := s.postImportHook(ctx, item); err != nil {
			failureReason := err.Error()
			if errors.Is(err, library.ErrNoVirtualFiles) {
				if updated2, lookupErr := s.repo.GetSelectedReleaseSummary(ctx, current.SelectedReleaseID); lookupErr == nil {
					failureReason = zeroVirtualFilesReason(updated2.ArchiveRejects)
				}
			}
			return s.promoteNextAfterFailureDepth(ctx, current, failureReason, depth)
		}
	}
	value := current.SelectedReleaseID
	return &value, nil
}

// promoteNextAfterFailure is the depth=0 entry point into
// promoteNextAfterFailureDepth's recursive candidate-promotion chain.
func (s *Service) promoteNextAfterFailure(ctx context.Context, current database.ReleaseSummary, reason string) (*int64, error) {
	return s.promoteNextAfterFailureDepth(ctx, current, reason, 0)
}

// cleanupCtx returns a non-canceled context for DB state cleanup. If the
// caller's context is already canceled (e.g. BullMQ stalled-job detection),
// DB calls to record the failure would fail immediately, leaving the item
// stuck in a transitional state. Using context.Background() as the fallback
// is safe: FailSelectedReleaseAndPromoteNext wraps with its own 90s timeout.
func cleanupCtx(ctx context.Context) context.Context {
	if ctx.Err() == nil {
		return ctx
	}
	return context.Background()
}

// maxInlineFallbackDepth returns how many levels of candidate-promotion
// fallback promoteNextAfterFailureDepth may run inline/synchronously before
// deferring the rest to a later queue pass. The fast-lane context gets the
// most generous budget (a user is actively waiting); otherwise the budget
// shrinks under a large active search backlog or work-queue depth so a
// single bad episode cannot monopolize workers while many other items wait.
func (s *Service) maxInlineFallbackDepth(ctx context.Context) int {
	if s == nil {
		return defaultInlineFallbackDepth
	}
	if s.repo != nil {
		if backlog, err := s.repo.CountActiveSearchBacklog(ctx); err == nil && backlog >= busyQueueDepthThreshold {
			return busyInlineFallbackDepth
		}
	}
	if s.WorkQueue == nil {
		return defaultInlineFallbackDepth
	}
	if s.WorkQueue.Depth(ctx) >= busyQueueDepthThreshold {
		return busyInlineFallbackDepth
	}
	return defaultInlineFallbackDepth
}

// promoteNextAfterFailureDepth adds a depth counter to prevent infinite recursive
// promotion chains (e.g. all candidates fail with 403 from the indexer).
// Radarr/Sonarr never recurse here — they let the scheduler re-try later.
// Under heavy backlog, cap inline churn aggressively so one bad episode does
// not monopolize workers for minutes while hundreds of other items wait.
func (s *Service) promoteNextAfterFailureDepth(ctx context.Context, current database.ReleaseSummary, reason string, depth int) (*int64, error) {
	s.logger.Warn().
		Int64("libraryItemId", current.LibraryItemID).
		Str("release", current.Title).
		Str("reason", reason).
		Msg("workqueue: release failed — checking for next candidate")
	// Use a fresh context for DB cleanup if the caller's context was already
	// canceled — prevents the item from remaining stuck in a transitional state.
	dbCtx := cleanupCtx(ctx)
	if depth >= s.maxInlineFallbackDepth(ctx) {
		// Stop inline candidate churn and leave the next candidate selected for a
		// later queue pass. This keeps throughput fair when backlog is large.
		if _, depthErr := s.repo.FailSelectedReleaseAndPromoteNext(context.Background(), current.SelectedReleaseID, reason); depthErr != nil {
			s.logger.Error().Err(depthErr).Int64("selectedReleaseId", current.SelectedReleaseID).Msg("workqueue: depth-limit fail failed")
			_ = s.repo.MarkLibrarySearchFailed(context.Background(), current.LibraryItemID, reason)
		}
		return nil, nil
	}
	metrics.M.FallbackReleaseAttempts.Add(1)
	next, promoteErr := s.repo.FailSelectedReleaseAndPromoteNext(dbCtx, current.SelectedReleaseID, reason)
	if promoteErr != nil {
		// Transient DB errors (e.g. "driver: bad connection") must not leave the item
		// stuck in fetching_nzb. Retry with increasing backoff; use a fresh
		// context.Background() for each attempt so a stale/canceled caller context
		// does not permanently block cleanup.
		for attempt, delay := range []time.Duration{300 * time.Millisecond, 1 * time.Second, 3 * time.Second} {
			time.Sleep(delay)
			next, promoteErr = s.repo.FailSelectedReleaseAndPromoteNext(context.Background(), current.SelectedReleaseID, reason)
			if promoteErr == nil {
				break
			}
			s.logger.Warn().Err(promoteErr).Int("attempt", attempt+1).Int64("libraryItemId", current.LibraryItemID).Msg("workqueue: promote retry failed")
		}
		if promoteErr != nil {
			s.logger.Error().Err(promoteErr).Int64("libraryItemId", current.LibraryItemID).Msg("workqueue: promote failed — falling back to direct fail")
			_ = s.repo.MarkLibrarySearchFailed(context.Background(), current.LibraryItemID, reason)
			return nil, nil
		}
	}
	if next == nil {
		return nil, nil
	}
	if next.FailureCount >= maxCandidateFailuresBeforeGiveUp {
		// This candidate has already failed many times — skip it and promote again.
		return s.promoteNextAfterFailureDepth(ctx, *next, "too_many_failures", depth+1)
	}
	if strings.TrimSpace(next.ExternalURL) == "" {
		return s.retrySelectedReleaseFromStoredNZB(ctx, *next, depth+1)
	}
	// Recursively try the next candidate, but track depth to prevent stack overflow.
	// Claim next.SelectedReleaseID in-flight for the duration of this inline
	// attempt, exactly like the normal submit()/next() dispatch path does --
	// see downloadDispatcher.claimInFlight's doc comment for why this
	// mattered: without it, a second, fully independent dispatch (e.g.
	// DispatchAutomaticPending's passive sweep, which can see this same
	// selectedReleaseID the instant FailSelectedReleaseAndPromoteNext
	// committed it above) could submit() a second worker for the identical
	// release while this inline chain is still working on it.
	if !s.downloader.claimInFlight(next.SelectedReleaseID) {
		// Someone else (the passive dispatch sweep, or a concurrent inline
		// chain) already claimed this exact selectedReleaseID -- let that
		// claimant own it rather than racing a second in-process attempt.
		return nil, nil
	}
	defer s.downloader.markDone(next.SelectedReleaseID)
	result, err := s.fetchAndImportSelectedReleaseDepth(ctx, next.SelectedReleaseID, depth+1)
	return result, err
}

// retrySelectedReleaseFromStoredNZB re-imports a release using its
// already-downloaded NZB document rather than fetching it again from the
// indexer -- used when a prior attempt was interrupted after fetch (e.g.
// stuck in preflight, then reset). This is what keeps a reset-and-retry from
// appearing to NZBHydra2/the indexer as a repeated duplicate download.
func (s *Service) retrySelectedReleaseFromStoredNZB(ctx context.Context, current database.ReleaseSummary, depth int) (*int64, error) {
	if err := s.repo.MarkSelectedReleaseFetching(ctx, current.SelectedReleaseID); err != nil {
		return nil, err
	}
	doc, err := s.repo.GetStoredNZBDocument(ctx, current.SelectedReleaseID)
	if err != nil {
		return s.promoteNextAfterFailureDepth(ctx, current, err.Error(), depth)
	}
	imported, err := nzb.ImportStoredDocument(doc, fmt.Sprintf("selected-release:%d:stored", current.SelectedReleaseID))
	if err != nil {
		return s.promoteNextAfterFailureDepth(ctx, current, err.Error(), depth)
	}
	return s.importSelectedRelease(ctx, current, imported, depth)
}

// ErrReleaseCandidateGone is returned by SelectRelease when the candidate is
// no longer available to select (already consumed/removed by a concurrent
// caller), distinguishing that genuine failure from a legitimate async
// dispatch success, which also has a nil SelectedReleaseID.
var ErrReleaseCandidateGone = errors.New("release candidate no longer available")

// SelectRelease is the manual "select this release" action: it marks
// releaseCandidateID as the selected release for its library item and drives
// it through fetch/import/publish via fetchAndImportSelectedRelease.
func (s *Service) SelectRelease(ctx context.Context, releaseCandidateID int64) (ReleaseActionResult, error) {
	current, err := s.repo.SelectReleaseCandidate(ctx, releaseCandidateID)
	if err != nil {
		return ReleaseActionResult{}, err
	}
	if current == nil {
		return ReleaseActionResult{}, ErrReleaseCandidateGone
	}
	finalSelected, err := s.fetchAndImportSelectedRelease(ctx, current.SelectedReleaseID)
	if err != nil {
		return ReleaseActionResult{}, err
	}
	return ReleaseActionResult{
		ReleaseCandidateID: releaseCandidateID,
		Action:             "selected",
		SelectedReleaseID:  finalSelected,
	}, nil
}

// RejectRelease is the manual "reject this release" action: it marks
// releaseCandidateID as rejected (defaulting reason to "manual_reject" when
// blank) and, if another candidate is promoted as a result, drives it through
// fetch/import/publish. A nil next candidate (nothing left to promote) is a
// graceful no-op.
func (s *Service) RejectRelease(ctx context.Context, releaseCandidateID int64, reason string) (ReleaseActionResult, error) {
	if strings.TrimSpace(reason) == "" {
		reason = "manual_reject"
	}
	next, err := s.repo.RejectReleaseCandidate(ctx, releaseCandidateID, reason)
	if err != nil {
		return ReleaseActionResult{}, err
	}
	if next == nil {
		return ReleaseActionResult{
			ReleaseCandidateID: releaseCandidateID,
			Action:             "rejected",
		}, nil
	}
	finalSelected, err := s.fetchAndImportSelectedRelease(ctx, next.SelectedReleaseID)
	if err != nil {
		return ReleaseActionResult{}, err
	}
	return ReleaseActionResult{
		ReleaseCandidateID: releaseCandidateID,
		Action:             "rejected",
		SelectedReleaseID:  finalSelected,
	}, nil
}

// RestoreRelease reverses a manual reject/skip on a single release candidate,
// making it eligible for selection again. It does not itself trigger a new
// fetch/import.
func (s *Service) RestoreRelease(ctx context.Context, releaseCandidateID int64) (ReleaseActionResult, error) {
	if err := s.repo.RestoreReleaseCandidate(ctx, releaseCandidateID); err != nil {
		return ReleaseActionResult{}, err
	}
	return ReleaseActionResult{
		ReleaseCandidateID: releaseCandidateID,
		Action:             "restored",
	}, nil
}

// RestoreRejectedReleases reverses rejection for every rejected release
// candidate belonging to libraryItemID, making them eligible for selection
// again.
func (s *Service) RestoreRejectedReleases(ctx context.Context, libraryItemID int64) (database.RejectedReleaseRestoreResult, error) {
	return s.repo.RestoreRejectedReleaseCandidates(ctx, libraryItemID)
}

// SkipRelease is the manual "skip this release" action: unlike RejectRelease
// it marks the candidate as skipped (not rejected) while still promoting the
// next candidate and driving it through fetch/import/publish when one
// exists. A nil next candidate is a graceful no-op.
func (s *Service) SkipRelease(ctx context.Context, releaseCandidateID int64) (ReleaseActionResult, error) {
	next, err := s.repo.SkipReleaseCandidate(ctx, releaseCandidateID)
	if err != nil {
		return ReleaseActionResult{}, err
	}
	if next == nil {
		return ReleaseActionResult{
			ReleaseCandidateID: releaseCandidateID,
			Action:             "skipped",
		}, nil
	}
	finalSelected, err := s.fetchAndImportSelectedRelease(ctx, next.SelectedReleaseID)
	if err != nil {
		return ReleaseActionResult{}, err
	}
	return ReleaseActionResult{
		ReleaseCandidateID: releaseCandidateID,
		Action:             "skipped",
		SelectedReleaseID:  finalSelected,
	}, nil
}

// buildSearchRequests creates a tiered list of Hydra search requests matching
// Radarr/Sonarr's NewznabRequestGenerator strategy:
//
//	Tier 1 (ID-based):  tmdbid, imdbid, tvdbid — sent first to NZBHydra2.
//	                    If any tier-1 query returns candidates the search
//	                    stops (title queries are NOT sent).  This is identical
//	                    to Radarr calling chain.Add() then chain.AddTier().
//	Tier 2 (title):     title+year variants — only used when ID queries return
//	                    nothing or when no IDs are available.
//
// The caller's search loop breaks as soon as a selectedRelease is chosen, so
// the tiers naturally prevent unnecessary Hydra calls.
func buildSearchRequests(input database.LibrarySearchInput) SearchRequestPlan {
	var tier1, tier2 []hydra.SearchRequest

	dedup := func(list *[]hydra.SearchRequest, req hydra.SearchRequest) {
		for _, ex := range *list {
			if sameSearchRequest(ex, req) {
				return
			}
		}
		// Also check cross-tier duplicates
		for _, ex := range tier1 {
			if sameSearchRequest(ex, req) {
				return
			}
		}
		*list = append(*list, req)
	}

	baseMovie := func(query string, tmdbID int64, imdbID string) hydra.SearchRequest {
		return hydra.SearchRequest{
			MediaType: input.MediaType,
			Query:     query,
			TMDBID:    tmdbID,
			IMDbID:    imdbID,
		}
	}

	baseTV := func(query string, tmdbID int64, imdbID string, tvdbID int64) hydra.SearchRequest {
		return hydra.SearchRequest{
			MediaType:     input.MediaType,
			Query:         query,
			TMDBID:        tmdbID,
			IMDbID:        imdbID,
			TVDBID:        tvdbID,
			SeasonNumber:  input.SeasonNumber,
			EpisodeNumber: input.EpisodeNumber,
		}
	}
	addTVTitleVariant := func(show string, season, episode int, showYear int, episodeTitle string) {
		show = strings.TrimSpace(show)
		if show == "" {
			return
		}
		add := func(query string) {
			query = strings.TrimSpace(query)
			if query == "" {
				return
			}
			dedup(&tier2, baseTV(query, 0, "", 0))
		}
		if season > 0 && episode > 0 {
			// Servarr-style fallback: keep q= focused on the series title and let
			// the structured season/episode parameters do the narrowing. This
			// avoids spraying Hydra with many near-duplicate text searches.
			add(show)
			if showYear > 0 {
				add(fmt.Sprintf("%s %d", show, showYear))
			}
			if strings.TrimSpace(episodeTitle) != "" {
				add(fmt.Sprintf("%s %s", show, strings.TrimSpace(episodeTitle)))
			}
			return
		}
		if season > 0 {
			add(fmt.Sprintf("%s S%02d", show, season))
			add(fmt.Sprintf("%s Season %d", show, season))
			if showYear > 0 {
				add(fmt.Sprintf("%s %d S%02d", show, showYear, season))
			}
			add(show)
			if showYear > 0 {
				add(fmt.Sprintf("%s %d", show, showYear))
			}
			return
		}
		add(show)
		if showYear > 0 {
			add(fmt.Sprintf("%s %d", show, showYear))
		}
	}

	switch strings.ToLower(input.MediaType) {
	case "movie":
		// Tier 1: IDs — send TMDB+IMDb together (Radarr's aggregated approach).
		// A separate IMDb-only query is redundant: the combined request already
		// includes the IMDb ID, so NZBHydra2 routes it to IMDb-capable indexers.
		if input.MovieTMDBID > 0 {
			r := baseMovie("", input.MovieTMDBID, input.IMDbID)
			dedup(&tier1, r)
		} else if input.IMDbID != "" {
			// Only fallback to IMDb-only when there is no TMDB ID at all.
			r := baseMovie("", 0, input.IMDbID)
			dedup(&tier1, r)
		}
		// Tier 2: title fallbacks
		if input.MovieYear > 0 {
			r := baseMovie(fmt.Sprintf("%s %d", input.Title, input.MovieYear), 0, "")
			dedup(&tier2, r)
		}
		r := baseMovie(input.Title, 0, "")
		dedup(&tier2, r)

	case "episode", "tv":
		show := input.ShowTitle
		if show == "" {
			show = input.Title
		}
		// Tier 1: IDs — send tvdbid+tmdbid+imdbid (Sonarr aggregates these)
		if input.ShowTMDBID > 0 || input.ShowTVDBID > 0 || input.ShowIMDbID != "" {
			r := baseTV("", input.ShowTMDBID, input.ShowIMDbID, input.ShowTVDBID)
			dedup(&tier1, r)
		}
		if isWholeShowRequest(input) {
			// Whole-show request: title fallbacks only
			addTVTitleVariant(show, input.SeasonNumber, input.EpisodeNumber, input.ShowYear, input.EpisodeTitle)
			break
		}
		// Tier 2: broader TV title variants. Old TV backlog often needs multiple
		// naming styles because indexers vary between SxxExx, 1x02, season, and
		// episode-title conventions.
		addTVTitleVariant(show, input.SeasonNumber, input.EpisodeNumber, input.ShowYear, input.EpisodeTitle)

	default:
		return SearchRequestPlan{Tier2: []hydra.SearchRequest{{
			MediaType: input.MediaType,
			Query:     strings.TrimSpace(input.Title),
			IMDbID:    input.IMDbID,
		}}}
	}

	if len(tier1) == 0 && len(tier2) == 0 {
		return SearchRequestPlan{Tier2: []hydra.SearchRequest{{
			MediaType: input.MediaType,
			Query:     strings.TrimSpace(input.Title),
		}}}
	}
	return SearchRequestPlan{Tier1: tier1, Tier2: tier2}
}

// SearchRequestPlan holds ID-based (tier 1) and title-based (tier 2) search
// requests.  Tier 1 is tried first; tier 2 is only used if tier 1 found no
// usable candidates (matching Radarr/Sonarr's IndexerPageableRequestChain tiers).
type SearchRequestPlan struct {
	Tier1 []hydra.SearchRequest
	Tier2 []hydra.SearchRequest
}

func sameSearchRequest(left, right hydra.SearchRequest) bool {
	return strings.EqualFold(left.Query, right.Query) &&
		strings.EqualFold(left.IMDbID, right.IMDbID) &&
		left.TMDBID == right.TMDBID &&
		left.TVDBID == right.TVDBID &&
		left.SeasonNumber == right.SeasonNumber &&
		left.EpisodeNumber == right.EpisodeNumber &&
		strings.EqualFold(left.MediaType, right.MediaType)
}

func isWholeShowRequest(input database.LibrarySearchInput) bool {
	return (strings.EqualFold(input.MediaType, "episode") || strings.EqualFold(input.MediaType, "tv")) &&
		input.SeasonNumber <= 0 &&
		input.EpisodeNumber <= 0
}

func searchRequestLabel(request hydra.SearchRequest) string {
	if strings.TrimSpace(request.Query) != "" {
		return request.Query
	}
	if strings.TrimSpace(request.IMDbID) != "" {
		return request.IMDbID
	}
	if request.TVDBID > 0 {
		return fmt.Sprintf("tvdb:%d", request.TVDBID)
	}
	return ""
}

// RetryQueueItem retries a single queue item, choosing the cheapest viable
// recovery path in order: already-available items are a no-op; a failed
// selected release first tries promoting a different, untried candidate for
// the same library item (PromoteAlternativeRetryCandidate) before re-fetching
// the same one; a release with no stored external URL replays from its
// stored NZB document (retrySelectedReleaseFromStoredNZB) instead of
// re-fetching; only when no existing candidate is usable does it fall back to
// promoting any existing candidate, and finally to a fresh SearchLibrary call.
func (s *Service) RetryQueueItem(ctx context.Context, queueItemID int64) (QueueRetryResult, error) {
	target, err := s.repo.GetQueueRetryTarget(ctx, queueItemID)
	if err != nil {
		return QueueRetryResult{}, err
	}
	// An already-available item has nothing to retry -- most notably, an
	// episode fulfilled purely by season-pack fan-out (createSeasonPackEpisodeItem)
	// shares the pack's release_candidate_id/external_url but not the pack's
	// own selected_releases.id, so GetSelectedReleaseSummary for its row
	// always reports NZBDocumentID=nil/VirtualFileCount=0 -- indistinguishable
	// from "never fetched" to everything below. Without this guard, retrying
	// such an item (e.g. a direct API/script call; the UI's Retry button
	// only renders for failed rows) would re-fetch the entire season pack
	// from the indexer just to resolve one already-available episode.
	if target.State == database.QueueAvailable {
		return QueueRetryResult{QueueItemID: queueItemID, Action: "already_available"}, nil
	}
	if err := s.repo.ClearDispatchBackoff(ctx, target.LibraryItemID); err != nil {
		return QueueRetryResult{}, err
	}
	if target.SelectedReleaseID != nil {
		summary, err := s.repo.GetSelectedReleaseSummary(ctx, *target.SelectedReleaseID)
		if err != nil {
			return QueueRetryResult{}, err
		}
		if summary.FailureCount > 0 {
			if alternative, err := s.repo.PromoteAlternativeRetryCandidate(ctx, target.LibraryItemID, summary.ReleaseCandidateID); err != nil {
				return QueueRetryResult{}, err
			} else if alternative != nil {
				selectedReleaseID, err := s.fetchAndImportSelectedRelease(ctx, alternative.SelectedReleaseID)
				if err != nil {
					return QueueRetryResult{}, err
				}
				return QueueRetryResult{
					QueueItemID:       queueItemID,
					Action:            "retried_alternative_candidate",
					SelectedReleaseID: selectedReleaseID,
				}, nil
			}
		}
		if strings.TrimSpace(summary.ExternalURL) == "" {
			selectedReleaseID, err := s.retrySelectedReleaseFromStoredNZB(ctx, summary, 0)
			if err != nil {
				return QueueRetryResult{}, err
			}
			return QueueRetryResult{
				QueueItemID:       queueItemID,
				Action:            "retried_stored_nzb",
				SelectedReleaseID: selectedReleaseID,
			}, nil
		}
		selectedReleaseID, err := s.fetchAndImportSelectedRelease(ctx, *target.SelectedReleaseID)
		if err != nil {
			return QueueRetryResult{}, err
		}
		return QueueRetryResult{
			QueueItemID:       queueItemID,
			Action:            "retried_selected_release",
			SelectedReleaseID: selectedReleaseID,
		}, nil
	}
	if existing, err := s.repo.PromoteBestRetryCandidate(ctx, target.LibraryItemID); err != nil {
		return QueueRetryResult{}, err
	} else if existing != nil {
		selectedReleaseID, err := s.fetchAndImportSelectedRelease(ctx, existing.SelectedReleaseID)
		if err != nil {
			return QueueRetryResult{}, err
		}
		return QueueRetryResult{
			QueueItemID:       queueItemID,
			Action:            "retried_existing_candidate",
			SelectedReleaseID: selectedReleaseID,
		}, nil
	}
	search, err := s.SearchLibrary(ctx, target.LibraryItemID)
	if err != nil {
		return QueueRetryResult{}, err
	}
	return QueueRetryResult{
		QueueItemID:        queueItemID,
		Action:             "researched_library_item",
		SelectedReleaseID:  search.SelectedReleaseID,
		SearchCandidateCnt: search.CandidateCount,
	}, nil
}

// PauseQueueItem puts a single queue item on hold: any in-flight fetch for
// its currently selected release is cancelled immediately, its selection is
// cleared, and it's excluded from every automatic scan (pending search,
// failed retry, upgrade check) until ResumeQueueItem is called. Resuming
// re-fetches from scratch -- cancelling mid-fetch discards whatever partial
// data was in flight, there is no persisted resume point.
func (s *Service) PauseQueueItem(ctx context.Context, queueItemID int64) error {
	selectedReleaseID, err := s.repo.PauseQueueItem(ctx, queueItemID)
	if err != nil {
		return err
	}
	if selectedReleaseID != 0 {
		s.downloader.cancel(selectedReleaseID)
	}
	return nil
}

// ResumeQueueItem clears a queue item's on_hold flag so it re-enters the
// normal search/select/fetch cycle.
func (s *Service) ResumeQueueItem(ctx context.Context, queueItemID int64) error {
	return s.repo.ResumeQueueItem(ctx, queueItemID)
}

// ManageQueueItem applies a user-requested queue action (remove,
// remove-and-blocklist, or remove-blocklist-and-search) to a single queue
// item, loading the current queue policy settings to determine the
// blocklist TTL.
func (s *Service) ManageQueueItem(ctx context.Context, queueItemID int64, action string) (QueueManageResult, error) {
	settings := policy.DefaultSettings()
	if s.queuePolicy != nil {
		if loaded, loadErr := s.queuePolicy.Settings(ctx); loadErr == nil {
			settings = loaded
		}
	}
	return s.manageQueueItemWithSettings(ctx, queueItemID, action, settings)
}

// manageQueueItemWithSettings is ManageQueueItem's implementation, taking
// already-loaded policy settings so bulk callers (ManageQueueItems,
// ManageFailedQueue) load them once per call instead of once per item.
func (s *Service) manageQueueItemWithSettings(ctx context.Context, queueItemID int64, action string, settings policy.Settings) (QueueManageResult, error) {
	target, err := s.repo.GetQueueRetryTarget(ctx, queueItemID)
	if err != nil {
		return QueueManageResult{}, err
	}
	switch strings.TrimSpace(action) {
	case string(policy.QueueActionRemove):
		if err := s.repo.ClearQueueSelectedRelease(ctx, queueItemID); err != nil {
			return QueueManageResult{}, err
		}
		return QueueManageResult{QueueItemID: queueItemID, Action: string(policy.QueueActionRemove)}, nil
	case string(policy.QueueActionRemoveAndBlocklist):
		if err := s.repo.BlocklistQueueSelectedRelease(ctx, queueItemID, "manual_reject", settings.BlocklistTTLDays); err != nil {
			return QueueManageResult{}, err
		}
		// ResetLibraryItem, not the bare ClearQueueSelectedRelease this used to
		// call: blocklisting is reachable against a queue item in ANY state,
		// including one that's currently `available` (e.g. the details page's
		// per-episode "blocklist bad release" action) -- see the sibling
		// QueueActionRemoveBlocklistAndSearch case below for why
		// ClearQueueSelectedRelease alone is unsafe for that case.
		if err := s.ResetLibraryItem(ctx, target.LibraryItemID); err != nil {
			return QueueManageResult{}, err
		}
		return QueueManageResult{QueueItemID: queueItemID, Action: string(policy.QueueActionRemoveAndBlocklist)}, nil
	case string(policy.QueueActionRemoveBlocklistAndSearch):
		if err := s.repo.BlocklistQueueSelectedRelease(ctx, queueItemID, "manual_reject", settings.BlocklistTTLDays); err != nil {
			return QueueManageResult{}, err
		}
		// ResetLibraryItem (symlink cleanup + ResetLibraryItemState), not the
		// bare ClearQueueSelectedRelease this used to call. Confirmed live
		// (2026-08-23): this action is reachable against a queue item that is
		// currently `state='available'` (a published, currently-playing
		// episode whose release a health check or the user has just found to
		// be bad) -- ClearQueueSelectedRelease only deletes the DB
		// selected_releases/virtual_files/symlink_publications rows (cascade),
		// it never calls os.Remove on the actual filesystem symlink, and it
		// deliberately leaves queue_items.state and library_items.available
		// untouched "so the item can be re-dispatched by the normal retry
		// loop" -- correct for an already-failed item (nothing published to
		// clean up), wrong for an available one: the on-disk symlink is left
		// dangling (pointing at now-deleted backing data) while
		// library_items.available still reports true, until either the
		// search below republishes over the same path or the 30-minute
		// ResetOrphanedAvailableItems sweep notices and cleans up. It also
		// meant the immediately-following SearchLibrary call still saw an
		// existing selection reference get raced by GetLatestSelectedReleaseSummaryByLibraryItem
		// inconsistently depending on timing. ResetLibraryItem removes the
		// symlink synchronously, marks available=false honestly, and fully
		// clears the selection before the search below runs -- for an
		// already-failed item (the only case this action was reachable for
		// before), DeleteSymlinkPublicationsForLibraryItem is simply a no-op
		// (no symlink exists yet), so behavior is unchanged there.
		if err := s.ResetLibraryItem(ctx, target.LibraryItemID); err != nil {
			return QueueManageResult{}, err
		}
		search, err := s.SearchLibrary(ctx, target.LibraryItemID)
		if err != nil {
			return QueueManageResult{}, err
		}
		return QueueManageResult{
			QueueItemID:        queueItemID,
			Action:             string(policy.QueueActionRemoveBlocklistAndSearch),
			SelectedReleaseID:  search.SelectedReleaseID,
			SearchCandidateCnt: search.CandidateCount,
		}, nil
	default:
		return QueueManageResult{}, fmt.Errorf("unsupported queue action: %q", action)
	}
}

// ManageFailedQueue applies action to every currently failed queue item
// (bounded by the indexer's release grace period), delegating the per-item
// work to ManageQueueItems.
func (s *Service) ManageFailedQueue(ctx context.Context, action string) (BulkQueueRetryResult, error) {
	targets, err := s.repo.ListFailedQueueRetryTargets(ctx, 0, s.indexerLimits.ReleaseGraceHours)
	if err != nil {
		return BulkQueueRetryResult{}, err
	}
	ids := make([]int64, len(targets))
	for i, target := range targets {
		ids[i] = target.QueueItemID
	}
	return s.ManageQueueItems(ctx, ids, action)
}

// ManageQueueItems applies action to each of queueItemIDs, loading the queue
// policy settings once for the whole batch rather than once per item. Each
// item's outcome is tracked independently -- one item's failure does not
// abort the batch.
func (s *Service) ManageQueueItems(ctx context.Context, queueItemIDs []int64, action string) (BulkQueueRetryResult, error) {
	settings := policy.DefaultSettings()
	if s.queuePolicy != nil {
		if loaded, loadErr := s.queuePolicy.Settings(ctx); loadErr == nil {
			settings = loaded
		}
	}
	result := BulkQueueRetryResult{Processed: len(queueItemIDs)}
	for _, queueItemID := range queueItemIDs {
		// This is reachable synchronously from POST /api/queue/bulk-action
		// (r.Context()), so ctx can end early either from the caller's own
		// deadline or the HTTP client/an intervening proxy giving up on a
		// large batch. Once that happens, stop STARTING new work -- same
		// guard as RetryFailedQueue/SearchRecentPending -- rather than
		// marking every remaining item Failed for a reason that has nothing
		// to do with the item itself.
		if ctx.Err() != nil {
			break
		}
		result.ProcessedQueues = append(result.ProcessedQueues, queueItemID)
		// Same class of bug already fixed in RetryFailedQueue/
		// SearchRecentPending: sharing ctx across every item in this loop
		// means one slow item (queueActionRemoveBlocklistAndSearch calls
		// SearchLibrary, a real indexer round-trip + ranking) can exhaust
		// the batch deadline mid-search and take every remaining item down
		// with it, each surfacing the same soft "context canceled" failure.
		// Each item gets its own budget, detached from ctx, matching
		// RetryFailedQueue's identical perItemRetryBudget for the same
		// SearchLibrary-shaped work.
		itemCtx, cancel := context.WithTimeout(context.Background(), perItemRetryBudget)
		item, err := s.manageQueueItemWithSettings(itemCtx, queueItemID, action, settings)
		cancel()
		if err != nil {
			result.Failed++
			result.FailedQueues = append(result.FailedQueues, queueItemID)
			continue
		}
		if item.Action == string(policy.QueueActionRemoveBlocklistAndSearch) {
			if item.SelectedReleaseID != nil || item.SearchCandidateCnt > 0 {
				result.Retried++
			}
			continue
		}
		result.Retried++
	}
	return result, nil
}

// UpgradeSearchResult reports the outcome of a SearchUpgrades pass.
type UpgradeSearchResult struct {
	Checked  int `json:"checked"`
	Upgraded int `json:"upgraded"`
	Failed   int `json:"failed"`
}

// SearchUpgrades re-searches library items whose quality profile has
// allow_upgrade=true and that are currently in state 'available'. If a
// higher-scored release is found it replaces the existing one.
func (s *Service) SearchUpgrades(ctx context.Context) (UpgradeSearchResult, error) {
	items, err := s.repo.ListUpgradableLibraryItems(ctx)
	if err != nil {
		return UpgradeSearchResult{}, err
	}
	result := UpgradeSearchResult{Checked: len(items)}
	for _, libraryItemID := range items {
		// O-05: skip if another goroutine (a manual search, backlog_search,
		// or queue_housekeeping retry) is already searching/selecting for
		// this item -- the same per-item guard SearchLibrary uses. Without
		// it, this upgrade search's ReplaceSearchCandidates+fetch cycle
		// could race one of those, each independently selecting and
		// fetching a different candidate's URL for the same library item.
		if _, loaded := s.searchInflight.LoadOrStore(libraryItemID, struct{}{}); loaded {
			continue
		}
		res, err := s.searchLibraryOnceWithMode(ctx, libraryItemID, true)
		s.searchInflight.Delete(libraryItemID)
		// Record search time regardless of outcome so ListUpgradableLibraryItems'
		// oldest-first ordering rotates through the whole eligible set across
		// runs instead of reprocessing the same batch every cycle.
		_ = s.repo.TouchQueueItemSearched(ctx, libraryItemID)
		if err != nil {
			s.logger.Warn().Int64("libraryItemId", libraryItemID).Err(err).Msg("upgrade search failed")
			result.Failed++
			continue
		}
		if res.SelectedReleaseID != nil {
			result.Upgraded++
		}
	}
	return result, nil
}

// parseCandidate converts a raw Hydra search result into a ranking.Candidate,
// detecting resolution/source/codec/language/release-group from the title
// text and looking up the indexer's configured policy score.
func parseCandidate(item hydra.SearchResult, history database.CandidateHistory, effectiveFailureCount int, degraded bool, indexerPolicies map[string]int) ranking.Candidate {
	titleLower := strings.ToLower(item.Title)
	policyScore := 0
	if indexerPolicies != nil {
		policyScore = indexerPolicies[item.Indexer]
	}
	return ranking.Candidate{
		Title:              item.Title,
		SizeBytes:          item.SizeBytes,
		Resolution:         detectResolution(titleLower),
		Source:             detectSource(titleLower),
		Codec:              detectOne(titleLower, "x265", "h265", "x264", "h264", "av1"),
		Language:           detectLanguage(titleLower),
		Indexer:            item.Indexer,
		ReleaseGroup:       detectReleaseGroup(item.Title),
		UploadedAt:         item.PublishedAt,
		FailureCount:       effectiveFailureCount,
		Degraded:           degraded,
		Grabs:              item.Grabs,
		IndexerScore:       item.IndexerScore,
		IndexerPolicyScore: policyScore,
	}
}

// SetDefaultProfileNames configures which quality profile names are used for
// movies and TV episodes. Call this once at startup from the app config.
func (s *Service) SetDefaultProfileNames(movie, tv string) {
	s.movieProfileName = movie
	s.tvProfileName = tv
}

// profilePreferencesForItem returns the ranking preferences for a specific
// library item, using its per-item profile override if set, falling back to
// the media-type default.
func (s *Service) profilePreferencesForItem(ctx context.Context, libraryItemID int64, mediaType string) ranking.Preferences {
	if libraryItemID > 0 {
		if p, err := s.repo.GetLibraryItemQualityProfile(ctx, libraryItemID); err == nil && p != nil {
			return s.preferencesFromProfile(ctx, *p, mediaType)
		}
	}
	return s.defaultProfilePreferences(ctx, mediaType)
}

// defaultProfilePreferences returns the ranking preferences for the given
// media type ("movie" or "episode"). Results are cached for 5 minutes.
func (s *Service) defaultProfilePreferences(ctx context.Context, mediaType string) ranking.Preferences {
	if s == nil || s.repo == nil {
		return ranking.Preferences{RejectCam: true}
	}
	const cacheTTL = 5 * time.Minute

	s.profileCacheMu.Lock()
	if s.profileCacheAt == nil {
		s.profileCacheAt = make(map[string]time.Time)
		s.profileCachedPrefs = make(map[string]ranking.Preferences)
	}
	if time.Since(s.profileCacheAt[mediaType]) < cacheTTL {
		prefs := s.profileCachedPrefs[mediaType]
		s.profileCacheMu.Unlock()
		return prefs
	}
	s.profileCacheMu.Unlock()

	// Pick the configured profile name for this media type.
	name := s.movieProfileName
	if mediaType == "episode" && s.tvProfileName != "" {
		name = s.tvProfileName
	}

	var profile database.QualityProfile
	var err error
	if name != "" {
		profile, err = s.repo.GetQualityProfileByName(ctx, name)
	}
	if err != nil || name == "" {
		profile, err = s.repo.GetDefaultQualityProfile(ctx)
	}
	if err != nil {
		return ranking.Preferences{RejectCam: true}
	}

	prefs := s.preferencesFromProfile(ctx, profile, mediaType)

	s.profileCacheMu.Lock()
	s.profileCachedPrefs[mediaType] = prefs
	s.profileCacheAt[mediaType] = time.Now()
	s.profileCacheMu.Unlock()
	return prefs
}

// preferencesFromProfile converts a stored quality profile into ranking
// preferences, adding the global custom formats, block rules and per-tier
// size limits that every search applies on top of the profile itself.
func (s *Service) preferencesFromProfile(ctx context.Context, p database.QualityProfile, mediaType string) ranking.Preferences {
	return ranking.Preferences{
		Resolutions:                     append([]string(nil), p.Resolutions...),
		Sources:                         append([]string(nil), p.Sources...),
		Codecs:                          append([]string(nil), p.Codecs...),
		Languages:                       append([]string(nil), p.Languages...),
		AudioFormats:                    append([]string(nil), p.AudioFormats...),
		HdrFormats:                      append([]string(nil), p.HdrFormats...),
		ExcludePatterns:                 append([]string(nil), p.ExcludePatterns...),
		PreferProper:                    p.PreferProper,
		PreferRepack:                    p.PreferRepack,
		RejectCam:                       p.RejectCam,
		MinimumUpgradeCustomFormatScore: p.MinimumUpgradeCustomFormatScore,
		MinMBPerMinute:                  p.MinMBPerMinute,
		MaxMBPerMinute:                  p.MaxMBPerMinute,
		TierMBPerMinuteLimits:           s.loadTierSizeLimits(ctx, mediaType),
		MinimumAgeHours:                 p.MinimumAgeHours,
		CutoffResolution:                p.CutoffResolution,
		CustomFormats:                   s.loadCustomFormats(ctx),
		BlockRules:                      s.loadBlockRules(ctx),
	}
}

// loadTierSizeLimits returns a map from resolution → [minMB, maxMB] built from
// the quality_definitions table. Results are cached for 5 minutes (O-04).
func (s *Service) loadTierSizeLimits(ctx context.Context, mediaType string) map[string][2]int {
	const cacheTTL = 5 * time.Minute
	s.profileCacheMu.Lock()
	if s.tierSizeCache != nil {
		if at, ok := s.tierSizeCacheAt[mediaType]; ok && time.Since(at) < cacheTTL {
			cached := s.tierSizeCache[mediaType]
			s.profileCacheMu.Unlock()
			return cached
		}
	}
	s.profileCacheMu.Unlock()

	defs, err := s.repo.ListQualityDefinitions(ctx)
	if err != nil || len(defs) == 0 {
		return nil
	}
	// Map DB quality keys (no dashes) to resolution strings used in ranking.
	keyToResolution := map[string]string{
		"bluray2160p": "2160p", "webdl2160p": "2160p", "webrip2160p": "2160p", "hdtv2160p": "2160p",
		"bluray1080p": "1080p", "webdl1080p": "1080p", "webrip1080p": "1080p", "hdtv1080p": "1080p",
		"bluray720p": "720p", "webdl720p": "720p", "webrip720p": "720p", "hdtv720p": "720p",
		"dvd": "576p", "sdtv": "480p",
		// Remux gets its own "<resolution>-remux" bucket, not merged into the
		// plain resolution bucket above -- see rejectBySize's comment. A
		// remux's real max (~1000 MB/min) is many times looser than
		// WEB-DL/BluRay's (~130-155) at the same resolution; merging them
		// would either wrongly reject real remuxes (tight bucket wins) or
		// silently let oversized non-remux releases through (loose bucket
		// wins), depending on which happened to be inserted/compared last.
		"remux1080p": "1080p-remux", "remux2160p": "2160p-remux",
	}
	out := make(map[string][2]int)
	for _, d := range defs {
		if d.MediaType != mediaType {
			continue
		}
		if d.MinMBPerMinute == 0 && d.MaxMBPerMinute == 0 {
			continue
		}
		res, ok := keyToResolution[d.QualityKey]
		if !ok {
			continue
		}
		existing := out[res]
		if d.MinMBPerMinute > 0 && (existing[0] == 0 || d.MinMBPerMinute < existing[0]) {
			existing[0] = d.MinMBPerMinute
		}
		if d.MaxMBPerMinute > 0 && d.MaxMBPerMinute > existing[1] {
			existing[1] = d.MaxMBPerMinute
		}
		out[res] = existing
	}
	var result map[string][2]int
	if len(out) > 0 {
		result = out
	}

	s.profileCacheMu.Lock()
	if s.tierSizeCache == nil {
		s.tierSizeCache = make(map[string]map[string][2]int)
		s.tierSizeCacheAt = make(map[string]time.Time)
	}
	s.tierSizeCache[mediaType] = result
	s.tierSizeCacheAt[mediaType] = time.Now()
	s.profileCacheMu.Unlock()

	return result
}

// loadCustomFormats fetches custom formats from the DB and converts them to
// ranking.CustomFormat values. Results are cached for 5 minutes (O-04).
func (s *Service) loadCustomFormats(ctx context.Context) []ranking.CustomFormat {
	if s == nil || s.repo == nil {
		return nil
	}
	const cacheTTL = 5 * time.Minute
	s.profileCacheMu.Lock()
	if s.customFormatsCache != nil && time.Since(s.customFormatsCacheAt) < cacheTTL {
		out := make([]ranking.CustomFormat, len(s.customFormatsCache))
		copy(out, s.customFormatsCache)
		s.profileCacheMu.Unlock()
		return out
	}
	s.profileCacheMu.Unlock()

	dbFormats, err := s.repo.ListCustomFormats(ctx)
	if err != nil || len(dbFormats) == 0 {
		return nil
	}
	out := make([]ranking.CustomFormat, len(dbFormats))
	for i, f := range dbFormats {
		out[i] = ranking.CustomFormat{
			Name:    f.Name,
			Pattern: f.Pattern,
			Score:   f.Score,
			Enabled: f.Enabled,
			Source:  f.Source,
		}
	}

	cached := make([]ranking.CustomFormat, len(out))
	copy(cached, out)
	s.profileCacheMu.Lock()
	s.customFormatsCache = cached
	s.customFormatsCacheAt = time.Now()
	s.profileCacheMu.Unlock()

	return out
}

// loadBlockRules fetches release block rules from the DB and converts them to
// ranking.BlockRule values. Results are cached for 5 minutes (O-04).
func (s *Service) loadBlockRules(ctx context.Context) []ranking.BlockRule {
	if s == nil || s.repo == nil {
		return nil
	}
	const cacheTTL = 5 * time.Minute
	s.profileCacheMu.Lock()
	if s.blockRulesCache != nil && time.Since(s.blockRulesCacheAt) < cacheTTL {
		out := make([]ranking.BlockRule, len(s.blockRulesCache))
		copy(out, s.blockRulesCache)
		s.profileCacheMu.Unlock()
		return out
	}
	s.profileCacheMu.Unlock()

	dbRules, err := s.repo.ListReleaseBlockRules(ctx)
	if err != nil || len(dbRules) == 0 {
		return nil
	}
	out := make([]ranking.BlockRule, len(dbRules))
	for i, r := range dbRules {
		out[i] = ranking.BlockRule{
			ID:           r.ID,
			Type:         r.Type,
			Pattern:      r.Pattern,
			MediaType:    r.MediaType,
			Action:       r.Action,
			ScorePenalty: r.ScorePenalty,
			Enabled:      r.Enabled,
			Source:       r.Source,
			Note:         r.Note,
		}
	}

	cached := make([]ranking.BlockRule, len(out))
	copy(cached, out)
	s.profileCacheMu.Lock()
	s.blockRulesCache = cached
	s.blockRulesCacheAt = time.Now()
	s.profileCacheMu.Unlock()

	return out
}

// loadIndexerPolicyMap fetches the enabled indexer policy score modifiers.
// Results are cached for 5 minutes (O-04). Returns nil on error.
// indexerReliabilityAdjustment penalises an indexer whose grabs failed
// more than 15% of the time over at least 10 grabs: up to -100 points
// (about the gap between two resolution tiers) at a 35% success rate or
// worse, nothing for a reliable one.
func indexerReliabilityAdjustment(st database.IndexerStat) int {
	const minGrabs, target = 10, 0.85
	if st.Grabs < minGrabs || st.SuccessRate >= target {
		return 0
	}
	return -min(100, int((target-st.SuccessRate)*200+0.5))
}

func (s *Service) loadIndexerPolicyMap(ctx context.Context) map[string]int {
	if s == nil || s.repo == nil {
		return nil
	}
	const cacheTTL = 5 * time.Minute
	s.profileCacheMu.Lock()
	if s.indexerPolicyCache != nil && time.Since(s.indexerPolicyCacheAt) < cacheTTL {
		out := make(map[string]int, len(s.indexerPolicyCache))
		for k, v := range s.indexerPolicyCache {
			out[k] = v
		}
		s.profileCacheMu.Unlock()
		return out
	}
	s.profileCacheMu.Unlock()

	m, err := s.repo.LoadIndexerPolicyMap(ctx)
	if err != nil {
		return nil
	}
	if m == nil {
		m = map[string]int{}
	}
	// On top of the manual per-indexer score modifier, indexers whose grabs
	// keep failing (broken, incomplete or fake releases) are ranked down
	// automatically, based on the last 30 days.
	if sr, ok := s.repo.(interface {
		ListIndexerStats(ctx context.Context, days int) ([]database.IndexerStat, error)
	}); ok {
		if stats, err := sr.ListIndexerStats(ctx, 30); err == nil {
			for _, st := range stats {
				m[st.Indexer] += indexerReliabilityAdjustment(st)
			}
		}
	}

	cached := make(map[string]int, len(m))
	for k, v := range m {
		cached[k] = v
	}
	s.profileCacheMu.Lock()
	s.indexerPolicyCache = cached
	s.indexerPolicyCacheAt = time.Now()
	s.profileCacheMu.Unlock()

	return m
}

// ImportNZBFromPush imports an NZB file received via the SABnzbd-compatible API
// (pushed by Radarr/Sonarr). It bypasses the search/ranking pipeline and
// immediately starts the import → preflight → publish sequence asynchronously.
// Returns the nzo_id (e.g. "item-42") that Radarr/Sonarr use to poll status.
func (s *Service) ImportNZBFromPush(ctx context.Context, src io.Reader, filename, mediaType string) (string, error) {
	limit := s.pushNZBUploadLimit
	if limit <= 0 {
		limit = config.DefaultNZBUploadLimitBytes
	}
	content, err := io.ReadAll(io.LimitReader(src, limit+1))
	if err != nil {
		return "", fmt.Errorf("read nzb: %w", err)
	}
	if err := nzb.ValidateUploadLimit(int64(len(content)), limit); err != nil {
		return "", err
	}
	idempotencyKey := sabPushIdempotencyKey(content, mediaType)
	imported, err := nzb.BuildImportedNZB(filename, content, idempotencyKey, "")
	if err != nil {
		return "", fmt.Errorf("parse nzb: %w", err)
	}
	imported.MediaType = mediaType

	select {
	case s.importSem <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	semReleased := false
	defer func() {
		if !semReleased {
			<-s.importSem
		}
	}()
	item, created, err := s.createSABPushImport(ctx, imported)
	<-s.importSem
	semReleased = true
	if err != nil {
		return "", fmt.Errorf("create imported nzb: %w", err)
	}
	if !created {
		return fmt.Sprintf("item-%d", item.LibraryItemID), nil
	}

	current, err := s.repo.GetSelectedReleaseSummary(ctx, *item.SelectedRelease)
	if err != nil {
		return "", fmt.Errorf("get release summary: %w", err)
	}
	go func() {
		defer observability.Recover("sabnzbd-push-import")
		// 10m ceiling: generous relative to preflightChecker's own internal 5m
		// timeout (app.go) so this doesn't truncate a legitimate preflight run,
		// while still bounding the whole chain -- every sibling fire-and-forget
		// goroutine in this file wraps context.Background() in a timeout; this
		// was the one exception, left fully unbounded.
		bgCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		if err := s.repo.SetImportedNZBIndexed(bgCtx, item.QueueItemID); err != nil {
			s.logger.Error().Err(err).Int64("queueItemId", item.QueueItemID).Msg("sabnzbd: SetImportedNZBIndexed failed")
			return
		}
		item.State = database.QueuePreflight
		if s.preflightChecker != nil {
			if err := s.preflightChecker(bgCtx, item); err != nil {
				if shouldIgnorePreflightFailure(err) {
					s.logger.Info().Err(err).Int64("srId", current.SelectedReleaseID).Msg("sabnzbd preflight advisory only; continuing publish")
				} else {
					if _, promoteErr := s.promoteNextAfterFailure(bgCtx, current, err.Error()); promoteErr != nil {
						s.logger.Error().Err(promoteErr).Msg("sabnzbd: promoteNextAfterFailure failed (preflight)")
					}
					return
				}
			}
		}
		updated, lookupErr := s.repo.GetSelectedReleaseSummary(bgCtx, current.SelectedReleaseID)
		if lookupErr == nil && updated.VirtualFileCount == 0 {
			if _, promoteErr := s.promoteNextAfterFailure(bgCtx, current, zeroVirtualFilesReason(updated.ArchiveRejects)); promoteErr != nil {
				s.logger.Error().Err(promoteErr).Msg("sabnzbd: promoteNextAfterFailure failed (no files)")
			}
			return
		}
		if publisher, ok := s.repo.(interface {
			MarkQueueItemPublishing(context.Context, int64) error
		}); ok {
			if err := publisher.MarkQueueItemPublishing(bgCtx, item.QueueItemID); err != nil {
				if _, promoteErr := s.promoteNextAfterFailure(bgCtx, current, err.Error()); promoteErr != nil {
					s.logger.Error().Err(promoteErr).Msg("sabnzbd: promoteNextAfterFailure failed (publishing state)")
				}
				return
			}
			item.State = database.QueuePublishing
		}
		if s.postImportHook != nil {
			if err := s.postImportHook(bgCtx, item); err != nil {
				if _, promoteErr := s.promoteNextAfterFailure(bgCtx, current, err.Error()); promoteErr != nil {
					s.logger.Error().Err(promoteErr).Msg("sabnzbd: promoteNextAfterFailure failed (post-import)")
				}
			}
		}
	}()

	return fmt.Sprintf("item-%d", item.LibraryItemID), nil
}

type importedNZBIfAbsentCreator interface {
	CreateImportedNZBIfAbsent(ctx context.Context, imported database.ImportedNZB) (database.QueueSnapshot, bool, error)
}

func (s *Service) createSABPushImport(ctx context.Context, imported database.ImportedNZB) (database.QueueSnapshot, bool, error) {
	if creator, ok := s.repo.(importedNZBIfAbsentCreator); ok {
		return creator.CreateImportedNZBIfAbsent(ctx, imported)
	}
	item, err := s.repo.CreateImportedNZB(ctx, imported)
	return item, true, err
}

func sabPushIdempotencyKey(content []byte, mediaType string) string {
	digest := sha256.Sum256(content)
	scope := strings.ToLower(strings.TrimSpace(mediaType))
	if scope == "" {
		scope = "unknown"
	}
	return fmt.Sprintf("sabnzbd-push:%s:%x", scope, digest)
}

// reUHDToken matches a standalone "4k" or "uhd" token: many 2160p releases
// are named "...UHD.BluRay..." or "...4K.HDR..." without "2160p".
var reUHDToken = regexp.MustCompile(`(^|[^a-z0-9])(4k|uhd)([^a-z0-9]|$)`)

// detectResolution returns the resolution token in a lowercased release
// title. An explicit "2160p"/"1080p"/... always wins; "4k"/"uhd" only counts
// when no explicit resolution is present.
func detectResolution(titleLower string) string {
	if r := detectOne(titleLower, "2160p", "1080p", "720p", "576p", "480p"); r != "" {
		return r
	}
	if reUHDToken.MatchString(titleLower) {
		return "2160p"
	}
	return ""
}

// reCamSourceToken matches cam-type source tokens only as whole words, so
// "ghosts" or "watch" no longer parse as a "ts"/"tc" (telesync/telecine)
// source and lose their WEB/streaming-service source score.
var reCamSourceToken = regexp.MustCompile(`(?:^|[^a-z0-9])(camrip|hdcam|cam|telesync|telecine|ts|tc)(?:[^a-z0-9]|$)`)

// detectSource returns the release source parsed from a lowercased title.
func detectSource(titleLower string) string {
	if src := detectOne(titleLower, "web-dl", "webrip", "bluray", "remux", "hdtv"); src != "" {
		return src
	}
	if m := reCamSourceToken.FindStringSubmatch(titleLower); m != nil {
		return m[1]
	}
	return ""
}

func detectOne(title string, options ...string) string {
	for _, option := range options {
		if strings.Contains(title, option) {
			return option
		}
	}
	return ""
}

func detectLanguage(title string) string {
	switch {
	case strings.Contains(title, ".nl.") || strings.Contains(title, " dutch"):
		return "nl"
	case strings.Contains(title, " multi") || strings.Contains(title, ".multi."):
		return "multi"
	case strings.Contains(title, " german") || strings.Contains(title, ".ger.") || strings.Contains(title, " french") || strings.Contains(title, " truefrench") || strings.Contains(title, ".vostfr.") || strings.Contains(title, " spanish") || strings.Contains(title, " latino") || strings.Contains(title, " italian"):
		return "foreign"
	case strings.Contains(title, ".en.") || strings.Contains(title, " english"):
		return "en"
	default:
		return "unknown"
	}
}

func detectReleaseGroup(title string) string {
	if idx := strings.LastIndex(title, "-"); idx >= 0 && idx < len(title)-1 {
		return strings.TrimSpace(title[idx+1:])
	}
	return ""
}

// HTTPNZBFetcher downloads NZB files, normally through whatever client is
// privacy-routed (Client), except for indexers listed in ExcludedIndexers
// (matched case-insensitively against a release candidate's IndexerName),
// which always use DirectClient regardless of the active privacy mode --
// e.g. a private, already-trusted indexer the user doesn't want routed.
//
// It also always uses DirectClient when the fetch URL's host matches the
// configured NZBHydra2 host (see SetLocalHost). Some NZBHydra2 setups proxy
// the actual NZB file through NZBHydra2 itself rather than handing back a
// link straight to the real indexer -- in that case the "getnzb" URL points
// at the same self-hosted, almost-always-LAN NZBHydra2 instance that search
// traffic is already deliberately excluded from privacy routing for (see
// app.go), and routing it through WireGuard breaks connectivity the same
// way (confirmed live: getnzb fetches to a LAN NZBHydra2 host timed out
// under WireGuard with "context deadline exceeded" on every download).
type HTTPNZBFetcher struct {
	Client       *http.Client
	DirectClient *http.Client

	excludedIndexers atomic.Pointer[map[string]struct{}]
	localHost        atomic.Pointer[string]
}

// NewHTTPNZBFetcher builds a fetcher. Either client may be nil; Fetch falls
// back to prepareNZBHTTPClient's own default in that case.
func NewHTTPNZBFetcher(client, directClient *http.Client) *HTTPNZBFetcher {
	return &HTTPNZBFetcher{Client: client, DirectClient: directClient}
}

// SetExcludedIndexers updates, live, which indexer names always bypass
// privacy routing for NZB downloads. Safe to call concurrently with Fetch.
func (f *HTTPNZBFetcher) SetExcludedIndexers(names []string) {
	set := make(map[string]struct{}, len(names))
	for _, n := range names {
		n = strings.ToLower(strings.TrimSpace(n))
		if n != "" {
			set[n] = struct{}{}
		}
	}
	f.excludedIndexers.Store(&set)
}

// SetLocalHost updates, live, the host (host:port or bare host, matched
// case-insensitively against the fetch URL's host) that always bypasses
// privacy routing for NZB downloads -- normally the configured NZBHydra2
// host. Safe to call concurrently with Fetch. An empty host clears the
// bypass.
func (f *HTTPNZBFetcher) SetLocalHost(host string) {
	host = strings.ToLower(strings.TrimSpace(host))
	f.localHost.Store(&host)
}

// clientFor selects the HTTP client for a fetch to targetHost from
// indexerName, honoring both the live SetExcludedIndexers configuration
// (excluded indexers always use DirectClient) and SetLocalHost (a fetch
// URL host matching the configured NZBHydra2 host always uses DirectClient,
// regardless of indexerName).
func (f *HTTPNZBFetcher) clientFor(indexerName, targetHost string) *http.Client {
	if f.DirectClient != nil {
		if host := f.localHost.Load(); host != nil && *host != "" && strings.EqualFold(*host, targetHost) {
			// Only NZBHydra2 itself is reached directly. Hydra can answer
			// with a redirect to the real indexer; with the whole request
			// on the direct client that hop went out over the real IP.
			// Routing per request keeps every other host on the privacy
			// route, redirects included.
			if f.Client == nil {
				return f.DirectClient
			}
			routed := *f.DirectClient
			routed.Transport = hostRoutedTransport{
				localHost: *host,
				direct:    transportOf(f.DirectClient),
				protected: transportOf(f.Client),
			}
			return &routed
		}
		if set := f.excludedIndexers.Load(); set != nil {
			if _, excluded := (*set)[strings.ToLower(strings.TrimSpace(indexerName))]; excluded {
				return f.DirectClient
			}
		}
	}
	return f.Client
}

// hostRoutedTransport sends requests for localHost over direct and every
// other host over protected.
type hostRoutedTransport struct {
	localHost         string
	direct, protected http.RoundTripper
}

func (t hostRoutedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.EqualFold(req.URL.Host, t.localHost) {
		return t.direct.RoundTrip(req)
	}
	return t.protected.RoundTrip(req)
}

func transportOf(c *http.Client) http.RoundTripper {
	if c != nil && c.Transport != nil {
		return c.Transport
	}
	return http.DefaultTransport
}

// nzbFetchInterval enforces a minimum gap between NZB downloads to prevent
// burst floods. Radarr/Sonarr cap indexer grabs at 2/sec; we use a simpler
// fixed interval of 2 seconds between any two NZB fetches.
var (
	nzbFetchMu       sync.Mutex
	nzbFetchLastTime time.Time
)

// reManualSearchEpisode matches SxxExx / sxxexx in a manual search query.
var reManualSearchEpisode = regexp.MustCompile(`(?i)s(\d{1,2})e(\d{1,2})`)

// ErrFetchRateLimitWaitCanceled is returned by Fetch when the caller's
// context is done while still queued behind the global 1/sec rate-limit
// gate, before any real network request was even attempted. Deliberately
// distinct from every other Fetch error (network failure, bad status,
// timeout mid-request): a candidate that never got a turn hasn't had
// anything about IT proven bad, so callers must not treat this the same as
// a real fetch failure -- see promoteNextAfterFailureDepth's caller-side
// check for why. Confirmed live (2026-08-12): under enough concurrent
// dispatch load, a bounded per-item context (e.g. RetryFailedQueue's
// 2-minute budget) could expire entirely while queued behind this gate,
// which previously fed straight into promoteNextAfterFailureDepth as a
// generic "context canceled" failure -- burning through a perfectly good
// candidate for a reason that had nothing to do with the release itself,
// on every retry, forever.
var ErrFetchRateLimitWaitCanceled = errors.New("nzb fetch: rate-limit wait canceled before request started")

// Fetch downloads the NZB document at rawURL and returns a filename derived
// from the URL path along with the raw bytes. It enforces a global 1-second
// minimum gap between any two NZB fetches (across all indexers) to avoid
// bursting an indexer's grab-rate limit, sets browser-like headers to reduce
// the chance of an indexer rejecting an obvious script client, and treats a
// 403 following a cross-host redirect as a distinct, more specific error
// (direct indexer download forbidden) rather than a generic status error.
func (f *HTTPNZBFetcher) Fetch(ctx context.Context, rawURL, indexerName string) (string, []byte, error) {
	// Rate-limit NZB fetches globally: wait if less than 2 seconds since last fetch.
	nzbFetchMu.Lock()
	wait := time.Second - time.Since(nzbFetchLastTime) // was 2s; 1s is safe with 5-failure hard cap
	if wait > 0 {
		nzbFetchMu.Unlock()
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return "", nil, ErrFetchRateLimitWaitCanceled
		}
		nzbFetchMu.Lock()
	}
	nzbFetchLastTime = time.Now()
	nzbFetchMu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", nil, err
	}
	client := prepareNZBHTTPClient(f.clientFor(indexerName, req.URL.Host))
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; Drakkar/1.0; +https://github.com/drakkar-media/drakkar)")
	req.Header.Set("Accept", "application/x-nzb,application/xml,text/xml,application/octet-stream,*/*;q=0.9")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Pragma", "no-cache")
	resp, err := client.Do(req)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		initialHost := req.URL.Host
		finalHost := ""
		if resp.Request != nil && resp.Request.URL != nil {
			finalHost = resp.Request.URL.Host
		}
		if resp.StatusCode == http.StatusForbidden && finalHost != "" && !strings.EqualFold(initialHost, finalHost) {
			return "", nil, fmt.Errorf("nzb fetch status 403 after redirect to indexer host %s; direct indexer download was forbidden", finalHost)
		}
		return "", nil, fmt.Errorf("nzb fetch status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", nil, err
	}
	name := path.Base(req.URL.Path)
	if name == "" || name == "." || name == "/" {
		name = "selected.nzb"
	}
	return name, raw, nil
}

// prepareNZBHTTPClient clones base (or builds a 60s-timeout default when nil)
// and configures it for NZB downloads: a cookie jar is attached so
// session/auth cookies survive redirects, and CheckRedirect propagates the
// original request's identifying headers (and a synthesized Referer) to
// every redirect hop, since some indexers reject a redirected request that
// arrives without them. An existing CheckRedirect is preserved and still
// invoked after header propagation; otherwise redirects are capped at 10.
func prepareNZBHTTPClient(base *http.Client) *http.Client {
	if base == nil {
		base = &http.Client{Timeout: 60 * time.Second}
	} else {
		cloned := *base
		base = &cloned
	}
	if base.Jar == nil {
		if jar, err := cookiejar.New(nil); err == nil {
			base.Jar = jar
		}
	}
	prevRedirect := base.CheckRedirect
	base.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 0 {
			prev := via[len(via)-1]
			copyRedirectHeader(req, prev, "User-Agent")
			copyRedirectHeader(req, prev, "Accept")
			copyRedirectHeader(req, prev, "Accept-Language")
			copyRedirectHeader(req, prev, "Cache-Control")
			copyRedirectHeader(req, prev, "Pragma")
			if req.Header.Get("Referer") == "" {
				req.Header.Set("Referer", redirectReferer(prev.URL, req.URL))
			} else if !strings.EqualFold(prev.URL.Host, req.URL.Host) {
				// net/http copies the previous URL as Referer; across hosts
				// that handed NZBHydra2's full link (with its API key) to
				// the indexer.
				req.Header.Set("Referer", redirectReferer(prev.URL, req.URL))
			}
		}
		if prevRedirect != nil {
			return prevRedirect(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return base
}

// redirectReferer is the full previous URL for a same-host redirect and
// only its origin for a cross-host one.
func redirectReferer(prev, next *url.URL) string {
	if strings.EqualFold(prev.Host, next.Host) {
		return prev.String()
	}
	return prev.Scheme + "://" + prev.Host + "/"
}

func copyRedirectHeader(req, prev *http.Request, name string) {
	if req.Header.Get(name) != "" {
		return
	}
	if value := prev.Header.Get(name); value != "" {
		req.Header.Set(name, value)
	}
}

// BackfillMetadataResult summarises a metadata re-enrichment pass.
type BackfillMetadataResult struct {
	ProcessedMovies int `json:"processedMovies"`
	ProcessedShows  int `json:"processedShows"`
	Enriched        int `json:"enriched"`
	Failed          int `json:"failed"`
	Skipped         int `json:"skipped"`
}

type metadataBackfillKey struct {
	mediaType string
	tmdbID    int64
	tvdbID    int64
}

// BackfillMetadata refreshes movies and shows missing optional metadata until
// one provider response succeeds. Successful responses are not retried solely
// because optional upstream fields remain empty; failures remain eligible and
// are counted separately from provider-unavailable skips.
func (s *Service) BackfillMetadata(ctx context.Context) (BackfillMetadataResult, error) {
	if s == nil || s.repo == nil {
		return BackfillMetadataResult{}, fmt.Errorf("metadata repository unavailable")
	}
	targets, err := s.repo.ListMetadataBackfillTargets(ctx)
	if err != nil {
		return BackfillMetadataResult{}, err
	}

	var result BackfillMetadataResult
	seen := make(map[metadataBackfillKey]struct{}, len(targets))
	for _, t := range targets {
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		default:
		}
		key := metadataBackfillKey{mediaType: t.MediaType, tmdbID: t.TMDBID, tvdbID: t.TVDBID}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}

		var enrichErr error
		switch t.MediaType {
		case "movie":
			result.ProcessedMovies++
			enrichErr = s.enrichMovieRequest(ctx, t.LibraryItemID, t.TMDBID)
		case "episode", "tv":
			result.ProcessedShows++
			enrichErr = s.enrichEpisodeRequest(ctx, t.LibraryItemID, t.TMDBID, t.TVDBID, t.EpisodeTitle)
		default:
			enrichErr = fmt.Errorf("unsupported metadata media type %q", t.MediaType)
		}
		if enrichErr == nil {
			result.Enriched++
			continue
		}
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		if errors.Is(enrichErr, errMetadataProviderUnavailable) {
			result.Skipped++
		} else {
			result.Failed++
		}
		if err := s.recordMetadataRefreshIssue(ctx, t.LibraryItemID, t.MediaType, enrichErr); err != nil {
			return result, fmt.Errorf("record metadata refresh outcome for library item %d: %w", t.LibraryItemID, err)
		}
	}
	return result, nil
}

// FillMissingEpisodesResult summarises how many episode items were created.
type FillMissingEpisodesResult struct {
	ShowsProcessed int `json:"showsProcessed"`
	EpisodesFound  int `json:"episodesFound"`
	ItemsCreated   int `json:"itemsCreated"`
	Queued         int `json:"queued"`
}

// PrioritizeTVShowResult reports the outcome of a PrioritizeTVShowMissing
// pass for a single TV show.
type PrioritizeTVShowResult struct {
	TVShowID      int64 `json:"tvShowId"`
	EpisodesFound int   `json:"episodesFound"`
	ItemsCreated  int   `json:"itemsCreated"`
	Queued        int   `json:"queued"`
}

// missingEpisodeBatchEnsurer is an optional Repository capability that lets
// FillMissingEpisodes create all of a season's missing episode library items
// in a single batched call instead of one repo round-trip per episode.
// Repositories that don't implement it fall back to the per-episode
// EnsureEpisodeLibraryItem path.
type missingEpisodeBatchEnsurer interface {
	EnsureEpisodeLibraryItemsBatch(ctx context.Context, tvShowID int64, showTitle string, episodes []database.MissingEpisodeBatchInput) ([]int64, error)
}

// FillMissingEpisodes queries TMDB for the episode list of every TV show that
// has missing episodes, then creates library_item + queue_item rows for each
// episode not yet in the local database. To mirror Sonarr's episode-refresh
// behavior, only newly created episodes that aired recently are auto-searched.
func (s *Service) FillMissingEpisodes(ctx context.Context) (FillMissingEpisodesResult, error) {
	if s == nil || s.repo == nil || s.tmdb == nil || !s.tmdb.Enabled() {
		return FillMissingEpisodesResult{}, nil
	}
	// Find TV shows where we have fewer available episodes than the TMDB total.
	targets, err := s.repo.ListShowsWithMissingEpisodes(ctx)
	if err != nil {
		return FillMissingEpisodesResult{}, err
	}

	var result FillMissingEpisodesResult
	autoSearchIDs := make([]int64, 0)
	now := time.Now().UTC()
	batchRepo, hasBatchRepo := s.repo.(missingEpisodeBatchEnsurer)
	for _, show := range targets {
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		default:
		}
		if show.TMDBID <= 0 {
			continue
		}
		result.ShowsProcessed++

		seasonNums, err := s.tmdb.TVSeasonNumbers(ctx, show.TMDBID)
		if err != nil {
			continue
		}
		for _, seasonNum := range seasonNums {
			season, err := s.tmdb.TVSeason(ctx, show.TMDBID, seasonNum)
			if err != nil {
				continue
			}

			batch := make([]database.MissingEpisodeBatchInput, 0, len(season.Episodes))
			for _, ep := range season.Episodes {
				if ep.EpisodeNumber <= 0 {
					continue
				}
				result.EpisodesFound++
				batch = append(batch, database.MissingEpisodeBatchInput{
					SeasonNumber:  seasonNum,
					EpisodeNumber: ep.EpisodeNumber,
					Title:         ep.Name,
					AirDate:       ep.AirDate,
				})
			}
			if len(batch) == 0 {
				continue
			}

			recentBatch := make([]database.MissingEpisodeBatchInput, 0, len(batch))
			olderBatch := make([]database.MissingEpisodeBatchInput, 0, len(batch))
			for _, ep := range batch {
				if shouldAutoSearchNewlyAddedEpisode(ep.AirDate, now) {
					recentBatch = append(recentBatch, ep)
				} else {
					olderBatch = append(olderBatch, ep)
				}
			}

			if hasBatchRepo {
				if len(recentBatch) > 0 {
					createdRecentIDs, err := batchRepo.EnsureEpisodeLibraryItemsBatch(ctx, show.TVShowID, show.ShowTitle, recentBatch)
					if err == nil {
						result.ItemsCreated += len(createdRecentIDs)
						autoSearchIDs = append(autoSearchIDs, createdRecentIDs...)
					}
				}
				if len(olderBatch) > 0 {
					createdOlderIDs, err := batchRepo.EnsureEpisodeLibraryItemsBatch(ctx, show.TVShowID, show.ShowTitle, olderBatch)
					if err == nil {
						result.ItemsCreated += len(createdOlderIDs)
					}
				}
				continue
			}

			for _, ep := range batch {
				created, err := s.repo.EnsureEpisodeLibraryItem(ctx, show.TVShowID, show.ShowTitle, ep.SeasonNumber, ep.EpisodeNumber, ep.Title, ep.AirDate)
				if err != nil || !created {
					continue
				}
				result.ItemsCreated++
			}
		}
	}
	if len(autoSearchIDs) > 0 {
		autoSearchIDs = dedupeInt64s(autoSearchIDs)
		s.PushLibraryItemsToQueue(autoSearchIDs, 10)
		result.Queued = len(autoSearchIDs)
	}
	return result, nil
}

// shouldAutoSearchNewlyAddedEpisode reports whether a newly discovered
// episode aired recently enough (within the last 14 days, or airing within
// the next day) to warrant an immediate search, mirroring Sonarr's
// episode-refresh behavior of only auto-searching current episodes rather
// than flooding searches for an entire back catalog whenever a show is
// refreshed.
func shouldAutoSearchNewlyAddedEpisode(airDate string, now time.Time) bool {
	airDate = strings.TrimSpace(airDate)
	if airDate == "" {
		return false
	}
	parsed, err := time.Parse("2006-01-02", airDate)
	if err != nil {
		return false
	}
	airDateUTC := parsed.UTC()
	return !airDateUTC.Before(now.AddDate(0, 0, -14)) &&
		!airDateUTC.After(now.AddDate(0, 0, 1))
}

func dedupeInt64s(values []int64) []int64 {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[int64]struct{}, len(values))
	out := make([]int64, 0, len(values))
	for _, value := range values {
		if value <= 0 {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

// PrioritizeTVShowMissing is the single-show, user-triggered equivalent of
// FillMissingEpisodes: it fetches missing episodes for tvShowID from TMDB,
// creates any missing library items, and immediately queues both the newly
// created episodes and any other still-pending episodes for this show at
// high priority -- unlike FillMissingEpisodes' recency filter, every missing
// episode is searched regardless of air date, since this is an explicit user
// request for this specific show.
func (s *Service) PrioritizeTVShowMissing(ctx context.Context, tvShowID int64) (PrioritizeTVShowResult, error) {
	if s == nil || s.repo == nil || s.tmdb == nil || !s.tmdb.Enabled() || tvShowID <= 0 {
		return PrioritizeTVShowResult{}, nil
	}
	show, err := s.repo.GetShowWithMissingEpisodes(ctx, tvShowID)
	if err != nil {
		return PrioritizeTVShowResult{}, err
	}
	if show == nil || show.TMDBID <= 0 {
		return PrioritizeTVShowResult{TVShowID: tvShowID}, nil
	}

	result := PrioritizeTVShowResult{TVShowID: tvShowID}
	seasonNums, err := s.tmdb.TVSeasonNumbers(ctx, show.TMDBID)
	if err != nil {
		return result, err
	}
	queuedSet := make(map[int64]struct{})
	for _, seasonNum := range seasonNums {
		season, err := s.tmdb.TVSeason(ctx, show.TMDBID, seasonNum)
		if err != nil {
			continue
		}
		batch := make([]database.MissingEpisodeBatchInput, 0, len(season.Episodes))
		for _, ep := range season.Episodes {
			if ep.EpisodeNumber <= 0 {
				continue
			}
			result.EpisodesFound++
			batch = append(batch, database.MissingEpisodeBatchInput{
				SeasonNumber:  seasonNum,
				EpisodeNumber: ep.EpisodeNumber,
				Title:         ep.Name,
				AirDate:       ep.AirDate,
			})
		}
		if len(batch) == 0 {
			continue
		}
		if batchRepo, ok := s.repo.(missingEpisodeBatchEnsurer); ok {
			createdIDs, err := batchRepo.EnsureEpisodeLibraryItemsBatch(ctx, show.TVShowID, show.ShowTitle, batch)
			if err != nil {
				continue
			}
			result.ItemsCreated += len(createdIDs)
			for _, id := range createdIDs {
				queuedSet[id] = struct{}{}
			}
			continue
		}
		for _, ep := range batch {
			created, err := s.repo.EnsureEpisodeLibraryItem(ctx, show.TVShowID, show.ShowTitle, ep.SeasonNumber, ep.EpisodeNumber, ep.Title, ep.AirDate)
			if err != nil || !created {
				continue
			}
			result.ItemsCreated++
		}
	}

	pendingIDs, err := s.repo.ListPendingTVShowLibraryItemIDs(ctx, tvShowID)
	if err != nil {
		return result, err
	}
	for _, id := range pendingIDs {
		queuedSet[id] = struct{}{}
	}
	if s.WorkQueue != nil {
		for id := range queuedSet {
			_ = s.WorkQueue.Remove(ctx, id)
			s.WorkQueue.Push(ctx, id, 0)
			result.Queued++
		}
		return result, nil
	}
	for id := range queuedSet {
		if _, err := s.SearchLibrary(ctx, id); err == nil {
			result.Queued++
		}
	}
	return result, nil
}

// searchFailureLogThrottle rate-limits the "indexer unreachable" warning.
var searchFailureLogThrottle = observability.NewThrottle(5 * time.Minute)

// ManualSearchItem is one result from a free-text Hydra search.
type ManualSearchItem struct {
	Title        string `json:"title"`
	ExternalURL  string `json:"externalUrl"`
	Indexer      string `json:"indexer"`
	SizeBytes    int64  `json:"sizeBytes"`
	Score        int    `json:"score"`
	Rejected     bool   `json:"rejected,omitempty"`
	RejectReason string `json:"rejectReason,omitempty"`
	Resolution   string `json:"resolution,omitempty"`
	Source       string `json:"source,omitempty"`
	Codec        string `json:"codec,omitempty"`
	Audio        string `json:"audio,omitempty"`
	HDR          string `json:"hdr,omitempty"`
}

// ManualSearchOptions selects the quality profile a manual search is scored
// against. ProfileID wins; otherwise LibraryItemID uses that item's own
// profile (or its media-type default); otherwise Kind ("movie"/"tv") or an
// SxxExx token in the query picks the movie or TV default profile.
type ManualSearchOptions struct {
	ProfileID     int64
	LibraryItemID int64
	Kind          string
}

// ManualSearchResult is a scored manual search plus the profile it was
// scored against (empty when no profile could be resolved).
type ManualSearchResult struct {
	Items       []ManualSearchItem `json:"items"`
	ProfileID   int64              `json:"profileId,omitempty"`
	ProfileName string             `json:"profileName,omitempty"`
}

var reManualSearchSeason = regexp.MustCompile(`(?i)\bs\d{1,2}(e\d{1,3})?\b`)

// manualSearchProfile resolves the profile and ranking preferences for a
// manual search. It falls back to RejectCam-only scoring (the old behaviour)
// when no profile exists at all.
func (s *Service) manualSearchProfile(ctx context.Context, query string, opts ManualSearchOptions) (database.QualityProfile, ranking.Preferences, bool) {
	mediaType := "movie"
	if opts.Kind == "tv" || (opts.Kind != "movie" && reManualSearchSeason.MatchString(query)) {
		mediaType = "episode"
	}
	if opts.ProfileID > 0 {
		if p, err := s.repo.GetQualityProfileByID(ctx, opts.ProfileID); err == nil {
			return p, s.preferencesFromProfile(ctx, p, mediaType), true
		}
	}
	if opts.LibraryItemID > 0 {
		if input, err := s.repo.GetLibrarySearchInput(ctx, opts.LibraryItemID); err == nil && input.MediaType != "" {
			mediaType = input.MediaType
		}
		if p, err := s.repo.GetLibraryItemQualityProfile(ctx, opts.LibraryItemID); err == nil && p != nil {
			return *p, s.preferencesFromProfile(ctx, *p, mediaType), true
		}
	}
	name := s.movieProfileName
	if mediaType == "episode" && s.tvProfileName != "" {
		name = s.tvProfileName
	}
	var p database.QualityProfile
	err := sql.ErrNoRows
	if name != "" {
		p, err = s.repo.GetQualityProfileByName(ctx, name)
	}
	if err != nil {
		p, err = s.repo.GetDefaultQualityProfile(ctx)
	}
	if err != nil || p.ID == 0 {
		return database.QualityProfile{}, ranking.Preferences{
			RejectCam:     true,
			CustomFormats: s.loadCustomFormats(ctx),
			BlockRules:    s.loadBlockRules(ctx),
		}, false
	}
	return p, s.preferencesFromProfile(ctx, p, mediaType), true
}

// ManualSearch queries NZBHydra2 with a free-text query and returns candidates
// scored against a quality profile (see ManualSearchOptions). Releases the
// profile rejects are still returned, flagged Rejected, so the user can see
// why a result ranks last instead of it silently vanishing.
// When the query contains a specific episode token (SxxExx), results for other
// episodes are filtered out — only the requested episode and season packs are
// returned.
func (s *Service) ManualSearch(ctx context.Context, query string, opts ManualSearchOptions) (ManualSearchResult, error) {
	if s == nil || s.hydra == nil || query == "" {
		return ManualSearchResult{Items: []ManualSearchItem{}}, nil
	}
	results, err := s.searchHydraWithRetry(ctx, hydra.SearchRequest{
		Query:     query,
		MediaType: "search",
	})
	if err != nil {
		return ManualSearchResult{}, err
	}

	profile, prefs, hasProfile := s.manualSearchProfile(ctx, query, opts)
	res := ManualSearchResult{Items: make([]ManualSearchItem, 0, len(results))}
	if hasProfile {
		res.ProfileID, res.ProfileName = profile.ID, profile.Name
	}

	// Parse SxxExx from query so we can drop wrong-episode results.
	var filterSeason, filterEpisode int
	if m := reManualSearchEpisode.FindStringSubmatch(query); m != nil {
		filterSeason, _ = strconv.Atoi(m[1])
		filterEpisode, _ = strconv.Atoi(m[2])
	}

	for _, r := range results {
		titleLower := strings.ToLower(r.Title)
		// Drop results that clearly belong to a different season -- including
		// season-PACK titles with no episode token at all, which
		// hasWrongEpisodeToken deliberately lets through untouched (see its
		// own doc comment). Confirmed live: a season-2 pack scored as a good
		// match for a season-1 episode-1 manual search, since nothing here
		// ever checked the season token at all.
		if filterSeason > 0 && hasWrongSeasonToken(titleLower, filterSeason) {
			continue
		}
		// Drop results that clearly belong to a different episode (same season).
		if filterEpisode > 0 && hasWrongEpisodeToken(titleLower, filterSeason, filterEpisode) {
			continue
		}
		// Same title parser the automatic search uses, so manual scores are
		// comparable with the scores shown on a library item's releases.
		candidate := parseCandidate(r, database.CandidateHistory{}, 0, false, nil)
		result := ranking.ScoreWithPreferences(candidate, ranking.Requirements{}, prefs)
		res.Items = append(res.Items, ManualSearchItem{
			Title:        r.Title,
			ExternalURL:  r.Link,
			Indexer:      r.Indexer,
			SizeBytes:    r.SizeBytes,
			Score:        result.Score,
			Rejected:     result.Rejected,
			RejectReason: result.RejectReason,
			Resolution:   candidate.Resolution,
			Source:       candidate.Source,
			Codec:        candidate.Codec,
			Audio:        ranking.ParseAudioFormat(titleLower),
			HDR:          ranking.ParseHDRFormat(titleLower),
		})
	}
	return res, nil
}

// ManualImport takes a single free-text search result (from ManualSearch) that
// the user picked for a specific library item, stores it as a release
// candidate, and selects it — running the normal fetch/import/publish
// pipeline, including automatic season-pack episode fan-out if the release
// turns out to contain multiple episodes.
func (s *Service) ManualImport(ctx context.Context, libraryItemID int64, title, externalURL, indexerName, resolution string, sizeBytes int64, score int) (ReleaseActionResult, error) {
	if strings.TrimSpace(externalURL) == "" {
		return ReleaseActionResult{}, fmt.Errorf("manual import: externalUrl is required")
	}
	if strings.TrimSpace(title) == "" {
		title = "Manual import"
	}
	candidateID, err := s.repo.InsertManualReleaseCandidate(ctx, libraryItemID, title, externalURL, indexerName, resolution, sizeBytes, score)
	if err != nil {
		return ReleaseActionResult{}, err
	}
	return s.SelectRelease(ctx, candidateID)
}

// ResetLibraryItem removes the symlinks for a library item from the filesystem,
// deletes the associated NZB data, and resets the queue entry to 'requested' so
// the item re-enters the normal search cycle as if it were newly added.
func (s *Service) ResetLibraryItem(ctx context.Context, libraryItemID int64) error {
	paths, err := s.repo.DeleteSymlinkPublicationsForLibraryItem(ctx, libraryItemID)
	if err != nil {
		return err
	}
	for _, p := range paths {
		if removeErr := os.Remove(p); removeErr != nil && !os.IsNotExist(removeErr) {
			s.logger.Warn().Str("path", p).Err(removeErr).Msg("reset: could not remove symlink")
		}
	}
	return s.repo.ResetLibraryItemState(ctx, libraryItemID)
}

// MediaDeletionResult summarizes a destructive movie/show removal. For TV,
// LibraryItemsDeleted includes every episode. CleanupPending means local data
// is gone but a durable job will retry one or more external integrations.
type MediaDeletionResult struct {
	MediaType             string   `json:"mediaType"`
	Title                 string   `json:"title"`
	LibraryItemsDeleted   int      `json:"libraryItemsDeleted"`
	RequestsDeleted       int64    `json:"requestsDeleted"`
	SymlinksDeleted       int      `json:"symlinksDeleted"`
	SubtitlesDeleted      int      `json:"subtitlesDeleted"`
	SeerrRequestsDeleted  int      `json:"seerrRequestsDeleted"`
	SeerrWatchlistRemoved bool     `json:"seerrWatchlistRemoved"`
	PlexWatchlistRemoved  bool     `json:"plexWatchlistRemoved"`
	CleanupPending        bool     `json:"cleanupPending"`
	Warnings              []string `json:"warnings,omitempty"`
}

// MediaCleanupRetryResult reports one durable external-cleanup retry pass.
type MediaCleanupRetryResult struct {
	Processed int
	Completed int
	Failed    int
}

type mediaCleanupOutcome struct {
	seerrRequestsDeleted  int
	seerrWatchlistRemoved bool
	plexWatchlistRemoved  bool
	symlinksDeleted       int
	subtitlesDeleted      int
}

// DeleteMedia removes a movie or complete TV show from Drakkar, cancels its
// active downloads, deletes tracked media/subtitle files, and attempts Seerr,
// Plex, and Jellyfin cleanup. External failures remain durable and retryable.
func (s *Service) DeleteMedia(ctx context.Context, libraryItemID int64) (MediaDeletionResult, error) {
	s.mediaMutationMu.Lock()
	defer s.mediaMutationMu.Unlock()

	record, err := s.repo.DeleteMediaByLibraryItem(ctx, libraryItemID)
	if err != nil {
		return MediaDeletionResult{}, err
	}
	for _, selectedReleaseID := range record.SelectedReleaseIDs {
		if s.downloader != nil {
			s.downloader.cancel(selectedReleaseID)
		}
	}

	result := MediaDeletionResult{
		MediaType:           record.CleanupJob.MediaType,
		Title:               record.CleanupJob.Title,
		LibraryItemsDeleted: len(record.LibraryItemIDs),
		RequestsDeleted:     record.RequestsDeleted,
	}
	if s.WorkQueue != nil {
		for _, id := range record.LibraryItemIDs {
			if err := s.WorkQueue.Remove(ctx, id); err != nil {
				result.Warnings = append(result.Warnings, fmt.Sprintf("remove search job for library item %d: %v", id, err))
			}
		}
	}
	outcome, cleanupErr, claimed := s.processMediaCleanupJob(ctx, record.CleanupJob)
	result.SeerrRequestsDeleted = outcome.seerrRequestsDeleted
	result.SeerrWatchlistRemoved = outcome.seerrWatchlistRemoved
	result.PlexWatchlistRemoved = outcome.plexWatchlistRemoved
	result.SymlinksDeleted = outcome.symlinksDeleted
	result.SubtitlesDeleted = outcome.subtitlesDeleted
	if !claimed || cleanupErr != nil {
		result.CleanupPending = true
		if cleanupErr != nil {
			result.Warnings = append(result.Warnings, cleanupErr.Error())
		}
	}
	return result, nil
}

// RetryPendingMediaCleanup retries due Seerr/Plex/Jellyfin cleanup jobs left
// by prior deletions. Jobs use idempotent upstream operations and persisted
// exponential backoff, so restarts cannot lose unfinished work.
func (s *Service) RetryPendingMediaCleanup(ctx context.Context) (MediaCleanupRetryResult, error) {
	s.mediaMutationMu.Lock()
	defer s.mediaMutationMu.Unlock()

	jobs, err := s.repo.ListPendingMediaCleanupJobs(ctx, 25)
	if err != nil {
		return MediaCleanupRetryResult{}, err
	}
	result := MediaCleanupRetryResult{}
	for _, job := range jobs {
		_, cleanupErr, claimed := s.processMediaCleanupJob(ctx, job)
		if !claimed {
			continue
		}
		result.Processed++
		if cleanupErr != nil {
			result.Failed++
			s.logger.Warn().Int64("cleanupJobId", job.ID).Err(cleanupErr).Msg("media cleanup retry failed")
		} else {
			result.Completed++
		}
	}
	return result, nil
}

func (s *Service) processMediaCleanupJob(ctx context.Context, job database.MediaCleanupJob) (mediaCleanupOutcome, error, bool) {
	if _, loaded := s.cleanupInflight.LoadOrStore(job.ID, struct{}{}); loaded {
		return mediaCleanupOutcome{}, nil, false
	}
	defer s.cleanupInflight.Delete(job.ID)

	var (
		outcome mediaCleanupOutcome
		errs    []error
	)
	localOutcome, localErr := s.removeDeletedMediaFiles(job)
	outcome.symlinksDeleted = localOutcome.symlinksDeleted
	outcome.subtitlesDeleted = localOutcome.subtitlesDeleted
	if localErr != nil {
		errs = append(errs, localErr)
	}
	if remover, ok := s.seerr.(seerrMediaRemover); ok && remover.Enabled() {
		removed, err := remover.RemoveMedia(ctx, job.MediaType, job.TMDBID, job.ExternalRequestIDs)
		outcome.seerrRequestsDeleted = removed.RequestsDeleted
		outcome.seerrWatchlistRemoved = removed.WatchlistRemoved
		if err != nil {
			errs = append(errs, fmt.Errorf("seerr cleanup: %w", err))
		}
	}
	if s.plexMedia != nil && s.plexMedia.Enabled() {
		removed, err := s.plexMedia.RemoveFromWatchlist(ctx, job.MediaType, job.TMDBID)
		outcome.plexWatchlistRemoved = removed
		if err != nil {
			errs = append(errs, fmt.Errorf("plex watchlist cleanup: %w", err))
		}
		for _, dir := range uniqueParentDirectories(job.LibraryPaths) {
			if err := s.plexMedia.RefreshPathAuto(ctx, "", dir); err != nil {
				errs = append(errs, fmt.Errorf("plex library refresh %s: %w", dir, err))
			}
		}
	}
	if s.jellyfinMedia != nil && s.jellyfinMedia.Enabled() {
		if err := s.jellyfinMedia.RefreshLibraries(ctx); err != nil {
			errs = append(errs, fmt.Errorf("jellyfin library refresh: %w", err))
		}
	}
	cleanupErr := errors.Join(errs...)
	if err := s.repo.RecordMediaCleanupAttempt(ctx, job.ID, cleanupErr); err != nil {
		cleanupErr = errors.Join(cleanupErr, fmt.Errorf("record cleanup result: %w", err))
	}
	return outcome, cleanupErr, true
}

func (s *Service) removeDeletedMediaFiles(job database.MediaCleanupJob) (mediaCleanupOutcome, error) {
	root := s.movieLibraryRoot
	if job.MediaType == "tv" {
		root = s.tvLibraryRoot
	}
	var (
		outcome mediaCleanupOutcome
		errs    []error
	)
	for _, path := range job.LibraryPaths {
		removed, err := removeOwnedPath(path, root, true)
		if err != nil {
			errs = append(errs, err)
		} else if removed {
			outcome.symlinksDeleted++
		}
	}
	for _, path := range job.SubtitlePaths {
		removed, err := removeOwnedPath(path, root, false)
		if err != nil {
			errs = append(errs, err)
		} else if removed {
			outcome.subtitlesDeleted++
		}
	}
	paths := append(append([]string{}, job.LibraryPaths...), job.SubtitlePaths...)
	removeEmptyMediaDirectories(paths, root)
	return outcome, errors.Join(errs...)
}

func removeOwnedPath(path, root string, requireSymlink bool) (bool, error) {
	path = filepath.Clean(strings.TrimSpace(path))
	root = filepath.Clean(strings.TrimSpace(root))
	if !pathWithinRoot(path, root) {
		return false, fmt.Errorf("refusing to remove path outside library root: %s", path)
	}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("remove %s: %w", path, err)
	}
	if requireSymlink && info.Mode()&os.ModeSymlink == 0 {
		return false, fmt.Errorf("refusing to remove non-symlink publication: %s", path)
	}
	if err := os.Remove(path); err != nil {
		return false, fmt.Errorf("remove %s: %w", path, err)
	}
	return true, nil
}

func pathWithinRoot(path, root string) bool {
	if path == "." || root == "." || path == root {
		return false
	}
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func uniqueParentDirectories(paths []string) []string {
	seen := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		path = filepath.Clean(strings.TrimSpace(path))
		if path != "." && path != "" {
			seen[filepath.Dir(path)] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for dir := range seen {
		out = append(out, dir)
	}
	sort.Strings(out)
	return out
}

func removeEmptyMediaDirectories(paths []string, root string) {
	root = filepath.Clean(strings.TrimSpace(root))
	dirs := uniqueParentDirectories(paths)
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	seen := make(map[string]struct{})
	for _, start := range dirs {
		for dir := start; pathWithinRoot(dir, root); dir = filepath.Dir(dir) {
			if _, ok := seen[dir]; ok {
				continue
			}
			seen[dir] = struct{}{}
			if err := os.Remove(dir); err != nil && !os.IsNotExist(err) {
				break
			}
		}
	}
}

// FailAndBlocklistRelease blocklists the given selected release (so it is never
// re-selected for this library item) and promotes the next ranked candidate if
// one exists, or marks the item failed so the retry task can trigger a fresh
// search. Use this instead of ResetLibraryItem when the failure reason should
// be persisted — e.g. from the NZB health check when segments are confirmed
// missing on the NNTP server.
func (s *Service) FailAndBlocklistRelease(ctx context.Context, selectedReleaseID int64, reason string) error {
	next, err := s.repo.FailSelectedReleaseAndPromoteNext(ctx, selectedReleaseID, reason)
	if err != nil {
		return err
	}
	if next != nil && s.WorkQueue != nil {
		s.WorkQueue.Push(ctx, next.LibraryItemID, 10)
	}
	return nil
}

// ResetOrphanedAvailableItemsResult summarises a bulk orphan-reset pass.
type ResetOrphanedAvailableItemsResult struct {
	Found  int `json:"found"`
	Reset  int `json:"reset"`
	Failed int `json:"failed"`
}

// ResetOrphanedAvailableItems finds library items that are available=true but
// have no symlink and no recoverable virtual-file path, then resets each one
// back to 'requested' so it re-enters the normal search cycle.
func (s *Service) ResetOrphanedAvailableItems(ctx context.Context) (ResetOrphanedAvailableItemsResult, error) {
	ids, err := s.repo.ListUnrecoverableLibraryItems(ctx)
	if err != nil {
		return ResetOrphanedAvailableItemsResult{}, err
	}
	result := ResetOrphanedAvailableItemsResult{Found: len(ids)}
	for _, id := range ids {
		if err := s.ResetLibraryItem(ctx, id); err != nil {
			result.Failed++
			continue
		}
		result.Reset++
	}
	return result, nil
}
