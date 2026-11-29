import { browser } from '$app/env';
import { goto } from '$app/navigation';
import type { BackgroundTaskEvent } from '#lib/events.js';
import type {
  LibraryItem,
  LibraryPage,
  MaintenanceResult,
  SpeedTestResult,
  QueueItem,
  WorkQueueStatus,
  BulkQueueRetryResult,
  ReleaseItem,
  RequestItem,
  BulkSearchResult,
  BulkRepublishResult,
  DashboardHome,
  Status,
  IntegrationProbeReport,
  DiscoverDetails,
  DiscoverListResult,
  DiscoverSearchResult,
  SubtitleFile,
  SubtitleCandidate,
  SubtitleLibraryPage,
  ManualSearchItem,
  BlocklistItem,
  BlocklistMutation,
  LibraryDetail,
  CurrentFile,
  QualityProfile,
  QualityDefinition,
  TaskSchedule,
  PolicySettings,
  FullSettings,
  PrivacyStatus,
  GrabHistoryEntry,
  CustomFormat,
  User,
  APIToken,
  ReleaseBlockRule,
  BlockTestResult,
  IndexerPolicy,
  SubtitleProfile,
  ReleaseActionResult,
  DeletedCount,
  QueuedResult,
  MediaDeletionResult,
  BackupInfo,
  BackupOperationStatus,
  RestoreStatus
} from '#lib/types.js';

function baseURL() {
  if (!browser) {
    return 'http://localhost:8080';
  }
  return window.location.origin;
}

function eventsURL() {
  return `${baseURL()}/api/events`;
}

/**
 * Shared fetch wrapper used by every `api.*` call.
 *
 * Resolves `path` against {@link baseURL} (server-side default vs. the
 * browser's own origin), then handles the response uniformly:
 *
 * - A `401` redirects to `/login` and throws, so callers never need to
 *   special-case authentication failures — except for the `/api/auth` and
 *   `/api/setup` paths themselves, which are exempted to avoid redirect
 *   loops while logging in or completing first-run setup.
 * - Any other non-OK status throws an `Error` whose message is the
 *   response's `error` field when the body is JSON, or the raw response
 *   text/status line otherwise.
 * - A `204 No Content` resolves to `undefined` rather than attempting to
 *   parse an empty body as JSON.
 *
 * @param path - API path, including leading `/api/...`.
 * @param init - Standard `fetch` options (method, headers, body).
 * @returns The parsed JSON response body, cast to `T`.
 * @throws {Error} On a `401` (after redirecting to `/login`) or any other
 * non-OK HTTP status.
 */
async function request<T>(path: string, init?: RequestInit): Promise<T> {
  const response = await fetch(`${baseURL()}${path}`, init);
  if (response.status === 401 && browser && !path.startsWith('/api/auth') && !path.startsWith('/api/setup')) {
    await goto('/login', { replace: true });
    throw new Error('Session expired');
  }
  if (!response.ok) {
    const text = await response.text();
    let message = text || `${response.status} ${response.statusText}`;
    try {
      const json = JSON.parse(text);
      if (typeof json?.error === 'string') message = json.error;
    } catch { /* not JSON — use raw text */ }
    throw new Error(message);
  }
  if (response.status === 204) {
    return undefined as T;
  }
  return (await response.json()) as T;
}

/**
 * Thin, typed wrappers around every backend REST endpoint, all routed
 * through {@link request} for consistent auth/error handling.
 *
 * Each entry is a one-line fetch wrapper unless documented otherwise; the
 * function name and return type describe its contract.
 */
