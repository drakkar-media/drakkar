<script lang="ts">
  import { errorMessage } from '#lib/format.js';
  /**
   * Displays recent backend log lines with level/text filtering and download.
   *
   * Polls the log API every 30s while the tab is visible. Entries are parsed
   * from raw JSON log lines into plain objects up front and reassigned as a
   * fresh array on every load — this avoids a Svelte 5 legacy-mode reactivity
   * gap where a derived `rawLines → parsed → filtered` chain failed to
   * re-trigger; see inline comments below for why this shape was chosen.
   */
  import { onMount } from 'svelte';
  import { debounce } from '#lib/debounce.js';
  import { getSearchParam, setSearchParams } from '#lib/urlState.js';
  import Download from '@lucide/svelte/icons/download';
  import RefreshCw from '@lucide/svelte/icons/refresh-cw';
  import Search from '@lucide/svelte/icons/search';
  import PageHeader from '#lib/components/PageHeader.svelte';
  import Button from '#lib/components/Button.svelte';
  import Pagination from '#lib/components/Pagination.svelte';
  import Alert from '#lib/components/Alert.svelte';
  import * as Select from '#lib/components/ui/select/index.js';
  import { api } from '#lib/api.js';

  type LogEntry = {
    level: string;
    service: string;
    message: string;
    time: string;
    raw: string;
  };

  // Store log entries directly as parsed objects, not as raw strings.
  // This eliminates the reactive chain rawLines → parsed → filtered
  // that was not re-triggering in Svelte 5 legacy mode.
  let entries: LogEntry[] = [];
  let loading = false;
  let levelFilter = 'all';
  let term = '';
  let loadError = '';
  const pageSize = 100;
  let page = 1;
  let total = 0;
  $: totalPages = Math.max(1, Math.ceil(total / pageSize));

  async function load() {
    loading = true;
    loadError = '';
    try {
      const data = await api.logs({ page, pageSize, level: levelFilter !== 'all' ? levelFilter : undefined, q: term.trim() || undefined });
      total = data.total ?? 0;
      const lines = data.lines ?? [];
      // Parse inline and assign a fresh array so Svelte detects the change.
      entries = lines.map(({ raw }) => {
        try {
          const obj = JSON.parse(raw);
          return {
            level:   obj.level ?? '',
            service: obj.service ?? obj.component ?? obj.module ?? '',
            message: obj.message ?? obj.msg ?? raw,
            time:    obj.time ?? '',
            raw
          };
        } catch {
          return { level: '', service: '', message: raw, time: '', raw };
        }
      });
    } catch (e) {
      loadError = errorMessage(e);
    } finally {
      loading = false;
    }
  }

  function fmtDate(iso: string) {
    if (!iso) return '';
    try {
      return new Date(iso).toLocaleString('en-GB', {
        month: 'short', day: '2-digit',
        hour: '2-digit', minute: '2-digit', second: '2-digit'
      });
    } catch { return iso; }
  }

  const levelLabels: Record<string, string> = {
    all: 'All levels',
    info: 'Info',
    warn: 'Warn',
    error: 'Error',
    debug: 'Debug'
  };
  $: levelFilterLabel = levelLabels[levelFilter] ?? 'All levels';

  function levelTone(level: string) {
    return level === 'error' ? 'error' : level === 'warn' ? 'warn' : 'default';
  }

  // Level and text filtering happen server-side across the whole recent log.
  $: filtered = entries.slice().sort((a, b) => b.time.localeCompare(a.time));

  // Fields beyond time/level/service/message, shown when a row is expanded.
  function extraFields(raw: string): [string, string][] {
    try {
      const obj = JSON.parse(raw) as Record<string, unknown>;
      return Object.entries(obj)
        .filter(([k]) => !['time', 'level', 'message', 'msg', 'service'].includes(k))
        .map(([k, v]) => [k, typeof v === 'string' ? v : JSON.stringify(v)]);
    } catch {
      return [];
    }
  }

  const searchLater = debounce(() => {
    page = 1;
    setSearchParams({ q: term.trim() || null });
    void load();
  }, 400);

  function changeLevel() {
    page = 1;
    setSearchParams({ level: levelFilter === 'all' ? null : levelFilter });
    void load();
  }

  function changePage(e: CustomEvent<number>) {
    page = e.detail;
    void load();
  }

  onMount(() => {
    levelFilter = getSearchParam('level') ?? 'all';
    term = getSearchParam('q') ?? '';
    void load();
    const timer = window.setInterval(() => {
      if (document.visibilityState === 'visible') void load();
    }, 30000);
    return () => window.clearInterval(timer);
  });
</script>

<svelte:head><title>Logs — Drakkar</title></svelte:head>

