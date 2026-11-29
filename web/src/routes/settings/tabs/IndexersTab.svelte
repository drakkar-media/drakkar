<script lang="ts">
  /** Indexers tab: indexer search settings (shared settings draft), per-indexer
   * reliability stats, and per-indexer score policies (saved on their own). */
  import { onMount } from 'svelte';
  import Plus from '@lucide/svelte/icons/plus';
  import Save from '@lucide/svelte/icons/save';
  import Trash2 from '@lucide/svelte/icons/trash-2';
  import Button from '#lib/components/Button.svelte';
  import Panel from '#lib/components/Panel.svelte';
  import { api } from '#lib/api.js';
  import { toastError, toastSuccess } from '#lib/toast.js';
  import { runAction, confirmed } from '#lib/actions.js';
  import type { FullSettings, IndexerPolicy } from '#lib/types.js';

  export let draft: FullSettings | null;

  // ── Indexer Policies tab state ──────────────────────────────────────────────
  let indexerPolicies: IndexerPolicy[] = [];
  let indexerStats: { indexer: string; grabs: number; failures: number; successRate: number }[] = [];
  let editingPolicy: IndexerPolicy | null = null;
  let ipSaving = false;

  async function loadIndexerPolicies() {
    try {
      const res = await api.listIndexerPolicies();
      indexerPolicies = res.items ?? [];
    } catch { /* ignore */ }
    try {
      indexerStats = (await api.indexerStats(30)).items ?? [];
    } catch { indexerStats = []; }
  }

  async function saveIndexerPolicy() {
    if (!editingPolicy) return;
    ipSaving = true;
    try {
      let saved: IndexerPolicy;
      if (editingPolicy.id) {
        saved = await api.updateIndexerPolicy(editingPolicy);
        indexerPolicies = indexerPolicies.map(p => p.id === saved.id ? saved : p);
      } else {
        saved = await api.upsertIndexerPolicy(editingPolicy);
        const existing = indexerPolicies.findIndex(p => p.indexerName === saved.indexerName);
        if (existing >= 0) {
          indexerPolicies = indexerPolicies.map(p => p.indexerName === saved.indexerName ? saved : p);
        } else {
          indexerPolicies = [...indexerPolicies, saved];
        }
      }
      editingPolicy = null;
      toastSuccess('Saved');
    } catch (e) { toastError(e instanceof Error ? e.message : String(e)); }
    finally { ipSaving = false; }
  }

  async function deleteIndexerPolicy(id: number) {
    if (!confirmed('Delete this indexer policy?')) return;
    await runAction(() => api.deleteIndexerPolicy(id), {
      setWorking: () => {},
      successMessage: () => 'Deleted',
      afterSuccess: () => {
        indexerPolicies = indexerPolicies.filter(p => p.id !== id);
        editingPolicy = null;
      }
    });
  }

  onMount(() => {
    void loadIndexerPolicies();
  });
</script>