export const api = {
  status: () => request<Status>('/api/status'),
  dashboardHome: () => request<DashboardHome>('/api/dashboard/home'),
  discoverSearch: (query: string) => request<DiscoverSearchResult>(`/api/discover/search?query=${encodeURIComponent(query)}`),
  discoverList: (mediaType: 'movie' | 'tv', page = 1) => request<DiscoverListResult>(`/api/discover/${mediaType}?page=${page}`),
  discoverDetails: (mediaType: 'movie' | 'tv', query: { title?: string; year?: number; tmdbId?: number; imdbId?: string }) => {
    const params = new URLSearchParams();
    if (query.title) params.set('title', query.title);
    if (query.year) params.set('year', String(query.year));
    if (query.tmdbId) params.set('tmdbId', String(query.tmdbId));
    if (query.imdbId) params.set('imdbId', query.imdbId);
    return request<DiscoverDetails>(`/api/discover/details/${mediaType}?${params.toString()}`);
  },
  probeIntegrations: () => request<IntegrationProbeReport>('/api/integrations/probe', { method: 'POST' }),
  runSpeedTest: () => request<SpeedTestResult>('/api/speedtest', { method: 'POST' }),
  queue: () => request<{ items: QueueItem[]; workQueue: WorkQueueStatus }>('/api/queue'),
  pauseQueue: () => request<WorkQueueStatus>('/api/queue/pause', { method: 'POST' }),
  resumeQueue: () => request<WorkQueueStatus>('/api/queue/resume', { method: 'POST' }),
  retryQueue: (queueItemID: number) =>
    request<{ queueItemId: number; action: string; selectedReleaseId?: number; searchCandidateCount?: number }>(`/api/queue/${queueItemID}/retry`, { method: 'POST' }),
  pauseQueueItem: (queueItemID: number) =>
    request<{ paused: boolean }>(`/api/queue/${queueItemID}/pause`, { method: 'POST' }),
  resumeQueueItem: (queueItemID: number) =>
    request<{ paused: boolean }>(`/api/queue/${queueItemID}/resume`, { method: 'POST' }),
  queueAction: (queueItemID: number, action: string) =>
    request<{ queueItemId: number; action: string; selectedReleaseId?: number; searchCandidateCount?: number }>(`/api/queue/${queueItemID}/action`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ action })
    }),
  bulkQueueAction: (queueItemIds: number[], action: string) =>
    request<BulkQueueRetryResult>('/api/queue/bulk-action', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ queueItemIds, action })
    }),
  failedQueueAction: (action: string) =>
    request<QueuedResult>('/api/queue/failed/action', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ action })
    }),
  retryFailedQueue: () => request<QueuedResult>('/api/queue/retry-failed', { method: 'POST' }),
  clearFailedQueue: () => request<{ cleared: number }>('/api/queue/clear-failed', { method: 'POST' }),
  requests: () => request<{ requests: RequestItem[] }>('/api/requests'),
  setRequestProfile: (requestID: number, profileId: number | null) =>
    request<{ requestId: number; libraryItemId: number; profileId: number | null }>(`/api/requests/${requestID}/profile`, {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ profileId })
    }),
  library: (opts?: { page?: number; pageSize?: number; q?: string; kind?: string; state?: string }) => {
    const params = new URLSearchParams();
    if (opts?.page) params.set('page', String(opts.page));
    if (opts?.pageSize) params.set('pageSize', String(opts.pageSize));
    if (opts?.q) params.set('q', opts.q);
    if (opts?.kind && opts.kind !== 'all') params.set('kind', opts.kind);
    if (opts?.state && opts.state !== 'all') params.set('state', opts.state);
    const query = params.toString();
    return request<LibraryPage>(query ? `/api/library?${query}` : '/api/library');
  },
  librarySearch: (query: string) => request<{ items: LibraryItem[] }>(`/api/library/search?q=${encodeURIComponent(query)}`),
  libraryDetail: (libraryItemID: number) => request<LibraryDetail>(`/api/library/${libraryItemID}/details`),
  currentFile: (libraryItemID: number) => request<{ currentFile: CurrentFile | null }>(`/api/library/${libraryItemID}/current-file`),
  releases: (libraryItemID: number) => request<{ items: ReleaseItem[] }>(`/api/releases/${libraryItemID}`),
  subtitles: (libraryItemID: number) => request<{ items: SubtitleFile[] }>(`/api/subtitles/${libraryItemID}`),
  subtitleCandidates: (libraryItemID: number) => request<{ items: SubtitleCandidate[] }>(`/api/subtitle-candidates/${libraryItemID}`),
  blocklistPaged: (opts?: { page?: number; pageSize?: number; q?: string; reason?: string; sort?: string; dir?: string }) => {
    const p = new URLSearchParams();
    if (opts?.page) p.set('page', String(opts.page));
    if (opts?.pageSize) p.set('pageSize', String(opts.pageSize));
    if (opts?.q) p.set('q', opts.q);
    if (opts?.reason) p.set('reason', opts.reason);
    if (opts?.sort) p.set('sort', opts.sort);
    if (opts?.dir) p.set('dir', opts.dir);
    return request<{ items: BlocklistItem[]; page: number; pageSize: number; total: number; totalPages: number }>(`/api/blocklist?${p.toString()}`);
  },
  blocklistStats: () => request<{ total: number; active: number; expired: number; byReason: Record<string, number> }>('/api/blocklist/stats'),
  syncRequests: () => request<QueuedResult>('/api/requests/sync', { method: 'POST' }),
  pushMissingToSeerr: () => request<QueuedResult>('/api/requests/push-library', { method: 'POST' }),
  searchPendingLibrary: () => request<QueuedResult>('/api/library/search-pending', { method: 'POST' }),
  searchUpgrades: () => request<{ checked: number; upgraded: number; failed: number }>('/api/library/search-upgrades', { method: 'POST' }),
  searchLibrary: (libraryItemID: number) =>
    request<{ candidateCount: number; selectedReleaseId?: number }>(`/api/library/${libraryItemID}/search`, { method: 'POST' }),
  replacementCandidates: (libraryItemID: number) =>
    request<{ libraryItemId: number; candidateCount: number; selectedReleaseId?: number; items: ReleaseItem[] }>(`/api/library/${libraryItemID}/replacements`, { method: 'POST' }),
  resetLibraryItem: (libraryItemID: number) =>
    request<{ libraryItemId: number }>(`/api/library/${libraryItemID}/reset`, { method: 'POST' }),
  deleteMedia: (libraryItemID: number) =>
    request<MediaDeletionResult>(`/api/library/${libraryItemID}`, { method: 'DELETE' }),
  republishLibrary: (libraryItemID: number) =>
    request<{ status: string; libraryItemId: number }>(`/api/library/${libraryItemID}/republish`, { method: 'POST' }),
  restoreRejectedLibrary: (libraryItemID: number) =>
    request<{ libraryItemId: number; restored: number }>(`/api/library/${libraryItemID}/restore-rejected`, { method: 'POST' }),
  republishPendingLibrary: () => request<BulkRepublishResult>('/api/library/republish-pending', { method: 'POST' }),
  resetOrphanedAvailableItems: () => request<{ found: number; reset: number; failed: number }>('/api/library/reset-orphaned-available', { method: 'POST' }),
  selectRelease: (releaseCandidateID: number) =>
    request<ReleaseActionResult>(`/api/releases/${releaseCandidateID}/select`, { method: 'POST' }),
  rejectRelease: (releaseCandidateID: number, reason = 'manual_reject') =>
    request<ReleaseActionResult>(`/api/releases/${releaseCandidateID}/reject`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ reason })
    }),
  restoreRelease: (releaseCandidateID: number) =>
    request<ReleaseActionResult>(`/api/releases/${releaseCandidateID}/restore`, { method: 'POST' }),
  skipRelease: (releaseCandidateID: number) =>
    request<ReleaseActionResult>(`/api/releases/${releaseCandidateID}/skip`, { method: 'POST' }),
  nzbHealthCheck: () =>
    request<MaintenanceResult>('/api/maintenance/nzb-health-check', { method: 'POST' }),
  pruneCache: () => request<QueuedResult>('/api/cache/prune', { method: 'POST' }),
  clearBlocklist: (id: number) => request<{ status: string; blocklistItemId: number }>(`/api/blocklist/${id}`, { method: 'DELETE' }),
  clearAllBlocklist: () => request<{ cleared: number }>('/api/blocklist', { method: 'DELETE' }),
  clearBlocklistByReason: (reason: string) => request<{ cleared: number }>(`/api/blocklist?reason=${encodeURIComponent(reason)}`, { method: 'DELETE' }),
  createManualBlocklist: (item: BlocklistMutation) =>
    request<BlocklistItem>('/api/blocklist/manual', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(item)
    }),
  updateBlocklist: (id: number, item: BlocklistMutation) =>
    request<BlocklistItem>(`/api/blocklist/${id}`, {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(item)
    }),
  searchSubtitles: (libraryItemID: number, languages: string[]) =>
    request<{ libraryItemId: number; candidateCount: number }>(`/api/subtitles/${libraryItemID}/search`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ languages })
    }),
  downloadSubtitleCandidate: (candidateID: number) =>
    request<{ libraryItemId: number; language: string; provider: string; createdPaths: string[] }>(`/api/subtitle-candidates/${candidateID}/download`, { method: 'POST' }),
  uploadSubtitle: async (libraryItemID: number, language: string, file: File) => {
    const form = new FormData();
    form.set('language', language);
    form.set('file', file);
    return request<{ libraryItemId: number; language: string; provider: string; createdPaths: string[] }>(`/api/subtitles/${libraryItemID}/upload`, {
      method: 'POST',
      body: form
    });
  },
  deleteSubtitle: (subtitleID: number) =>
    request<{ status: string; subtitleFileId: number }>(`/api/subtitle-files/${subtitleID}`, { method: 'DELETE' }),
  subtitleLibrary: (opts?: { page?: number; pageSize?: number; q?: string; mediaType?: string; missingOnly?: boolean }) => {
    const p = new URLSearchParams();
    if (opts?.page) p.set('page', String(opts.page));
    if (opts?.pageSize) p.set('pageSize', String(opts.pageSize));
    if (opts?.q) p.set('q', opts.q);
    if (opts?.mediaType && opts.mediaType !== 'all') p.set('mediaType', opts.mediaType);
    if (opts?.missingOnly) p.set('missingOnly', 'true');
    const query = p.toString();
    return request<SubtitleLibraryPage>(query ? `/api/subtitles?${query}` : '/api/subtitles');
  },
  bulkSubtitleAction: (action: 'search' | 'delete', libraryItemIds: number[], languages?: string[]) =>
    request<{ queued?: boolean; status?: string; count: number }>('/api/subtitles/bulk', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ action, libraryItemIds, languages })
    }),
  metrics: () => request<Record<string, number>>('/api/metrics'),
  listProfiles: () => request<{ profiles: QualityProfile[] }>('/api/profiles'),
  saveProfile: (p: QualityProfile) => request<QualityProfile>('/api/profiles', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(p) }),
  deleteProfile: (id: number) => request<DeletedCount>(`/api/profiles/${id}`, { method: 'DELETE' }),
  listQualityDefinitions: () => request<{ definitions: QualityDefinition[] }>('/api/quality-definitions'),
  updateQualityDefinition: (d: QualityDefinition) => request<QualityDefinition>(`/api/quality-definitions/${d.id}`, { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(d) }),
  taskSchedules: () => request<{ items: TaskSchedule[] }>('/api/tasks/schedules'),
  policies: () => request<PolicySettings>('/api/policies'),
  savePolicies: (settings: PolicySettings) =>
    request<PolicySettings>('/api/policies', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(settings)
    }),
  getSettings: () => request<FullSettings>('/api/settings'),
  saveSettings: (s: FullSettings) =>
    request<FullSettings>('/api/settings', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(s)
    }),
  // Live status of the currently-active privacy routing (SOCKS5/WireGuard).
  getPrivacyStatus: () => request<PrivacyStatus>('/api/settings/privacy/status'),
  // Validates a not-yet-saved privacy config against the real target before
  // the user commits to it, so a bad SOCKS5/WireGuard setting doesn't lock
  // out indexer traffic once saved.
  testPrivacyConnection: (candidate: {
    mode: string;
    socks5?: { host: string; port: number; username?: string; password?: string; timeoutSeconds?: number };
    wireguard?: { configText?: string; timeoutSeconds?: number };
    targetAddr?: string;
  }) =>
    request<{ ok: boolean; error?: string }>('/api/settings/privacy/test', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(candidate)
    }),
  // Enabled indexer names from NZBHydra2's own config, for the Privacy
  // Routing exclusion-list picker. Empty (with an `error`) when
  // NZBHydra2 isn't configured/reachable -- callers should fall back to
  // manual text entry rather than treating that as fatal.
  listIndexerNames: () => request<{ names: string[]; error?: string }>('/api/indexers/names'),
  healthSummary: () => request<{ total: number; checked: number; healthy: number; neverChecked: number; consistencyIssues: number; uncalibratedNZBFiles: number }>('/api/health/summary'),
  healthEntries: (opts?: { filter?: string; limit?: number; offset?: number }) => {
    const params = new URLSearchParams();
    if (opts?.filter) params.set('filter', opts.filter);
    if (opts?.limit) params.set('limit', String(opts.limit));
    if (opts?.offset) params.set('offset', String(opts.offset));
    const query = params.toString();
    return request<{ items: { id: number; libraryItemId: number; libraryPath: string; targetPath: string; createdAt: string; lastCheckedAt?: string; healthOk?: boolean }[]; total: number }>(query ? `/api/health/entries?${query}` : '/api/health/entries');
  },
  healthConsistency: () => request<{ items: { libraryItemId: number; title: string; mediaType: string; queueState: string }[] }>('/api/health/consistency'),
  runHealthCheck: () => request<QueuedResult>('/api/health/check', { method: 'POST' }),
  backfillMetadata: () => request<QueuedResult>('/api/library/backfill-metadata', { method: 'POST' }),
  fillMissingEpisodes: () => request<QueuedResult>('/api/library/fill-missing-episodes', { method: 'POST' }),
  logs: (opts?: { page?: number; pageSize?: number; level?: string }) => {
    const params = new URLSearchParams();
    if (opts?.page) params.set('page', String(opts.page));
    if (opts?.pageSize) params.set('pageSize', String(opts.pageSize));
    if (opts?.level) params.set('level', opts.level);
    return request<{ lines: { raw: string }[]; page: number; pageSize: number; total: number }>(`/api/logs?${params.toString()}`);
  },
  vfs: (path?: string) => {
    const params = new URLSearchParams();
    if (path) params.set('path', path);
    return request<{ path: string; entries: { name: string; path: string; isDir: boolean; size: number }[] }>(`/api/vfs?${params.toString()}`);
  },
  // Plex integration
  plexTest: () => request<{ ok: boolean; serverName?: string; libraries?: { key: string; title: string; type: string }[]; error?: string }>('/api/plex/test', { method: 'POST' }),
  plexRefresh: () => request<QueuedResult>('/api/plex/refresh', { method: 'POST' }),
  plexLibraries: () => request<{ libraries: { key: string; title: string; type: string }[] }>('/api/plex/libraries'),
  // Starts a Plex OAuth PIN login; the returned authUrl is opened for the
  // user while the caller polls plexOauthPoll for completion.
  plexOauthStart: () => request<{ pinId: number; code: string; authUrl: string; clientIdentifier: string }>('/api/plex/oauth/start', { method: 'POST' }),
  plexOauthPoll: (pinId: number) => request<{ authorized: boolean; token?: string }>('/api/plex/oauth/poll', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ pinId })
  }),
  jellyfinTest: () => request<{ ok: boolean; serverName?: string; version?: string; error?: string }>('/api/jellyfin/test', { method: 'POST' }),
  jellyfinRefresh: () => request<{ status: string }>('/api/jellyfin/refresh', { method: 'POST' }),
  // NZB file upload — multipart POST to the import endpoint
  // An optional archive password is sent alongside; NZB names using the
  // {{password}} convention and <meta type="password"> are detected anyway.
  addNzb: (file: File, password = '') => {
    const form = new FormData();
    form.set('file', file, file.name);
    if (password.trim()) form.set('password', password.trim());
    return request<{ queueItemId: number; libraryItemId: number }>('/api/nzbs/import', { method: 'POST', body: form });
  },
  // NZB import by URL — backend fetches and imports
  addNzbUrl: (url: string, password = '') => request<{ queueItemId: number; libraryItemId: number }>('/api/nzbs/import-url', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ url, password: password.trim() || undefined })
  }),
  // Request media via Seerr then sync to library. Usually resolves with the
  // real seen/created counts, but on a very large Seerr request history the
  // sync step can fall back to {queued: true} and finish in the background
  // -- the real counts then arrive via the "requests.sync" SSE event.
  requestMedia: (tmdbId: number, mediaType: 'movie' | 'tv', seasons?: number[]) =>
    request<{ seen?: number; created?: number; queued?: boolean }>('/api/discover/request', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ tmdbId, mediaType, seasons })
    }),
  // Manual search via Hydra
  manualSearch: (
    query: string,
    opts: { kind?: 'movie' | 'tv' | 'all'; profileId?: number | null; libraryItemId?: number | null } = {}
  ) => {
    const params = new URLSearchParams({ q: query, kind: opts.kind ?? 'all' });
    if (opts.profileId) params.set('profileId', String(opts.profileId));
    if (opts.libraryItemId) params.set('libraryItemId', String(opts.libraryItemId));
    return request<{ items: ManualSearchItem[]; profileId?: number; profileName?: string }>(`/api/search/manual?${params}`);
  },
  manualImportRelease: (libraryItemID: number, item: ManualSearchItem) =>
    request<ReleaseActionResult>(`/api/library/${libraryItemID}/manual-import`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        title: item.title,
        externalUrl: item.externalUrl,
        indexerName: item.indexer,
        resolution: item.resolution,
        sizeBytes: item.sizeBytes,
        score: item.score
      })
    }),
  manualImportUpload: async (libraryItemID: number, file: File) => {
    const form = new FormData();
    form.set('file', file);
    return request<QueueItem>(`/api/library/${libraryItemID}/manual-import/upload`, {
      method: 'POST',
      body: form
    });
  },
  // Library replacement — find better release for existing item
  searchReplacements: (libraryItemID: number) =>
    request<{ candidateCount: number; selectedReleaseId?: number }>(`/api/library/${libraryItemID}/search`, { method: 'POST' }),
  // Release calendar — library items by release/air date
  releaseCalendar: (month?: string) => {
    const params = new URLSearchParams();
    if (month) params.set('month', month);
    return request<{ entries: { id: number; libraryItemId: number; type: string; title: string; releaseDate: string; tmdbId?: number; posterUrl?: string; available: boolean; queueState?: string; seasonNumber?: number; episodeNumber?: number; episodeTitle?: string }[] }>(`/api/release-calendar?${params.toString()}`);
  },
  // Active VFS streams
  streams: () => request<{ sessions: { sessionId: string; virtualFileId: number; fileName: string; fileSizeBytes: number; openedAt: string; currentOffset: number }[] }>('/api/streams'),
  stopStream: (sessionId: string) => request<{ stopped: boolean }>(`/api/streams/${encodeURIComponent(sessionId)}/stop`, { method: 'POST' }),
  // Per-library item quality profile override
  getLibraryProfile: (libraryItemID: number) =>
    request<{ profile: QualityProfile | null }>(`/api/library/${libraryItemID}/profile`),
  setLibraryProfile: (libraryItemID: number, profileId: number | null) =>
    request<{ libraryItemId: number; profileId: number | null }>(`/api/library/${libraryItemID}/profile`, {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ profileId })
    }),
  // Grab history
  grabHistory: (libraryItemID: number) =>
    request<{ items: GrabHistoryEntry[] }>(`/api/library/${libraryItemID}/grab-history`),
  // Release block rules
  listReleaseBlockRules: () => request<{ items: ReleaseBlockRule[] }>('/api/release-block-rules'),
  createReleaseBlockRule: (r: ReleaseBlockRule) =>
    request<ReleaseBlockRule>('/api/release-block-rules', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(r) }),
  updateReleaseBlockRule: (r: ReleaseBlockRule) =>
    request<ReleaseBlockRule>(`/api/release-block-rules/${r.id}`, { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(r) }),
  deleteReleaseBlockRule: (id: number) =>
    request<DeletedCount>(`/api/release-block-rules/${id}`, { method: 'DELETE' }),
  testReleaseBlockRule: (title: string, mediaType: string) =>
    request<BlockTestResult>('/api/release-block-rules/test', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ title, mediaType }) }),
  // Custom formats
  listCustomFormats: () => request<{ items: CustomFormat[] }>('/api/custom-formats'),
  createCustomFormat: (f: CustomFormat) =>
    request<CustomFormat>('/api/custom-formats', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(f) }),
  updateCustomFormat: (f: CustomFormat) =>
    request<CustomFormat>(`/api/custom-formats/${f.id}`, { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(f) }),
  deleteCustomFormat: (id: number) =>
    request<DeletedCount>(`/api/custom-formats/${id}`, { method: 'DELETE' }),
  importCustomFormats: (formats: CustomFormat[]) =>
    request<{ imported: number; total: number }>('/api/custom-formats/import', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(formats) }),
  importReleaseBlockRules: (rules: ReleaseBlockRule[]) =>
    request<{ imported: number; total: number }>('/api/release-block-rules/import', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(rules) }),
  // Indexer policies
  listIndexerPolicies: () => request<{ items: IndexerPolicy[] }>('/api/indexer-policies'),
  upsertIndexerPolicy: (p: IndexerPolicy) =>
    request<IndexerPolicy>('/api/indexer-policies', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(p) }),
  updateIndexerPolicy: (p: IndexerPolicy) =>
    request<IndexerPolicy>(`/api/indexer-policies/${p.id}`, { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(p) }),
  deleteIndexerPolicy: (id: number) =>
    request<DeletedCount>(`/api/indexer-policies/${id}`, { method: 'DELETE' }),
  // Subtitle profiles
  listSubtitleProfiles: () => request<{ items: SubtitleProfile[] }>('/api/subtitle-profiles'),
  createSubtitleProfile: (p: SubtitleProfile) =>
    request<SubtitleProfile>('/api/subtitle-profiles', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(p) }),
  updateSubtitleProfile: (p: SubtitleProfile) =>
    request<SubtitleProfile>(`/api/subtitle-profiles/${p.id}`, { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(p) }),
  deleteSubtitleProfile: (id: number) =>
    request<DeletedCount>(`/api/subtitle-profiles/${id}`, { method: 'DELETE' }),
  // TV show monitoring mode
  setTVShowMonitoring: (tvShowId: number, mode: string) =>
    request<{ tvShowId: number; mode: string }>(`/api/tv-shows/${tvShowId}/monitoring`, {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ mode })
    }),
  prioritizeTVShowMissing: (tvShowId: number) =>
    request<QueuedResult>(`/api/tv-shows/${tvShowId}/prioritize-missing`, { method: 'POST' }),
  backups: () => request<{ items: BackupInfo[] }>('/api/system/backups'),
  createBackup: () => request<BackupOperationStatus>('/api/system/backups', { method: 'POST' }),
  backupOperation: () => request<BackupOperationStatus>('/api/system/backup-operation'),
  uploadBackup: (file: File) => {
    const form = new FormData();
    form.set('backup', file);
    return request<BackupInfo>('/api/system/backups/upload', { method: 'POST', body: form });
  },
  deleteBackup: (name: string) => request<void>(`/api/system/backups/${encodeURIComponent(name)}`, { method: 'DELETE' }),
  restoreBackup: (name: string) =>
    request<BackupOperationStatus>(`/api/system/backups/${encodeURIComponent(name)}/restore`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ confirmation: name })
    }),
  restoreStatus: () => request<RestoreStatus>('/api/system/restore-status'),
  backupDownloadURL: (name: string) => `${baseURL()}/api/system/backups/${encodeURIComponent(name)}/download`,
  // Auth
  me: () => request<User>('/api/auth/me'),
  // Uses a raw fetch rather than request(): logging out must always clear
  // local session state even if the server call fails (already-expired
  // session, network blip) — request() throwing here would skip that.
  // fetch() itself still rejects on a genuine network-level failure (not
  // just a non-2xx status), so that's caught here too -- otherwise a caller
  // awaiting this with no try/catch of its own (see AppShell.svelte's
  // logout()) never reaches its own local-state-clearing code either.
  logout: () => fetch(`${baseURL()}/api/auth/logout`, { method: 'POST' }).catch(() => undefined),
  listApiTokens: () => request<APIToken[]>('/api/auth/tokens'),
  createApiToken: (name: string, expiresAt?: string | null) =>
    request<APIToken & { token: string }>('/api/auth/tokens', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ name, expiresAt: expiresAt || '' })
    }),
  deleteApiToken: (id: number) => request<void>(`/api/auth/tokens/${id}`, { method: 'DELETE' }),
  // User management
  listUsers: () => request<User[]>('/api/users'),
  createUser: (username: string, password: string, role = 'admin') =>
    request<User>('/api/users', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ username, password, role }) }),
  deleteUser: (id: number) => request<void>(`/api/users/${id}`, { method: 'DELETE' }),
  changePassword: (id: number, password: string) =>
    request<void>(`/api/users/${id}/password`, {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ password })
    }),
  // Setup
  setupStatus: () => request<{ required: boolean }>('/api/setup/status'),
};

