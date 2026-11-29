<script lang="ts">
  /** Blocklist tab (id 'rules'): the runtime blocklist with its manual entry
   * editor, ignored file patterns (part of the page's queue policy), and
   * cache maintenance. */
  import X from '@lucide/svelte/icons/x';
  import Search from '@lucide/svelte/icons/search';
  import Save from '@lucide/svelte/icons/save';
  import Wrench from '@lucide/svelte/icons/wrench';
  import Trash2 from '@lucide/svelte/icons/trash-2';
  import Pencil from '@lucide/svelte/icons/pencil';
  import Copy from '@lucide/svelte/icons/copy';
  import Button from '#lib/components/Button.svelte';
  import Pagination from '#lib/components/Pagination.svelte';
  import Panel from '#lib/components/Panel.svelte';
  import * as Table from '#lib/components/ui/table/index.js';
  import * as Select from '#lib/components/ui/select/index.js';
  import { api } from '#lib/api.js';
  import { bytes, errorMessage } from '#lib/format.js';
  import { toastError, toastSuccess } from '#lib/toast.js';
  import { copyToClipboard } from '#lib/clipboard.js';
  import { runAction, confirmed } from '#lib/actions.js';
  import { debounce } from '#lib/debounce.js';
  import type { BlocklistItem, BlocklistMutation, PolicySettings } from '#lib/types.js';
  import type { IsBusy, SetBusy } from './shared.js';

  /** True while this tab is the one shown. */
  export let active: boolean;
  export let policySettings: PolicySettings | null;
  export let savePolicies: () => Promise<void>;
  /** Stats from the last background cache prune (arrives via page events). */
  export let lastCachePrune: { root: string; filesBefore: number; filesAfter: number; bytesBefore: number; bytesAfter: number; deletedFiles: number; deletedBytes: number; limitBytes: number } | null;
  export let loading: boolean;
  export let isBusy: IsBusy;
  export let setBusy: SetBusy;

  const REASONS = ['manual', 'archive_rejected', 'missing_articles', 'nzb_parse_failed', 'unsupported_archive', 'no_video_content', 'wrong_title', 'quality_rejected'] as const;

  let blocklist: BlocklistItem[] = [];
  let blPage = 1;
  let blPageSize = 50;
  let blTotal = 0;
  let blTotalPages = 1;
  let blLoading = false;
  let blStats: { total: number; active: number; expired: number; byReason: Record<string, number> } | null = null;

  let blockQuery = '';
  let blLoadToken = 0;
  let blockReasonFilter = 'all';
  let blockSortCol: 'reason' | 'key' | 'expires' | 'createdAt' = 'createdAt';
  let blockSortDir: 'asc' | 'desc' = 'desc';
  let blShowAllReasons = false;
  const BL_REASON_CHIP_LIMIT = 10;
  type BlocklistEditor = {
    id?: number;
    keyType: 'raw' | 'external_url' | 'release_signature';
    key: string;
    externalUrl: string;
    releaseTitle: string;
    indexerName: string;
    sizeMb: number;
    postedDate: string;
    reason: string;
    expiresAt: string;
  };

  function blankBlocklistEditor(): BlocklistEditor {
    return {
      keyType: 'external_url',
      key: '',
      externalUrl: '',
      releaseTitle: '',
      indexerName: '',
      sizeMb: 0,
      postedDate: '',
      reason: 'manual',
      expiresAt: '',
    };
  }

  let blockEditor: BlocklistEditor = blankBlocklistEditor();

  const blockEditorKeyTypeLabels: Record<string, string> = { external_url: 'External URL', release_signature: 'Release Signature', raw: 'Raw Key' };

  async function loadBlocklist() {
    const token = ++blLoadToken;
    blLoading = true;
    try {
      const [page, stats] = await Promise.all([
        api.blocklistPaged({ page: blPage, pageSize: blPageSize, q: blockQuery || undefined, reason: blockReasonFilter !== 'all' ? blockReasonFilter : undefined, sort: blockSortCol === 'expires' ? 'expiresAt' : blockSortCol === 'createdAt' ? 'createdAt' : blockSortCol, dir: blockSortDir }),
        api.blocklistStats()
      ]);
      if (token !== blLoadToken) return;
      blocklist = page.items ?? [];
      blTotal = page.total;
      blTotalPages = page.totalPages;
      blStats = stats;
    } catch (e) {
      if (token !== blLoadToken) return;
      toastError(errorMessage(e));
    } finally {
      if (token === blLoadToken) blLoading = false;
    }
  }

  // Unlike every other search input in the app, this one used to fire two
  // full API calls (blocklistPaged + blocklistStats) on every single
  // keystroke with no debounce -- debounced here the same way the SSE
  // reload elsewhere in this file already is.
  const debouncedBlocklistSearch = debounce(() => { blPage = 1; void loadBlocklist(); }, 400);

  /** Toggles direction if already sorting by col, otherwise switches to col at defaultDir. */
  function sortBlocklistBy(col: typeof blockSortCol, defaultDir: 'asc' | 'desc' = 'asc') {
    if (blockSortCol === col) blockSortDir = blockSortDir === 'asc' ? 'desc' : 'asc';
    else {
      blockSortCol = col;
      blockSortDir = defaultDir;
    }
    void loadBlocklist();
  }

  /** aria-sort value for a sortable blocklist column header. */
  function blocklistAriaSort(col: typeof blockSortCol): 'ascending' | 'descending' | 'none' {
    if (blockSortCol !== col) return 'none';
    return blockSortDir === 'asc' ? 'ascending' : 'descending';
  }

  async function clearBlocklist(id: number) {
    if (!confirmed('Clear this runtime blocklist entry?')) return;
    setBusy(`clear-blocklist-${id}`, true);
    try {
      await api.clearBlocklist(id);
      toastSuccess('Blocklist item cleared');
      await loadBlocklist();
    } catch (e) {
      toastError(errorMessage(e));
    } finally {
      setBusy(`clear-blocklist-${id}`, false);
    }
  }

  async function clearAllBlocklist() {
    if (!confirmed('Clear all active runtime blocklist entries?')) return;
    setBusy('clear-all-blocklist', true);
    try {
      const r = await api.clearAllBlocklist();
      toastSuccess(`Cleared ${r.cleared} blocklist entr${r.cleared === 1 ? 'y' : 'ies'}`);
      blPage = 1;
      await loadBlocklist();
    } catch (e) {
      toastError(errorMessage(e));
    } finally {
      setBusy('clear-all-blocklist', false);
    }
  }

  async function clearBlocklistByReason(reason: string) {
    if (!confirmed(`Clear all active runtime blocklist entries with reason "${reason}"?`)) return;
    setBusy(`clear-blocklist-reason-${reason}`, true);
    try {
      const r = await api.clearBlocklistByReason(reason);
      toastSuccess(`Cleared ${r.cleared} ${reason} entr${r.cleared === 1 ? 'y' : 'ies'}`);
      if (blockReasonFilter === reason) blockReasonFilter = 'all';
      blPage = 1;
      await loadBlocklist();
    } catch (e) {
      toastError(errorMessage(e));
    } finally {
      setBusy(`clear-blocklist-reason-${reason}`, false);
    }
  }

  async function copyBlocklistKey(key: string) {
    try {
      await copyToClipboard(key);
      toastSuccess('Blocklist key copied');
    } catch (e) {
      toastError(errorMessage(e));
    }
  }

  function resetBlockEditor() {
    blockEditor = blankBlocklistEditor();
  }

  function toDatetimeLocal(value?: string) {
    if (!value) return '';
    const date = new Date(value);
    if (Number.isNaN(date.getTime())) return '';
    return new Date(date.getTime() - date.getTimezoneOffset() * 60000).toISOString().slice(0, 16);
  }

  function startEditBlocklist(item: BlocklistItem) {
    blockEditor = {
      id: item.id,
      keyType: 'raw',
      key: item.key,
      externalUrl: item.keyType === 'external_url' ? item.key.replace(/^external_url:/, '') : '',
      releaseTitle: item.releaseTitle || '',
      indexerName: item.indexerName || '',
      sizeMb: item.sizeBytes ? Math.round(item.sizeBytes / (1024 * 1024)) : 0,
      postedDate: item.postedAt ? item.postedAt.slice(0, 10) : '',
      reason: item.reason || 'manual',
      expiresAt: toDatetimeLocal(item.expiresAt)
    };
  }

  async function saveBlocklistEntry() {
    const payload: BlocklistMutation = {
      keyType: blockEditor.keyType,
      key: blockEditor.key.trim(),
      externalUrl: blockEditor.externalUrl.trim(),
      releaseTitle: blockEditor.releaseTitle.trim(),
      indexerName: blockEditor.indexerName.trim(),
      sizeMb: blockEditor.sizeMb,
      postedDate: blockEditor.postedDate.trim(),
      reason: blockEditor.reason.trim() || 'manual',
      expiresAt: blockEditor.expiresAt ? new Date(blockEditor.expiresAt).toISOString() : undefined
    };
    setBusy('save-blocklist-entry', true);
    try {
      if (blockEditor.id) {
        await api.updateBlocklist(blockEditor.id, payload);
        toastSuccess('Runtime blocklist entry updated');
      } else {
        await api.createManualBlocklist(payload);
        toastSuccess('Runtime blocklist entry created');
      }
      resetBlockEditor();
      blPage = 1;
      await loadBlocklist();
    } catch (e) {
      toastError(errorMessage(e));
    } finally {
      setBusy('save-blocklist-entry', false);
    }
  }

  function blocklistKeyLabel(item: BlocklistItem) {
    switch (item.keyType) {
      case 'external_url': return 'URL';
      case 'release_signature': return 'Signature';
      default: return 'Key';
    }
  }

  function blocklistContext(item: BlocklistItem) {
    const parts: string[] = [];
    if (item.releaseTitle) parts.push(item.releaseTitle);
    if (item.indexerName) parts.push(item.indexerName);
    if (item.sizeBytes) parts.push(bytes(item.sizeBytes));
    return parts.join(' • ');
  }

  // Orphaned-content / broken-symlink cleanup is now handled automatically by the
  // storage_maintenance scheduled task (every 6h). No individual API endpoints remain.

  async function pruneCache() {
    if (!confirmed('Prune the block cache now?')) return;
    // Backend responds immediately with {queued: true} and prunes in a
    // background goroutine — the real stats (previously expected directly
    // off this call, which made lastCachePrune/the toast always show
    // "undefined") arrive later via the 'cache.prune' event handled in
    // onMount below, which populates lastCachePrune itself.
    await runAction(() => api.pruneCache(), {
      setWorking: (v) => setBusy('prune-cache', v),
      successMessage: () => 'Cache prune queued — processing in background…'
    });
  }

  $: if (active && !blLoading && blStats === null) { void loadBlocklist(); }
  $: filteredBlocklist = blocklist;
