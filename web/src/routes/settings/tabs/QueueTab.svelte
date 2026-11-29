<script lang="ts">
  /** Queue tab: connection/worker overview (read from the settings draft) and
   * queue policy (release handling + automatic failure actions). The policy
   * object and its save live on the page, which guards unsaved edits from
   * background reloads. */
  import Save from '@lucide/svelte/icons/save';
  import Button from '#lib/components/Button.svelte';
  import Panel from '#lib/components/Panel.svelte';
  import * as Select from '#lib/components/ui/select/index.js';
  import type { FullSettings, PolicySettings, QueueDecisionAction, Status } from '#lib/types.js';
  import type { IsBusy } from './shared.js';

  export let draft: FullSettings | null;
  export let status: Status | null;
  export let policySettings: PolicySettings | null;
  export let savePolicies: () => Promise<void>;
  export let loading: boolean;
  export let isBusy: IsBusy;

  const queueDecisionRows = [
    // ── Drakkar-native failures ───────────────────────────────────────────────
    ['allCandidatesWrongTitle',     'All candidates matched search but had wrong titles'],
    ['allCandidatesRejected',       'All candidates were rejected (bad source, size, quality)'],
    ['noReleaseFound',              'No NZBs returned by indexers'],
    ['preflightFailed',             'Archive inspection (preflight) failed'],
    ['nzbFetch4xx',                 'NZB fetch returned a permanent HTTP error (401/404/410/451)'],
    ['nzbFetch403',                 'NZB fetch returned 403 (quota or rate-limit)'],
    ['nzbFetchFailed',              'NZB fetch failed for a transient reason'],
    ['publishFailed',               'Publishing (FUSE/symlink) failed'],
    ['badSource',                   'Bad source detected (CAM, TS, etc.)'],
    ['interruptedByRestart',        'Download was interrupted by a process restart'],
    // ── Sonarr/Radarr-compatible failures ────────────────────────────────────
    ['grabbedSeriesIdMismatch',     'Found matching series via grab history, but release was matched to series by ID. Automatic import is not possible.'],
    ['grabbedMovieIdMismatch',      'Found matching movie via grab history, but release was matched to movie by ID. Manual import required.'],
    ['episodeMissingInRelease',     'Episode was not found in the grabbed release'],
    ['unexpectedEpisodes',          'Episode(s) were unexpected considering the folder name'],
    ['notEpisodeUpgrade',           'Not an upgrade for existing episode file(s)'],
    ['notMovieUpgrade',             'Not an upgrade for existing movie file'],
    ['notCustomFormatUpgrade',      'Not a Custom Format upgrade'],
    ['noEligibleFiles',             'No files found are eligible for import'],
    ['episodeAlreadyImported',      'Episode file already imported'],
    ['noAudioTracks',               'No audio tracks detected'],
    ['invalidSeasonEpisode',        'Invalid season or episode'],
    ['singleEpisodeContainsSeason', 'Single episode file contains all episodes in seasons'],
    ['unableToDetermineSample',     'Unable to determine if file is a sample'],
    ['sample',                      'Sample'],
    ['archiveNeedsExtraction',      'Found archive file, might need to be extracted'],
    ['missingArticles',             'Missing articles / expired Usenet parts']
  ] as const;

  const queueDecisionLabels: Record<string, string> = {
    do_nothing:              'Do Nothing',
    remove:                  'Remove',
    remove_and_blocklist:    'Remove and Blocklist',
    remove_blocklist_and_search: 'Remove, Blocklist, and Search',
    search_again:            'Search Again'
  };
</script>