<PageHeader title="Logs" subtitle="Operational events assembled from backend runtime and job state.">
  <Button kind="secondary" on:click={load} disabled={loading}>
    <RefreshCw size={14} />
    Refresh
  </Button>
  <a
    class="inline-flex min-h-9 items-center gap-2 rounded-md border border-border bg-transparent px-3.5 font-medium text-foreground transition-colors hover:bg-muted"
    href="/api/logs?limit=2000" target="_blank" rel="noreferrer" download
  >
    <Download size={14} />
    Download
  </a>
</PageHeader>

{#if loadError}<div class="mb-3"><Alert title="Could not load logs">{loadError}</Alert></div>{/if}

<div class="mb-3 grid grid-cols-1 items-center gap-3 sm:grid-cols-[1fr_auto]">
  <div class="flex h-11 items-center gap-2 rounded-xl border border-border bg-muted/40 px-3.5 text-muted-foreground">
    <Search size={14} />
    <input bind:value={term} on:input={searchLater} type="search" aria-label="Search logs" placeholder="Search logs — message, service, request IDs…" class="!h-auto flex-1 !border-0 !bg-transparent p-0 text-sm text-foreground" />
  </div>
  <Select.Root type="single" bind:value={levelFilter} onValueChange={changeLevel}>
    <Select.Trigger class="!h-11 w-full">
      {levelFilterLabel}
    </Select.Trigger>
    <Select.Content>
      <Select.Item value="all">All levels</Select.Item>
      <Select.Item value="info">Info</Select.Item>
      <Select.Item value="warn">Warn</Select.Item>
      <Select.Item value="error">Error</Select.Item>
      <Select.Item value="debug">Debug</Select.Item>
    </Select.Content>
  </Select.Root>
</div>

<div class="my-2.5 flex items-center justify-between gap-3">
  <span class="text-sm text-muted-foreground">{total.toLocaleString()} matching entries</span>
  <Pagination {page} {totalPages} on:change={changePage} />
</div>

<div class="overflow-hidden rounded-2xl border border-border bg-background/60">
  <div class="hidden grid-cols-[9rem_5rem_10rem_1fr] gap-3 border-b border-border px-4 py-2.5 text-[11px] font-semibold uppercase tracking-[0.14em] text-muted-foreground md:grid" aria-hidden="true">
    <span>Time</span><span>Level</span><span>Service</span><span>Message</span>
  </div>
  {#if loading && entries.length === 0}
    <div class="p-8 text-center text-sm text-muted-foreground">Loading…</div>
  {:else if filtered.length === 0}
    <div class="p-8 text-center text-sm text-muted-foreground">No log entries match the current filter.</div>
  {:else}
    {#each filtered as entry, i (i)}
      <details class="group border-b border-white/[0.04] last:border-b-0 {levelTone(entry.level) === 'error' ? 'bg-status-failed/6' : levelTone(entry.level) === 'warn' ? 'bg-status-warning/6' : ''}">
        <summary class="grid cursor-pointer list-none grid-cols-[auto_auto_1fr] items-start gap-x-3 gap-y-1 px-4 py-2.5 outline-none hover:bg-white/[0.02] focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-ring/50 md:grid-cols-[9rem_5rem_10rem_1fr] [&::-webkit-details-marker]:hidden">
          <span class="whitespace-nowrap font-mono text-xs text-muted-foreground">{fmtDate(entry.time)}</span>
          <span>
            <span
              class="inline-block rounded-md px-2 py-0.5 font-mono text-[10px] font-bold tracking-[0.06em] {entry.level === 'error' ? 'bg-status-failed/20 text-status-failed'
                : entry.level === 'warn' ? 'bg-status-warning/20 text-status-warning'
                : entry.level === 'info' ? 'bg-status-unreleased/15 text-status-unreleased'
                : 'bg-muted-foreground/15 text-muted-foreground'}"
            >{(entry.level || '?').toUpperCase()}</span>
          </span>
          <span class="truncate font-mono text-xs text-muted-foreground">{entry.service || '—'}</span>
          <span class="col-span-3 break-words text-sm md:col-span-1">{entry.message}</span>
        </summary>
        <div class="px-4 pb-3">
          {#if extraFields(entry.raw).length}
            <dl class="grid grid-cols-[minmax(6rem,auto)_1fr] gap-x-3 gap-y-1 rounded-lg bg-muted/30 p-3 font-mono text-xs">
              {#each extraFields(entry.raw) as [k, v]}
                <dt class="text-muted-foreground">{k}</dt><dd class="break-all">{v}</dd>
              {/each}
            </dl>
          {:else}
            <pre class="overflow-x-auto whitespace-pre-wrap break-all rounded-lg bg-muted/30 p-3 font-mono text-xs">{entry.raw}</pre>
          {/if}
        </div>
      </details>
    {/each}
  {/if}
</div>

<div class="my-2.5 flex items-center justify-between gap-3">
  <Pagination {page} {totalPages} on:change={changePage} />
</div>