</script>

<Panel title="Runtime Blocklist" subtitle="Operational blocks created from failed fetches, archive rejects, missing articles, and manual runtime clears. Separate from Release Filtering rules and Custom Formats scoring.">
  <div class="bl-editor">
    <div class="bl-editor-head">
      <div>
        <strong>{blockEditor.id ? `Edit Entry #${blockEditor.id}` : 'Add Manual Entry'}</strong>
        <p>Use a structured URL/signature entry or paste a raw runtime key directly.</p>
      </div>
      {#if blockEditor.id}
        <Button kind="ghost" on:click={resetBlockEditor}>
          <X size={14} />
          Cancel Edit
        </Button>
      {/if}
    </div>
    <div class="form-grid form-grid--3col">
      <label class="form-field">
        <span>Entry Type</span>
        <Select.Root type="single" value={blockEditor.keyType} onValueChange={(v) => { blockEditor.keyType = v as BlocklistEditor['keyType']; }} disabled={!!blockEditor.id}>
          <Select.Trigger class="w-full">{blockEditorKeyTypeLabels[blockEditor.keyType]}</Select.Trigger>
          <Select.Content>
            <Select.Item value="external_url">External URL</Select.Item>
            <Select.Item value="release_signature">Release Signature</Select.Item>
            <Select.Item value="raw">Raw Key</Select.Item>
          </Select.Content>
        </Select.Root>
      </label>
      <label class="form-field">
        <span>Reason</span>
        <input type="text" bind:value={blockEditor.reason} placeholder="manual" />
      </label>
      <label class="form-field">
        <span>Expires At</span>
        <input type="datetime-local" bind:value={blockEditor.expiresAt} />
      </label>
    </div>
    {#if blockEditor.keyType === 'external_url'}
      <div class="form-grid">
        <label class="form-field">
          <span>External URL</span>
          <input type="url" bind:value={blockEditor.externalUrl} placeholder="https://indexer.example/download/..." />
        </label>
      </div>
    {:else if blockEditor.keyType === 'release_signature'}
      <div class="form-grid form-grid--3col">
        <label class="form-field">
          <span>Release Title</span>
          <input type="text" bind:value={blockEditor.releaseTitle} placeholder="Dune.2021.2160p..." />
        </label>
        <label class="form-field">
          <span>Indexer Name</span>
          <input type="text" bind:value={blockEditor.indexerName} placeholder="NZB Finder" />
        </label>
        <label class="form-field">
          <span>Size (MB bucket)</span>
          <input type="number" min="0" bind:value={blockEditor.sizeMb} placeholder="7000" />
        </label>
      </div>
      <div class="form-grid">
        <label class="form-field">
          <span>Posted Date</span>
          <input type="date" bind:value={blockEditor.postedDate} />
        </label>
      </div>
    {:else}
      <div class="form-grid">
        <label class="form-field">
          <span>Raw Key</span>
          <input type="text" bind:value={blockEditor.key} placeholder="external_url:https://... or release_signature:..." />
        </label>
      </div>
    {/if}
    <div class="bl-editor-actions">
      <Button kind="primary" on:click={saveBlocklistEntry} disabled={isBusy('save-blocklist-entry')}>
        <Save size={14} />
        {blockEditor.id ? 'Update Entry' : 'Create Entry'}
      </Button>
    </div>
  </div>

  <!-- Stats chips -->
  {#if blStats}
    {@const sortedReasons = Object.entries(blStats.byReason).sort(([,a],[,b]) => b - a)}
    {@const visibleReasons = blShowAllReasons ? sortedReasons : sortedReasons.slice(0, BL_REASON_CHIP_LIMIT)}
    {@const hiddenCount = sortedReasons.length - BL_REASON_CHIP_LIMIT}
    <div class="bl-stats-row">
      <div class="bl-stat-chip">
        <span class="bl-stat-num">{blStats.active}</span>
        <span class="bl-stat-lbl">active</span>
      </div>
      <div class="bl-stat-chip warn">
        <span class="bl-stat-num">{blStats.expired}</span>
        <span class="bl-stat-lbl">expired</span>
      </div>
      {#each visibleReasons as [reason, count]}
        {@const label = reason.length > 40 ? reason.slice(0, 37) + '…' : reason}
        {@const colorKey = reason.split(':')[0].split('_')[0]}
        <button class="bl-reason-chip" class:active={blockReasonFilter === reason} title={reason}
          on:click={() => { blockReasonFilter = blockReasonFilter === reason ? 'all' : reason; blPage = 1; void loadBlocklist(); }}>
          <span class="reason-badge reason-{colorKey}">{label}</span>
          <span class="bl-reason-count">{count}</span>
        </button>
      {/each}
      {#if !blShowAllReasons && hiddenCount > 0}
        <button class="bl-show-more" on:click={() => blShowAllReasons = true}>+{hiddenCount} more</button>
      {:else if blShowAllReasons && sortedReasons.length > BL_REASON_CHIP_LIMIT}
        <button class="bl-show-more" on:click={() => blShowAllReasons = false}>show less</button>
      {/if}
    </div>
  {/if}

  <!-- Toolbar -->
  <div class="bl-toolbar">
    <div class="bl-search">
      <Search size={14} />
      <input bind:value={blockQuery} placeholder="Search key or reason…"
        on:input={debouncedBlocklistSearch} />
    </div>
    {#if blockReasonFilter !== 'all'}
      <button class="bl-filter-active" title={blockReasonFilter} aria-label="Remove reason filter" on:click={() => { blockReasonFilter = 'all'; blPage = 1; void loadBlocklist(); }}>
        <span class="bl-reason-text">{blockReasonFilter}</span> <X size={11} />
      </button>
      <Button kind="ghost" on:click={() => clearBlocklistByReason(blockReasonFilter)} disabled={isBusy(`clear-blocklist-reason-${blockReasonFilter}`)}>
        <Trash2 size={14} />
        Clear all with this reason{blStats?.byReason?.[blockReasonFilter] ? ` (${blStats.byReason[blockReasonFilter]})` : ''}
      </Button>
    {/if}
    <div class="bl-stats-text mono">
      {blTotal} entr{blTotal === 1 ? 'y' : 'ies'}
    </div>
    <Select.Root type="single" value={String(blPageSize)} onValueChange={(v) => { blPageSize = Number(v); blPage = 1; void loadBlocklist(); }}>
      <Select.Trigger class="w-auto">{blPageSize} / page</Select.Trigger>
      <Select.Content>
        <Select.Item value="25">25 / page</Select.Item>
        <Select.Item value="50">50 / page</Select.Item>
        <Select.Item value="100">100 / page</Select.Item>
      </Select.Content>
    </Select.Root>
    {#if blTotal > 0}
      <Button kind="ghost" on:click={clearAllBlocklist} disabled={loading || isBusy('clear-all-blocklist')}>
        <X size={14} />
        Clear all
      </Button>
    {/if}
  </div>

  <!-- Table -->
  {#if blLoading}
    <div class="empty">Loading…</div>
  {:else if filteredBlocklist.length > 0}
    <div class="bl-table-wrap">
      <Table.Root class="bl-table">
        <Table.Header>
          <Table.Row>
            <Table.Head class="sortable" aria-sort={blocklistAriaSort('reason')}>
              <button type="button" class="bl-sort-btn" on:click={() => sortBlocklistBy('reason', 'asc')}>Reason {blockSortCol === 'reason' ? (blockSortDir === 'asc' ? '↑' : '↓') : ''}</button>
            </Table.Head>
            <Table.Head class="sortable" aria-sort={blocklistAriaSort('key')}>
              <button type="button" class="bl-sort-btn" on:click={() => sortBlocklistBy('key', 'asc')}>Runtime Key {blockSortCol === 'key' ? (blockSortDir === 'asc' ? '↑' : '↓') : ''}</button>
            </Table.Head>
            <Table.Head>Matched Release</Table.Head>
            <Table.Head class="sortable" aria-sort={blocklistAriaSort('createdAt')}>
              <button type="button" class="bl-sort-btn" on:click={() => sortBlocklistBy('createdAt', 'desc')}>Added {blockSortCol === 'createdAt' ? (blockSortDir === 'asc' ? '↑' : '↓') : ''}</button>
            </Table.Head>
            <Table.Head class="sortable" aria-sort={blocklistAriaSort('expires')}>
              <button type="button" class="bl-sort-btn" on:click={() => sortBlocklistBy('expires', 'asc')}>Expires {blockSortCol === 'expires' ? (blockSortDir === 'asc' ? '↑' : '↓') : ''}</button>
            </Table.Head>
            <Table.Head></Table.Head>
          </Table.Row>
        </Table.Header>
        <Table.Body>
          {#each filteredBlocklist as item (item.id)}
            <Table.Row>
              <Table.Cell>
                <span class="reason-badge reason-{item.reason.split('_')[0]} bl-reason-text" title={item.reason}>{item.reason}</span>
              </Table.Cell>
              <Table.Cell class="bl-key-cell">
                <div class="bl-key-top">
                  {#if item.keyType === 'external_url' || item.keyType === 'release_signature'}
                    <span class="reason-badge neutral">{blocklistKeyLabel(item)}</span>
                  {/if}
                  <span class="bl-key mono" title={item.key}>{item.key}</span>
                  <button class="icon-btn" type="button" on:click={() => copyBlocklistKey(item.key)} title="Copy runtime key">
                    <Copy size={13} />
                  </button>
                </div>
              </Table.Cell>
              <Table.Cell class="bl-context-cell">
                {#if blocklistContext(item)}
                  <div class="bl-context-title">{item.releaseTitle || 'Matched release'}</div>
                  <div class="muted mono">{blocklistContext(item)}</div>
                  {#if item.libraryItemId || item.selectedReleaseId}
                    <div class="muted mono">
                      {#if item.libraryItemId}library #{item.libraryItemId}{/if}
                      {#if item.libraryItemId && item.selectedReleaseId} • {/if}
                      {#if item.selectedReleaseId}selected #{item.selectedReleaseId}{/if}
                    </div>
                  {/if}
                {:else}
                  <span class="muted" title="No linked release metadata available.">—</span>
                {/if}
              </Table.Cell>
              <Table.Cell class="muted mono">{item.createdAt ? new Date(item.createdAt).toLocaleDateString('en-GB') : '—'}</Table.Cell>
              <Table.Cell class="muted mono">{item.expiresAt ? new Date(item.expiresAt).toLocaleDateString('en-GB') : 'Never'}</Table.Cell>
              <Table.Cell class="bl-action">
                <div class="bl-row-actions">
                  <button class="icon-btn" type="button" on:click={() => startEditBlocklist(item)} title="Edit entry" aria-label="Edit entry">
                    <Pencil size={13} />
                  </button>
                  <button class="clear-btn" on:click={() => clearBlocklist(item.id)} disabled={isBusy(`clear-blocklist-${item.id}`)} title="Clear this entry" aria-label="Clear this entry">
                    <X size={13} />
                  </button>
                </div>
              </Table.Cell>
            </Table.Row>
          {/each}
        </Table.Body>
      </Table.Root>
    </div>
    <!-- Pagination -->
    <div class="bl-pagination">
      <Pagination page={blPage} totalPages={blTotalPages} on:change={(e) => { blPage = e.detail; void loadBlocklist(); }} />
    </div>
  {:else}
    <div class="empty">{blStats?.active === 0 ? 'No active blocklist entries.' : 'No entries match the current filter.'}</div>
  {/if}
</Panel>

<div class="grid-2" style="margin-top:16px">
  <Panel title="Ignored File Patterns" subtitle="Patterns skipped from imported NZBs and library processing.">
    {#if policySettings}
      <textarea class="pattern-box" value={policySettings.ignoredPatterns.join('\n')} on:change={(e) => {
        const t = e.currentTarget as HTMLTextAreaElement;
        const cur = policySettings;
        if (!cur) return;
        policySettings = { ...cur, ignoredPatterns: t.value.split('\n').map((l) => l.trim()).filter(Boolean) };
      }}></textarea>
      <div class="actions-row">
        <Button kind="secondary" on:click={savePolicies} disabled={loading || isBusy('save-policies')}>
          <Save size={16} />
          Save Patterns
        </Button>
      </div>
    {:else}
      <div class="empty">Unavailable.</div>
    {/if}
  </Panel>

  <Panel title="Maintenance" subtitle="Operator cleanup and cache controls.">
    <div class="maint-list">
      <Button kind="secondary" on:click={pruneCache} disabled={loading || isBusy('prune-cache')}>
        <Wrench size={16} />
        Prune Block Cache
      </Button>
    </div>
    <p class="maint-note">Orphaned VFS content, broken symlinks, and completed orphans are cleaned automatically by the <strong>Storage Maintenance</strong> scheduled task (every 6 h). Run it from the Tasks tab for an immediate pass.</p>
    {#if lastCachePrune}
      <div class="result-box">
        <strong>cache-prune</strong>
        <div class="result-grid mono">
          <span>limit: {bytes(lastCachePrune.limitBytes)}</span>
          <span>deleted: {lastCachePrune.deletedFiles} files</span>
          <span>before: {lastCachePrune.filesBefore}</span>
          <span>after: {lastCachePrune.filesAfter}</span>
        </div>
      </div>
    {/if}
  </Panel>
</div>

<style>
  .bl-editor-head {
    display: flex;
    justify-content: space-between;
    gap: 12px;
    align-items: flex-start;
  }

  .bl-editor-head p {
    margin: 4px 0 0;
    color: var(--muted-foreground);
    font-size: 12px;
  }

  .bl-editor-actions {
    display: flex;
    justify-content: flex-end;
  }

  .bl-stats-row {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;
    margin-bottom: 14px;
    align-items: center;
  }

  .bl-stat-chip {
    display: flex;
    align-items: center;
    gap: 6px;
    padding: 4px 10px;
    border-radius: 10px;
    border: 1px solid hsl(0 0% 100% / 0.08);
    background: hsl(0 0% 100% / 0.04);
    font-size: 12px;
  }

  .bl-stat-chip.warn .bl-stat-num { color: hsl(47 100% 77%); }
  .bl-stat-num { font-weight: 700; }
  .bl-stat-lbl { color: var(--muted-foreground); }

  .bl-reason-chip {
    display: flex;
    align-items: center;
    gap: 6px;
    border-radius: 12px;
    border: 1px solid hsl(0 0% 100% / 0.08);
    background: hsl(0 0% 100% / 0.04);
    padding: 4px 8px;
    cursor: pointer;
    font-size: 12px;
    transition: border-color 0.15s, background 0.15s;
  }

  .bl-reason-chip:hover { background: hsl(0 0% 100% / 0.08); }

  .bl-reason-chip.active {
    border-color: color-mix(in oklch, var(--primary) 50%, transparent);
    background: color-mix(in oklch, var(--primary) 8%, transparent);
  }

  .bl-reason-count {
    font-weight: 700;
    color: var(--foreground);
  }

  .bl-pagination {
    display: flex;
    align-items: center;
    gap: 6px;
    justify-content: center;
    padding: 14px 0 4px;
  }

  .bl-stats-text { color: var(--muted-foreground); font-size: 12px; white-space: nowrap; }

  .bl-show-more {
    padding: 4px 10px;
    border-radius: 12px;
    border: 1px dashed hsl(0 0% 100% / 0.15);
    background: none;
    color: var(--muted-foreground);
    font-size: 12px;
    cursor: pointer;
    white-space: nowrap;
  }
  .bl-show-more:hover { color: var(--foreground); border-color: hsl(0 0% 100% / 0.3); }

  .bl-filter-active {
    display: flex;
    align-items: center;
    gap: 5px;
    height: 32px;
    padding: 0 10px;
    border-radius: 10px;
    border: 1px solid color-mix(in oklch, var(--primary) 40%, transparent);
    background: color-mix(in oklch, var(--primary) 10%, transparent);
    color: color-mix(in oklch, var(--primary), white 40%);
    font-size: 12px;
    font-family: 'JetBrains Mono', monospace;
    cursor: pointer;
  }

  .bl-filter-active:hover { background: color-mix(in oklch, var(--primary) 15%, transparent); }

  .bl-toolbar {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 10px;
    margin-bottom: 14px;
  }

  .bl-search {
    display: flex;
    align-items: center;
    gap: 8px;
    flex: 1;
    min-width: 200px;
    height: 40px;
    padding: 0 12px;
    border: 1px solid hsl(0 0% 100% / 0.08);
    border-radius: 12px;
    background: hsl(0 0% 100% / 0.04);
    color: var(--muted-foreground);
  }

  .bl-search input {
    flex: 1;
    background: transparent;
    border: none;
    outline: none;
    color: var(--foreground);
    font-size: 13px;
  }

  .bl-table-wrap {
    overflow-x: auto;
    border: 1px solid hsl(0 0% 100% / 0.06);
    border-radius: 14px;
  }

  :global(.bl-table th) {
    font-size: 11px;
    text-transform: uppercase;
    letter-spacing: 0.12em;
  }

  .bl-sort-btn { all: unset; cursor: pointer; user-select: none; border-radius: 4px; }
  .bl-sort-btn:hover { color: var(--foreground); }
  .bl-sort-btn:focus-visible { outline: 2px solid var(--ring); outline-offset: 2px; }
  .bl-reason-text { display: inline-block; max-width: 22ch; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; vertical-align: bottom; }

  :global(.bl-table td) {
    font-size: 13px;
    vertical-align: middle;
  }

  :global(.bl-key-cell), :global(.bl-context-cell) { min-width: 220px; }
  :global(.bl-key-cell) { max-width: 420px; }
  .bl-key-top, .bl-row-actions {
    display: flex;
    align-items: center;
    gap: 8px;
  }
  .bl-key-top { min-width: 0; }
  .bl-key {
    flex: 1;
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    color: var(--muted-foreground);
    font-size: 11px;
    cursor: default;
  }
  .bl-context-title {
    font-size: 13px;
    font-weight: 600;
    margin-bottom: 3px;
  }
  :global(.bl-action) { width: 84px; text-align: right; }

  .clear-btn {
    display: inline-grid;
    place-items: center;
    width: 28px;
    height: 28px;
    border-radius: 8px;
    border: 1px solid hsl(0 0% 100% / 0.08);
    background: transparent;
    color: var(--muted-foreground);
    cursor: pointer;
  }
  .clear-btn:hover { background: hsl(0 72% 51% / 0.15); color: hsl(0 96% 82%); border-color: hsl(0 72% 51% / 0.3); }

  .reason-badge.neutral {
    border: 1px solid hsl(0 0% 100% / 0.08);
    background: hsl(0 0% 100% / 0.04);
    color: var(--muted-foreground);
  }

  .reason-badge {
    display: inline-block;
    padding: 2px 8px;
    border-radius: 8px;
    font-size: 11px;
    font-family: 'JetBrains Mono', monospace;
    background: hsl(0 0% 100% / 0.06);
    color: var(--muted-foreground);
  }
  .reason-badge.reason-manual   { background: hsl(271 75% 65% / 0.15); color: hsl(271 75% 82%); }
  .reason-badge.reason-missing  { background: hsl(0 72% 51% / 0.15);  color: hsl(0 96% 82%); }
  .reason-badge.reason-archive  { background: hsl(38 96% 55% / 0.15); color: hsl(38 100% 72%); }

  .pattern-box {
    width: 100%;
    min-height: 160px; resize: vertical;
    font-family: 'JetBrains Mono', monospace; font-size: 12px;
  }

  .maint-note { font-size: 13px; color: var(--muted-foreground); margin: 8px 0 0; line-height: 1.5; }
  .result-box {
    margin-top: 14px;
    padding: 12px 14px;
    border: 1px solid hsl(0 0% 100% / 0.06);
    border-radius: 12px;
    background: hsl(0 0% 100% / 0.03);
  }
  .result-box strong { display: block; margin-bottom: 8px; font-size: 13px; }
  .result-grid { display: grid; grid-template-columns: repeat(2, 1fr); gap: 6px; }
  .result-grid span { color: var(--muted-foreground); font-size: 12px; }

  .muted { color: var(--muted-foreground); }
  .empty { color: var(--muted-foreground); padding: 12px 0; }

  /* responsive */

  @media (max-width: 900px) {
    .result-grid { grid-template-columns: 1fr; }
  }

  /* restored: still used by this tab */
  .icon-btn { display: inline-grid; place-items: center; width: 30px; height: 30px; border-radius: 8px; border: 1px solid hsl(0 0% 100% / 0.08); background: transparent; color: var(--muted-foreground); cursor: pointer; transition: background 0.1s, color 0.1s; }
  .bl-editor { display: grid; gap: 12px; margin-bottom: 18px; padding: 14px; border-radius: 16px; border: 1px solid hsl(0 0% 100% / 0.06); background: hsl(0 0% 100% / 0.03); }
  .maint-list { display: grid; gap: 10px; margin-bottom: 14px; }
  .actions-row { display: flex; justify-content: flex-end; margin-top: 14px; }
  .mono { font-family: 'JetBrains Mono', monospace; }
</style>