type EventListener = (event?: BackgroundTaskEvent) => void;

const eventListeners = new Set<EventListener>();
let eventSource: EventSource | null = null;
let eventRetry: ReturnType<typeof setTimeout> | null = null;

function dispatchEvent(raw: string) {
  let parsed: BackgroundTaskEvent | undefined;
  try { parsed = JSON.parse(raw); } catch { parsed = undefined; }
  for (const listener of [...eventListeners]) {
    try { listener(parsed); } catch (err) { console.error('event listener failed', err); }
  }
}

function openEventSource() {
  if (eventSource || eventListeners.size === 0) return;
  const source = new EventSource(eventsURL());
  eventSource = source;
  source.addEventListener('message', (e) => dispatchEvent(e.data as string));
  source.onerror = () => {
    // EventSource retries transient drops itself; once it gives up (CLOSED,
    // e.g. a 401 after the session expired or a backend restart), reopen
    // after a pause while anyone is still subscribed.
    if (source.readyState !== EventSource.CLOSED) return;
    source.close();
    if (eventSource === source) eventSource = null;
    if (eventListeners.size > 0 && !eventRetry) {
      eventRetry = setTimeout(() => { eventRetry = null; openEventSource(); }, 5000);
    }
  };
}

/**
 * Subscribes to the shared SSE connection (`/api/events`): one
 * reference-counted EventSource per tab, however many components listen.
 * Each subscriber used to open its own connection, so a details page plus
 * its subtitle panel held two, and a few tabs exhausted the browser's
 * ~6-connections-per-origin limit, stalling ordinary API requests.
 *
 * A no-op on the server (SSR): `EventSource` is browser-only. Malformed
 * event payloads call `onMessage` with no argument rather than throwing, so
 * one bad message can't kill the subscription.
 *
 * @param onMessage - Called with the parsed event, or `undefined` if the
 * payload failed to parse.
 * @returns An unsubscribe function. Callers must invoke it on teardown
 * (e.g. component unmount); the connection closes with the last subscriber.
 */
export function subscribeEvents(onMessage: EventListener): () => void {
  if (!browser) {
    return () => {};
  }
  eventListeners.add(onMessage);
  openEventSource();
  return () => {
    eventListeners.delete(onMessage);
    if (eventListeners.size > 0) return;
    eventSource?.close();
    eventSource = null;
    if (eventRetry) {
      clearTimeout(eventRetry);
      eventRetry = null;
    }
  };
}