{#if draft}
  <div class="grid-2">
    <Panel title="Connection Budget" subtitle="Edit in the Providers tab. Shown here for reference.">
      <div class="kv-list">
        <div><span>Max connections</span><strong>{draft.usenet.maxDownloadConnections}</strong></div>
        <div><span>Streaming priority</span><strong>{draft.usenet.streamingPriorityPercent}%</strong></div>
        <div><span>Article buffer</span><strong>{draft.usenet.articleBufferSize}</strong></div>
        <div><span>Background queue depth</span><strong>{status?.backgroundQueueDepth ?? '—'}</strong></div>
      </div>
    </Panel>

    <Panel title="Worker Lanes" subtitle="Three independent worker lanes — read-ahead can never block interactive playback reads, at any load.">
      <div class="kv-list">
        <div><span>Interactive lane (playback reads)</span><strong>{100 - draft.usenet.streamingPriorityPercent}% of download connections</strong></div>
        <div><span>Read-ahead lane (prefetch)</span><strong>{draft.usenet.streamingPriorityPercent}% of download connections</strong></div>
        <div><span>Background lane</span><strong>{status?.backgroundQueueDepth ?? 0} queued</strong></div>
        <div><span>Retry path</span><strong>candidate fallback first</strong></div>
        <div><span>Seek prefetch</span><strong>deferred until first read</strong></div>
      </div>
    </Panel>
  </div>
{/if}

{#if policySettings}
  <Panel title="Release Handling" subtitle="Video validation and how long blocklisted releases stay blocked.">
    <div class="form-grid">
      <label class="flex items-start gap-3 text-sm">
        <input type="checkbox" class="mt-0.5" bind:checked={policySettings.failNzbWithoutVideo} />
        <span>
          <span class="font-medium">Fail NZBs without video</span>
          <span class="block text-xs text-muted-foreground">Mark a download failed when it contains no playable video file, so another release is tried.</span>
        </span>
      </label>
      <label class="form-field max-w-48">
        <span>Blocklist expiry (days)</span>
        <input type="number" min="1" bind:value={policySettings.blocklistTtlDays} placeholder="30" />
      </label>
    </div>
    <div class="actions-row">
      <Button kind="secondary" on:click={savePolicies} disabled={loading || isBusy('save-policies')}>
        <Save size={16} />
        Save Behavior
      </Button>
    </div>
  </Panel>
{/if}

<Panel title="Automatic Queue Management" subtitle="Automated actions for failed releases. Applies only to known Drakkar failure reasons.">
  {#if policySettings}
    <div class="queue-rules">
      {#each queueDecisionRows as [key, label]}
        <label class="rule-row">
          <span class="rule-label">{label}</span>
          <Select.Root type="single" value={policySettings.queueDecisionActions[key]} onValueChange={(v) => { if (policySettings) policySettings.queueDecisionActions[key] = v as QueueDecisionAction; }}>
            <Select.Trigger class="w-full">{queueDecisionLabels[policySettings.queueDecisionActions[key]] ?? policySettings.queueDecisionActions[key]}</Select.Trigger>
            <Select.Content>
              {#each Object.entries(queueDecisionLabels) as [v, text]}
                <Select.Item value={v}>{text}</Select.Item>
              {/each}
            </Select.Content>
          </Select.Root>
        </label>
      {/each}
    </div>
    <div class="actions-row">
      <Button kind="secondary" on:click={savePolicies} disabled={loading || isBusy('save-policies')}>
        <Save size={16} />
        Save Queue Rules
      </Button>
    </div>
  {:else}
    <div class="empty">Policy settings unavailable.</div>
  {/if}
</Panel>

<style>
  .kv-list div { display: flex; justify-content: space-between; align-items: baseline; gap: 12px; padding: 10px 0; border-bottom: 1px solid hsl(0 0% 100% / 0.04); }
  .kv-list div:last-child { border-bottom: none; }
  .kv-list span { color: var(--muted-foreground); font-size: 13px; }
  .kv-list strong { font-size: 13px; }

  @media (max-width: 900px) { .queue-rules { grid-template-columns: 1fr; } }
  .rule-row { display: grid; gap: 6px; }
  .rule-label { color: var(--muted-foreground); font-size: 13px; }

  .empty { color: var(--muted-foreground); padding: 12px 0; }

  /* restored: still used by this tab */
  .kv-list { display: grid; gap: 12px; }
  .actions-row { display: flex; justify-content: flex-end; margin-top: 14px; }
</style>
