package workflow

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/drakkar-media/drakkar/internal/database"
	"github.com/drakkar-media/drakkar/internal/hydra"
	"github.com/drakkar-media/drakkar/internal/library"
	"github.com/drakkar-media/drakkar/internal/nzb"
	"github.com/drakkar-media/drakkar/internal/policy"
	"github.com/drakkar-media/drakkar/internal/seerr"
	"github.com/drakkar-media/drakkar/internal/tmdb"
	"github.com/drakkar-media/drakkar/internal/tvdb"
)

type repoStub struct {
	profiles                  []database.QualityProfile
	metaMu                    sync.RWMutex
	movieMetaReady            chan struct{}
	episodeMetaReady          chan struct{}
	existingRequests          bool
	selectCandidateGone       bool
	persistedDispatchedURLsMu sync.Mutex
	persistedDispatchedURLs   map[string]bool
	requests                  []database.MediaRequestSummary
	searchInput               database.LibrarySearchInput
	searchInputByItem         map[int64]database.LibrarySearchInput
	history                   map[string]database.CandidateHistory
	defaultProfile            database.QualityProfile
	itemProfile               *database.QualityProfile
	conflict                  string
	searchApplied             []database.SearchCandidateRecord
	lastUpgradeSearch         bool
	searchFailed              []string
	pending                   []database.PendingLibrarySearchTarget
	backlog                   int
	selectedBacklog           int
	failedQueues              []database.FailedQueueRetryTarget
	selectedQueues            []database.SelectedQueueRetryTarget
	upgradable                []int64
	movieCalls                int
	tvCalls                   int
	fetching                  int64
	imported                  database.ImportedNZB
	indexed                   int64
	selected                  database.ReleaseSummary
	selectedByID              map[int64]database.ReleaseSummary
	promoted                  *database.ReleaseSummary
	alternative               *database.ReleaseSummary
	next                      *database.ReleaseSummary
	failed                    []string
	rejected                  []string
	retryTarget               database.QueueRetryTarget
	skipped                   []int64
	resetLibraryItems         []int64
	requeued                  []int64
	clearedDispatchBackoff    []int64
	paused                    []int64
	resumed                   []int64
	pausedSelectedReleaseID   int64
	stored                    database.StoredNZBDocument
	restoredGroup             []int64
	calibrateFn               func(context.Context, int64) error
	movieMeta                 struct {
		libraryItemID int64
		tmdbID        int64
		title         string
		year          int
		imdbID        string
	}
	episodeMeta struct {
		libraryItemID int64
		tmdbID        int64
		show          string
		year          int
		imdbID        string
		episodeTitle  string
	}
	missingShows        []database.ShowWithMissingEpisodes
	batchCreatedIDs     []int64
	batchCreatedBatches int
	mediaDeletion       database.MediaDeletionRecord
	mediaDeletionErr    error
	mediaCleanupJobs    []database.MediaCleanupJob
	mediaCleanupResults []error
}

func (r *repoStub) ListMediaRequests(ctx context.Context) ([]database.MediaRequestSummary, error) {
	return r.requests, nil
}
func (r *repoStub) UpsertMovieRequest(ctx context.Context, externalID string, tmdbID int64, title string, year int) (int64, bool, error) {
	r.movieCalls++
	return 11, !r.existingRequests, nil
}
func (r *repoStub) UpsertEpisodeRequest(ctx context.Context, externalID string, tvdbID, tmdbID int64, show string, year, season, episode int, episodeTitle string) (int64, bool, error) {
	r.tvCalls++
	return 12, !r.existingRequests, nil
}
func (r *repoStub) EnrichMovieMetadata(ctx context.Context, libraryItemID, tmdbID int64, title string, year int, imdbID string) error {
	r.metaMu.Lock()
	r.movieMeta = struct {
		libraryItemID int64
		tmdbID        int64
		title         string
		year          int
		imdbID        string
	}{libraryItemID, tmdbID, title, year, imdbID}
	ready := r.movieMetaReady
	r.metaMu.Unlock()
	if ready != nil {
		ready <- struct{}{}
	}
	return nil
}
func (r *repoStub) EnrichEpisodeMetadata(ctx context.Context, libraryItemID, tmdbID int64, show string, year int, imdbID, episodeTitle string) error {
	r.metaMu.Lock()
	r.episodeMeta = struct {
		libraryItemID int64
		tmdbID        int64
		show          string
		year          int
		imdbID        string
		episodeTitle  string
	}{libraryItemID, tmdbID, show, year, imdbID, episodeTitle}
	ready := r.episodeMetaReady
	r.metaMu.Unlock()
	if ready != nil {
		ready <- struct{}{}
	}
	return nil
}

func (r *repoStub) EnrichMovieFull(_ context.Context, _ int64, e database.MovieEnrichment) error {
	r.metaMu.Lock()
	r.movieMeta = struct {
		libraryItemID int64
		tmdbID        int64
		title         string
		year          int
		imdbID        string
	}{0, e.TMDBID, e.Title, e.Year, e.IMDbID}
	ready := r.movieMetaReady
	r.metaMu.Unlock()
	if ready != nil {
		ready <- struct{}{}
	}
	return nil
}

func (r *repoStub) EnrichTVFull(_ context.Context, _ int64, episodeTitle string, e database.TVShowEnrichment) error {
	r.metaMu.Lock()
	r.episodeMeta = struct {
		libraryItemID int64
		tmdbID        int64
		show          string
		year          int
		imdbID        string
		episodeTitle  string
	}{0, e.TMDBID, e.ShowTitle, e.Year, e.IMDbID, episodeTitle}
	ready := r.episodeMetaReady
	r.metaMu.Unlock()
	if ready != nil {
		ready <- struct{}{}
	}
	return nil
}

func (r *repoStub) metadata() (movie struct {
	libraryItemID int64
	tmdbID        int64
	title         string
	year          int
	imdbID        string
}, episode struct {
	libraryItemID int64
	tmdbID        int64
	show          string
	year          int
	imdbID        string
	episodeTitle  string
}) {
	r.metaMu.RLock()
	defer r.metaMu.RUnlock()
	return r.movieMeta, r.episodeMeta
}
func (r *repoStub) DetectMovieSearchConflict(ctx context.Context, libraryItemID int64) (string, error) {
	return r.conflict, nil
}
func (r *repoStub) GetDefaultQualityProfile(ctx context.Context) (database.QualityProfile, error) {
	return r.defaultProfile, nil
}
func (r *repoStub) GetLibrarySearchInput(ctx context.Context, libraryItemID int64) (database.LibrarySearchInput, error) {
	if r.searchInputByItem != nil {
		if input, ok := r.searchInputByItem[libraryItemID]; ok {
			return input, nil
		}
	}
	return r.searchInput, nil
}
func (r *repoStub) LookupCandidateHistory(ctx context.Context, libraryItemID int64) (map[string]database.CandidateHistory, error) {
	return r.history, nil
}
func (r *repoStub) ListPendingLibrarySearchTargets(ctx context.Context, releaseGraceHours int) ([]database.PendingLibrarySearchTarget, error) {
	return r.pending, nil
}

// RecordDispatchAttempt mutates the matching entry in r.pending in place, so
// a test that calls DispatchAutomaticPending twice in a row sees the second
// call's own ListPendingLibrarySearchTargets read reflect the first call's
// persisted attempt -- mirroring the real DB round-trip this stub replaces.
func (r *repoStub) RecordDispatchAttempt(ctx context.Context, libraryItemID int64, newCount int, backoffUntil time.Time) error {
	for i := range r.pending {
		if r.pending[i].LibraryItemID == libraryItemID {
			r.pending[i].DispatchAttemptCount = newCount
			r.pending[i].DispatchBackoffUntil = &backoffUntil
		}
	}
	return nil
}
func (r *repoStub) ClearDispatchBackoff(ctx context.Context, libraryItemID int64) error {
	r.clearedDispatchBackoff = append(r.clearedDispatchBackoff, libraryItemID)
	return nil
}
func (r *repoStub) CountActiveSearchBacklog(ctx context.Context) (int, error) {
	return r.backlog, nil
}
func (r *repoStub) CountSelectedQueueBacklog(ctx context.Context) (int, error) {
	return r.selectedBacklog, nil
}
func (r *repoStub) GetShowWithMissingEpisodes(_ context.Context, tvShowID int64) (*database.ShowWithMissingEpisodes, error) {
	for _, show := range r.missingShows {
		if show.TVShowID == tvShowID {
			item := show
			return &item, nil
		}
	}
	return nil, nil
}
func (r *repoStub) ListPendingTVShowLibraryItemIDs(_ context.Context, _ int64) ([]int64, error) {
	return append([]int64(nil), r.batchCreatedIDs...), nil
}
func (r *repoStub) ListFailedQueueRetryTargets(ctx context.Context, limit int, releaseGraceHours int) ([]database.FailedQueueRetryTarget, error) {
	return r.failedQueues, nil
}
func (r *repoStub) ListSelectedQueueRetryTargets(ctx context.Context, limit int) ([]database.SelectedQueueRetryTarget, error) {
	return r.selectedQueues, nil
}
func (r *repoStub) GetQueueRetryTarget(ctx context.Context, queueItemID int64) (database.QueueRetryTarget, error) {
	return r.retryTarget, nil
}
func (r *repoStub) BlocklistQueueSelectedRelease(ctx context.Context, queueItemID int64, reason string, ttlDays int) error {
	r.failed = append(r.failed, "blocklist:"+reason)
	return nil
}
func (r *repoStub) ClearQueueSelectedRelease(ctx context.Context, queueItemID int64) error {
	r.skipped = append(r.skipped, queueItemID)
	return nil
}
func (r *repoStub) PauseQueueItem(ctx context.Context, queueItemID int64) (int64, error) {
	r.paused = append(r.paused, queueItemID)
	return r.pausedSelectedReleaseID, nil
}
func (r *repoStub) ResumeQueueItem(ctx context.Context, queueItemID int64) error {
	r.resumed = append(r.resumed, queueItemID)
	return nil
}
func (r *repoStub) RequeueSelectedRelease(ctx context.Context, queueItemID int64) error {
	r.requeued = append(r.requeued, queueItemID)
	return nil
}
func (r *repoStub) InsertManualReleaseCandidate(ctx context.Context, libraryItemID int64, title, externalURL, indexerName, resolution string, sizeBytes int64, score int) (int64, error) {
	return 1, nil
}

func (r *repoStub) ReplaceSearchCandidates(ctx context.Context, libraryItemID int64, candidates []database.SearchCandidateRecord, upgradeSearch bool) (*int64, error) {
	r.searchApplied = candidates
	r.lastUpgradeSearch = upgradeSearch
	if len(candidates) == 0 || candidates[0].Rejected {
		return nil, nil
	}
	value := int64(88)
	r.selected = database.ReleaseSummary{
		SelectedReleaseID:  value,
		ReleaseCandidateID: 1,
		LibraryItemID:      libraryItemID,
		Title:              candidates[0].Title,
		ExternalURL:        candidates[0].ExternalURL,
	}
	return &value, nil
}

func (r *repoStub) PromoteExistingCandidate(ctx context.Context, libraryItemID int64) (*int64, error) {
	return nil, nil
}

func (r *repoStub) MarkLibrarySearchFailed(ctx context.Context, libraryItemID int64, reason string) error {
	r.searchFailed = append(r.searchFailed, fmt.Sprintf("%d:%s", libraryItemID, reason))
	return nil
}

func (r *repoStub) GetSelectedReleaseSummary(ctx context.Context, selectedReleaseID int64) (database.ReleaseSummary, error) {
	if r.selectedByID != nil {
		if item, ok := r.selectedByID[selectedReleaseID]; ok {
			return item, nil
		}
	}
	return r.selected, nil
}

func (r *repoStub) GetLatestSelectedReleaseSummaryByLibraryItem(_ context.Context, libraryItemID int64) (*database.ReleaseSummary, error) {
	if r.selected.LibraryItemID == libraryItemID && r.selected.SelectedReleaseID != 0 {
		item := r.selected
		return &item, nil
	}
	return nil, nil
}

func (r *repoStub) GetStoredNZBDocument(ctx context.Context, selectedReleaseID int64) (database.StoredNZBDocument, error) {
	return r.stored, nil
}

func (r *repoStub) PromoteBestRetryCandidate(ctx context.Context, libraryItemID int64) (*database.ReleaseSummary, error) {
	if r.promoted == nil {
		return nil, nil
	}
	next := *r.promoted
	r.selected = next
	return &next, nil
}

func (r *repoStub) PromoteAlternativeRetryCandidate(ctx context.Context, libraryItemID int64, excludeReleaseCandidateID int64) (*database.ReleaseSummary, error) {
	if r.alternative == nil {
		return nil, nil
	}
	next := *r.alternative
	r.selected = next
	return &next, nil
}

func (r *repoStub) SelectReleaseCandidate(ctx context.Context, releaseCandidateID int64) (*database.ReleaseSummary, error) {
	if r.selectCandidateGone {
		return nil, nil
	}
	r.selected = database.ReleaseSummary{
		SelectedReleaseID:  101,
		ReleaseCandidateID: releaseCandidateID,
		LibraryItemID:      42,
		Title:              "Manual.Select.Release",
		ExternalURL:        "http://example/manual.nzb",
	}
	return &r.selected, nil
}

func (r *repoStub) RejectReleaseCandidate(ctx context.Context, releaseCandidateID int64, reason string) (*database.ReleaseSummary, error) {
	r.rejected = append(r.rejected, reason)
	if r.next == nil {
		return nil, nil
	}
	next := *r.next
	r.selected = next
	r.next = nil
	return &next, nil
}

func (r *repoStub) RestoreReleaseCandidate(ctx context.Context, releaseCandidateID int64) error {
	r.rejected = append(r.rejected, "restored")
	return nil
}

func (r *repoStub) RestoreRejectedReleaseCandidates(ctx context.Context, libraryItemID int64) (database.RejectedReleaseRestoreResult, error) {
	r.restoredGroup = append(r.restoredGroup, libraryItemID)
	return database.RejectedReleaseRestoreResult{LibraryItemID: libraryItemID, Restored: 2}, nil
}

func (r *repoStub) SkipReleaseCandidate(ctx context.Context, releaseCandidateID int64) (*database.ReleaseSummary, error) {
	r.skipped = append(r.skipped, releaseCandidateID)
	if r.next == nil {
		return nil, nil
	}
	next := *r.next
	r.selected = next
	r.next = nil
	return &next, nil
}

func (r *repoStub) MarkSelectedReleaseFetching(ctx context.Context, selectedReleaseID int64) error {
	r.fetching = selectedReleaseID
	return nil
}

// ClaimURLDispatchPersisted mimics the real atomic claim: returns false
// (not claimed -- someone already holds it) if rawURL is already marked,
// otherwise marks it and returns true (claimed).
func (r *repoStub) ClaimURLDispatchPersisted(ctx context.Context, rawURL string, cooldown time.Duration) (bool, error) {
	r.persistedDispatchedURLsMu.Lock()
	defer r.persistedDispatchedURLsMu.Unlock()
	if r.persistedDispatchedURLs == nil {
		r.persistedDispatchedURLs = make(map[string]bool)
	}
	if r.persistedDispatchedURLs[rawURL] {
		return false, nil
	}
	r.persistedDispatchedURLs[rawURL] = true
	return true, nil
}

func (r *repoStub) StoreRawNZBDocument(ctx context.Context, selectedReleaseID int64, fileName string, xml []byte, externalURL string) error {
	return nil
}

func (r *repoStub) ImportSelectedReleaseNZB(ctx context.Context, selectedReleaseID int64, imported database.ImportedNZB) (database.QueueSnapshot, error) {
	r.imported = imported
	// Simulate real import creating virtual files so VirtualFileCount==0 fast-fail doesn't trigger.
	// Only update r.selected when selectedByID has no explicit override for this release.
	if _, hasOverride := r.selectedByID[selectedReleaseID]; !hasOverride {
		r.selected.VirtualFileCount = 1
	}
	return database.QueueSnapshot{
		QueueItemID:     99,
		LibraryItemID:   42,
		LibraryTitle:    "Dune",
		State:           database.QueueIndexing,
		SelectedRelease: &selectedReleaseID,
		NZBDocumentID:   func() *int64 { value := int64(123); return &value }(),
	}, nil
}

func (r *repoStub) SetImportedNZBIndexed(ctx context.Context, queueItemID int64) error {
	r.indexed = queueItemID
	return nil
}

func (r *repoStub) FailSelectedReleaseAndPromoteNext(ctx context.Context, selectedReleaseID int64, reason string) (*database.ReleaseSummary, error) {
	r.failed = append(r.failed, reason)
	if r.next == nil {
		return nil, nil
	}
	next := *r.next
	r.selected = next
	r.next = nil
	return &next, nil
}

func (r *repoStub) ShouldAttemptSeasonPack(_ context.Context, _ int64, _ int) (bool, error) {
	return false, nil // tests skip season pack logic by default
}

func (r *repoStub) RecordSeasonPackAttempt(_ context.Context, _ int64, _ int, _ string) error {
	return nil
}

func (r *repoStub) ClearFailedQueueItems(_ context.Context) (int, error) { return 0, nil }
func (r *repoStub) ListMetadataBackfillTargets(_ context.Context) ([]database.MetadataBackfillTarget, error) {
	return nil, nil
}
func (r *repoStub) RecordMetadataRefreshOutcome(_ context.Context, _ int64, _ string, _ database.MetadataRefreshStatus, _ string) error {
	return nil
}
func (r *repoStub) ListShowsWithMissingEpisodes(_ context.Context) ([]database.ShowWithMissingEpisodes, error) {
	return r.missingShows, nil
}
func (r *repoStub) EnsureEpisodeLibraryItem(_ context.Context, _ int64, _ string, _, _ int, _, _ string) (bool, error) {
	return false, nil
}
func (r *repoStub) EnsureEpisodeLibraryItemsBatch(_ context.Context, _ int64, _ string, episodes []database.MissingEpisodeBatchInput) ([]int64, error) {
	r.batchCreatedBatches++
	if len(r.batchCreatedIDs) == 0 {
		return nil, nil
	}
	out := append([]int64(nil), r.batchCreatedIDs...)
	return out, nil
}
func (r *repoStub) ListCustomFormats(_ context.Context) ([]database.CustomFormat, error) {
	return nil, nil
}
func (r *repoStub) GetLibraryItemQualityProfile(_ context.Context, _ int64) (*database.QualityProfile, error) {
	return r.itemProfile, nil
}
func (r *repoStub) GetQualityProfileByName(_ context.Context, name string) (database.QualityProfile, error) {
	for _, p := range r.profiles {
		if p.Name == name {
			return p, nil
		}
	}
	return database.QualityProfile{}, nil
}
func (r *repoStub) GetQualityProfileByID(_ context.Context, id int64) (database.QualityProfile, error) {
	for _, p := range r.profiles {
		if p.ID == id {
			return p, nil
		}
	}
	return database.QualityProfile{}, sql.ErrNoRows
}
func (r *repoStub) ListQualityDefinitions(_ context.Context) ([]database.QualityDefinition, error) {
	return nil, nil
}
func (r *repoStub) ListUpgradableLibraryItems(_ context.Context) ([]int64, error) {
	return r.upgradable, nil
}
func (r *repoStub) CreateImportedNZB(_ context.Context, _ database.ImportedNZB) (database.QueueSnapshot, error) {
	return database.QueueSnapshot{}, nil
}
func (r *repoStub) ListSabQueueItems(_ context.Context, _ string, _, _ int) ([]database.SabQueueItem, int, error) {
	return nil, 0, nil
}
func (r *repoStub) ListSabHistoryItems(_ context.Context, _ string, _, _ int, _ []int64) ([]database.SabHistoryItem, int, error) {
	return nil, 0, nil
}
func (r *repoStub) DismissSabItems(_ context.Context, _ []int64) error { return nil }
func (r *repoStub) DeleteSymlinkPublicationsForLibraryItem(_ context.Context, _ int64) ([]string, error) {
	return nil, nil
}
func (r *repoStub) ResetLibraryItemState(_ context.Context, libraryItemID int64) error {
	r.resetLibraryItems = append(r.resetLibraryItems, libraryItemID)
	return nil
}
func (r *repoStub) ListUnrecoverableLibraryItems(_ context.Context) ([]int64, error) {
	return nil, nil
}
func (r *repoStub) ListMovieTmdbIDs(_ context.Context) ([]int64, error) {
	return nil, nil
}
func (r *repoStub) ListTVShowTmdbIDsWithSeasons(_ context.Context) ([]database.TVShowSeerrInfo, error) {
	return nil, nil
}
func (r *repoStub) ListReleaseBlockRules(_ context.Context) ([]database.ReleaseBlockRule, error) {
	return nil, nil
}

func (r *repoStub) LoadIndexerPolicyMap(_ context.Context) (map[string]int, error) {
	return nil, nil
}
func (r *repoStub) ListPublishedDirectNzbSegments(_ context.Context) ([]database.PublishedDirectNzbSegment, error) {
	return nil, nil
}
func (r *repoStub) TouchQueueItemSearched(_ context.Context, _ int64) error {
	return nil
}
func (r *repoStub) DeleteMediaByLibraryItem(_ context.Context, _ int64) (database.MediaDeletionRecord, error) {
	return r.mediaDeletion, r.mediaDeletionErr
}
func (r *repoStub) ListPendingMediaCleanupJobs(_ context.Context, _ int) ([]database.MediaCleanupJob, error) {
	return r.mediaCleanupJobs, nil
}
func (r *repoStub) RecordMediaCleanupAttempt(_ context.Context, _ int64, cleanupErr error) error {
	r.mediaCleanupResults = append(r.mediaCleanupResults, cleanupErr)
	return nil
}
func (r *repoStub) CalibrateNZBOffsets(ctx context.Context, id int64) error {
	if r.calibrateFn != nil {
		return r.calibrateFn(ctx, id)
	}
	return nil
}

type seerrStub struct {
	requests []seerr.Request
}

func (s seerrStub) PendingRequests(ctx context.Context) ([]seerr.Request, error) {
	return s.requests, nil
}
func (s seerrStub) CreateRequest(_ context.Context, _ string, _ int64) error        { return nil }
func (s seerrStub) CreateTVSeasonRequest(_ context.Context, _ int64, _ []int) error { return nil }
func (s seerrStub) CreateTVSeasonRequestNoWait(_ context.Context, _ int64, _ []int) error {
	return nil
}
func (s seerrStub) PartialTVItems(_ context.Context) ([]seerr.PartialTVItem, error) { return nil, nil }

type cleanupSeerrStub struct {
	seerrStub
	calls int
}

func (s *cleanupSeerrStub) Enabled() bool { return true }
func (s *cleanupSeerrStub) RemoveMedia(_ context.Context, _ string, _ int64, _ []string) (seerr.RemoveMediaResult, error) {
	s.calls++
	return seerr.RemoveMediaResult{RequestsDeleted: 2, WatchlistRemoved: true}, nil
}

type cleanupPlexStub struct {
	removeCalls  int
	refreshPaths []string
}

func (s *cleanupPlexStub) Enabled() bool { return true }
func (s *cleanupPlexStub) RemoveFromWatchlist(_ context.Context, _ string, _ int64) (bool, error) {
	s.removeCalls++
	return true, nil
}
func (s *cleanupPlexStub) RefreshPathAuto(_ context.Context, _ string, path string) error {
	s.refreshPaths = append(s.refreshPaths, path)
	return nil
}

type cleanupJellyfinStub struct {
	refreshCalls int
}