{#if draft}
  <Panel title="Indexer Settings" subtitle="Mirrors Sonarr/Radarr Settings → Indexers. Controls how Drakkar searches NZBHydra2.">
    <div class="form-grid form-grid--2col">
      <label class="form-field">
        <span>TV RSS Sync Interval (minutes)</span>
        <input type="number" min="15" max="120" bind:value={draft.indexer.tvRssSyncIntervalMinutes} />
        <small class="field-hint">How often to poll for new TV/episode releases. Minimum 15 min (Sonarr default). Applies immediately.</small>
      </label>
      <label class="form-field">
        <span>Movie RSS Sync Interval (minutes)</span>
        <input type="number" min="30" max="120" bind:value={draft.indexer.movieRssSyncIntervalMinutes} />
        <small class="field-hint">How often to poll for new movie releases. Minimum 30 min (Radarr default). Applies immediately.</small>
      </label>
      <label class="form-field">
        <span>Minimum Age (minutes)</span>
        <input type="number" min="0" bind:value={draft.indexer.minimumAgeMinutes} />
        <small class="field-hint">Don't grab a release posted less than this many minutes ago. Gives Usenet time to propagate. Sonarr/Radarr default: 0. Applies immediately.</small>
      </label>
      <label class="form-field">
        <span>Retention (days)</span>
        <input type="number" min="0" bind:value={draft.indexer.retentionDays} placeholder="0 = unlimited" />
        <small class="field-hint">Skip releases older than this. Set to match your Usenet provider's retention. 0 = unlimited. Applies immediately.</small>
      </label>
      <label class="form-field">
        <span>Maximum Size (MB)</span>
        <input type="number" min="0" bind:value={draft.indexer.maximumSizeMB} placeholder="0 = no limit" />
        <small class="field-hint">Reject releases larger than this. 0 = no limit. Sonarr/Radarr default: 0. Applies immediately.</small>
      </label>
      <label class="form-field">
        <span>Search Delay (ms)</span>
        <input type="number" min="0" bind:value={draft.indexer.searchDelayMs} placeholder="2000" />
        <small class="field-hint">Minimum delay between consecutive NZBHydra2 API calls. Default: 2000; 0 uses the default. Applies immediately.</small>
      </label>
      <label class="form-field">
        <span>Background Search Workers</span>
        <input type="number" min="1" bind:value={draft.indexer.backgroundSearchWorkers} />
        <small class="field-hint">Concurrent background workers for missing-item and backlog searches. Higher values drain big queues faster but increase Hydra/indexer load. Applies immediately.</small>
      </label>
      <label class="form-field">
        <span>Release Grace Period (hours)</span>
        <input type="number" min="0" bind:value={draft.indexer.releaseGraceHours} placeholder="12" />
        <small class="field-hint">Don't search for a movie/episode until this many hours after its release/air date — a release posts at a specific time, not literally at midnight the moment the calendar date flips. Default: 12; 0 uses the default. Applies immediately.</small>
      </label>
    </div>
  </Panel>
{/if}

<Panel title="Indexer Reliability" subtitle="Grabs and failed releases (broken, incomplete or fake content) per indexer over the last 30 days. Indexers below 85% success are ranked down automatically, on top of any policy below.">
  {#if indexerStats.length === 0}
    <div class="text-sm text-muted-foreground">No grabs recorded yet.</div>
  {:else}
    <div class="overflow-x-auto">
      <table class="w-full text-sm">
        <thead>
          <tr class="text-left text-[11px] uppercase tracking-[0.14em] text-muted-foreground">
            <th class="py-1.5 pr-4 font-semibold">Indexer</th>
            <th class="py-1.5 pr-4 font-semibold">Grabs</th>
            <th class="py-1.5 pr-4 font-semibold">Failed</th>
            <th class="py-1.5 font-semibold">Success</th>
          </tr>
        </thead>
        <tbody>
          {#each indexerStats as st (st.indexer)}
            <tr class="border-t border-border">
              <td class="py-1.5 pr-4 font-medium">{st.indexer}</td>
              <td class="py-1.5 pr-4 font-mono">{st.grabs}</td>
              <td class="py-1.5 pr-4 font-mono">{st.failures}</td>
              <td class="py-1.5 font-mono" style={st.grabs >= 10 && st.successRate < 0.85 ? 'color: hsl(var(--status-failed))' : undefined}>
                {Math.round(st.successRate * 100)}%{st.grabs < 10 ? ' (few grabs)' : ''}
              </td>
            </tr>
          {/each}
        </tbody>
      </table>
    </div>
  {/if}
</Panel>

<Panel title="Per-Indexer Policies" subtitle="Assign a static score modifier to releases from a specific indexer. Positive boosts, negative penalises.">
  <div class="settings-list-layout">
    <div class="settings-list">
      <div class="settings-list-header">
        <span>Policies</span>
        <Button kind="secondary" on:click={() => { editingPolicy = { indexerName: '', scoreModifier: 0, enabled: true, note: '' }; }}>
          <Plus size={14} /> New
        </Button>
      </div>
      {#if indexerPolicies.length === 0}
        <div class="empty-state">No per-indexer policies yet.</div>
      {/if}
      {#each indexerPolicies as p (p.id)}
        <button class="settings-list-item" class:active={editingPolicy?.id === p.id} on:click={() => { editingPolicy = { ...p }; }}>
          <span class="settings-list-item-name">{p.indexerName}</span>
          <div style="display:flex;align-items:center;gap:4px;flex-shrink:0">
            <span class="settings-list-item-score" class:positive={p.scoreModifier > 0} class:negative={p.scoreModifier < 0}>{p.scoreModifier > 0 ? '+' : ''}{p.scoreModifier}</span>
            {#if !p.enabled}<span class="settings-disabled-badge">off</span>{/if}
          </div>
        </button>
      {/each}
    </div>
    <div class="settings-editor">
      {#if editingPolicy}
        <div class="field">
          <label class="field-label" for="ip-name">Indexer Name <span class="field-hint">(exact match — case-sensitive)</span></label>
          <input id="ip-name" type="text" bind:value={editingPolicy.indexerName} placeholder="e.g. NZBFinder" disabled={!!editingPolicy.id} />
        </div>
        <div class="field">
          <label class="field-label" for="ip-score">Score Modifier</label>
          <input id="ip-score" type="number" bind:value={editingPolicy.scoreModifier} placeholder="e.g. 50 or -100" />
        </div>
        <div class="field">
          <label class="field-label" for="ip-note">Note <span class="field-hint">(optional)</span></label>
          <input id="ip-note" type="text" bind:value={editingPolicy.note} placeholder="Why this modifier exists" />
        </div>
        <label class="flag-row">
          <input type="checkbox" bind:checked={editingPolicy.enabled} />
          <div><strong>Enabled</strong><span>Apply this modifier when scoring releases</span></div>
        </label>
        <div class="editor-actions" style="margin-top:16px">
          {#if editingPolicy.id}
            <Button kind="danger" on:click={() => editingPolicy?.id && deleteIndexerPolicy(editingPolicy.id)}>
              <Trash2 size={15} /> Delete
            </Button>
          {/if}
          <Button kind="ghost" on:click={() => { editingPolicy = null; }}>Cancel</Button>
          <Button kind="primary" on:click={saveIndexerPolicy} disabled={ipSaving}>
            <Save size={15} /> {ipSaving ? 'Saving…' : 'Save'}
          </Button>
        </div>
      {:else}
        <div class="empty-state">Select a policy to edit, or add a new one.</div>
      {/if}
    </div>
  </div>
</Panel>

<style>
  .flag-row { display: flex; align-items: flex-start; gap: 12px; padding: 12px 14px; border-radius: 12px; border: 1px solid hsl(0 0% 100% / 0.06); background: hsl(0 0% 100% / 0.03); cursor: pointer; }
  .flag-row input[type=checkbox] { width: 16px; height: 16px; flex-shrink: 0; margin-top: 2px; accent-color: var(--primary); cursor: pointer; }
  .flag-row strong { display: block; font-size: 13px; margin-bottom: 2px; }
  .flag-row span { display: block; font-size: 12px; color: var(--muted-foreground); }
  .editor-actions { display: flex; justify-content: flex-end; gap: 10px; margin-top: 6px; }
</style>