func (s *cleanupJellyfinStub) Enabled() bool { return true }
func (s *cleanupJellyfinStub) RefreshLibraries(_ context.Context) error {
	s.refreshCalls++
	return nil
}

type blockingSeerrStub struct {
	seerrStub
	started   chan struct{}
	release   chan struct{}
	startOnce sync.Once
	calls     atomic.Int32
}

func (s *blockingSeerrStub) PendingRequests(ctx context.Context) ([]seerr.Request, error) {
	s.calls.Add(1)
	s.startOnce.Do(func() { close(s.started) })
	select {
	case <-s.release:
		return s.requests, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type seasonRequestSeerrStub struct {
	seerrStub
	seasonRequestID int64
	seasonNumbers   []int
}

func (s *seasonRequestSeerrStub) CreateTVSeasonRequest(_ context.Context, tmdbID int64, seasons []int) error {
	s.seasonRequestID = tmdbID
	s.seasonNumbers = append([]int(nil), seasons...)
	return nil
}

func (s *seasonRequestSeerrStub) CreateTVSeasonRequestNoWait(_ context.Context, tmdbID int64, seasons []int) error {
	return s.CreateTVSeasonRequest(context.Background(), tmdbID, seasons)
}

type hydraStub struct {
	results    []hydra.SearchResult
	recent     map[string][]hydra.SearchResult
	recentErr  map[string]error
	byQuery    map[string][]hydra.SearchResult
	seqByQuery map[string][]hydraReply
	errByQuery map[string]error
	queries    *[]string
	requests   *[]hydra.SearchRequest
}

type hydraReply struct {
	results []hydra.SearchResult
	err     error
}

func (h hydraStub) Search(ctx context.Context, request hydra.SearchRequest) ([]hydra.SearchResult, error) {
	query := request.Query
	if query == "" {
		if request.IMDbID != "" {
			query = request.IMDbID
		} else if request.TVDBID > 0 {
			query = fmt.Sprintf("tvdb:%d", request.TVDBID)
		}
	}
	if h.queries != nil {
		*h.queries = append(*h.queries, query)
	}
	if h.requests != nil {
		*h.requests = append(*h.requests, request)
	}
	if h.seqByQuery != nil {
		if replies, ok := h.seqByQuery[query]; ok && len(replies) > 0 {
			reply := replies[0]
			h.seqByQuery[query] = replies[1:]
			return reply.results, reply.err
		}
	}
	if h.errByQuery != nil {
		if err, ok := h.errByQuery[query]; ok {
			return nil, err
		}
	}
	if h.byQuery != nil {
		return h.byQuery[query], nil
	}
	return h.results, nil
}

func (h hydraStub) SearchRecent(ctx context.Context, mediaType string) ([]hydra.SearchResult, error) {
	if h.recentErr != nil {
		if err, ok := h.recentErr[mediaType]; ok {
			return nil, err
		}
	}
	if h.recent != nil {
		return h.recent[mediaType], nil
	}
	return h.results, nil
}

type fetcherStub struct {
	fileName string
	raw      []byte
}

func (f fetcherStub) Fetch(ctx context.Context, rawURL, indexerName string) (string, []byte, error) {
	return f.fileName, f.raw, nil
}

// countingFetcherFunc adapts a func to NZBFetcher, letting a test assert on
// how many times (if any) a real fetch was attempted.
type countingFetcherFunc func(ctx context.Context, rawURL string) (string, []byte, error)

func (f countingFetcherFunc) Fetch(ctx context.Context, rawURL, indexerName string) (string, []byte, error) {
	return f(ctx, rawURL)
}

type tmdbStub struct{}

func (tmdbStub) Enabled() bool { return true }
func (tmdbStub) MovieDetails(ctx context.Context, tmdbID int64) (tmdb.MovieDetails, error) {
	return tmdb.MovieDetails{Title: "Dune", Year: 2021, IMDbID: "tt1160419"}, nil
}
func (tmdbStub) TVDetails(ctx context.Context, tmdbID int64) (tmdb.TVDetails, error) {
	return tmdb.TVDetails{Name: "Loki", Year: 2021, IMDbID: "tt9140554"}, nil
}
func (tmdbStub) TVSeasonNumbers(_ context.Context, _ int64) ([]int, error) { return nil, nil }
func (tmdbStub) TVSeason(_ context.Context, _ int64, _ int) (tmdb.TVSeason, error) {
	return tmdb.TVSeason{}, nil
}

type tmdbDisabledStub struct{}

func (tmdbDisabledStub) Enabled() bool { return false }
func (tmdbDisabledStub) MovieDetails(ctx context.Context, tmdbID int64) (tmdb.MovieDetails, error) {
	return tmdb.MovieDetails{}, nil
}
func (tmdbDisabledStub) TVDetails(ctx context.Context, tmdbID int64) (tmdb.TVDetails, error) {
	return tmdb.TVDetails{}, nil
}
func (tmdbDisabledStub) TVSeasonNumbers(_ context.Context, _ int64) ([]int, error) { return nil, nil }
func (tmdbDisabledStub) TVSeason(_ context.Context, _ int64, _ int) (tmdb.TVSeason, error) {
	return tmdb.TVSeason{}, nil
}

type tvdbStub struct{}

func (tvdbStub) Enabled() bool { return true }
func (tvdbStub) SeriesDetails(ctx context.Context, tvdbID int64) (tvdb.SeriesDetails, error) {
	return tvdb.SeriesDetails{Name: "The Bear", Year: 2022, IMDbID: "tt14452776"}, nil
}

type syncBatchRepo struct {
	repoStub
	nextLibraryItemID atomic.Int64
	tvEnrichCalls     atomic.Int32
	tvEnriched        chan struct{}
}

func (r *syncBatchRepo) UpsertMovieRequest(context.Context, string, int64, string, int) (int64, bool, error) {
	return r.nextLibraryItemID.Add(1), true, nil
}

func (r *syncBatchRepo) UpsertEpisodeRequest(context.Context, string, int64, int64, string, int, int, int, string) (int64, bool, error) {
	return r.nextLibraryItemID.Add(1), true, nil
}

func (r *syncBatchRepo) EnrichTVFull(context.Context, int64, string, database.TVShowEnrichment) error {
	r.tvEnrichCalls.Add(1)
	select {
	case r.tvEnriched <- struct{}{}:
	default:
	}
	return nil
}

type countingBatchTMDB struct {
	tvCalls atomic.Int32
}

func (*countingBatchTMDB) Enabled() bool { return true }
func (*countingBatchTMDB) MovieDetails(context.Context, int64) (tmdb.MovieDetails, error) {
	return tmdb.MovieDetails{}, nil
}
func (c *countingBatchTMDB) TVDetails(context.Context, int64) (tmdb.TVDetails, error) {
	c.tvCalls.Add(1)
	return tmdb.TVDetails{Name: "Shared Show", Year: 2026}, nil
}
func (*countingBatchTMDB) TVSeasonNumbers(context.Context, int64) ([]int, error) {
	return nil, nil
}
func (*countingBatchTMDB) TVSeason(context.Context, int64, int) (tmdb.TVSeason, error) {
	return tmdb.TVSeason{}, nil
}

type blockingMovieTMDB struct {
	started  chan struct{}
	finished chan struct{}
}

func (*blockingMovieTMDB) Enabled() bool { return true }
func (c *blockingMovieTMDB) MovieDetails(ctx context.Context, _ int64) (tmdb.MovieDetails, error) {
	close(c.started)
	<-ctx.Done()
	close(c.finished)
	return tmdb.MovieDetails{}, ctx.Err()
}
func (*blockingMovieTMDB) TVDetails(context.Context, int64) (tmdb.TVDetails, error) {
	return tmdb.TVDetails{}, nil
}
func (*blockingMovieTMDB) TVSeasonNumbers(context.Context, int64) ([]int, error) {
	return nil, nil
}
func (*blockingMovieTMDB) TVSeason(context.Context, int64, int) (tmdb.TVSeason, error) {
	return tmdb.TVSeason{}, nil
}

type boundedMovieTMDB struct {
	active  atomic.Int32
	max     atomic.Int32
	calls   atomic.Int32
	started chan struct{}
	release chan struct{}
}

func (*boundedMovieTMDB) Enabled() bool { return true }
func (c *boundedMovieTMDB) MovieDetails(ctx context.Context, _ int64) (tmdb.MovieDetails, error) {
	c.calls.Add(1)
	active := c.active.Add(1)
	defer c.active.Add(-1)
	for {
		current := c.max.Load()
		if active <= current || c.max.CompareAndSwap(current, active) {
			break
		}
	}
	c.started <- struct{}{}
	select {
	case <-c.release:
		return tmdb.MovieDetails{Title: "Bounded Movie"}, nil
	case <-ctx.Done():
		return tmdb.MovieDetails{}, ctx.Err()
	}
}
func (*boundedMovieTMDB) TVDetails(context.Context, int64) (tmdb.TVDetails, error) {
	return tmdb.TVDetails{}, nil
}
func (*boundedMovieTMDB) TVSeasonNumbers(context.Context, int64) ([]int, error) {
	return nil, nil
}
func (*boundedMovieTMDB) TVSeason(context.Context, int64, int) (tmdb.TVSeason, error) {
	return tmdb.TVSeason{}, nil
}

type metadataOutcomeRepo struct {
	repoStub
	targets      []database.MetadataBackfillTarget
	outcomeReady chan struct{}
	mu           sync.Mutex
	movies       []int64
	shows        []int64
	outcome      []struct {
		libraryItemID int64
		status        database.MetadataRefreshStatus
		detail        string
	}
}

func (r *metadataOutcomeRepo) ListMetadataBackfillTargets(context.Context) ([]database.MetadataBackfillTarget, error) {
	return append([]database.MetadataBackfillTarget(nil), r.targets...), nil
}

func (r *metadataOutcomeRepo) EnrichMovieFull(_ context.Context, libraryItemID int64, _ database.MovieEnrichment) error {
	r.mu.Lock()
	r.movies = append(r.movies, libraryItemID)
	r.mu.Unlock()
	return nil
}

func (r *metadataOutcomeRepo) EnrichTVFull(_ context.Context, libraryItemID int64, _ string, _ database.TVShowEnrichment) error {
	r.mu.Lock()
	r.shows = append(r.shows, libraryItemID)
	r.mu.Unlock()
	return nil
}

func (r *metadataOutcomeRepo) RecordMetadataRefreshOutcome(_ context.Context, libraryItemID int64, _ string, status database.MetadataRefreshStatus, detail string) error {
	r.mu.Lock()
	r.outcome = append(r.outcome, struct {
		libraryItemID int64
		status        database.MetadataRefreshStatus
		detail        string
	}{libraryItemID: libraryItemID, status: status, detail: detail})
	ready := r.outcomeReady
	r.mu.Unlock()
	if ready != nil {
		select {
		case ready <- struct{}{}:
		default:
		}
	}
	return nil
}

type metadataOutcomeTMDB struct {
	movieCalls atomic.Int32
	tvCalls    atomic.Int32
}

func (*metadataOutcomeTMDB) Enabled() bool { return true }
func (c *metadataOutcomeTMDB) MovieDetails(_ context.Context, tmdbID int64) (tmdb.MovieDetails, error) {
	c.movieCalls.Add(1)
	if tmdbID == 99 {
		return tmdb.MovieDetails{}, errors.New("provider timeout")
	}
	return tmdb.MovieDetails{Title: "Backfill Movie"}, nil
}
func (c *metadataOutcomeTMDB) TVDetails(context.Context, int64) (tmdb.TVDetails, error) {
	c.tvCalls.Add(1)
	return tmdb.TVDetails{Name: "Backfill Show"}, nil
}
func (*metadataOutcomeTMDB) TVSeasonNumbers(context.Context, int64) ([]int, error) {
	return nil, nil
}
func (*metadataOutcomeTMDB) TVSeason(context.Context, int64, int) (tmdb.TVSeason, error) {
	return tmdb.TVSeason{}, nil
}

type tmdbFillMissingStub struct{}

func (tmdbFillMissingStub) Enabled() bool { return true }
func (tmdbFillMissingStub) MovieDetails(context.Context, int64) (tmdb.MovieDetails, error) {
	return tmdb.MovieDetails{}, nil
}
func (tmdbFillMissingStub) TVDetails(context.Context, int64) (tmdb.TVDetails, error) {
	return tmdb.TVDetails{}, nil
}
func (tmdbFillMissingStub) TVSeasonNumbers(_ context.Context, _ int64) ([]int, error) {
	return []int{1}, nil
}
func (tmdbFillMissingStub) TVSeason(_ context.Context, _ int64, seasonNumber int) (tmdb.TVSeason, error) {
	return tmdb.TVSeason{
		Episodes: []tmdb.TVEpisode{
			{EpisodeNumber: 1, Name: "Pilot", AirDate: "2024-01-01"},
			{EpisodeNumber: 2, Name: "Second", AirDate: "2024-01-08"},
		},
	}, nil
}

type tmdbFillMissingRecentStub struct{}

func (tmdbFillMissingRecentStub) Enabled() bool { return true }
func (tmdbFillMissingRecentStub) MovieDetails(context.Context, int64) (tmdb.MovieDetails, error) {
	return tmdb.MovieDetails{}, nil
}
func (tmdbFillMissingRecentStub) TVDetails(context.Context, int64) (tmdb.TVDetails, error) {
	return tmdb.TVDetails{}, nil
}
func (tmdbFillMissingRecentStub) TVSeasonNumbers(_ context.Context, _ int64) ([]int, error) {
	return []int{1}, nil
}
func (tmdbFillMissingRecentStub) TVSeason(_ context.Context, _ int64, _ int) (tmdb.TVSeason, error) {
	now := time.Now().UTC()
	return tmdb.TVSeason{
		Episodes: []tmdb.TVEpisode{
			{EpisodeNumber: 1, Name: "Fresh One", AirDate: now.AddDate(0, 0, -1).Format("2006-01-02")},
			{EpisodeNumber: 2, Name: "Fresh Two", AirDate: now.Format("2006-01-02")},
		},
	}, nil
}

func TestSyncRequests(t *testing.T) {
	repo := &repoStub{movieMetaReady: make(chan struct{}, 1), episodeMetaReady: make(chan struct{}, 1)}
	service := NewService(repo, seerrStub{requests: []seerr.Request{
		{ID: 1, Type: "movie", MediaTitle: "Dune", MediaYear: 2021, TMDBID: 438631},
		{ID: 2, Type: "tv", MediaTitle: "Loki", MediaYear: 2021, TVDBID: 362472, TMDBID: 84958, SeasonNumber: 2, EpisodeNumber: 1},
	}}, hydraStub{})
	service.SetTMDBClient(tmdbStub{})

	result, err := service.SyncRequests(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Created != 2 || repo.movieCalls != 1 || repo.tvCalls != 1 {
		t.Fatalf("unexpected sync result %+v repo=%+v", result, repo)
	}
	waitForSignal(t, repo.movieMetaReady)
	waitForSignal(t, repo.episodeMetaReady)
	movieMeta, episodeMeta := repo.metadata()
	if movieMeta.tmdbID != 438631 || movieMeta.imdbID != "tt1160419" || movieMeta.title != "Dune" {
		t.Fatalf("unexpected movie metadata %+v", movieMeta)
	}
	if episodeMeta.tmdbID != 84958 || episodeMeta.show != "Loki" || episodeMeta.imdbID != "tt9140554" {
		t.Fatalf("unexpected episode metadata %+v", episodeMeta)
	}
}

func TestSyncRequestsCoalescesOverlappingCalls(t *testing.T) {
	repo := &repoStub{existingRequests: true}
	client := &blockingSeerrStub{
		seerrStub: seerrStub{requests: []seerr.Request{
			{ID: 91, Type: "movie", MediaTitle: "Shared Sync", MediaYear: 2026, TMDBID: 910091},
		}},
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	service := NewService(repo, client, hydraStub{})

	type syncOutcome struct {
		result SyncResult
		err    error
	}
	ownerDone := make(chan syncOutcome, 1)
	go func() {
		result, err := service.SyncRequests(context.Background())
		ownerDone <- syncOutcome{result: result, err: err}
	}()

	select {
	case <-client.started:
	case <-time.After(time.Second):
		t.Fatal("initial request sync did not start")
	}

	waiterCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := service.SyncRequests(waiterCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("overlapping caller error = %v, want context deadline exceeded", err)
	}
	if calls := client.calls.Load(); calls != 1 {
		t.Fatalf("overlapping caller started %d Seerr fetches, want 1", calls)
	}

	close(client.release)
	select {
	case outcome := <-ownerDone:
		if outcome.err != nil {
			t.Fatalf("initial request sync: %v", outcome.err)
		}
		if outcome.result.Seen != 1 || outcome.result.Created != 0 {
			t.Fatalf("unexpected initial sync result: %+v", outcome.result)
		}
	case <-time.After(time.Second):
		t.Fatal("initial request sync did not finish")
	}
	if repo.movieCalls != 1 {
		t.Fatalf("overlapping sync performed %d movie upserts, want 1", repo.movieCalls)
	}

	if _, err := service.SyncRequests(context.Background()); err != nil {
		t.Fatalf("sync after completed flight: %v", err)
	}
	if calls := client.calls.Load(); calls != 2 {
		t.Fatalf("completed flight was not cleared: Seerr fetches = %d, want 2", calls)
	}
}

func TestSyncRequestsTVDBFallback(t *testing.T) {
	repo := &metadataOutcomeRepo{
		repoStub:     repoStub{episodeMetaReady: make(chan struct{}, 1)},
		outcomeReady: make(chan struct{}, 1),
	}
	service := NewService(repo, seerrStub{requests: []seerr.Request{
		{ID: 3, Type: "tv", MediaTitle: "The Bear", MediaYear: 2022, TVDBID: 412567, SeasonNumber: 1, EpisodeNumber: 1, EpisodeTitle: "System"},
	}}, hydraStub{})
	service.SetTMDBClient(tmdbDisabledStub{})
	service.SetTVDBClient(tvdbStub{})
	t.Cleanup(service.Close)

	result, err := service.SyncRequests(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Created != 1 || repo.tvCalls != 1 {
		t.Fatalf("unexpected sync result %+v repo=%+v", result, repo)
	}
	waitForSignal(t, repo.episodeMetaReady)
	waitForSignal(t, repo.outcomeReady)
	_, episodeMeta := repo.metadata()
	if episodeMeta.tmdbID != 0 || episodeMeta.show != "The Bear" || episodeMeta.imdbID != "tt14452776" || episodeMeta.year != 2022 {
		t.Fatalf("unexpected episode metadata %+v", episodeMeta)
	}
	repo.mu.Lock()
	defer repo.mu.Unlock()
	if len(repo.outcome) != 1 || repo.outcome[0].status != database.MetadataRefreshSkipped {
		t.Fatalf("TVDB-only fallback outcome = %+v, want skipped rich-metadata refresh", repo.outcome)
	}
}

func TestSyncRequestsSkipsEnrichmentForExistingItems(t *testing.T) {
	repo := &repoStub{
		existingRequests: true,
		movieMetaReady:   make(chan struct{}, 1),
		episodeMetaReady: make(chan struct{}, 1),
	}
	service := NewService(repo, seerrStub{requests: []seerr.Request{
		{ID: 1, Type: "movie", MediaTitle: "Dune", MediaYear: 2021, TMDBID: 438631},
		{ID: 2, Type: "tv", MediaTitle: "Loki", MediaYear: 2021, TVDBID: 362472, TMDBID: 84958, SeasonNumber: 2, EpisodeNumber: 1},
	}}, hydraStub{})
	service.SetTMDBClient(tmdbStub{})

	result, err := service.SyncRequests(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Created != 0 || repo.movieCalls != 1 || repo.tvCalls != 1 {
		t.Fatalf("unexpected sync result %+v repo=%+v", result, repo)
	}
	select {
	case <-repo.movieMetaReady:
		t.Fatal("existing movie was enriched")
	case <-repo.episodeMetaReady:
		t.Fatal("existing episode was enriched")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestSyncRequestsBatchesSameShowEnrichment(t *testing.T) {
	repo := &syncBatchRepo{tvEnriched: make(chan struct{}, 1)}
	requests := make([]seerr.Request, 12)
	for i := range requests {
		requests[i] = seerr.Request{
			ID:            int64(i + 1),
			Type:          "tv",
			MediaTitle:    "Shared Show",
			MediaYear:     2026,
			TMDBID:        740001,
			TVDBID:        840001,
			SeasonNumber:  1,
			EpisodeNumber: i + 1,
			EpisodeTitle:  fmt.Sprintf("Episode %d", i+1),
		}
	}
	client := &countingBatchTMDB{}
	service := NewService(repo, seerrStub{requests: requests}, hydraStub{})
	service.SetTMDBClient(client)
	t.Cleanup(service.Close)

	result, err := service.SyncRequests(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Created != len(requests) {
		t.Fatalf("created = %d, want %d", result.Created, len(requests))
	}
	waitForSignal(t, repo.tvEnriched)
	service.Close()
	if calls := client.tvCalls.Load(); calls != 1 {
		t.Fatalf("same-show TMDB lookups = %d, want 1", calls)
	}
	if calls := repo.tvEnrichCalls.Load(); calls != 1 {
		t.Fatalf("same-show repository enrichments = %d, want 1", calls)
	}
}

func TestRequestEnrichmentStopsWithServiceLifecycle(t *testing.T) {
	repo := &syncBatchRepo{tvEnriched: make(chan struct{}, 1)}
	client := &blockingMovieTMDB{started: make(chan struct{}), finished: make(chan struct{})}
	service := NewService(repo, seerrStub{requests: []seerr.Request{{
		ID: 1, Type: "movie", MediaTitle: "Lifecycle Movie", MediaYear: 2026, TMDBID: 750001,
	}}}, hydraStub{})
	service.SetTMDBClient(client)
	lifecycleCtx, cancelLifecycle := context.WithCancel(context.Background())
	service.BindLifecycleContext(lifecycleCtx)

	if _, err := service.SyncRequests(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitForSignal(t, client.started)
	cancelLifecycle()
	waitForSignal(t, client.finished)

	closed := make(chan struct{})
	go func() {
		service.Close()
		close(closed)
	}()
	waitForSignal(t, closed)
}

func TestRequestEnrichmentBatchBoundsProviderConcurrency(t *testing.T) {
	const requestCount = 20
	repo := &syncBatchRepo{tvEnriched: make(chan struct{}, 1)}
	requests := make([]seerr.Request, requestCount)
	for i := range requests {
		requests[i] = seerr.Request{
			ID: int64(i + 1), Type: "movie", MediaTitle: fmt.Sprintf("Movie %d", i+1),
			MediaYear: 2026, TMDBID: int64(760000 + i),
		}
	}
	client := &boundedMovieTMDB{
		started: make(chan struct{}, requestCount),
		release: make(chan struct{}),
	}
	service := NewService(repo, seerrStub{requests: requests}, hydraStub{})
	service.SetTMDBClient(client)

	if _, err := service.SyncRequests(context.Background()); err != nil {
		t.Fatal(err)
	}
	for range tmdbEnrichWorkers {
		waitForSignal(t, client.started)
	}
	select {
	case <-client.started:
		t.Fatalf("more than %d provider calls started concurrently", tmdbEnrichWorkers)
	case <-time.After(100 * time.Millisecond):
	}
	close(client.release)
	for range requestCount - tmdbEnrichWorkers {
		waitForSignal(t, client.started)
	}
	service.Close()
	if calls := client.calls.Load(); calls != requestCount {
		t.Fatalf("provider calls = %d, want %d", calls, requestCount)
	}
	if maximum := client.max.Load(); maximum != tmdbEnrichWorkers {
		t.Fatalf("maximum provider concurrency = %d, want %d", maximum, tmdbEnrichWorkers)
	}
}

func TestSyncRequestsDispatchesCreatedItemsAfterEnrichment(t *testing.T) {
	repo := &syncBatchRepo{}
	client := &boundedMovieTMDB{
		started: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	queue := newWorkQueueStub()
	service := NewService(repo, seerrStub{requests: []seerr.Request{{
		ID: 1, Type: "movie", TMDBID: 770001,
	}}}, hydraStub{})
	service.SetTMDBClient(client)
	service.WorkQueue = queue
	t.Cleanup(service.Close)

	result, err := service.SyncRequests(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Created != 1 {
		t.Fatalf("created = %d, want 1", result.Created)
	}
	waitForSignal(t, client.started)
	if depth := queue.Depth(context.Background()); depth != 0 {
		t.Fatalf("queue depth before enrichment = %d, want 0", depth)
	}

	close(client.release)
	deadline := time.Now().Add(time.Second)
	for queue.Depth(context.Background()) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if depth := queue.Depth(context.Background()); depth != 1 {
		t.Fatalf("queue depth after enrichment = %d, want 1", depth)
	}
}

func TestBackfillMetadataReportsFailuresAndUsesTypedKeys(t *testing.T) {
	// Old arithmetic key: 1*1_000_000+2 collided with movie TMDB ID 1_000_002.
	repo := &metadataOutcomeRepo{targets: []database.MetadataBackfillTarget{
		{LibraryItemID: 11, MediaType: "movie", TMDBID: 1_000_002},
		{LibraryItemID: 12, MediaType: "episode", TMDBID: 2, TVDBID: 1, EpisodeTitle: "Pilot"},
		{LibraryItemID: 13, MediaType: "movie", TMDBID: 99},
	}}
	client := &metadataOutcomeTMDB{}
	service := NewService(repo, nil, hydraStub{})
	service.SetTMDBClient(client)
	defer service.Close()

	result, err := service.BackfillMetadata(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.ProcessedMovies != 2 || result.ProcessedShows != 1 || result.Enriched != 2 || result.Failed != 1 || result.Skipped != 0 {
		t.Fatalf("unexpected result: %+v", result)
	}
	if calls := client.movieCalls.Load(); calls != 2 {
		t.Fatalf("movie lookups = %d, want 2", calls)
	}
	if calls := client.tvCalls.Load(); calls != 1 {
		t.Fatalf("show lookups = %d, want 1; typed key must not collide with movie", calls)
	}
	repo.mu.Lock()
	defer repo.mu.Unlock()
	if len(repo.movies) != 1 || len(repo.shows) != 1 {
		t.Fatalf("successful repository enrichments movies=%v shows=%v", repo.movies, repo.shows)
	}
	if len(repo.outcome) != 3 {
		t.Fatalf("persisted outcomes = %+v, want two successes and one failure", repo.outcome)
	}
	statuses := make(map[int64]database.MetadataRefreshStatus, len(repo.outcome))
	var failureDetail string
	for _, outcome := range repo.outcome {
		statuses[outcome.libraryItemID] = outcome.status
		if outcome.libraryItemID == 13 {
			failureDetail = outcome.detail
		}
	}
	if statuses[11] != database.MetadataRefreshSucceeded || statuses[12] != database.MetadataRefreshSucceeded || statuses[13] != database.MetadataRefreshFailed || !strings.Contains(failureDetail, "provider timeout") {
		t.Fatalf("unexpected persisted outcomes: %+v", repo.outcome)
	}
}

func TestBackfillMetadataReportsProviderUnavailableAsSkipped(t *testing.T) {
	repo := &metadataOutcomeRepo{targets: []database.MetadataBackfillTarget{
		{LibraryItemID: 21, MediaType: "movie", TMDBID: 101},
		{LibraryItemID: 22, MediaType: "episode", TMDBID: 102, TVDBID: 202},
	}}
	service := NewService(repo, nil, hydraStub{})
	service.SetTMDBClient(tmdbDisabledStub{})
	defer service.Close()

	result, err := service.BackfillMetadata(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.ProcessedMovies != 1 || result.ProcessedShows != 1 || result.Enriched != 0 || result.Failed != 0 || result.Skipped != 2 {
		t.Fatalf("unexpected result: %+v", result)
	}
	repo.mu.Lock()
	defer repo.mu.Unlock()
	if len(repo.outcome) != 2 || repo.outcome[0].status != database.MetadataRefreshSkipped || repo.outcome[1].status != database.MetadataRefreshSkipped {
		t.Fatalf("persisted outcomes = %+v, want two skips", repo.outcome)
	}
}

func TestSABPushIdempotencyKeyUsesContentAndMediaScope(t *testing.T) {
	bodyA := []byte("first nzb")
	bodyB := []byte("second nzb")
	if sabPushIdempotencyKey(bodyA, "movie") == sabPushIdempotencyKey(bodyB, "movie") {
		t.Fatal("different NZB bodies must not share a key")
	}
	if sabPushIdempotencyKey(bodyA, "movie") == sabPushIdempotencyKey(bodyA, "tv") {
		t.Fatal("different media scopes must not share a key")
	}
	if sabPushIdempotencyKey(bodyA, " Movie ") != sabPushIdempotencyKey(bodyA, "movie") {
		t.Fatal("media scope normalization must be stable")
	}
}

type existingSABPushRepo struct {
	repoStub
}

func (r *existingSABPushRepo) CreateImportedNZBIfAbsent(_ context.Context, _ database.ImportedNZB) (database.QueueSnapshot, bool, error) {
	return database.QueueSnapshot{LibraryItemID: 42}, false, nil
}

func TestImportNZBFromPushDoesNotRestartExistingImport(t *testing.T) {
	repo := &existingSABPushRepo{}
	service := NewService(repo, nil, hydraStub{})
	raw := []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Dune (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`)
	nzoID, err := service.ImportNZBFromPush(context.Background(), bytes.NewReader(raw), "Dune.nzb", "movie")
	if err != nil {
		t.Fatal(err)
	}
	if nzoID != "item-42" {
		t.Fatalf("nzo_id = %q, want item-42", nzoID)
	}
}

func TestImportNZBFromPushRejectsConfiguredUploadLimit(t *testing.T) {
	service := NewService(&repoStub{}, nil, hydraStub{})
	service.SetPushNZBUploadLimit(4)

	_, err := service.ImportNZBFromPush(context.Background(), strings.NewReader("12345"), "large.nzb", "movie")
	if !errors.Is(err, nzb.ErrUploadTooLarge) {
		t.Fatalf("expected ErrUploadTooLarge, got %v", err)
	}
}

func waitForSignal(t *testing.T, ready <-chan struct{}) {
	t.Helper()
	select {
	case <-ready:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for background enrichment")
	}
}

func TestCreateSeerrSeasonRequest(t *testing.T) {
	seerrClient := &seasonRequestSeerrStub{
		seerrStub: seerrStub{
			requests: []seerr.Request{
				{ID: 2, Type: "tv", MediaTitle: "Loki", MediaYear: 2021, TVDBID: 362472, TMDBID: 84958, SeasonNumber: 2, EpisodeNumber: 1},
			},
		},
	}
	service := NewService(&repoStub{}, seerrClient, hydraStub{})

	result, err := service.CreateSeerrSeasonRequest(context.Background(), 84958, []int{2})
	if err != nil {
		t.Fatal(err)
	}
	if result.Seen != 1 || result.Created != 1 {
		t.Fatalf("unexpected sync result %+v", result)
	}
	if seerrClient.seasonRequestID != 84958 {
		t.Fatalf("unexpected tmdb id %d", seerrClient.seasonRequestID)
	}
	if len(seerrClient.seasonNumbers) != 1 || seerrClient.seasonNumbers[0] != 2 {
		t.Fatalf("unexpected seasons %+v", seerrClient.seasonNumbers)
	}
}

func TestSearchLibrary(t *testing.T) {
	repo := &repoStub{
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			MovieYear:     2021,
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{results: []hydra.SearchResult{
		{Title: "Dune.2021.1080p.WEB-DL.x265-GRP", Link: "http://example/nzb", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
		{Title: "Other.Movie.2021.720p", Link: "http://example/other", Indexer: "hydra", SizeBytes: 4567, PublishedAt: time.Now()},
	}})
	service.fetcher = fetcherStub{
		fileName: "dune.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Dune (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	result, err := service.SearchLibrary(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if result.CandidateCount != 2 || result.SelectedReleaseID == nil {
		t.Fatalf("unexpected result %+v", result)
	}
	if len(repo.searchApplied) != 2 || repo.searchApplied[0].Rejected {
		t.Fatalf("unexpected candidates %+v", repo.searchApplied)
	}
	if repo.fetching != 88 || repo.indexed != 99 || repo.imported.FileName != "dune.nzb" {
		t.Fatalf("unexpected import state fetching=%d indexed=%d imported=%+v", repo.fetching, repo.indexed, repo.imported)
	}
}

func TestSearchLibraryFallsBackToLaterQuery(t *testing.T) {
	repo := &repoStub{
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			IMDbID:        "tt1160419",
			MovieYear:     2021,
		},
	}
	var queries []string
	service := NewService(repo, seerrStub{}, hydraStub{byQuery: map[string][]hydra.SearchResult{
		"tt1160419": {},
		"Dune 2021": {
			{Title: "Dune.2021.1080p.WEB-DL.x265-GRP", Link: "http://example/nzb", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
		},
	}, queries: &queries})
	service.fetcher = fetcherStub{
		fileName: "dune.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Dune (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	result, err := service.SearchLibrary(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if result.SelectedReleaseID == nil || result.Query != "Dune 2021" {
		t.Fatalf("unexpected result %+v", result)
	}
	if len(queries) < 2 || queries[0] != "tt1160419" || queries[1] != "Dune 2021" {
		t.Fatalf("unexpected queries %+v", queries)
	}
}

func TestSearchLibraryUsesStructuredIMDbSearchRequest(t *testing.T) {
	repo := &repoStub{
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			IMDbID:        "tt1160419",
			MovieYear:     2021,
		},
	}
	var requests []hydra.SearchRequest
	service := NewService(repo, seerrStub{}, hydraStub{
		byQuery: map[string][]hydra.SearchResult{
			"tt1160419": {
				{Title: "Dune.2021.1080p.WEB-DL.x265-GRP", Link: "http://example/nzb", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
			},
		},
		requests: &requests,
	})
	service.fetcher = fetcherStub{
		fileName: "dune.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Dune (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	result, err := service.SearchLibrary(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if result.SelectedReleaseID == nil {
		t.Fatalf("expected selected release, got %+v", result)
	}
	if len(requests) == 0 || requests[0].IMDbID != "tt1160419" || requests[0].MediaType != "movie" {
		t.Fatalf("expected structured movie request, got %+v", requests)
	}
	if requests[0].Query != "" {
		t.Fatalf("expected id-only lookup to omit free-text query, got %+v", requests[0])
	}
}

func TestSearchLibraryMarksMetadataConflictWithoutHydraCall(t *testing.T) {
	repo := &repoStub{conflict: "metadata_conflict"}
	var requests []hydra.SearchRequest
	hydraClient := hydraStub{requests: &requests}
	service := NewService(repo, nil, hydraClient)

	result, err := service.SearchLibrary(context.Background(), 34)
	if err != nil {
		t.Fatalf("SearchLibrary error = %v", err)
	}
	if result.LibraryItemID != 34 {
		t.Fatalf("expected library item 34, got %+v", result)
	}
	if len(repo.searchFailed) != 1 || repo.searchFailed[0] != "34:metadata_conflict" {
		t.Fatalf("expected metadata_conflict failure, got %#v", repo.searchFailed)
	}
	if len(requests) != 0 {
		t.Fatalf("expected no hydra search, got %#v", requests)
	}
}

// TestSearchLibrarySkipsSearchWithNoTitleToVerifyAgainst guards against the
// cross-show contamination bug found in production: containsNormalized's
// title check trivially accepts ANY candidate when the required title
// tokenizes to zero words (see ranking.titlesWordMatch). A library item
// whose show/episode metadata hasn't finished populating yet (Title and
// ShowTitle both blank) must never reach Hydra/ranking at all -- two real
// shows each had a completely unrelated show's season pack selected and
// fanned out across every sibling episode this way.
func TestSearchLibrarySkipsSearchWithNoTitleToVerifyAgainst(t *testing.T) {
	repo := &repoStub{searchInput: database.LibrarySearchInput{LibraryItemID: 77, MediaType: "episode"}}
	var requests []hydra.SearchRequest
	hydraClient := hydraStub{requests: &requests}
	service := NewService(repo, nil, hydraClient)

	result, err := service.SearchLibrary(context.Background(), 77)
	if err != nil {
		t.Fatalf("SearchLibrary error = %v", err)
	}
	if result.LibraryItemID != 77 {
		t.Fatalf("expected library item 77, got %+v", result)
	}
	if len(repo.searchFailed) != 1 || repo.searchFailed[0] != "77:no title available to verify search results against" {
		t.Fatalf("expected a no-title search-failed marker, got %#v", repo.searchFailed)
	}
	if len(requests) != 0 {
		t.Fatalf("expected no hydra search when there is no title to verify against, got %#v", requests)
	}
}

func TestSearchLibraryFallsBackWhenEarlierQueryOnlyReturnsRejectedCandidates(t *testing.T) {
	repo := &repoStub{
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			IMDbID:        "tt1160419",
			MovieYear:     2021,
		},
	}
	var queries []string
	service := NewService(repo, seerrStub{}, hydraStub{byQuery: map[string][]hydra.SearchResult{
		"tt1160419": {
			{Title: "Other.Movie.2022.720p", Link: "http://example/bad", Indexer: "hydra", SizeBytes: 555, PublishedAt: time.Now()},
		},
		"Dune 2021": {
			{Title: "Dune.2021.1080p.WEB-DL.x265-GRP", Link: "http://example/good", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
		},
	}, queries: &queries})
	service.fetcher = fetcherStub{
		fileName: "dune.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Dune (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	result, err := service.SearchLibrary(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if result.SelectedReleaseID == nil || result.Query != "Dune 2021" {
		t.Fatalf("unexpected result %+v", result)
	}
	if len(queries) < 2 || queries[0] != "tt1160419" || queries[1] != "Dune 2021" {
		t.Fatalf("unexpected queries %+v", queries)
	}
	if len(repo.searchApplied) != 2 || repo.searchApplied[0].Rejected || repo.searchApplied[0].ExternalURL != "http://example/good" {
		t.Fatalf("unexpected final candidates %+v", repo.searchApplied)
	}
}

func TestSearchLibraryPrefersExactEpisodeOverSeasonPack(t *testing.T) {
	repo := &repoStub{
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "episode",
			Title:         "Loki S01E02",
			ShowTitle:     "Loki",
			ShowYear:      2021,
			SeasonNumber:  1,
			EpisodeNumber: 2,
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{results: []hydra.SearchResult{
		{Title: "Loki.Season.1.Complete.1080p.WEB-DL", Link: "http://example/pack", Indexer: "hydra", SizeBytes: 5000, PublishedAt: time.Now()},
		{Title: "Loki.S01E02.1080p.WEB-DL", Link: "http://example/exact", Indexer: "hydra", SizeBytes: 1200, PublishedAt: time.Now()},
	}})
	service.fetcher = fetcherStub{
		fileName: "loki.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Loki S01E02.mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.tv</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	result, err := service.SearchLibrary(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if result.SelectedReleaseID == nil {
		t.Fatalf("expected selected release, got %+v", result)
	}
	if len(repo.searchApplied) != 2 {
		t.Fatalf("unexpected candidates %+v", repo.searchApplied)
	}
	if repo.searchApplied[0].Title != "Loki.S01E02.1080p.WEB-DL" {
		t.Fatalf("expected exact episode ranked first, got %+v", repo.searchApplied)
	}
}

// TestHasSeasonPackTokenIgnoresRepackTag guards against a real production bug
// (House of the Dragon S03): "REPACK" is a routine "corrected re-release" tag
// with no relation to season packs, but a bare substring check on "pack"
// matched inside it, so filterToPacksOnly kept an ordinary single-episode
// REPACK release as if it were a season pack — trySeasonPack then selected it
// for unrelated episodes of the season that hadn't aired yet.
func TestHasSeasonPackTokenIgnoresRepackTag(t *testing.T) {
	singleEpisodeRepack := normalizeSearchText("House.of.the.Dragon.S03E02.REPACK.Queens.Landing.1080p.AMZN.WEB-DL.DD+5.1.H.264-playWEB")
	if hasSeasonPackToken(singleEpisodeRepack, 3) {
		t.Fatalf("REPACK single-episode release must not be classified as a season pack: %q", singleEpisodeRepack)
	}

	genuinePack := normalizeSearchText("House.of.the.Dragon.S03.Complete.1080p.AMZN.WEB-DL.DD+5.1.H.264-GRP")
	if !hasSeasonPackToken(genuinePack, 3) {
		t.Fatalf("expected a genuine season pack to still be detected: %q", genuinePack)
	}

	repackedPack := normalizeSearchText("House.of.the.Dragon.S03.REPACK.Complete.1080p.AMZN.WEB-DL.DD+5.1.H.264-GRP")
	if !hasSeasonPackToken(repackedPack, 3) {
		t.Fatalf("expected a repacked season pack (still containing the standalone word 'complete') to be detected: %q", repackedPack)
	}
}

func TestFilterToPacksOnlyDropsRepackSingleEpisode(t *testing.T) {
	candidates := []database.SearchCandidateRecord{
		{Title: "House.of.the.Dragon.S03E02.REPACK.Queens.Landing.1080p.AMZN.WEB-DL.DD+5.1.H.264-playWEB", ExternalURL: "http://example/repack-e02"},
		{Title: "House.of.the.Dragon.S03.Complete.1080p.AMZN.WEB-DL.DD+5.1.H.264-GRP", ExternalURL: "http://example/pack"},
	}
	filtered := filterToPacksOnly(candidates, 3)
	if len(filtered) != 1 || filtered[0].ExternalURL != "http://example/pack" {
		t.Fatalf("expected only the genuine season pack to survive filtering, got %+v", filtered)
	}
}

// TestMergeSearchCandidatesCollapsesSameIndexerSameTitleDifferentURL guards
// against a real production bug: NZB Finder sent a warning threatening account
// termination after repeated duplicate downloads of the same releases. Root
// cause was that the same indexer can mint a fresh external_url/GUID for the
// same underlying release across different search tiers within one search
// pass (e.g. a tier1 ID search and a tier2 title search both matching the
// same posting). Keying merge dedup purely on ExternalURL let that "same"
// release survive into release_candidates as multiple distinct rows, and
// FailSelectedReleaseAndPromoteNext's fallback chain cycled between them on
// failure, re-fetching the identical NZB under a different URL every time.
func TestMergeSearchCandidatesCollapsesSameIndexerSameTitleDifferentURL(t *testing.T) {
	tier1 := []database.SearchCandidateRecord{
		{Title: "NCIS.Los.Angeles.S09E02.Peruanische.Blueten.GERMAN.DUBBED.WebHDRiP.x264-SOF", ExternalURL: "http://hydra/getnzb/api/111", IndexerName: "NZB Finder", SizeBytes: 1_000_000_000, Score: 50},
	}
	tier2 := []database.SearchCandidateRecord{
		{Title: "NCIS.Los.Angeles.S09E02.Peruanische.Blueten.GERMAN.DUBBED.WebHDRiP.x264-SOF", ExternalURL: "http://hydra/getnzb/api/222", IndexerName: "NZB Finder", SizeBytes: 1_000_000_000, Score: 50},
	}
	merged := mergeSearchCandidates(tier1, tier2)
	if len(merged) != 1 {
		t.Fatalf("expected the two same-indexer, same-title hits to collapse into 1 candidate, got %d: %+v", len(merged), merged)
	}
}

// TestMergeSearchCandidatesKeepsSameTitleFromDifferentIndexers preserves the
// documented, intentional behavior: the same release reported by two
// different indexers stays as two separate candidates so the fallback chain
// can still try every available source.
func TestMergeSearchCandidatesKeepsSameTitleFromDifferentIndexers(t *testing.T) {
	existing := []database.SearchCandidateRecord{
		{Title: "Show.S01E01.1080p.WEB-DL", ExternalURL: "http://hydra/a", IndexerName: "NZBGeek", SizeBytes: 1_000_000_000, Score: 50},
	}
	incoming := []database.SearchCandidateRecord{
		{Title: "Show.S01E01.1080p.WEB-DL", ExternalURL: "http://hydra/b", IndexerName: "NZB Finder", SizeBytes: 1_000_000_000, Score: 50},
	}
	merged := mergeSearchCandidates(existing, incoming)
	if len(merged) != 2 {
		t.Fatalf("expected the two different-indexer hits to stay separate, got %d: %+v", len(merged), merged)
	}
}

// TestMergeSearchCandidatesCollapsesIdenticalExternalURLDespiteDifferentTitle
// guards the fix requested 2026-07-17: two entries with the exact same
// getnzb URL/GUID are unambiguously the same underlying release even when
// their titles don't normalize to the same (title, indexer) group -- e.g. a
// scene tag NZBHydra2 reports slightly differently across merged tiers.
// Without this, both could survive as separate release_candidates rows, and
// the promotion chain could "fail over" to a candidate that's secretly the
// same URL that just failed.
func TestMergeSearchCandidatesCollapsesIdenticalExternalURLDespiteDifferentTitle(t *testing.T) {
	existing := []database.SearchCandidateRecord{
		{Title: "Show.S01E01.1080p.WEB-DL-GRP", ExternalURL: "http://hydra/getnzb/api/999", IndexerName: "NZB Finder", SizeBytes: 1_000_000_000, Score: 50},
	}
	incoming := []database.SearchCandidateRecord{
		// Same URL, differently-formatted title (extra release-group suffix) --
		// would NOT normalize to the same groupKey as the entry above.
		{Title: "Show S01E01 1080p WEB-DL GRP REPACK", ExternalURL: "http://hydra/getnzb/api/999", IndexerName: "NZB Finder", SizeBytes: 1_000_000_000, Score: 60},
	}
	merged := mergeSearchCandidates(existing, incoming)
	if len(merged) != 1 {
		t.Fatalf("expected identical-URL entries to collapse into 1 candidate despite differing titles, got %d: %+v", len(merged), merged)
	}
	if merged[0].Score != 60 {
		t.Fatalf("expected the higher-scored duplicate to win, got score %d", merged[0].Score)
	}
}

// TestDedupeSearchResultsByLinkCollapsesIdenticalLinkDespiteDifferentTitle is
// the dedupeSearchResults (single-response) counterpart to
// TestMergeSearchCandidatesCollapsesIdenticalExternalURLDespiteDifferentTitle.
func TestDedupeSearchResultsByLinkCollapsesIdenticalLinkDespiteDifferentTitle(t *testing.T) {
	results := []hydra.SearchResult{
		{Title: "Show.S01E01.1080p.WEB-DL-GRP", Link: "http://hydra/getnzb/api/999", Indexer: "NZB Finder", SizeBytes: 1_000_000_000, IndexerScore: 10, Grabs: 5},
		{Title: "Show S01E01 1080p WEB-DL GRP REPACK", Link: "http://hydra/getnzb/api/999", Indexer: "NZB Finder", SizeBytes: 1_000_000_000, IndexerScore: 20, Grabs: 1},
	}
	out := dedupeSearchResults(results)
	if len(out) != 1 {
		t.Fatalf("expected identical-Link entries to collapse into 1 result despite differing titles, got %d: %+v", len(out), out)
	}
	if out[0].IndexerScore != 20 {
		t.Fatalf("expected the higher-IndexerScore duplicate to win, got %+v", out[0])
	}
}

func TestSearchLibraryPenalizesPreviouslyFailedCandidateAcrossRefresh(t *testing.T) {
	repo := &repoStub{
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			MovieYear:     2021,
		},
		history: map[string]database.CandidateHistory{
			"http://example/old": {
				ExternalURL:       "http://example/old",
				FailureCount:      2,
				LastFailureReason: "context deadline exceeded",
			},
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{results: []hydra.SearchResult{
		{Title: "Dune.2021.1080p.WEB-DL.x265-GRP", Link: "http://example/old", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
		{Title: "Dune.2021.1080p.WEB-DL.x265-NEW", Link: "http://example/new", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
	}})
	service.fetcher = fetcherStub{
		fileName: "dune.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Dune (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	result, err := service.SearchLibrary(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if result.SelectedReleaseID == nil {
		t.Fatalf("expected selected release, got %+v", result)
	}
	if len(repo.searchApplied) != 2 {
		t.Fatalf("unexpected candidates %+v", repo.searchApplied)
	}
	if repo.searchApplied[0].ExternalURL != "http://example/new" {
		t.Fatalf("expected clean candidate ranked first, got %+v", repo.searchApplied)
	}
	if repo.searchApplied[1].FailureCount != 2 || repo.searchApplied[1].LastFailureReason != "context deadline exceeded" {
		t.Fatalf("expected history carried forward, got %+v", repo.searchApplied[1])
	}
	if !repo.searchApplied[1].Rejected {
		t.Fatalf("expected previously failed candidate to be durably rejected after 2 hard failures: %+v", repo.searchApplied[1])
	}
}

func TestSearchLibraryRejectsSinglePreviouslyFailedHardCandidate(t *testing.T) {
	// Hard failure (e.g. context deadline) on first attempt → durably rejected (threshold=1).
	// No selectable candidates remain so no release is selected.
	repo := &repoStub{
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			MovieYear:     2021,
		},
		history: map[string]database.CandidateHistory{
			"http://example/old": {
				ExternalURL:       "http://example/old",
				FailureCount:      1,
				LastFailureReason: "context deadline exceeded",
			},
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{results: []hydra.SearchResult{
		{Title: "Dune.2021.1080p.WEB-DL.x265-GRP", Link: "http://example/old", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
	}})
	service.fetcher = fetcherStub{
		fileName: "dune.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Dune (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	result, err := service.SearchLibrary(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if result.SelectedReleaseID != nil {
		t.Fatalf("expected no selection when only candidate has a hard failure, got %+v", result)
	}
}

// TestSearchLibraryDurablyRejectsArchiveFailureOnFirstRecurrence guards a
// real production incident (2026-07-17): archive_headers_invalid (and
// article-missing/430 preflight reasons) used to be treated as "soft" here,
// tolerating up to 3 real fetch attempts (with a reduced effective failure
// count) before durably rejecting -- on the theory those failures might be
// transient. They aren't: a corrupt archive header or a confirmed-gone NNTP
// article produces the exact same result on every retry. That leniency was
// the confirmed direct cause of a second NZB Finder account-termination
// warning (91 duplicate downloads across 23 releases). Every failure reason
// must now durably reject a candidate on its first recurrence, with no
// special-cased exceptions for archive/preflight reasons.
func TestSearchLibraryDurablyRejectsArchiveFailureOnFirstRecurrence(t *testing.T) {
	repo := &repoStub{
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			MovieYear:     2021,
		},
		history: map[string]database.CandidateHistory{
			"http://example/archive": {
				ExternalURL:       "http://example/archive",
				FailureCount:      1,
				LastFailureReason: "archive_headers_invalid",
			},
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{results: []hydra.SearchResult{
		{Title: "Dune.2021.1080p.WEB-DL.x265-ARCHIVE", Link: "http://example/archive", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
	}})

	result, err := service.SearchLibrary(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if result.SelectedReleaseID != nil {
		t.Fatalf("expected a single archive_headers_invalid failure to durably reject the candidate, got %+v", result)
	}
	if len(repo.searchApplied) != 1 || !repo.searchApplied[0].Rejected || repo.searchApplied[0].RejectReason != "previously_failed" {
		t.Fatalf("expected durable reject after 1 archive failure, got %+v", repo.searchApplied)
	}
}

func TestSearchLibraryStillRejectsRepeatedlyFailedCandidate(t *testing.T) {
	repo := &repoStub{
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			MovieYear:     2021,
		},
		history: map[string]database.CandidateHistory{
			"http://example/old": {
				ExternalURL:       "http://example/old",
				FailureCount:      5,
				LastFailureReason: "context deadline exceeded",
			},
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{results: []hydra.SearchResult{
		{Title: "Dune.2021.1080p.WEB-DL.x265-GRP", Link: "http://example/old", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
	}})

	result, err := service.SearchLibrary(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if result.SelectedReleaseID != nil {
		t.Fatalf("expected repeatedly failed candidate to stay rejected, got %+v", result)
	}
	if len(repo.searchApplied) != 1 || !repo.searchApplied[0].Rejected || repo.searchApplied[0].RejectReason != "previously_failed" {
		t.Fatalf("expected durable reject for repeated failures, got %+v", repo.searchApplied)
	}
}

func TestSearchLibraryContinuesPastSelectedCandidateWithFailureHistory(t *testing.T) {
	repo := &repoStub{
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			IMDbID:        "tt1160419",
			MovieYear:     2021,
		},
		history: map[string]database.CandidateHistory{
			"http://example/old": {
				ExternalURL:       "http://example/old",
				FailureCount:      1,
				LastFailureReason: "context deadline exceeded",
			},
		},
	}
	var queries []string
	service := NewService(repo, seerrStub{}, hydraStub{byQuery: map[string][]hydra.SearchResult{
		"tt1160419": {
			{Title: "Dune.2021.1080p.WEB-DL.x265-OLD", Link: "http://example/old", Indexer: "hydra", SizeBytes: 1200, PublishedAt: time.Now()},
		},
		"Dune 2021": {
			{Title: "Dune.2021.1080p.WEB-DL.x265-NEW", Link: "http://example/new", Indexer: "hydra", SizeBytes: 1200, PublishedAt: time.Now()},
		},
	}, queries: &queries})
	service.fetcher = fetcherStub{
		fileName: "dune.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Dune (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	result, err := service.SearchLibrary(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if result.SelectedReleaseID == nil {
		t.Fatalf("expected selected release, got %+v", result)
	}
	if len(queries) < 2 || queries[0] != "tt1160419" || queries[1] != "Dune 2021" {
		t.Fatalf("expected search to continue to later query, got %+v", queries)
	}
	if repo.searchApplied[0].ExternalURL != "http://example/new" {
		t.Fatalf("expected fresh candidate ranked first after later query, got %+v", repo.searchApplied)
	}
}

func TestSearchLibrarySkipsRecentIdenticalHydraRequest(t *testing.T) {
	repo := &repoStub{
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			MovieYear:     2021,
		},
	}
	var queries []string
	service := NewService(repo, seerrStub{}, hydraStub{
		byQuery: map[string][]hydra.SearchResult{"Dune 2021": nil, "Dune": nil},
		queries: &queries,
	})

	first, err := service.SearchLibrary(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	second, err := service.SearchLibrary(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if first.CandidateCount != 0 || second.CandidateCount != 0 {
		t.Fatalf("expected no candidates, got first=%+v second=%+v", first, second)
	}
	if len(queries) != 2 {
		t.Fatalf("expected Hydra to be called only for the first search plan, got %+v", queries)
	}
	if queries[0] != "Dune 2021" || queries[1] != "Dune" {
		t.Fatalf("unexpected Hydra queries %+v", queries)
	}
}

func TestBuildSearchRequestsIncludesEpisodeQueryVariants(t *testing.T) {
	plan := buildSearchRequests(database.LibrarySearchInput{
		LibraryItemID: 42,
		MediaType:     "episode",
		Title:         "Loki S01E02",
		ShowTitle:     "Loki",
		EpisodeTitle:  "The Variant",
		ShowYear:      2021,
		SeasonNumber:  1,
		EpisodeNumber: 2,
	})
	var queries []string
	for _, req := range plan.Tier2 {
		queries = append(queries, req.Query)
	}
	expected := []string{
		"Loki",
		"Loki 2021",
		"Loki The Variant",
	}
	for _, q := range expected {
		found := false
		for _, got := range queries {
			if got == q {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected query %q in %+v", q, queries)
		}
	}
	if queries[0] != "Loki" {
		t.Fatalf("expected most-specific query first, got %+v", queries)
	}
}

func TestLargestFileFirstSegmentPrefersPayloadOverPar2AndSample(t *testing.T) {
	msgID := largestFileFirstSegment([]database.ImportedNZBFile{
		{
			FileName:      "Movie.vol000+01.par2",
			FileSizeBytes: 9_000,
			Segments:      []database.ImportedNZBSegment{{MessageID: "<par2@host>"}},
		},
		{
			FileName:      "sample.mkv",
			FileSizeBytes: 8_000,
			Segments:      []database.ImportedNZBSegment{{MessageID: "<sample@host>"}},
		},
		{
			FileName:      "Movie.part01.rar",
			FileSizeBytes: 7_000,
			Segments:      []database.ImportedNZBSegment{{MessageID: "<payload@host>"}},
		},
	})
	if msgID != "<payload@host>" {
		t.Fatalf("expected payload segment, got %q", msgID)
	}
}

func TestLargestFileFirstSegmentFallsBackWhenOnlySupportFilesExist(t *testing.T) {
	msgID := largestFileFirstSegment([]database.ImportedNZBFile{
		{
			FileName:      "Movie.vol000+01.par2",
			FileSizeBytes: 9_000,
			Segments:      []database.ImportedNZBSegment{{MessageID: "<par2@host>"}},
		},
		{
			FileName:      "proof.jpg",
			FileSizeBytes: 1_000,
			Segments:      []database.ImportedNZBSegment{{MessageID: "<jpg@host>"}},
		},
	})
	if msgID != "<par2@host>" {
		t.Fatalf("expected fallback support-file segment, got %q", msgID)
	}
}

// Per RFC 3977 and Newshosting's own support docs, "article missing"/status
// 430/423 mean the specific article is confirmed gone — that's the clearest
// signal to reject this candidate and try the next one, not something to
// shrug off as advisory. Only genuine connection/timing errors, where the
// article's actual status is unknown, should be treated as advisory.
func TestShouldIgnoreEarlyPreflightFailure(t *testing.T) {
	if shouldIgnoreEarlyPreflightFailure(errors.New("Newshosting attempt 1: article missing")) {
		t.Fatal("article missing is a confirmed-gone signal, must not be advisory-only")
	}
	if shouldIgnoreEarlyPreflightFailure(errors.New("article not found (cached): abc@host")) {
		t.Fatal("cached article-not-found is a confirmed-gone signal, must not be advisory-only")
	}
	if shouldIgnoreEarlyPreflightFailure(errors.New("yenc crc mismatch")) {
		t.Fatal("crc mismatch should stay fatal for early preflight")
	}
	if !shouldIgnoreEarlyPreflightFailure(errors.New("i/o timeout")) {
		t.Fatal("a genuine connection timeout is ambiguous and should be advisory-only")
	}
}

func TestShouldIgnorePreflightFailure(t *testing.T) {
	if shouldIgnorePreflightFailure(errors.New("preflight: first segment unavailable: article not found (cached)")) {
		t.Fatal("article-not-found is a confirmed-gone signal, must not be advisory-only")
	}
	if shouldIgnorePreflightFailure(errors.New("preflight: first segment unavailable: Newshosting attempt 1: article missing")) {
		t.Fatal("article-missing is a confirmed-gone signal, must not be advisory-only")
	}
	if shouldIgnorePreflightFailure(errors.New("strict health: first segment unavailable: yenc crc mismatch")) {
		t.Fatal("strict health crc mismatch should stay fatal")
	}
	if shouldIgnorePreflightFailure(errors.New("preflight: first segment unavailable: yenc crc mismatch")) {
		t.Fatal("preflight crc mismatch should stay fatal")
	}
	if !shouldIgnorePreflightFailure(errors.New("preflight: first segment unavailable: i/o timeout")) {
		t.Fatal("a genuine connection timeout is ambiguous and should be advisory-only")
	}
}

func TestSearchLibraryUsesStructuredTVDBSearchRequest(t *testing.T) {
	repo := &repoStub{
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "episode",
			Title:         "Loki S02E03",
			ShowTitle:     "Loki",
			ShowIMDbID:    "tt9140554",
			ShowTVDBID:    362472,
			ShowYear:      2021,
			SeasonNumber:  2,
			EpisodeNumber: 3,
		},
	}
	var requests []hydra.SearchRequest
	service := NewService(repo, seerrStub{}, hydraStub{
		byQuery: map[string][]hydra.SearchResult{
			"Loki": {
				{Title: "Loki.S02E03.1080p.WEB-DL", Link: "http://example/episode", Indexer: "hydra", SizeBytes: 1200, PublishedAt: time.Now()},
			},
		},
		requests: &requests,
	})
	service.fetcher = fetcherStub{
		fileName: "loki.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Loki S02E03.mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.tv</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	result, err := service.SearchLibrary(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if result.SelectedReleaseID == nil {
		t.Fatalf("expected selected release, got %+v", result)
	}
	if len(requests) == 0 || requests[0].TVDBID != 362472 || requests[0].SeasonNumber != 2 || requests[0].EpisodeNumber != 3 {
		t.Fatalf("expected structured tv request, got %+v", requests)
	}
}

func TestSearchLibraryUsesWholeShowRequestsWhenEpisodeMissing(t *testing.T) {
	repo := &repoStub{
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "episode",
			Title:         "Wednesday",
			ShowTitle:     "Wednesday",
			ShowIMDbID:    "tt13443470",
			ShowTVDBID:    397060,
			ShowYear:      2022,
		},
	}
	var requests []hydra.SearchRequest
	service := NewService(repo, seerrStub{}, hydraStub{
		byQuery: map[string][]hydra.SearchResult{
			"tt13443470": {
				{Title: "Wednesday.2022.S01.1080p.NF.WEB-DL", Link: "http://example/show", Indexer: "hydra", SizeBytes: 1200, PublishedAt: time.Now()},
			},
		},
		requests: &requests,
	})
	service.fetcher = fetcherStub{
		fileName: "wednesday.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Wednesday S01E01.mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.tv</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	result, err := service.SearchLibrary(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if result.SelectedReleaseID == nil {
		t.Fatalf("expected selected release, got %+v", result)
	}
	if len(requests) == 0 {
		t.Fatal("expected at least one hydra request")
	}
	if requests[0].SeasonNumber != 0 || requests[0].EpisodeNumber != 0 {
		t.Fatalf("whole-show request should not send season/episode, got %+v", requests[0])
	}
	if requests[0].TVDBID != 397060 {
		t.Fatalf("expected tvdb id, got %+v", requests[0])
	}
}

func TestSearchLibraryKeepsEarlierUsableCandidatesWhenLaterQueryErrors(t *testing.T) {
	repo := &repoStub{
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			IMDbID:        "tt1160419",
			MovieYear:     2021,
		},
		history: map[string]database.CandidateHistory{
			"http://example/good": {
				ExternalURL:       "http://example/good",
				FailureCount:      1,
				LastFailureReason: "interrupted_by_restart",
			},
		},
	}
	var queries []string
	service := NewService(repo, seerrStub{}, hydraStub{
		byQuery: map[string][]hydra.SearchResult{
			"tt1160419": {
				{Title: "Dune.2021.1080p.WEB-DL.x265-GRP", Link: "http://example/good", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
			},
		},
		errByQuery: map[string]error{
			"Dune 2021": errors.New("temporary hydra failure"),
		},
		queries: &queries,
	})
	service.fetcher = fetcherStub{
		fileName: "dune.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Dune (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	result, err := service.SearchLibrary(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if result.SelectedReleaseID == nil {
		t.Fatalf("expected selected release, got %+v", result)
	}
	if len(queries) < 2 || queries[0] != "tt1160419" || queries[1] != "Dune 2021" {
		t.Fatalf("expected both queries to be attempted, got %+v", queries)
	}
	if repo.searchApplied[0].ExternalURL != "http://example/good" {
		t.Fatalf("expected earlier good candidate to survive later error, got %+v", repo.searchApplied)
	}
}

func TestSearchLibraryReturnsErrorWhenAllQueriesFail(t *testing.T) {
	repo := &repoStub{
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			IMDbID:        "tt1160419",
			MovieYear:     2021,
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{
		errByQuery: map[string]error{
			"tt1160419": errors.New("hydra unavailable"),
			"Dune 2021": errors.New("hydra unavailable"),
			"Dune":      errors.New("hydra unavailable"),
		},
	})

	if _, err := service.SearchLibrary(context.Background(), 42); err == nil {
		t.Fatal("expected hydra error when all queries fail")
	}
	if len(repo.searchFailed) != 1 || repo.searchFailed[0] != "42:search_error" {
		t.Fatalf("expected durable search failure state, got %+v", repo.searchFailed)
	}
}

func TestSearchLibraryClassifiesTimeoutFailure(t *testing.T) {
	repo := &repoStub{
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			IMDbID:        "tt1160419",
			MovieYear:     2021,
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{
		errByQuery: map[string]error{
			"tt1160419": context.DeadlineExceeded,
			"Dune 2021": context.DeadlineExceeded,
			"Dune":      context.DeadlineExceeded,
		},
	})

	if _, err := service.SearchLibrary(context.Background(), 42); err == nil {
		t.Fatal("expected hydra timeout")
	}
	if len(repo.searchFailed) != 1 || repo.searchFailed[0] != "42:search_timeout" {
		t.Fatalf("expected timeout failure state, got %+v", repo.searchFailed)
	}
}

func TestClassifySearchFailureReason(t *testing.T) {
	cases := map[string]string{
		"nzbhydra2 search status 401":                 "search_auth_error",
		"nzbhydra2 search status 429":                 "search_rate_limited",
		"nzbhydra2 search status 503":                 "search_unavailable",
		"nzbhydra2 cloudflare unavailable status 522": "search_unavailable",
		"nzbhydra2 cloudflare timeout status 524":     "search_timeout",
		"dial tcp: connection refused":                "search_unavailable",
		"something else":                              "search_error",
	}
	for input, expected := range cases {
		if got := classifySearchFailureReason(errors.New(input)); got != expected {
			t.Fatalf("for %q expected %q, got %q", input, expected, got)
		}
	}
}

func TestSearchLibraryRetriesTransientHydraFailure(t *testing.T) {
	repo := &repoStub{
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			IMDbID:        "tt1160419",
			MovieYear:     2021,
		},
	}
	var queries []string
	service := NewService(repo, seerrStub{}, hydraStub{
		seqByQuery: map[string][]hydraReply{
			"tt1160419": {
				{err: context.DeadlineExceeded},
				{results: []hydra.SearchResult{
					{Title: "Dune.2021.1080p.WEB-DL.x265-GRP", Link: "http://example/good", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
				}},
			},
		},
		queries: &queries,
	})
	service.fetcher = fetcherStub{
		fileName: "dune.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Dune (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	result, err := service.SearchLibrary(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if result.SelectedReleaseID == nil {
		t.Fatalf("expected selected release, got %+v", result)
	}
	if len(queries) != 2 || queries[0] != "tt1160419" || queries[1] != "tt1160419" {
		t.Fatalf("expected one retry of same query, got %+v", queries)
	}
}

func TestSearchLibraryDoesNotRetryAuthFailure(t *testing.T) {
	repo := &repoStub{
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			IMDbID:        "tt1160419",
			MovieYear:     2021,
		},
	}
	var queries []string
	service := NewService(repo, seerrStub{}, hydraStub{
		errByQuery: map[string]error{
			"tt1160419": errors.New("nzbhydra2 search status 401"),
			"Dune 2021": errors.New("nzbhydra2 search status 401"),
			"Dune":      errors.New("nzbhydra2 search status 401"),
		},
		queries: &queries,
	})

	if _, err := service.SearchLibrary(context.Background(), 42); err == nil {
		t.Fatal("expected auth failure")
	}
	if len(queries) != 3 || queries[0] != "tt1160419" || queries[1] != "Dune 2021" || queries[2] != "Dune" {
		t.Fatalf("expected no per-query retry on auth failure, got %+v", queries)
	}
}

func TestManualSearchRetriesTransientHydraFailure(t *testing.T) {
	var queries []string
	service := NewService(&repoStub{}, seerrStub{}, hydraStub{
		seqByQuery: map[string][]hydraReply{
			"dune": {
				{err: errors.New("nzbhydra2 cloudflare timeout status 524")},
				{results: []hydra.SearchResult{
					{Title: "Dune.2021.1080p.WEB-DL.x265-GRP", Link: "http://example/good", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
				}},
			},
		},
		queries: &queries,
	})

	items, err := service.ManualSearch(context.Background(), "dune", ManualSearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(items.Items) != 1 {
		t.Fatalf("expected one result, got %+v", items)
	}
	if len(queries) != 2 || queries[0] != "dune" || queries[1] != "dune" {
		t.Fatalf("expected one retry of same query, got %+v", queries)
	}
}

// TestManualSearchDropsWrongSeasonPack guards a real production mismatch
// (2026-08-11): searching "Lioness S01E01" returned
// "Lioness.2023.S02.1080p.AMZN.WEB-DL.DDP5.1.H.264-NTb" (a season-2 pack,
// no episode token at all) scored as a good match. hasWrongEpisodeToken
// deliberately lets season-pack titles through untouched (it only flags a
// wrong EPISODE within the RIGHT season), so nothing in ManualSearch ever
// checked the season token at all. hasWrongSeasonToken must drop it before
// it's ever scored, the same way a same-season wrong-episode result
// already gets dropped.
func TestManualSearchDropsWrongSeasonPack(t *testing.T) {
	service := NewService(&repoStub{}, seerrStub{}, hydraStub{
		seqByQuery: map[string][]hydraReply{
			"lioness s01e01": {
				{results: []hydra.SearchResult{
					{Title: "Lioness.2023.S01E01.1080p.WEB-DL.x265-GRP", Link: "http://example/right-season", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
					{Title: "Lioness.2023.S02.1080p.AMZN.WEB-DL.DDP5.1.H.264-NTb", Link: "http://example/wrong-season", Indexer: "hydra", SizeBytes: 5678, PublishedAt: time.Now()},
				}},
			},
		},
	})

	items, err := service.ManualSearch(context.Background(), "lioness s01e01", ManualSearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(items.Items) != 1 || items.Items[0].ExternalURL != "http://example/right-season" {
		t.Fatalf("expected only the season-1 result to survive, got %+v", items)
	}
}

func TestMaxInlineFallbackDepthUsesBusyQueueLimit(t *testing.T) {
	service := NewService(&repoStub{}, seerrStub{}, hydraStub{})
	queue := newWorkQueueStub()
	for i := 0; i < busyQueueDepthThreshold; i++ {
		queue.Push(context.Background(), int64(i+1), 0)
	}
	service.WorkQueue = queue
	if got := service.maxInlineFallbackDepth(context.Background()); got != busyInlineFallbackDepth {
		t.Fatalf("expected busy inline depth %d, got %d", busyInlineFallbackDepth, got)
	}
}

func TestMaxInlineFallbackDepthUsesDefaultWhenQueueSmall(t *testing.T) {
	service := NewService(&repoStub{}, seerrStub{}, hydraStub{})
	queue := newWorkQueueStub()
	for i := 0; i < 10; i++ {
		queue.Push(context.Background(), int64(i+1), 0)
	}
	service.WorkQueue = queue
	if got := service.maxInlineFallbackDepth(context.Background()); got != defaultInlineFallbackDepth {
		t.Fatalf("expected default inline depth %d, got %d", defaultInlineFallbackDepth, got)
	}
}

func TestMaxInlineFallbackDepthUsesFastLaneOverride(t *testing.T) {
	service := NewService(&repoStub{backlog: busyQueueDepthThreshold + 50}, seerrStub{}, hydraStub{})
	if got := service.maxInlineFallbackDepth(withCompletionFastLane(context.Background())); got != fastLaneInlineFallbackDepth {
		t.Fatalf("expected fast-lane depth %d, got %d", fastLaneInlineFallbackDepth, got)
	}
}

func TestSearchPendingLibrary(t *testing.T) {
	// Item 42 and 43 must resolve to genuinely different releases/URLs here —
	// recentlyDispatchedURL's cooldown (see fetchIndexAndRelease) is keyed
	// purely on ExternalURL, matching real-world duplicate-download
	// prevention, so two items coincidentally sharing a URL in this fixture
	// would (correctly) have the second one skipped rather than re-fetched.
	repo := &repoStub{
		pending: []database.PendingLibrarySearchTarget{
			{LibraryItemID: 42},
			{LibraryItemID: 43},
		},
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			MovieYear:     2021,
		},
		searchInputByItem: map[int64]database.LibrarySearchInput{
			43: {LibraryItemID: 43, MediaType: "movie", Title: "Arrival", MovieYear: 2016},
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{byQuery: map[string][]hydra.SearchResult{
		"Dune 2021":    {{Title: "Dune.2021.1080p.WEB-DL.x265-GRP", Link: "http://example/dune.nzb", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()}},
		"Arrival 2016": {{Title: "Arrival.2016.1080p.WEB-DL.x265-GRP", Link: "http://example/arrival.nzb", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()}},
	}})
	service.fetcher = fetcherStub{
		fileName: "dune.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Dune (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	// Disable the work queue so SearchPendingLibrary searches synchronously in tests.
	service.WorkQueue = nil
	result, err := service.SearchPendingLibrary(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Processed != 2 || result.Searched != 2 || result.Selected != 2 || result.Failed != 0 {
		t.Fatalf("unexpected bulk result %+v", result)
	}
	if len(result.ProcessedItems) != 2 || result.ProcessedItems[0] != 42 || result.ProcessedItems[1] != 43 {
		t.Fatalf("unexpected processed items %+v", result.ProcessedItems)
	}
}

func TestProcessLibraryItemResumesSelectedRelease(t *testing.T) {
	repo := &repoStub{
		selected: database.ReleaseSummary{
			SelectedReleaseID: 303,
			LibraryItemID:     42,
			ExternalURL:       "http://example/retry.nzb",
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})
	service.fetcher = fetcherStub{
		fileName: "retry.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Retry (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	if err := service.ProcessLibraryItem(context.Background(), 42); err != nil {
		t.Fatal(err)
	}
	if repo.fetching != 303 {
		t.Fatalf("expected selected release fetch to resume, got fetching=%d", repo.fetching)
	}
}

// countingFetcherStub tracks how many times Fetch was actually called, so
// tests can assert an NZB was (or wasn't) re-downloaded.
type countingFetcherStub struct {
	fileName string
	raw      []byte
	calls    *int
}

func (f countingFetcherStub) Fetch(ctx context.Context, rawURL, indexerName string) (string, []byte, error) {
	*f.calls++
	return f.fileName, f.raw, nil
}

// TestFetchIndexAndReleaseSkipsRecentlyDispatchedURL guards a real production
// incident: an indexer (NZB Finder) flagged repeated duplicate downloads of
// the same NZB, threatening account termination. shouldDispatchSelectedTarget
// already had a 30-minute per-URL cooldown, but it only guarded the passive
// pending-dispatch resume path -- an active search that immediately fetches
// what it just selected (the far more common path: SearchLibrary, backlog
// search, season-pack search, manual retry) never consulted it at all, so
// re-discovering the same top candidate (nothing upstream had changed) kept
// re-fetching it. The cooldown must be enforced at the actual fetch point
// (fetchIndexAndRelease) so every caller is covered uniformly.
func TestFetchIndexAndReleaseSkipsRecentlyDispatchedURL(t *testing.T) {
	repo := &repoStub{
		selected: database.ReleaseSummary{
			SelectedReleaseID: 303,
			LibraryItemID:     42,
			ExternalURL:       "http://example/retry.nzb",
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})
	calls := 0
	service.fetcher = countingFetcherStub{
		fileName: "retry.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Retry (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
		calls:    &calls,
	}

	if err := service.ProcessLibraryItem(context.Background(), 42); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("expected exactly 1 fetch on first attempt, got %d", calls)
	}
	// A second attempt moments later (e.g. a fresh search rediscovering the
	// same candidate) must not re-fetch the identical URL.
	if err := service.ProcessLibraryItem(context.Background(), 42); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("expected the second attempt to skip re-fetching the same URL, got %d total fetches", calls)
	}
}

// TestFetchAndImportSelectedReleaseDepthSkipsRecentlyDispatchedURL guards a
// second real production incident (a NZB Finder duplicate-download warning
// jumped from 7 to 18 affected releases even after the fetchIndexAndRelease
// fix above shipped): fetchAndImportSelectedReleaseDepth is a separate,
// near-duplicate fetch path used by the recursive candidate-promotion chain
// (promoteNextAfterFailureDepth) that was missed when recentlyDispatchedURL
// was added -- it called s.fetcher.Fetch directly with no cooldown check at
// all, so promoting through the candidate list could re-fetch a URL another
// path had just tried moments earlier. Two different selectedReleaseIDs
// resolving to the same ExternalURL (the promotion chain moving to a
// "different" candidate that happens to share a URL with one already tried)
// must only result in one real fetch.
func TestFetchAndImportSelectedReleaseDepthSkipsRecentlyDispatchedURL(t *testing.T) {
	const sharedURL = "http://example/shared-release.nzb"
	repo := &repoStub{
		selectedByID: map[int64]database.ReleaseSummary{
			501: {SelectedReleaseID: 501, LibraryItemID: 42, ExternalURL: sharedURL},
			502: {SelectedReleaseID: 502, LibraryItemID: 42, ExternalURL: sharedURL},
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})
	calls := 0
	service.fetcher = countingFetcherStub{
		fileName: "shared-release.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Shared (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
		calls:    &calls,
	}

	if _, err := service.fetchAndImportSelectedReleaseDepth(context.Background(), 501, 0); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("expected exactly 1 fetch for the first release, got %d", calls)
	}
	// A "different" candidate (502) that happens to share the same URL --
	// exactly what the recursive promotion chain does when it moves to the
	// next candidate -- must not re-fetch it.
	if _, err := service.fetchAndImportSelectedReleaseDepth(context.Background(), 502, 0); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("expected the second candidate sharing a URL to skip re-fetching, got %d total fetches", calls)
	}
}

// TestFetchAndBuildImportedNZBDoesNotPromoteOnRateLimitWaitCancellation
// guards a real production incident (2026-08-12): a candidate that simply
// never got a turn at the global 1/sec fetch rate-limit gate before the
// caller's own bounded context expired used to be indistinguishable from a
// genuinely bad candidate -- Fetch returned ctx.Err() ("context canceled")
// either way, which fed straight into promoteNextAfterFailureDepth and
// burned through the candidate, only to hit the identical fate again next
// cycle. Nothing about the candidate itself was ever tested in this case,
// so it must be left completely alone (no promotion, no failure recorded)
// rather than discarded for a pure scheduling/throughput reason.
func TestFetchAndBuildImportedNZBDoesNotPromoteOnRateLimitWaitCancellation(t *testing.T) {
	repo := &repoStub{
		next: &database.ReleaseSummary{
			SelectedReleaseID: 601,
			LibraryItemID:     42,
			ExternalURL:       "http://example/next-candidate.nzb",
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})
	service.fetcher = countingFetcherFunc(func(ctx context.Context, rawURL string) (string, []byte, error) {
		return "", nil, ErrFetchRateLimitWaitCanceled
	})

	current := database.ReleaseSummary{SelectedReleaseID: 600, LibraryItemID: 42, ExternalURL: "http://example/current.nzb"}
	selectedReleaseID, imported, err := service.fetchAndBuildImportedNZB(context.Background(), current, 0)
	if err != nil {
		t.Fatalf("expected a graceful no-op, got error: %v", err)
	}
	if selectedReleaseID != nil {
		t.Fatalf("expected no selectedReleaseID (no promotion happened), got %v", *selectedReleaseID)
	}
	if imported != nil {
		t.Fatalf("expected no imported NZB, got %+v", imported)
	}
	if len(repo.failed) != 0 {
		t.Fatalf("expected FailSelectedReleaseAndPromoteNext to never be called, got %d call(s) with reasons %v", len(repo.failed), repo.failed)
	}
}

func TestRunDownloadJobKeepsContextAliveThroughPublish(t *testing.T) {
	const selectedReleaseID int64 = 701
	repo := &repoStub{
		selected: database.ReleaseSummary{
			SelectedReleaseID:  selectedReleaseID,
			ReleaseCandidateID: 1,
			LibraryItemID:      42,
			Title:              "Context.Alive.2026.1080p.WEB-DL",
			ExternalURL:        "http://example/context-alive.nzb",
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})
	service.fetcher = fetcherStub{
		fileName: "context-alive.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Context Alive (2026).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	var hookContextErr error
	service.SetPostImportHook(func(ctx context.Context, item database.QueueSnapshot) error {
		hookContextErr = ctx.Err()
		return hookContextErr
	})

	resultCh := make(chan downloadJobResult, 1)
	if !service.downloader.submit(downloadJob{
		ctx:               context.Background(),
		selectedReleaseID: selectedReleaseID,
		resultCh:          resultCh,
	}) {
		t.Fatal("expected dispatcher to accept job")
	}
	job, ok := service.downloader.next(context.Background())
	if !ok {
		t.Fatal("expected queued job")
	}
	service.runDownloadJob(job)

	result := <-resultCh
	if result.err != nil {
		t.Fatalf("expected publish to succeed, got %v", result.err)
	}
	if result.selectedReleaseID == nil || *result.selectedReleaseID != selectedReleaseID {
		t.Fatalf("unexpected selected release result %+v", result.selectedReleaseID)
	}
	if hookContextErr != nil {
		t.Fatalf("expected post-import hook to run before dispatcher context cancellation, got %v", hookContextErr)
	}
}

// TestFetchIndexAndReleaseSkipsPersistedlyDispatchedURLAfterRestart guards
// against the in-memory-cooldown restart gap found in the 2026-07-17
// exhaustive audit: recentURLHits (the in-memory 30-min per-URL fetch
// cooldown) is wiped on every process restart. A release fetch interrupted
// mid-flight by a redeploy (or a resume-dispatch pass racing a fresh
// process start) would otherwise be re-dispatched with zero cooldown
// protection. This simulates exactly that: an empty in-memory map (as if
// the process just restarted) but a persisted dispatch record surviving
// from before the restart -- the fetch must still be skipped.
func TestFetchIndexAndReleaseSkipsPersistedlyDispatchedURLAfterRestart(t *testing.T) {
	const restartURL = "http://example/restart-window.nzb"
	repo := &repoStub{
		selected: database.ReleaseSummary{
			SelectedReleaseID: 303,
			LibraryItemID:     42,
			ExternalURL:       restartURL,
		},
		persistedDispatchedURLs: map[string]bool{restartURL: true},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})
	calls := 0
	service.fetcher = countingFetcherStub{
		fileName: "restart-window.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Restart (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
		calls:    &calls,
	}
	// service.recentURLHits is intentionally left empty -- simulating a
	// process that just restarted and lost its in-memory cooldown state.

	if err := service.ProcessLibraryItem(context.Background(), 42); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("expected the persisted dispatch record to block the fetch even with an empty in-memory cooldown map, got %d fetches", calls)
	}
}

// TestFetchIndexAndReleaseGivesUpAfterOneFailure guards the 2026-07-17 fix:
// maxCandidateFailuresBeforeGiveUp was lowered from 5 to 1 after a single
// candidate (archive_headers_invalid) kept getting re-selected and
// re-fetched from the indexer up to 5 times before being force-blocklisted
// -- confirmed live as the direct cause of a second NZB Finder
// account-termination warning (91 duplicate downloads, 23 releases). A
// release whose own failure_count has already reached 1 must be treated as
// "too_many_failures" and promoted/failed without a second real fetch.
func TestFetchIndexAndReleaseGivesUpAfterOneFailure(t *testing.T) {
	repo := &repoStub{
		selected: database.ReleaseSummary{
			SelectedReleaseID: 404,
			LibraryItemID:     42,
			ExternalURL:       "http://example/one-strike.nzb",
			FailureCount:      1,
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})
	calls := 0
	service.fetcher = countingFetcherStub{
		fileName: "one-strike.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;OneStrike.mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
		calls:    &calls,
	}

	if err := service.ProcessLibraryItem(context.Background(), 42); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("expected a candidate with failure_count=1 to be given up on without a second real fetch, got %d fetches", calls)
	}
	if len(repo.failed) != 1 || repo.failed[0] != "too_many_failures" {
		t.Fatalf("expected the give-up path to record too_many_failures, got %+v", repo.failed)
	}
}

// TestClaimURLForFetchIsAtomicUnderConcurrency guards the exact gap found in
// the 2026-07-18 "make it a fact" audit: ClaimURLForFetch used to be
// implemented as a separate check (recentlyDispatchedURL) then, later, a
// separate mark (markSelectedReleaseURLDispatched) -- two independent
// critical sections with nothing held across them. Two goroutines racing on
// the identical URL could both see "not recently dispatched" before either
// committed its mark, both proceed to a real fetch. This is concretely
// reachable in production: season-pack search (trySeasonPack) legitimately
// creates one selected_releases row per missing episode, all referencing
// the identical season-pack URL, and up to 8 concurrent download workers
// can pick several of those up at nearly the same instant. This test fires
// many real goroutines at the in-memory claim for the same URL and asserts
// exactly one wins -- confirmed to fail (multiple winners) against the
// prior two-step implementation.
func TestClaimURLForFetchIsAtomicUnderConcurrency(t *testing.T) {
	service := NewService(&repoStub{}, seerrStub{}, hydraStub{})
	const rawURL = "http://example/season-pack-race.nzb"

	const attempts = 64
	start := make(chan struct{})
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start // released all at once below, to maximize genuine overlap
			if !service.ClaimURLForFetch(context.Background(), rawURL) {
				wins.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if got := wins.Load(); got != 1 {
		t.Fatalf("expected exactly 1 of %d concurrent claims on the identical URL to win (proceed with the fetch), got %d", attempts, got)
	}
}

// TestClaimURLInMemoryIsAtomicUnderConcurrency isolates the in-memory half
// of ClaimURLForFetch specifically (bypassing the independently-atomic
// Postgres-persisted layer, which would otherwise backstop a regression
// here) to directly guard against reintroducing a check-then-separately-
// mark pair for the in-memory map. See
// TestClaimURLForFetchIsAtomicUnderConcurrency for the combined-layer proof.
func TestClaimURLInMemoryIsAtomicUnderConcurrency(t *testing.T) {
	service := NewService(&repoStub{}, seerrStub{}, hydraStub{})
	const rawURL = "http://example/season-pack-race-2.nzb"
	now := time.Now()

	const attempts = 64
	start := make(chan struct{})
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if !service.claimURLInMemory(rawURL, now) {
				wins.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if got := wins.Load(); got != 1 {
		t.Fatalf("expected exactly 1 of %d concurrent in-memory claims on the identical URL to win, got %d", attempts, got)
	}
}

func TestSearchPendingLibraryQueuesAllItems(t *testing.T) {
	const total = pendingQueueBatchSize + 10
	pending := make([]database.PendingLibrarySearchTarget, 0, total)
	for i := range total {
		pending = append(pending, database.PendingLibrarySearchTarget{LibraryItemID: int64(i + 1)})
	}
	repo := &repoStub{pending: pending}
	service := NewService(repo, seerrStub{}, hydraStub{})
	service.WorkQueue = newWorkQueueStub()

	result, err := service.SearchPendingLibrary(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Processed != pendingQueueBatchSize || result.Searched != pendingQueueBatchSize {
		t.Fatalf("expected only %d items queued per tick, got %+v", pendingQueueBatchSize, result)
	}
	if depth := service.WorkQueue.Depth(context.Background()); depth != pendingQueueBatchSize {
		t.Fatalf("expected workqueue depth=%d got %d", pendingQueueBatchSize, depth)
	}
}

func TestSearchPendingLibraryDispatchesSelectedAndQueuesSearchItems(t *testing.T) {
	repo := &repoStub{
		selectedBacklog: 2,
		pending: []database.PendingLibrarySearchTarget{
			{LibraryItemID: 1, Selected: true, SelectedReleaseID: 101},
			{LibraryItemID: 2, Selected: false},
			{LibraryItemID: 3, Selected: true, SelectedReleaseID: 103},
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})
	service.WorkQueue = newWorkQueueStub()

	result, err := service.SearchPendingLibrary(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Processed != 3 || result.Searched != 3 {
		t.Fatalf("unexpected bulk result %+v", result)
	}
	if depth := service.WorkQueue.Depth(context.Background()); depth != 1 {
		t.Fatalf("expected only non-selected item in work queue, got depth %d", depth)
	}
}

// TestSearchPendingLibraryDoesNotPrematurelyMarkURLDispatched guards against
// a real production incident found 2026-07-17 while investigating "the queue
// never gets shorter": this call site used to mark a resume item's URL
// dispatched immediately after a successful submit() -- i.e. at the moment
// the job was merely queued, not when it was actually fetched. Since a
// worker goroutine picks up a queued job asynchronously (often within
// milliseconds), its own fetchIndexAndRelease call would then see that same
// mark (via ClaimURLForFetch) and silently skip the real fetch,
// every single time. Confirmed live: this made every item that reached this
// passive resume path (e.g. after a restart) permanently unable to
// complete a download -- zero real NZB fetches system-wide for ~20 hours
// across many redeploys, since each redeploy funnels interrupted downloads
// right back into this exact path via RequeueSelectedRelease.
func TestSearchPendingLibraryDoesNotPrematurelyMarkURLDispatched(t *testing.T) {
	const resumeURL = "http://example/resume-item.nzb"
	repo := &repoStub{
		pending: []database.PendingLibrarySearchTarget{
			{LibraryItemID: 1, Selected: true, SelectedReleaseID: 101, ExternalURL: resumeURL},
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})
	service.WorkQueue = newWorkQueueStub()

	if _, err := service.SearchPendingLibrary(context.Background()); err != nil {
		t.Fatal(err)
	}
	if service.peekRecentlyDispatchedURL(resumeURL, time.Now()) {
		t.Fatal("SearchPendingLibrary must not mark the URL dispatched itself at submit time -- only the actual fetch (inside ClaimURLForFetch, called from the worker that processes the queued job) should, otherwise that worker sees the URL as already dispatched and silently no-ops instead of ever fetching")
	}
}

// TestDispatchAutomaticPendingDoesNotPrematurelyMarkURLDispatched is the
// DispatchAutomaticPending counterpart to
// TestSearchPendingLibraryDoesNotPrematurelyMarkURLDispatched -- see that
// test's comment for the full incident writeup.
func TestDispatchAutomaticPendingDoesNotPrematurelyMarkURLDispatched(t *testing.T) {
	const resumeURL = "http://example/resume-item-2.nzb"
	repo := &repoStub{
		pending: []database.PendingLibrarySearchTarget{
			{LibraryItemID: 1, Selected: true, SelectedReleaseID: 202, ExternalURL: resumeURL},
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})

	if _, err := service.DispatchAutomaticPending(context.Background()); err != nil {
		t.Fatal(err)
	}
	if service.peekRecentlyDispatchedURL(resumeURL, time.Now()) {
		t.Fatal("DispatchAutomaticPending must not mark the URL dispatched itself at submit time -- only the actual fetch (inside ClaimURLForFetch, called from the worker that processes the queued job) should, otherwise that worker sees the URL as already dispatched and silently no-ops instead of ever fetching")
	}
}

// TestSearchPendingLibraryQueuesEveryMissingEpisode verifies every missing
// episode gets its own search turn each cycle, matching Sonarr's
// EpisodeSearchService (searches every missing episode/group, not a rotating
// per-season representative). Season-pack request dedup is handled separately
// and independently by ShouldAttemptSeasonPack's own cooldown.
func TestSearchPendingLibraryQueuesEveryMissingEpisode(t *testing.T) {
	repo := &repoStub{
		pending: []database.PendingLibrarySearchTarget{
			{LibraryItemID: 1, MediaType: "episode", TVShowID: 500},
			{LibraryItemID: 2, MediaType: "episode", TVShowID: 500},
			{LibraryItemID: 3, MediaType: "episode", TVShowID: 500},
			{LibraryItemID: 4, MediaType: "episode", TVShowID: 600},
			{LibraryItemID: 5, MediaType: "movie"},
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})
	service.WorkQueue = newWorkQueueStub()

	result, err := service.SearchPendingLibrary(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Processed != 5 || result.Searched != 5 {
		t.Fatalf("expected every missing item to be searched, got %+v", result)
	}
	if got := service.WorkQueue.Depth(context.Background()); got != 5 {
		t.Fatalf("expected workqueue depth 5, got %d", got)
	}
	for i, id := range []int64{1, 2, 3, 4, 5} {
		if result.ProcessedItems[i] != id {
			t.Fatalf("unexpected processed items %+v", result.ProcessedItems)
		}
	}
}

func TestDispatchAutomaticPendingOnlyResumesSelectedItems(t *testing.T) {
	now := time.Now()
	repo := &repoStub{
		pending: []database.PendingLibrarySearchTarget{
			{LibraryItemID: 1, Selected: true, SelectedReleaseID: 101, State: database.QueueRequested, UpdatedAt: now},
			{LibraryItemID: 2, MediaType: "movie", Selected: false, SelectedReleaseID: 0, State: database.QueueRequested, UpdatedAt: now},
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})

	result, err := service.DispatchAutomaticPending(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Processed != 1 || result.Searched != 1 {
		t.Fatalf("expected only selected item to auto-dispatch, got %+v", result)
	}
}

func TestShouldDispatchSelectedTargetAllowsFreshSelectedFallback(t *testing.T) {
	now := time.Now()
	service := NewService(&repoStub{}, seerrStub{}, hydraStub{})
	target := database.PendingLibrarySearchTarget{
		LibraryItemID:     42,
		SelectedReleaseID: 303,
		State:             database.QueueSelected,
		UpdatedAt:         now,
	}
	if !service.shouldDispatchSelectedTarget(target, now) {
		t.Fatal("expected selected fallback candidate to dispatch immediately")
	}
}

func TestShouldDispatchSelectedTargetImmediatelyDispatchesRequestedSelection(t *testing.T) {
	now := time.Now()
	service := NewService(&repoStub{}, seerrStub{}, hydraStub{})
	target := database.PendingLibrarySearchTarget{
		LibraryItemID:     42,
		SelectedReleaseID: 303,
		State:             database.QueueRequested,
		UpdatedAt:         now,
	}
	if !service.shouldDispatchSelectedTarget(target, now) {
		t.Fatal("expected requested item with a selected release to dispatch immediately")
	}
}

// TestShouldDispatchSelectedTargetBlocksRecentlyDispatchedSelectedFallback
// guards the account-risk production fix: a candidate left in QueueSelected
// (mid-fallback, after promoteNextAfterFailureDepth defers the rest of the
// chain to a later pass) previously bypassed the cooldown entirely, so the
// 30-second pending-dispatch loop re-submitted an actual NZB download for
// the same release on every tick. An indexer flagged this live as repeated
// duplicate downloads of the same NZB files with an account termination
// warning. The cooldown must apply regardless of state.
func TestShouldDispatchSelectedTargetBlocksRecentlyDispatchedSelectedFallback(t *testing.T) {
	now := time.Now()
	service := NewService(&repoStub{}, seerrStub{}, hydraStub{})
	rawURL := "http://example/release.nzb"
	service.claimURLInMemory(rawURL, now.Add(-selectedURLCooldown+time.Minute))
	target := database.PendingLibrarySearchTarget{
		LibraryItemID:     42,
		SelectedReleaseID: 303,
		ExternalURL:       rawURL,
		State:             database.QueueSelected,
		UpdatedAt:         now,
	}
	if service.shouldDispatchSelectedTarget(target, now) {
		t.Fatal("expected a recently-dispatched URL to stay in cooldown even in QueueSelected state")
	}
	// Once the cooldown window has genuinely elapsed, dispatch must resume.
	past := now.Add(-selectedURLCooldown - time.Minute)
	service.recentURLMu.Lock()
	service.recentURLHits[rawURL] = past
	service.recentURLMu.Unlock()
	if !service.shouldDispatchSelectedTarget(target, now) {
		t.Fatal("expected dispatch to resume once the cooldown window elapsed")
	}
}

func TestShouldDispatchSelectedTargetBlocksRecentlyDispatchedSameURL(t *testing.T) {
	now := time.Now()
	service := NewService(&repoStub{}, seerrStub{}, hydraStub{})
	rawURL := "http://example/release.nzb"
	service.claimURLInMemory(rawURL, now.Add(-selectedURLCooldown+time.Minute))
	target := database.PendingLibrarySearchTarget{
		LibraryItemID:     42,
		SelectedReleaseID: 303,
		ExternalURL:       rawURL,
		State:             database.QueueRequested,
		UpdatedAt:         now,
	}
	if service.shouldDispatchSelectedTarget(target, now) {
		t.Fatal("expected same external_url to stay in cooldown")
	}
	target.ExternalURL = "http://example/other.nzb"
	if !service.shouldDispatchSelectedTarget(target, now) {
		t.Fatal("expected different external_url to bypass duplicate cooldown")
	}
}

func TestClaimURLForFetchPersistedCollisionDoesNotExtendMemoryCooldown(t *testing.T) {
	ctx := context.Background()
	rawURL := "http://example/persisted-collision.nzb"
	repo := &repoStub{persistedDispatchedURLs: map[string]bool{rawURL: true}}
	service := NewService(repo, seerrStub{}, hydraStub{})
	if !service.ClaimURLForFetch(ctx, rawURL) {
		t.Fatal("expected persisted collision to skip fetch")
	}

	repo.persistedDispatchedURLsMu.Lock()
	delete(repo.persistedDispatchedURLs, rawURL)
	repo.persistedDispatchedURLsMu.Unlock()

	target := database.PendingLibrarySearchTarget{
		LibraryItemID:     42,
		SelectedReleaseID: 303,
		ExternalURL:       rawURL,
		State:             database.QueueSelected,
		UpdatedAt:         time.Now(),
	}
	if !service.shouldDispatchSelectedTarget(target, time.Now()) {
		t.Fatal("expected dispatch once persisted guard expires; in-memory guard must not be polluted by skipped fetch")
	}
}

// TestShouldDispatchSelectedTargetAppliesPerItemBackoffOnRepeatedFailure
// guards the 2026-08-10 production fix: promoteNextAfterFailure gives a
// failing item a brand new selected_release_id (and therefore a brand new,
// never-before-seen external_url) on every failure, so the per-URL cooldown
// alone never throttled an item with a large or continually-replenished
// candidate pool -- the 30-second passive-resume sweep kept re-dispatching a
// real NZB download for a different release every single tick, confirmed
// live as a sustained flood (dispatched=~222 pending=~238 every 30s,
// visible in NZBHydra's own download history -- which got 3 indexers
// auto-disabled by NZBHydra's own 20s-timeout protection -- and likely
// starving a concurrent real playback session for NNTP connections).
//
// A first attempt at this fix escalated on queue_items.consecutive_failure_searches,
// which turned out not to work: ReplaceSearchCandidates resets that counter
// to 0 on every successful *selection*, including a promotion mid-fallback
// cascade, so it never accumulated across the dispatch-and-fail cycle this
// backoff needs to slow down -- confirmed live, shipping that version did
// not reduce the observed dispatch count at all. A second attempt kept the
// counter in an in-memory map, which turned out not to work either: it reset
// to zero on every process restart, so a chronically-bad item's backoff
// never actually reached its longer tiers across a day with several
// redeploys -- confirmed live 2026-08-11 (Alien: Earth, Chicago P.D. S03E22,
// hundreds of rejected candidates each, still re-dispatched every ~1-2
// minutes). This exercises the DB-persisted replacement: the target struct
// itself carries DispatchAttemptCount/DispatchBackoffUntil, exactly as a
// fresh ListPendingLibrarySearchTargets read would return them after
// RecordDispatchAttempt persisted a prior attempt.
func TestShouldDispatchSelectedTargetAppliesPerItemBackoffOnRepeatedFailure(t *testing.T) {
	now := time.Now()
	service := NewService(&repoStub{}, seerrStub{}, hydraStub{})
	target := database.PendingLibrarySearchTarget{
		LibraryItemID:     42,
		SelectedReleaseID: 303,
		ExternalURL:       "http://example/brand-new-never-seen.nzb",
		State:             database.QueueSelected,
	}
	// Simulate one prior dispatch attempt, exactly as DispatchAutomaticPending
	// would have persisted it (via RecordDispatchAttempt) after a successful
	// submit().
	target.DispatchAttemptCount = 1
	backoffUntil := now.Add(dispatchBackoff(1))
	target.DispatchBackoffUntil = &backoffUntil

	if service.shouldDispatchSelectedTarget(target, now) {
		t.Fatal("expected an item with 1 recorded attempt to back off immediately after that attempt, even with a never-before-seen url")
	}
	if service.shouldDispatchSelectedTarget(target, now.Add(90*time.Second)) {
		t.Fatal("expected the 2-minute backoff to still be in effect after only 90s")
	}
	if !service.shouldDispatchSelectedTarget(target, now.Add(3*time.Minute)) {
		t.Fatal("expected dispatch to resume once the 2-minute backoff elapsed")
	}

	// Simulate 5 more attempts (6 total) to reach the escalated tier.
	attemptAt := now
	count := 1
	for i := 0; i < 5; i++ {
		attemptAt = attemptAt.Add(3 * time.Minute)
		count++
	}
	target.DispatchAttemptCount = count
	until := attemptAt.Add(dispatchBackoff(count))
	target.DispatchBackoffUntil = &until
	if service.shouldDispatchSelectedTarget(target, attemptAt.Add(3*time.Minute)) {
		t.Fatal("expected the escalated 1-hour backoff to still block a 6-attempt item after only 3 minutes")
	}
	if !service.shouldDispatchSelectedTarget(target, attemptAt.Add(61*time.Minute)) {
		t.Fatal("expected dispatch to resume once the escalated 1-hour backoff elapsed")
	}
}

func TestShouldDispatchSelectedTargetDispatchesImmediatelyOnFirstAttempt(t *testing.T) {
	now := time.Now()
	service := NewService(&repoStub{}, seerrStub{}, hydraStub{})
	target := database.PendingLibrarySearchTarget{
		LibraryItemID:     42,
		SelectedReleaseID: 303,
		ExternalURL:       "http://example/first-attempt.nzb",
		State:             database.QueueSelected,
	}
	if !service.shouldDispatchSelectedTarget(target, now) {
		t.Fatal("expected a first attempt (no prior recorded attempts) to dispatch immediately, not wait on the per-item backoff")
	}
}

// TestDispatchAutomaticPendingRecordsAttemptOnActualSubmit guards the wiring
// between DispatchAutomaticPending and recordDispatchAttempt: a target that's
// been submitted twice must be backed off on a third pass within the
// backoff window, since submit() itself is what's supposed to record the
// attempt (shouldDispatchSelectedTarget's own peek must never record).
func TestDispatchAutomaticPendingRecordsAttemptOnActualSubmit(t *testing.T) {
	repo := &repoStub{
		pending: []database.PendingLibrarySearchTarget{
			{LibraryItemID: 42, SelectedReleaseID: 303, ExternalURL: "http://example/repeat-dispatch.nzb", State: database.QueueSelected},
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})
	service.downloader.incWorker() // hasWorkers() must be true for submit() to enqueue rather than run inline
	defer service.downloader.decWorker()

	if _, err := service.DispatchAutomaticPending(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Drain the one job now queued so a second submit() for the same
	// selectedReleaseID isn't rejected by the dispatcher's own in-flight dedup
	// (a different mechanism than the backoff this test is targeting).
	job, ok := service.downloader.next(context.Background())
	if !ok {
		t.Fatal("expected a job to have been queued")
	}
	service.downloader.markDone(job.selectedReleaseID)

	result, err := service.DispatchAutomaticPending(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Searched != 0 {
		t.Fatalf("expected the second pass (within the 2-minute backoff) to skip dispatch, got Searched=%d", result.Searched)
	}
}

func TestSearchRecentPendingMovieSelectsWithoutActiveHydraSearch(t *testing.T) {
	repo := &repoStub{
		pending: []database.PendingLibrarySearchTarget{{LibraryItemID: 42}},
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			IMDbID:        "tt1160419",
			MovieYear:     2021,
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{
		recent: map[string][]hydra.SearchResult{
			"movie": {
				{Title: "Dune.2021.1080p.WEB-DL.x265-GRP", Link: "http://example/nzb", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
			},
		},
	})
	service.fetcher = fetcherStub{
		fileName: "dune.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Dune (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	result, err := service.SearchRecentPending(context.Background(), "movie")
	if err != nil {
		t.Fatal(err)
	}
	if result.Processed != 1 || result.Searched != 1 || result.Selected != 1 || result.Failed != 0 {
		t.Fatalf("unexpected result %+v", result)
	}
}

// TestSearchRecentPendingSkipsItemAlreadyInFlight guards against a real gap
// found in the 2026-07-17 exhaustive audit: SearchRecentPending (the RSS
// "recent feed" pass) computed candidates and called ReplaceSearchCandidates
// + fetchAndImportSelectedRelease directly, without ever checking
// s.searchInflight -- the only per-library-item mutual-exclusion guard
// SearchLibrary uses. A manual search, backlog_search, or queue_housekeeping
// retry racing this same item could independently select and fetch a
// different candidate's URL for it at the same time.
func TestSearchRecentPendingSkipsItemAlreadyInFlight(t *testing.T) {
	repo := &repoStub{
		pending: []database.PendingLibrarySearchTarget{{LibraryItemID: 42}},
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			IMDbID:        "tt1160419",
			MovieYear:     2021,
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{
		recent: map[string][]hydra.SearchResult{
			"movie": {
				{Title: "Dune.2021.1080p.WEB-DL.x265-GRP", Link: "http://example/nzb", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
			},
		},
	})
	service.fetcher = fetcherStub{
		fileName: "dune.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Dune (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	// Simulate another goroutine (a manual search, backlog_search, or
	// queue_housekeeping retry) already searching/selecting for this item.
	service.searchInflight.Store(int64(42), struct{}{})

	result, err := service.SearchRecentPending(context.Background(), "movie")
	if err != nil {
		t.Fatal(err)
	}
	if result.Searched != 0 || result.Selected != 0 {
		t.Fatalf("expected the in-flight item to be skipped without searching/selecting, got %+v", result)
	}
	if len(repo.searchApplied) != 0 {
		t.Fatalf("expected ReplaceSearchCandidates not to be called for an in-flight item, got %+v", repo.searchApplied)
	}
}

func TestSearchRecentPendingSkipsNonMatchingMediaType(t *testing.T) {
	repo := &repoStub{
		pending: []database.PendingLibrarySearchTarget{{LibraryItemID: 42}},
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			MovieYear:     2021,
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{
		recent: map[string][]hydra.SearchResult{
			"tv": {
				{Title: "Loki.S02E03.1080p.WEB-DL.x265-GRP", Link: "http://example/nzb", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
			},
		},
	})
	result, err := service.SearchRecentPending(context.Background(), "tv")
	if err != nil {
		t.Fatal(err)
	}
	if result.Processed != 0 || result.Searched != 0 || result.Selected != 0 {
		t.Fatalf("unexpected result %+v", result)
	}
}

func TestSyncRequestsDoesNotQueueCreatedItems(t *testing.T) {
	service := NewService(&repoStub{}, seerrStub{
		requests: []seerr.Request{
			{ID: 1, Type: "movie", TMDBID: 11, MediaTitle: "Dune", MediaYear: 2021},
		},
	}, hydraStub{})
	service.WorkQueue = newWorkQueueStub()
	if _, err := service.SyncRequests(context.Background()); err != nil {
		t.Fatal(err)
	}
	if depth := service.WorkQueue.Depth(context.Background()); depth != 0 {
		t.Fatalf("expected no auto-queued items after sync, got depth=%d", depth)
	}
}

func TestRestoreRejectedReleases(t *testing.T) {
	repo := &repoStub{}
	service := NewService(repo, seerrStub{}, hydraStub{})

	result, err := service.RestoreRejectedReleases(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if result.LibraryItemID != 42 || result.Restored != 2 {
		t.Fatalf("unexpected result %+v", result)
	}
	if len(repo.restoredGroup) != 1 || repo.restoredGroup[0] != 42 {
		t.Fatalf("unexpected restored groups %+v", repo.restoredGroup)
	}
}

func TestRetryFailedQueue(t *testing.T) {
	repo := &repoStub{
		failedQueues: []database.FailedQueueRetryTarget{
			{QueueItemID: 55, LibraryItemID: 42, FailureReason: "interrupted_by_restart", HasSelectedRelease: true, CandidateFailureCount: 0},
			{QueueItemID: 56, LibraryItemID: 43, FailureReason: "stale_worker", HasSelectedRelease: true, CandidateFailureCount: 0},
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})

	result, err := service.RetryFailedQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Processed != 2 || result.Retried != 2 || result.Failed != 0 {
		t.Fatalf("unexpected bulk retry result %+v", result)
	}
	if len(result.ProcessedQueues) != 2 || result.ProcessedQueues[0] != 55 || result.ProcessedQueues[1] != 56 {
		t.Fatalf("unexpected processed queues %+v", result.ProcessedQueues)
	}
	if len(repo.requeued) != 2 || repo.requeued[0] != 55 || repo.requeued[1] != 56 {
		t.Fatalf("unexpected requeued items %+v", repo.requeued)
	}
}

// TestRetryFailedQueueStopsCleanlyOnceBatchContextExpires guards the
// 2026-08-12 production incident: every target in RetryFailedQueue's loop
// used to share ONE context across the whole batch, all the way down
// through SearchLibrary's synchronous select-then-fetch. Once that shared
// deadline lapsed mid-fetch for one slow item (a season pack with a huge
// candidate pool is slow to rank and fetch), every remaining target in the
// loop failed instantly afterward with the transient reason "context
// canceled" -- which is never blocklisted, so the exact same candidate got
// reselected and re-cancelled on every subsequent housekeeping cycle,
// forever (confirmed live: dozens of TV episodes stuck this way, the
// library's missing count climbing instead of shrinking).
// The fix gives each target its own context, detached from the batch-level
// one, and stops STARTING new work once the batch-level context is already
// done rather than plowing on and recording a wave of bogus per-item
// failures. This test passes an already-canceled context and confirms
// RetryFailedQueue stops before processing anything, instead of marking
// every target Failed.
func TestRetryFailedQueueStopsCleanlyOnceBatchContextExpires(t *testing.T) {
	repo := &repoStub{
		failedQueues: []database.FailedQueueRetryTarget{
			{QueueItemID: 55, LibraryItemID: 42, FailureReason: "interrupted_by_restart", HasSelectedRelease: true, CandidateFailureCount: 0},
			{QueueItemID: 56, LibraryItemID: 43, FailureReason: "stale_worker", HasSelectedRelease: true, CandidateFailureCount: 0},
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // simulate the batch-level deadline already having lapsed

	result, err := service.RetryFailedQueue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if result.Failed != 0 {
		t.Fatalf("expected zero bogus per-item failures once the batch context is already done, got %+v", result)
	}
	if len(result.ProcessedQueues) != 0 {
		t.Fatalf("expected no targets to be started once the batch context is already done, got %+v", result.ProcessedQueues)
	}
	if len(repo.requeued) != 0 {
		t.Fatalf("expected no requeue calls once the batch context is already done, got %+v", repo.requeued)
	}
}

// TestSearchRecentPendingStopsCleanlyOnceBatchContextExpires guards the same
// class of bug as TestRetryFailedQueueStopsCleanlyOnceBatchContextExpires,
// found in this function via a 2026-08-20 codebase audit: every target in
// SearchRecentPending's loop shared ONE context across the whole batch, all
// the way down through fetchAndImportSelectedRelease's fetch/import chain.
// One slow/cancelled item would surface the transient "context canceled"
// reason for every remaining target too -- a reason that's never
// blocklisted, so the same candidate would be reselected and re-cancelled
// on every subsequent scheduled pass, forever, mirroring the exact
// RetryFailedQueue incident. The fix gives each target its own context,
// detached from the batch-level one, and stops STARTING new work once the
// batch-level context is already done. This test passes an already-canceled
// context and confirms SearchRecentPending stops before processing
// anything, instead of marking every target Failed.
func TestSearchRecentPendingStopsCleanlyOnceBatchContextExpires(t *testing.T) {
	// Mirrors TestSearchRecentPendingMovieSelectsWithoutActiveHydraSearch's
	// setup exactly -- a target that would fully process, search, and select
	// given a live context -- so an already-canceled context is the only
	// variable, and the old code's total indifference to ctx.Err() would
	// otherwise let this target sail through to Selected=1 regardless.
	repo := &repoStub{
		pending: []database.PendingLibrarySearchTarget{{LibraryItemID: 42}},
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			IMDbID:        "tt1160419",
			MovieYear:     2021,
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{
		recent: map[string][]hydra.SearchResult{
			"movie": {
				{Title: "Dune.2021.1080p.WEB-DL.x265-GRP", Link: "http://example/nzb", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
			},
		},
	})
	service.fetcher = fetcherStub{
		fileName: "dune.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Dune (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // simulate the batch-level deadline already having lapsed

	result, err := service.SearchRecentPending(ctx, "movie")
	if err != nil {
		t.Fatal(err)
	}
	if result.Failed != 0 {
		t.Fatalf("expected zero bogus per-item failures once the batch context is already done, got %+v", result)
	}
	if result.Processed != 0 || result.Searched != 0 || result.Selected != 0 {
		t.Fatalf("expected no target to be started once the batch context is already done, got %+v", result)
	}
}

// TestManageQueueItemsStopsCleanlyOnceBatchContextExpires guards the same
// class of bug as TestRetryFailedQueueStopsCleanlyOnceBatchContextExpires
// and TestSearchRecentPendingStopsCleanlyOnceBatchContextExpires, found in
// this function via a 2026-08-20 codebase audit: ManageQueueItems is
// reachable synchronously from POST /api/queue/bulk-action (r.Context()),
// and shared ONE context across every item in the batch, all the way down
// through manageQueueItemWithSettings's per-action cleanup call (and,
// for QueueActionRemoveBlocklistAndSearch, a real SearchLibrary indexer
// round-trip). A large batch outliving the client's own timeout or an
// intervening reverse-proxy's read timeout would cancel r.Context()
// mid-batch, and every remaining item would then fail for a reason that has
// nothing to do with the item itself. This test passes an already-canceled
// context and confirms ManageQueueItems stops before processing anything,
// instead of marking every item Failed.
func TestManageQueueItemsStopsCleanlyOnceBatchContextExpires(t *testing.T) {
	repo := &repoStub{
		retryTarget: database.QueueRetryTarget{QueueItemID: 55, LibraryItemID: 42},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // simulate the batch-level deadline already having lapsed

	result, err := service.ManageQueueItems(ctx, []int64{55, 56}, string(policy.QueueActionRemove))
	if err != nil {
		t.Fatal(err)
	}
	if result.Failed != 0 {
		t.Fatalf("expected zero bogus per-item failures once the batch context is already done, got %+v", result)
	}
	if len(result.ProcessedQueues) != 0 {
		t.Fatalf("expected no items to be started once the batch context is already done, got %+v", result)
	}
	if len(repo.skipped) != 0 {
		t.Fatalf("expected no ClearQueueSelectedRelease calls once the batch context is already done, got %v", repo.skipped)
	}
}

// TestManageQueueItemRemoveAndBlocklistUsesResetLibraryItem guards a real gap
// (2026-08-23): QueueActionRemoveAndBlocklist and QueueActionRemoveBlocklistAndSearch
// used to call the bare ClearQueueSelectedRelease after blocklisting, which
// only deletes DB rows (selected_releases/virtual_files/symlink_publications
// cascade) -- it never calls os.Remove on the actual filesystem symlink, and
// it deliberately leaves queue_items.state and library_items.available
// untouched. That's correct for an already-failed item (nothing published to
// clean up), but both actions are also reachable against a queue item that is
// currently state='available' (e.g. the details page's per-episode
// "blocklist bad release, search for a replacement" action, added for a
// currently-published episode found corrupt by the health check) -- for that
// case, ClearQueueSelectedRelease left a dangling on-disk symlink pointing at
// now-deleted backing data while library_items.available kept reporting
// true. ResetLibraryItem (symlink cleanup + ResetLibraryItemState) is correct
// for both cases: a no-op symlink deletion when none exists yet, and a real
// one when it does. This asserts ResetLibraryItemState (not the old
// ClearQueueSelectedRelease) is what actually runs.
func TestManageQueueItemRemoveAndBlocklistUsesResetLibraryItem(t *testing.T) {
	repo := &repoStub{
		retryTarget: database.QueueRetryTarget{QueueItemID: 55, LibraryItemID: 42, State: database.QueueAvailable},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})

	result, err := service.ManageQueueItem(context.Background(), 55, string(policy.QueueActionRemoveAndBlocklist))
	if err != nil {
		t.Fatal(err)
	}
	if result.Action != string(policy.QueueActionRemoveAndBlocklist) {
		t.Fatalf("unexpected action in result: %+v", result)
	}
	if len(repo.failed) != 1 || repo.failed[0] != "blocklist:manual_reject" {
		t.Fatalf("expected the release to be blocklisted, got %v", repo.failed)
	}
	if len(repo.skipped) != 0 {
		t.Fatalf("expected the old bare ClearQueueSelectedRelease NOT to be called anymore, got %v", repo.skipped)
	}
	if len(repo.resetLibraryItems) != 1 || repo.resetLibraryItems[0] != 42 {
		t.Fatalf("expected ResetLibraryItemState to be called for library item 42, got %v", repo.resetLibraryItems)
	}
}

// TestManageQueueItemRemoveBlocklistAndSearchUsesResetLibraryItem is the
// full-flow sibling of TestManageQueueItemRemoveAndBlocklistUsesResetLibraryItem:
// blocklist, reset (symlink+state cleanup), then a real search that finds and
// selects a replacement -- exactly the "this release is bad, get me a
// different one now" action a currently-available episode needs.
func TestManageQueueItemRemoveBlocklistAndSearchUsesResetLibraryItem(t *testing.T) {
	repo := &repoStub{
		retryTarget: database.QueueRetryTarget{QueueItemID: 55, LibraryItemID: 42, State: database.QueueAvailable},
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			MovieYear:     2021,
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{results: []hydra.SearchResult{
		{Title: "Dune.2021.1080p.WEB-DL.x265-GRP", Link: "http://example/nzb", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
	}})
	service.fetcher = fetcherStub{
		fileName: "dune.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Dune (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	result, err := service.ManageQueueItem(context.Background(), 55, string(policy.QueueActionRemoveBlocklistAndSearch))
	if err != nil {
		t.Fatal(err)
	}
	if len(repo.resetLibraryItems) != 1 || repo.resetLibraryItems[0] != 42 {
		t.Fatalf("expected ResetLibraryItemState to be called for library item 42 before the search ran, got %v", repo.resetLibraryItems)
	}
	if len(repo.skipped) != 0 {
		t.Fatalf("expected the old bare ClearQueueSelectedRelease NOT to be called anymore, got %v", repo.skipped)
	}
	if result.SelectedReleaseID == nil {
		t.Fatalf("expected the search to find and select a replacement, got %+v", result)
	}
}

// TestPromoteNextAfterFailureDepthNoOpsWhenNextAlreadyInFlight guards the
// secondary gap found in the same 2026-07-18 audit as the atomic URL claim:
// promoteNextAfterFailureDepth's recursive fallback-chain continuation used
// to call fetchAndImportSelectedReleaseDepth directly, never registering
// the newly-promoted selectedReleaseID in downloader.inFlight. That let a
// second, fully independent dispatch (e.g. DispatchAutomaticPending's
// passive sweep, which can see the freshly-promoted selection the instant
// it's committed) submit() a second worker for the identical release while
// this inline chain was still working on it -- with only the URL-level
// claim standing between that and an actual duplicate fetch. This test
// simulates the concurrent claim directly and confirms the inline
// continuation gracefully no-ops instead of racing it.
func TestPromoteNextAfterFailureDepthNoOpsWhenNextAlreadyInFlight(t *testing.T) {
	repo := &repoStub{
		next: &database.ReleaseSummary{
			SelectedReleaseID: 555,
			LibraryItemID:     42,
			ExternalURL:       "http://example/already-inflight.nzb",
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})
	calls := 0
	service.fetcher = countingFetcherStub{
		fileName: "already-inflight.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;AlreadyInFlight.mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
		calls:    &calls,
	}

	// Simulate a concurrent dispatch (e.g. DispatchAutomaticPending) having
	// already claimed the soon-to-be-promoted selectedReleaseID.
	if !service.downloader.claimInFlight(555) {
		t.Fatal("test setup: expected the pre-claim to succeed")
	}

	current := database.ReleaseSummary{SelectedReleaseID: 100, LibraryItemID: 42, ExternalURL: "http://example/original.nzb"}
	result, err := service.promoteNextAfterFailureDepth(context.Background(), current, "some failure", 0)
	if err != nil {
		t.Fatal(err)
	}
	if result != nil {
		t.Fatalf("expected a graceful no-op (nil result) when the next candidate is already in-flight, got %+v", result)
	}
	if calls != 0 {
		t.Fatalf("expected no fetch attempt for a candidate already claimed by a concurrent dispatch, got %d", calls)
	}
}

func TestSearchLibraryFallsBackToNextCandidate(t *testing.T) {
	repo := &repoStub{
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			MovieYear:     2021,
		},
		next: &database.ReleaseSummary{
			SelectedReleaseID:  89,
			ReleaseCandidateID: 2,
			LibraryItemID:      42,
			Title:              "Dune.2021.720p.WEB-DL.x264-GRP2",
			ExternalURL:        "http://example/next.nzb",
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{results: []hydra.SearchResult{
		{Title: "Dune.2021.1080p.WEB-DL.x265-GRP", Link: "http://example/bad.nzb", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
		{Title: "Dune.2021.720p.WEB-DL.x264-GRP2", Link: "http://example/next.nzb", Indexer: "hydra", SizeBytes: 4567, PublishedAt: time.Now()},
	}})
	service.fetcher = fetcherStub{
		fileName: "dune.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Dune (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}
	service.fetcher = &sequenceFetcher{
		results: []fetchResult{
			{err: context.DeadlineExceeded},
			{fileName: "next.nzb", raw: []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Dune (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`)},
		},
	}

	result, err := service.SearchLibrary(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if result.SelectedReleaseID == nil || *result.SelectedReleaseID != 89 {
		t.Fatalf("unexpected result %+v", result)
	}
	if len(repo.failed) != 1 || repo.fetching != 89 || repo.indexed != 99 {
		t.Fatalf("unexpected fallback state failed=%v fetching=%d indexed=%d", repo.failed, repo.fetching, repo.indexed)
	}
}

func TestSearchLibraryFallsBackWhenPublishFails(t *testing.T) {
	repo := &repoStub{
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			MovieYear:     2021,
		},
		next: &database.ReleaseSummary{
			SelectedReleaseID:  89,
			ReleaseCandidateID: 2,
			LibraryItemID:      42,
			Title:              "Dune.2021.720p.WEB-DL.x264-GRP2",
			ExternalURL:        "http://example/next.nzb",
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{results: []hydra.SearchResult{
		{Title: "Dune.2021.1080p.WEB-DL.x265-GRP", Link: "http://example/first.nzb", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
		{Title: "Dune.2021.720p.WEB-DL.x264-GRP2", Link: "http://example/next.nzb", Indexer: "hydra", SizeBytes: 4567, PublishedAt: time.Now()},
	}})
	service.fetcher = &sequenceFetcher{
		results: []fetchResult{
			{fileName: "first.nzb", raw: []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Dune (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`)},
			{fileName: "next.nzb", raw: []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Dune (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`)},
		},
	}
	calls := 0
	service.SetPostImportHook(func(ctx context.Context, item database.QueueSnapshot) error {
		calls++
		if calls == 1 {
			return library.ErrNoVirtualFiles
		}
		return nil
	})

	result, err := service.SearchLibrary(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if result.SelectedReleaseID == nil || *result.SelectedReleaseID != 89 {
		t.Fatalf("unexpected result %+v", result)
	}
	// "no_publishable_files", not the raw library.ErrNoVirtualFiles.Error()
	// string -- zeroVirtualFilesReason normalizes both fetch/publish paths to
	// this same permanent reject reason (see isPermanentArchiveRejectReason)
	// regardless of which path produced the zero-file outcome, closing a gap
	// found in the 2026-07-18 audit where this path alone left it classified
	// as a soft, retryable failure.
	if len(repo.failed) != 1 || repo.failed[0] != "no_publishable_files" {
		t.Fatalf("unexpected failed reasons %+v", repo.failed)
	}
}

func TestSearchLibraryFallsBackWithArchiveRejectReason(t *testing.T) {
	repo := &repoStub{
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			MovieYear:     2021,
		},
		next: &database.ReleaseSummary{
			SelectedReleaseID:  89,
			ReleaseCandidateID: 2,
			LibraryItemID:      42,
			Title:              "Dune.2021.720p.WEB-DL.x264-GRP2",
			ExternalURL:        "http://example/next.nzb",
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{results: []hydra.SearchResult{
		{Title: "Dune.2021.1080p.WEB-DL.x265-GRP", Link: "http://example/first.nzb", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
		{Title: "Dune.2021.720p.WEB-DL.x264-GRP2", Link: "http://example/next.nzb", Indexer: "hydra", SizeBytes: 4567, PublishedAt: time.Now()},
	}})
	service.fetcher = &sequenceFetcher{
		results: []fetchResult{
			{fileName: "first.nzb", raw: []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Movie.part01.rar&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`)},
			{fileName: "next.nzb", raw: []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Dune (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`)},
		},
	}
	calls := 0
	service.SetPostImportHook(func(ctx context.Context, item database.QueueSnapshot) error {
		calls++
		if calls == 1 {
			repo.selected.ArchiveRejects = "archive_video_not_found"
			return library.ErrNoVirtualFiles
		}
		return nil
	})

	result, err := service.SearchLibrary(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if result.SelectedReleaseID == nil || *result.SelectedReleaseID != 89 {
		t.Fatalf("unexpected result %+v", result)
	}
	if len(repo.failed) != 1 || repo.failed[0] != "archive_video_not_found" {
		t.Fatalf("unexpected failed reasons %+v", repo.failed)
	}
}

func TestImportSelectedReleaseFallsBackBeforePublishHookWhenArchiveRejectHasNoVirtualFiles(t *testing.T) {
	repo := &repoStub{
		selectedByID: map[int64]database.ReleaseSummary{
			88: {
				SelectedReleaseID:  88,
				ReleaseCandidateID: 1,
				LibraryItemID:      42,
				Title:              "First.Release",
				ExternalURL:        "http://example/first.nzb",
				ArchiveRejects:     "archive_video_not_found",
				VirtualFileCount:   0,
			},
		},
		next: &database.ReleaseSummary{
			SelectedReleaseID:  89,
			ReleaseCandidateID: 2,
			LibraryItemID:      42,
			Title:              "Next.Release",
			ExternalURL:        "http://example/next.nzb",
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})
	service.fetcher = &sequenceFetcher{
		results: []fetchResult{
			{fileName: "next.nzb", raw: []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Dune (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`)},
		},
	}
	postImportCalls := 0
	service.SetPostImportHook(func(ctx context.Context, item database.QueueSnapshot) error {
		postImportCalls++
		return nil
	})

	result, err := service.importSelectedRelease(context.Background(), database.ReleaseSummary{
		SelectedReleaseID:  88,
		ReleaseCandidateID: 1,
		LibraryItemID:      42,
		Title:              "First.Release",
		ExternalURL:        "http://example/first.nzb",
	}, database.ImportedNZB{
		FileName: "first.nzb",
		XML:      []byte(`<nzb/>`),
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if result == nil || *result != 89 {
		t.Fatalf("unexpected result %+v", result)
	}
	if len(repo.failed) != 1 || repo.failed[0] != "archive_video_not_found" {
		t.Fatalf("unexpected failed reasons %+v", repo.failed)
	}
	if postImportCalls != 1 {
		t.Fatalf("expected post import only for promoted candidate, got %d", postImportCalls)
	}
}

func TestSelectRelease(t *testing.T) {
	repo := &repoStub{}
	service := NewService(repo, seerrStub{}, hydraStub{})
	service.fetcher = fetcherStub{
		fileName: "manual.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Manual (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	result, err := service.SelectRelease(context.Background(), 77)
	if err != nil {
		t.Fatal(err)
	}
	if result.SelectedReleaseID == nil || *result.SelectedReleaseID != 101 {
		t.Fatalf("unexpected result %+v", result)
	}
	if repo.fetching != 101 || repo.indexed != 99 {
		t.Fatalf("unexpected state fetching=%d indexed=%d", repo.fetching, repo.indexed)
	}
}

func TestSelectReleaseReturnsGoneErrorWhenCandidateAlreadyConsumed(t *testing.T) {
	repo := &repoStub{selectCandidateGone: true}
	service := NewService(repo, seerrStub{}, hydraStub{})

	_, err := service.SelectRelease(context.Background(), 77)
	if !errors.Is(err, ErrReleaseCandidateGone) {
		t.Fatalf("expected ErrReleaseCandidateGone, got %v", err)
	}
}

func TestPauseQueueItemCancelsInFlightFetch(t *testing.T) {
	repo := &repoStub{pausedSelectedReleaseID: 101}
	service := NewService(repo, seerrStub{}, hydraStub{})

	jobCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resultCh := make(chan downloadJobResult, 1)
	if !service.downloader.submit(downloadJob{ctx: jobCtx, selectedReleaseID: 101, resultCh: resultCh}) {
		t.Fatal("expected submit to accept the job")
	}

	if err := service.PauseQueueItem(context.Background(), 55); err != nil {
		t.Fatal(err)
	}
	if len(repo.paused) != 1 || repo.paused[0] != 55 {
		t.Fatalf("expected repo.PauseQueueItem to be called with 55, got %+v", repo.paused)
	}

	select {
	case <-service.downloader.queue[0].ctx.Done():
	default:
		t.Fatal("expected the in-flight job's context to be cancelled")
	}
}

func TestPauseQueueItemNoopWhenNothingSelected(t *testing.T) {
	repo := &repoStub{pausedSelectedReleaseID: 0}
	service := NewService(repo, seerrStub{}, hydraStub{})

	if err := service.PauseQueueItem(context.Background(), 55); err != nil {
		t.Fatal(err)
	}
	if len(repo.paused) != 1 {
		t.Fatalf("expected repo.PauseQueueItem to be called, got %+v", repo.paused)
	}
}

func TestResumeQueueItemClearsHold(t *testing.T) {
	repo := &repoStub{}
	service := NewService(repo, seerrStub{}, hydraStub{})

	if err := service.ResumeQueueItem(context.Background(), 55); err != nil {
		t.Fatal(err)
	}
	if len(repo.resumed) != 1 || repo.resumed[0] != 55 {
		t.Fatalf("expected repo.ResumeQueueItem to be called with 55, got %+v", repo.resumed)
	}
}

func TestRejectReleasePromotesNext(t *testing.T) {
	repo := &repoStub{
		next: &database.ReleaseSummary{
			SelectedReleaseID:  202,
			ReleaseCandidateID: 9,
			LibraryItemID:      42,
			Title:              "Promoted.Release",
			ExternalURL:        "http://example/promoted.nzb",
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})
	service.fetcher = fetcherStub{
		fileName: "promoted.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Promoted (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	result, err := service.RejectRelease(context.Background(), 8, "manual_reject")
	if err != nil {
		t.Fatal(err)
	}
	if result.SelectedReleaseID == nil || *result.SelectedReleaseID != 202 {
		t.Fatalf("unexpected result %+v", result)
	}
	if len(repo.rejected) != 1 || repo.fetching != 202 {
		t.Fatalf("unexpected state rejected=%v fetching=%d", repo.rejected, repo.fetching)
	}
}

func TestRestoreRelease(t *testing.T) {
	repo := &repoStub{}
	service := NewService(repo, seerrStub{}, hydraStub{})

	result, err := service.RestoreRelease(context.Background(), 8)
	if err != nil {
		t.Fatal(err)
	}
	if result.Action != "restored" || result.ReleaseCandidateID != 8 {
		t.Fatalf("unexpected result %+v", result)
	}
	if len(repo.rejected) != 1 || repo.rejected[0] != "restored" {
		t.Fatalf("unexpected restore state %+v", repo.rejected)
	}
}

func TestSkipReleasePromotesNext(t *testing.T) {
	repo := &repoStub{
		next: &database.ReleaseSummary{
			SelectedReleaseID:  202,
			ReleaseCandidateID: 9,
			LibraryItemID:      42,
			Title:              "Promoted.Release",
			ExternalURL:        "http://example/promoted.nzb",
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})
	service.fetcher = fetcherStub{
		fileName: "promoted.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Promoted (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	result, err := service.SkipRelease(context.Background(), 8)
	if err != nil {
		t.Fatal(err)
	}
	if result.Action != "skipped" || result.SelectedReleaseID == nil || *result.SelectedReleaseID != 202 {
		t.Fatalf("unexpected result %+v", result)
	}
	if len(repo.skipped) != 1 || repo.skipped[0] != 8 || repo.fetching != 202 {
		t.Fatalf("unexpected skip state skipped=%v fetching=%d", repo.skipped, repo.fetching)
	}
}

func TestRetryQueueItemSelectedRelease(t *testing.T) {
	repo := &repoStub{
		retryTarget: database.QueueRetryTarget{
			QueueItemID:       55,
			LibraryItemID:     42,
			SelectedReleaseID: func() *int64 { v := int64(303); return &v }(),
		},
		selected: database.ReleaseSummary{
			SelectedReleaseID: 303,
			LibraryItemID:     42,
			ExternalURL:       "http://example/retry.nzb",
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})
	service.fetcher = fetcherStub{
		fileName: "retry.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Retry (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	result, err := service.RetryQueueItem(context.Background(), 55)
	if err != nil {
		t.Fatal(err)
	}
	if result.Action != "retried_selected_release" || result.SelectedReleaseID == nil || *result.SelectedReleaseID != 303 {
		t.Fatalf("unexpected result %+v", result)
	}
	if len(repo.clearedDispatchBackoff) != 1 || repo.clearedDispatchBackoff[0] != 42 {
		t.Fatalf("expected retry to clear dispatch backoff for library item 42, got %v", repo.clearedDispatchBackoff)
	}
}

// TestRetryQueueItemNoOpsWhenAlreadyAvailable guards against a gap found in
// the 2026-07-19 follow-up audit: an episode fulfilled purely by
// season-pack fan-out (createSeasonPackEpisodeItem) shares the pack's
// release_candidate_id/external_url but not the pack's own
// selected_releases.id, so its own GetSelectedReleaseSummary always reports
// NZBDocumentID=nil/VirtualFileCount=0 -- indistinguishable from "never
// fetched". Without a state guard, retrying such an item (e.g. a direct API
// call, since the UI's Retry button only renders for failed rows) would
// re-fetch the entire season pack from the indexer just to resolve one
// already-available episode.
func TestRetryQueueItemNoOpsWhenAlreadyAvailable(t *testing.T) {
	fetchCalls := 0
	repo := &repoStub{
		retryTarget: database.QueueRetryTarget{
			QueueItemID:       60,
			LibraryItemID:     42,
			SelectedReleaseID: func() *int64 { v := int64(305); return &v }(),
			State:             database.QueueAvailable,
		},
		selected: database.ReleaseSummary{
			SelectedReleaseID: 305,
			LibraryItemID:     42,
			ExternalURL:       "http://example/season-pack.nzb",
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})
	service.fetcher = countingFetcherFunc(func(ctx context.Context, rawURL string) (string, []byte, error) {
		fetchCalls++
		return "season-pack.nzb", []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb></nzb>`), nil
	})

	result, err := service.RetryQueueItem(context.Background(), 60)
	if err != nil {
		t.Fatal(err)
	}
	if result.Action != "already_available" {
		t.Fatalf("expected a no-op result for an already-available item, got %+v", result)
	}
	if fetchCalls != 0 {
		t.Fatalf("expected no NZB fetch for an already-available item, got %d", fetchCalls)
	}
}

func TestRetryQueueItemStoredNZB(t *testing.T) {
	repo := &repoStub{
		retryTarget: database.QueueRetryTarget{
			QueueItemID:       58,
			LibraryItemID:     42,
			SelectedReleaseID: func() *int64 { v := int64(304); return &v }(),
		},
		selected: database.ReleaseSummary{
			SelectedReleaseID: 304,
			LibraryItemID:     42,
			ExternalURL:       "",
		},
		stored: database.StoredNZBDocument{
			SelectedReleaseID: 304,
			FileName:          "stored-retry.nzb",
			XML:               []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Stored Retry (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})

	result, err := service.RetryQueueItem(context.Background(), 58)
	if err != nil {
		t.Fatal(err)
	}
	if result.Action != "retried_stored_nzb" || result.SelectedReleaseID == nil || *result.SelectedReleaseID != 304 {
		t.Fatalf("unexpected result %+v", result)
	}
	if repo.fetching != 304 || repo.imported.FileName != "stored-retry.nzb" || repo.indexed != 99 {
		t.Fatalf("unexpected stored retry state fetching=%d imported=%+v indexed=%d", repo.fetching, repo.imported, repo.indexed)
	}
}

func TestRetryQueueItemUsesAlternativeCandidateWhenSelectedHasFailureHistory(t *testing.T) {
	repo := &repoStub{
		retryTarget: database.QueueRetryTarget{
			QueueItemID:       59,
			LibraryItemID:     42,
			SelectedReleaseID: func() *int64 { v := int64(305); return &v }(),
		},
		selected: database.ReleaseSummary{
			SelectedReleaseID:  305,
			ReleaseCandidateID: 9001,
			LibraryItemID:      42,
			ExternalURL:        "http://example/old-retry.nzb",
			FailureCount:       2,
		},
		alternative: &database.ReleaseSummary{
			SelectedReleaseID: 406,
			LibraryItemID:     42,
			ExternalURL:       "http://example/alt.nzb",
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})
	service.fetcher = fetcherStub{
		fileName: "alt.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Alternative (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	result, err := service.RetryQueueItem(context.Background(), 59)
	if err != nil {
		t.Fatal(err)
	}
	if result.Action != "retried_alternative_candidate" || result.SelectedReleaseID == nil || *result.SelectedReleaseID != 406 {
		t.Fatalf("unexpected result %+v", result)
	}
	if repo.fetching != 406 {
		t.Fatalf("expected alternative release fetch, got %d", repo.fetching)
	}
}

func TestRetryQueueItemResearchesLibrary(t *testing.T) {
	repo := &repoStub{
		retryTarget: database.QueueRetryTarget{
			QueueItemID:   56,
			LibraryItemID: 42,
		},
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			MovieYear:     2021,
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{results: []hydra.SearchResult{
		{Title: "Dune.2021.1080p.WEB-DL.x265-GRP", Link: "http://example/nzb", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
	}})
	service.fetcher = fetcherStub{
		fileName: "dune.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Dune (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	result, err := service.RetryQueueItem(context.Background(), 56)
	if err != nil {
		t.Fatal(err)
	}
	if result.Action != "researched_library_item" || result.SearchCandidateCnt != 1 {
		t.Fatalf("unexpected result %+v", result)
	}
}

func TestRetryQueueItemUsesExistingCandidateBeforeResearch(t *testing.T) {
	repo := &repoStub{
		retryTarget: database.QueueRetryTarget{
			QueueItemID:   57,
			LibraryItemID: 42,
		},
		promoted: &database.ReleaseSummary{
			SelectedReleaseID: 404,
			LibraryItemID:     42,
			ExternalURL:       "http://example/existing.nzb",
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{results: []hydra.SearchResult{
		{Title: "Should.Not.Be.Used", Link: "http://example/new.nzb", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
	}})
	service.fetcher = fetcherStub{
		fileName: "existing.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Existing (2021).mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	result, err := service.RetryQueueItem(context.Background(), 57)
	if err != nil {
		t.Fatal(err)
	}
	if result.Action != "retried_existing_candidate" || result.SelectedReleaseID == nil || *result.SelectedReleaseID != 404 {
		t.Fatalf("unexpected result %+v", result)
	}
	if len(repo.searchApplied) != 0 {
		t.Fatalf("did not expect fresh search, got candidates %+v", repo.searchApplied)
	}
}

func TestSearchUpgradesRequiresMinimumCustomFormatScoreIncrement(t *testing.T) {
	repo := &repoStub{
		upgradable: []int64{42},
		itemProfile: &database.QualityProfile{
			Name:                            "Upgrade Gate",
			AllowUpgrade:                    true,
			MinimumUpgradeCustomFormatScore: 100,
		},
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			MovieYear:     2021,
			Available:     true,
		},
		selected: database.ReleaseSummary{
			SelectedReleaseID:  90,
			LibraryItemID:      42,
			CustomFormatScore:  50,
			ReleaseCandidateID: 9,
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{results: []hydra.SearchResult{
		{Title: "Dune.2021.1080p.WEB-DL.Atmos-GRP", Link: "http://example/nzb", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
	}})

	result, err := service.SearchUpgrades(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Upgraded != 0 {
		t.Fatalf("expected upgrade to be blocked by CF threshold, got %+v", result)
	}
	if len(repo.searchApplied) != 1 {
		t.Fatalf("expected one candidate, got %+v", repo.searchApplied)
	}
	if !repo.searchApplied[0].Rejected || repo.searchApplied[0].RejectReason != "upgrade_custom_format_score" {
		t.Fatalf("expected upgrade_custom_format_score reject, got %+v", repo.searchApplied[0])
	}
}

// TestSearchUpgradesSkipsItemAlreadyInFlight is the SearchUpgrades
// counterpart to TestSearchRecentPendingSkipsItemAlreadyInFlight: it called
// searchLibraryOnceWithMode directly, bypassing the same s.searchInflight
// guard SearchLibrary uses.
func TestSearchUpgradesSkipsItemAlreadyInFlight(t *testing.T) {
	repo := &repoStub{
		upgradable: []int64{42},
		itemProfile: &database.QualityProfile{
			Name:         "Upgrade Gate",
			AllowUpgrade: true,
		},
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			MovieYear:     2021,
			Available:     true,
		},
		selected: database.ReleaseSummary{
			SelectedReleaseID:  90,
			LibraryItemID:      42,
			CustomFormatScore:  50,
			ReleaseCandidateID: 9,
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{results: []hydra.SearchResult{
		{Title: "Dune.2021.2160p.WEB-DL.Atmos-GRP", Link: "http://example/nzb", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
	}})

	// Simulate another goroutine (a manual search, backlog_search, or
	// queue_housekeeping retry) already searching/selecting for this item.
	service.searchInflight.Store(int64(42), struct{}{})

	result, err := service.SearchUpgrades(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Upgraded != 0 || result.Failed != 0 {
		t.Fatalf("expected the in-flight item to be skipped without upgrading or failing, got %+v", result)
	}
	if len(repo.searchApplied) != 0 {
		t.Fatalf("expected no search candidates to be applied for an in-flight item, got %+v", repo.searchApplied)
	}
}

func TestFillMissingEpisodesBatchesWithoutAutoQueueingNewItems(t *testing.T) {
	repo := &repoStub{
		missingShows: []database.ShowWithMissingEpisodes{{
			TVShowID:  77,
			TMDBID:    1234,
			ShowTitle: "Loki",
		}},
		batchCreatedIDs: []int64{501, 502},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})
	service.SetTMDBClient(tmdbFillMissingStub{})
	service.WorkQueue = newWorkQueueStub()

	result, err := service.FillMissingEpisodes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.ShowsProcessed != 1 || result.EpisodesFound != 2 || result.ItemsCreated != 2 {
		t.Fatalf("unexpected result %+v", result)
	}
	if repo.batchCreatedBatches != 1 {
		t.Fatalf("expected one batch insert, got %d", repo.batchCreatedBatches)
	}
	if depth := service.WorkQueue.Depth(context.Background()); depth != 0 {
		t.Fatalf("expected no auto-queued items, got %d", depth)
	}
}

func TestFillMissingEpisodesQueuesRecentlyAiredNewItems(t *testing.T) {
	repo := &repoStub{
		missingShows: []database.ShowWithMissingEpisodes{{
			TVShowID:  88,
			TMDBID:    5678,
			ShowTitle: "The Bear",
		}},
		batchCreatedIDs: []int64{601, 602},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})
	service.SetTMDBClient(tmdbFillMissingRecentStub{})
	service.WorkQueue = newWorkQueueStub()

	result, err := service.FillMissingEpisodes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.ShowsProcessed != 1 || result.EpisodesFound != 2 || result.ItemsCreated != 2 || result.Queued != 2 {
		t.Fatalf("unexpected result %+v", result)
	}
	if repo.batchCreatedBatches != 1 {
		t.Fatalf("expected one batch insert, got %d", repo.batchCreatedBatches)
	}
	if depth := service.WorkQueue.Depth(context.Background()); depth != 2 {
		t.Fatalf("expected two queued recent items, got %d", depth)
	}
}

func TestPrioritizeTVShowMissingRequeuesAtFastLanePriority(t *testing.T) {
	repo := &repoStub{
		missingShows: []database.ShowWithMissingEpisodes{{
			TVShowID:  99,
			TMDBID:    9876,
			ShowTitle: "Priority Show",
		}},
		batchCreatedIDs: []int64{701, 702},
	}
	queue := newWorkQueueStub()
	queue.Push(context.Background(), 701, 10)

	service := NewService(repo, seerrStub{}, hydraStub{})
	service.SetTMDBClient(tmdbFillMissingStub{})
	service.WorkQueue = queue

	result, err := service.PrioritizeTVShowMissing(context.Background(), 99)
	if err != nil {
		t.Fatal(err)
	}
	if result.Queued != 2 {
		t.Fatalf("queued = %d, want 2", result.Queued)
	}
	for _, id := range []int64{701, 702} {
		if got := queue.items[id]; got != 0 {
			t.Fatalf("library item %d priority = %d, want fast-lane priority 0", id, got)
		}
	}
}

type fetchResult struct {
	fileName string
	raw      []byte
	err      error
}

type sequenceFetcher struct {
	results []fetchResult
	index   int
}

func (f *sequenceFetcher) Fetch(ctx context.Context, rawURL, indexerName string) (string, []byte, error) {
	result := f.results[f.index]
	if f.index < len(f.results)-1 {
		f.index++
	}
	return result.fileName, result.raw, result.err
}

func TestCalibrateImportedDocumentBestEffortAsyncDedupes(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	var calls atomic.Int32
	repo := &repoStub{
		calibrateFn: func(_ context.Context, id int64) error {
			if id != 42 {
				t.Errorf("unexpected nzb document id %d", id)
			}
			if calls.Add(1) == 1 {
				select {
				case started <- struct{}{}:
				default:
				}
				<-release
			}
			return nil
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{})

	start := time.Now()
	service.calibrateImportedDocumentBestEffort(42)
	service.calibrateImportedDocumentBestEffort(42)
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("calibration scheduling blocked for %s", elapsed)
	}

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("background calibration did not start")
	}

	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) && calls.Load() < 1 {
		time.Sleep(10 * time.Millisecond)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected one in-flight calibration, got %d", got)
	}

	done := make(chan struct{})
	go func() {
		service.calibrateImportedDocumentBestEffort(42)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("duplicate calibration schedule blocked while first run was in flight")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected duplicate schedule to be deduped, got %d calls", got)
	}

	close(release)

	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, ok := service.calibrateInflight.Load(int64(42)); !ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, ok := service.calibrateInflight.Load(int64(42)); ok {
		t.Fatal("calibration inflight marker was not cleared")
	}

	service.calibrateImportedDocumentBestEffort(42)
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) && calls.Load() < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected calibration to be schedulable again after completion, got %d calls", got)
	}
}

// TestForceSearchBypassesDedupCooldown verifies WithForceSearch lets a
// user-initiated re-search through even when an identical request was just
// remembered as skippable -- without it, "Search Again"/"Search Now" clicked
// twice in quick succession would silently no-op (see shouldSkipSearchRequest).
func TestForceSearchBypassesDedupCooldown(t *testing.T) {
	service := NewService(&repoStub{}, seerrStub{}, hydraStub{})
	req := hydraSearchRequestForTest()
	now := time.Now()

	if service.shouldSkipSearchRequest(context.Background(), 1, req, now) {
		t.Fatal("first request should never be skipped")
	}
	service.rememberSearchRequest(1, req, "empty", now)

	if !service.shouldSkipSearchRequest(context.Background(), 1, req, now) {
		t.Fatal("identical request within cooldown should be skipped for a normal (automated) caller")
	}
	if service.shouldSkipSearchRequest(WithForceSearch(context.Background()), 1, req, now) {
		t.Fatal("WithForceSearch should bypass the dedup cooldown for manual search callers")
	}
}

func TestSearchRequestDedupExpiresWithConfiguredSearchCacheTTL(t *testing.T) {
	service := NewService(&repoStub{}, seerrStub{}, hydraStub{})
	service.SetSearchCacheTTL(5 * time.Minute)
	req := hydraSearchRequestForTest()
	now := time.Now()

	service.rememberSearchRequest(1, req, "empty", now)
	if !service.shouldSkipSearchRequest(context.Background(), 1, req, now.Add(4*time.Minute)) {
		t.Fatal("identical automated request inside configured cache TTL should be skipped")
	}
	if service.shouldSkipSearchRequest(context.Background(), 1, req, now.Add(5*time.Minute)) {
		t.Fatal("identical automated request at configured cache TTL expiry should refresh")
	}
}

func TestSearchRequestDedupDisabledWhenSearchCacheDisabled(t *testing.T) {
	service := NewService(&repoStub{}, seerrStub{}, hydraStub{})
	service.SetSearchCacheTTL(0)
	req := hydraSearchRequestForTest()
	now := time.Now()

	service.rememberSearchRequest(1, req, "empty", now)
	if service.shouldSkipSearchRequest(context.Background(), 1, req, now) {
		t.Fatal("search dedupe should not skip when Hydra search cache TTL is disabled")
	}
}

func hydraSearchRequestForTest() hydra.SearchRequest {
	return hydra.SearchRequest{MediaType: "movie", Query: "Test Movie", TMDBID: 123}
}

// TestParseCandidateDetectsSDResolutions guards a real production incident: the
// automated search path's resolution detection only recognized "2160p",
// "1080p", "720p" tokens (unlike the manual-import path, which also checks
// "576p"/"480p"), so an SD release's Candidate.Resolution came out blank.
// Combined with a since-fixed ranking bug where a blank resolution skipped the
// profile's allow-list entirely, this let an SD DVD rip get selected under a
// profile locked to HD resolutions only.
func TestParseCandidateDetectsSDResolutions(t *testing.T) {
	cases := []struct {
		title string
		want  string
	}{
		{"Movie.Title.2021.480p.WEB-DL-GROUP", "480p"},
		{"Movie.Title.2021.576p.WEBRip-GROUP", "576p"},
		{"Movie.Title.2021.720p.WEB-DL-GROUP", "720p"},
	}
	for _, tc := range cases {
		result := hydra.SearchResult{Title: tc.title}
		candidate := parseCandidate(result, database.CandidateHistory{}, 0, false, nil)
		if candidate.Resolution != tc.want {
			t.Fatalf("title=%q: expected resolution %q, got %q", tc.title, tc.want, candidate.Resolution)
		}
	}
}

// TestApplyUpgradeMinimumsRequiresGenuineImprovement guards the 2026-07-19
// production fix: an upgrade search must never select a lateral or worse
// release just because it's today's top-scored fresh result -- it has to
// actually beat the currently-selected release's overall score.
func TestApplyUpgradeMinimumsRequiresGenuineImprovement(t *testing.T) {
	current := &database.ReleaseSummary{Score: 500, CustomFormatScore: 10}

	candidates := []database.SearchCandidateRecord{
		{Title: "worse", Score: 300},
		{Title: "lateral (equal score)", Score: 500},
		{Title: "genuinely better", Score: 600},
	}
	got := applyUpgradeMinimums(candidates, current, 0)
	if !got[0].Rejected || got[0].RejectReason != "not_an_upgrade" {
		t.Fatalf("expected worse candidate rejected as not_an_upgrade, got %+v", got[0])
	}
	if !got[1].Rejected || got[1].RejectReason != "not_an_upgrade" {
		t.Fatalf("expected equal-score candidate rejected as not_an_upgrade (lateral moves aren't upgrades), got %+v", got[1])
	}
	if got[2].Rejected {
		t.Fatalf("expected genuinely higher-scored candidate to survive, got %+v", got[2])
	}
}

// TestApplyUpgradeMinimumsNoOpWithoutCurrentRelease covers a first-time (or
// otherwise current-less) search: nothing to compare against, so no filtering.
func TestApplyUpgradeMinimumsNoOpWithoutCurrentRelease(t *testing.T) {
	candidates := []database.SearchCandidateRecord{{Title: "any", Score: 1}}
	got := applyUpgradeMinimums(candidates, nil, 0)
	if got[0].Rejected {
		t.Fatalf("expected no rejection when there's no current release to compare against, got %+v", got[0])
	}
}

// TestApplyUpgradeMinimumsAlsoAppliesCustomFormatFloor covers a profile that
// additionally configures MinimumUpgradeCustomFormatScore: a candidate must
// beat the overall score AND clear the custom-format floor.
func TestApplyUpgradeMinimumsAlsoAppliesCustomFormatFloor(t *testing.T) {
	current := &database.ReleaseSummary{Score: 500, CustomFormatScore: 10}
	candidates := []database.SearchCandidateRecord{
		{Title: "higher score but custom format too low", Score: 600, CustomFormatScore: 12},
	}
	got := applyUpgradeMinimums(candidates, current, 25)
	if !got[0].Rejected || got[0].RejectReason != "upgrade_custom_format_score" {
		t.Fatalf("expected rejection for failing the custom-format floor despite a higher overall score, got %+v", got[0])
	}
}

// TestTrySeasonPackAppliesUpgradeMinimums guards a real gap found in the
// 2026-07-19 full-audit follow-up: trySeasonPack threaded upgradeSearch
// straight into ReplaceSearchCandidates but never applied
// applyUpgradeMinimums to its own candidates -- during an upgrade search, a
// lateral or worse-scoring season pack could still replace a working
// release, unlike the tier1/tier2 path which was correctly gated. This test
// calls trySeasonPack directly with an upgrade-search baseline no realistic
// candidate could beat, and confirms the pack is rejected, not selected.
func TestTrySeasonPackAppliesUpgradeMinimums(t *testing.T) {
	repo := &repoStub{}
	service := NewService(repo, seerrStub{}, hydraStub{results: []hydra.SearchResult{
		{Title: "Loki.Season.1.Complete.1080p.WEB-DL", Link: "http://example/pack", Indexer: "hydra", SizeBytes: 5000, PublishedAt: time.Now()},
	}})

	input := database.LibrarySearchInput{
		LibraryItemID: 42,
		MediaType:     "episode",
		ShowTitle:     "Loki",
		ShowYear:      2021,
		SeasonNumber:  1,
		EpisodeNumber: 2,
	}
	// A baseline score no realistic fresh candidate could ever beat --
	// simulates an upgrade search where nothing genuinely better exists.
	currentSelected := &database.ReleaseSummary{Score: 1_000_000}

	_, selectedReleaseID, _, err := service.trySeasonPack(context.Background(), input, map[string]database.CandidateHistory{}, 42, true, currentSelected)
	if err != nil {
		t.Fatal(err)
	}
	if selectedReleaseID != nil {
		t.Fatalf("expected the season pack to be rejected as not a genuine upgrade, got selected release %d", *selectedReleaseID)
	}
	if len(repo.searchApplied) != 1 {
		t.Fatalf("expected exactly one pack candidate recorded, got %+v", repo.searchApplied)
	}
	if !repo.searchApplied[0].Rejected || repo.searchApplied[0].RejectReason != "not_an_upgrade" {
		t.Fatalf("expected the pack candidate rejected as not_an_upgrade, got %+v", repo.searchApplied[0])
	}
	if !repo.lastUpgradeSearch {
		t.Fatalf("expected ReplaceSearchCandidates to be called with upgradeSearch=true")
	}
}

// TestSearchLibraryTreatsExistingSelectionAsUpgradeSearch guards a real
// critical bug found in the 2026-07-19 full-audit: the manual "Find
// Replacements"/"Manual Replace" flow (POST /api/library/{id}/replacements)
// calls SearchLibrary, which unconditionally passed upgradeSearch=false --
// so it reused the exact "destroy the working release before confirming a
// genuine replacement" bug that commit 9da7d13 fixed for SearchUpgrades,
// just via a different, very much still-reachable entry point. SearchLibrary
// must now dynamically treat any item that already has a working selection
// as an upgrade search, regardless of which caller reached it.
func TestSearchLibraryTreatsExistingSelectionAsUpgradeSearch(t *testing.T) {
	repo := &repoStub{
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			MovieYear:     2021,
			Available:     true,
		},
		selected: database.ReleaseSummary{
			SelectedReleaseID:  90,
			LibraryItemID:      42,
			Score:              1_000_000, // no fresh candidate could beat this
			ReleaseCandidateID: 9,
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{results: []hydra.SearchResult{
		{Title: "Dune.2021.1080p.WEB-DL.Atmos-GRP", Link: "http://example/nzb", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
	}})

	result, err := service.SearchLibrary(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if !repo.lastUpgradeSearch {
		t.Fatal("expected SearchLibrary to treat an item with an existing selection as an upgrade search")
	}
	if result.SelectedReleaseID != nil {
		t.Fatalf("expected no replacement for an item whose existing release cannot be beaten, got %+v", result)
	}
}

// TestSearchLibraryTreatsNewItemAsNonUpgradeSearch is the other half: a
// brand-new item with no existing selection must keep ordinary (non-upgrade)
// search semantics -- nothing to protect, so the first candidate found should
// be selected normally, matching pre-fix behavior for this case.
func TestSearchLibraryTreatsNewItemAsNonUpgradeSearch(t *testing.T) {
	repo := &repoStub{
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			MovieYear:     2021,
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{results: []hydra.SearchResult{
		{Title: "Dune.2021.1080p.WEB-DL.Atmos-GRP", Link: "http://example/nzb", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
	}})
	service.fetcher = fetcherStub{
		fileName: "dune.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Dune.mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	result, err := service.SearchLibrary(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if repo.lastUpgradeSearch {
		t.Fatal("expected a brand-new item with no existing selection to use non-upgrade search semantics")
	}
	if result.SelectedReleaseID == nil {
		t.Fatalf("expected the fresh candidate to be selected normally, got %+v", result)
	}
}

// TestSearchLibraryTreatsUnavailableSelectionAsNonUpgradeSearch covers missing
// items whose queue row still points at an old, failed selected release. That
// selection is not playable, so it must not impose upgrade-only filtering.
func TestSearchLibraryTreatsUnavailableSelectionAsNonUpgradeSearch(t *testing.T) {
	repo := &repoStub{
		searchInput: database.LibrarySearchInput{
			LibraryItemID: 42,
			MediaType:     "movie",
			Title:         "Dune",
			MovieYear:     2021,
			Available:     false,
		},
		selected: database.ReleaseSummary{
			SelectedReleaseID:  90,
			LibraryItemID:      42,
			Score:              1_000_000,
			ReleaseCandidateID: 9,
		},
	}
	service := NewService(repo, seerrStub{}, hydraStub{results: []hydra.SearchResult{
		{Title: "Dune.2021.2160p.WEB-DL.Atmos-GRP", Link: "http://example/nzb", Indexer: "hydra", SizeBytes: 1234, PublishedAt: time.Now()},
	}})
	service.fetcher = fetcherStub{
		fileName: "dune.nzb",
		raw:      []byte(`<?xml version="1.0" encoding="UTF-8"?><nzb><file subject="&quot;Dune.mkv&quot;" poster="poster" date="1710000000"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1000" number="1">&lt;msg1&gt;</segment></segments></file></nzb>`),
	}

	result, err := service.SearchLibrary(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	if repo.lastUpgradeSearch {
		t.Fatal("expected an unavailable item with a stale selection to use non-upgrade search semantics")
	}
	if result.SelectedReleaseID == nil {
		t.Fatalf("expected unavailable stale-selection item to select a fresh candidate, got %+v", result)
	}
}

func TestDeleteMediaRemovesTrackedFilesAndExternalRecords(t *testing.T) {
	repo := &repoStub{}
	seerrClient := &cleanupSeerrStub{}
	plexClient := &cleanupPlexStub{}
	jellyfinClient := &cleanupJellyfinStub{}
	movieRoot := filepath.Join(t.TempDir(), "movies")
	tvRoot := filepath.Join(t.TempDir(), "tv")
	mediaDir := filepath.Join(movieRoot, "Example (2024)")
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	symlinkPath := filepath.Join(mediaDir, "Example (2024).mkv")
	if err := os.Symlink("/virtual/example.mkv", symlinkPath); err != nil {
		t.Fatal(err)
	}
	subtitlePath := filepath.Join(mediaDir, "Example (2024).en.srt")
	if err := os.WriteFile(subtitlePath, []byte("subtitle"), 0o600); err != nil {
		t.Fatal(err)
	}
	job := database.MediaCleanupJob{
		ID:                 9,
		MediaType:          "movie",
		TMDBID:             123,
		Title:              "Example",
		ExternalRequestIDs: []string{"41", "42"},
		LibraryPaths:       []string{symlinkPath},
		SubtitlePaths:      []string{subtitlePath},
	}
	repo.mediaDeletion = database.MediaDeletionRecord{
		CleanupJob:      job,
		LibraryItemIDs:  []int64{7},
		SymlinkPaths:    job.LibraryPaths,
		SubtitlePaths:   job.SubtitlePaths,
		RequestsDeleted: 2,
	}

	service := NewService(repo, seerrClient, nil)
	defer service.Close()
	service.SetMediaRemovalClients(plexClient, jellyfinClient, movieRoot, tvRoot)
	result, err := service.DeleteMedia(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if result.CleanupPending || result.SymlinksDeleted != 1 || result.SubtitlesDeleted != 1 {
		t.Fatalf("unexpected deletion result: %+v", result)
	}
	if result.SeerrRequestsDeleted != 2 || !result.SeerrWatchlistRemoved || !result.PlexWatchlistRemoved {
		t.Fatalf("external cleanup missing: %+v", result)
	}
	if seerrClient.calls != 1 || plexClient.removeCalls != 1 || len(plexClient.refreshPaths) != 1 || jellyfinClient.refreshCalls != 1 {
		t.Fatalf("unexpected integration calls: seerr=%d plex=%d paths=%v jellyfin=%d", seerrClient.calls, plexClient.removeCalls, plexClient.refreshPaths, jellyfinClient.refreshCalls)
	}
	if len(repo.mediaCleanupResults) != 1 || repo.mediaCleanupResults[0] != nil {
		t.Fatalf("cleanup job was not completed: %+v", repo.mediaCleanupResults)
	}
	for _, path := range []string{symlinkPath, subtitlePath} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("tracked file still exists at %s: %v", path, err)
		}
	}
}

func TestRetryPendingMediaCleanupRefusesRegularPublication(t *testing.T) {
	repo := &repoStub{}
	movieRoot := filepath.Join(t.TempDir(), "movies")
	if err := os.MkdirAll(movieRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	mediaPath := filepath.Join(movieRoot, "real-file.mkv")
	if err := os.WriteFile(mediaPath, []byte("media"), 0o600); err != nil {
		t.Fatal(err)
	}
	repo.mediaCleanupJobs = []database.MediaCleanupJob{{
		ID:           10,
		MediaType:    "movie",
		LibraryPaths: []string{mediaPath},
	}}

	service := NewService(repo, seerrStub{}, nil)
	defer service.Close()
	service.SetMediaRemovalClients(nil, nil, movieRoot, filepath.Join(t.TempDir(), "tv"))
	result, err := service.RetryPendingMediaCleanup(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Processed != 1 || result.Failed != 1 || result.Completed != 0 {
		t.Fatalf("unexpected retry result: %+v", result)
	}
	if len(repo.mediaCleanupResults) != 1 || repo.mediaCleanupResults[0] == nil {
		t.Fatalf("unsafe path did not keep cleanup pending: %+v", repo.mediaCleanupResults)
	}
	if _, err := os.Stat(mediaPath); err != nil {
		t.Fatalf("regular publication was removed: %v", err)
	}
}
