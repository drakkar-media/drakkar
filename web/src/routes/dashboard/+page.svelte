<script lang="ts">
  /**
   * Displays the home dashboard: an auto-advancing hero carousel, a live
   * strip (streams, downloads, failures, upcoming releases), integration
   * problems, and media rows for recently-added and trending content.
   *
   * Refreshes on SSE events (debounced) and falls back to a 2-minute
   * visibility-gated poll if an event is missed.
   */
  import { onMount } from 'svelte';
  import ChevronLeft from '@lucide/svelte/icons/chevron-left';
  import ChevronRight from '@lucide/svelte/icons/chevron-right';
  import Play from '@lucide/svelte/icons/play';
  import Download from '@lucide/svelte/icons/download';
  import AlertTriangle from '@lucide/svelte/icons/alert-triangle';
  import CalendarDays from '@lucide/svelte/icons/calendar-days';
  import CheckCircle from '@lucide/svelte/icons/check-circle';
  import AlertCircle from '@lucide/svelte/icons/alert-circle';
  import MediaRow from '#lib/components/MediaRow.svelte';
  import { Badge } from '#lib/components/ui/badge/index.js';
  import { Button } from '#lib/components/ui/button/index.js';
  import { api, subscribeEvents } from '#lib/api.js';
  import { detailsHref } from '#lib/detailsHref.js';
  import { toastError, toastSuccess } from '#lib/toast.js';
  import { errorMessage } from '#lib/format.js';
  import { ACTIVE_STATES } from '#lib/itemStatus.js';
  import { debounce } from '#lib/debounce.js';
  import type { DashboardHome, LibraryItem, PrivacyStatus, Status } from '#lib/types.js';

  let home: DashboardHome | null = null;
  let status: Status | null = null;
  let privacyStatus: PrivacyStatus | null = null;
  let loading = true;
  let heroIndex = 0;
  let heroTimer: number;
  let heroCarouselKey = '';
  // Live strip; null until loaded so a failed call shows "—" instead of 0.
  let live: { streams: number; downloading: number; failed: number | string; upcoming: number } | null = null;
  // /api/queue returns at most this many finished rows.
  const QUEUE_HISTORY_CAP = 200;

  async function loadLive() {
    const today = new Date();
    const inAWeek = new Date(today.getTime() + 7 * 86_400_000);
    const month = (d: Date) => `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}`;
    const months = [...new Set([month(today), month(inAWeek)])];
    const [streams, queue, ...cal] = await Promise.all([
      api.streams().catch(() => null),
      api.queue().catch(() => null),
      ...months.map((m) => api.releaseCalendar(m).catch(() => null))
    ]);
    const startOfToday = new Date(today.getFullYear(), today.getMonth(), today.getDate()).getTime();
    const upcoming = cal.flatMap((c) => c?.entries ?? []).filter((e) => {
      const t = Date.parse(e.releaseDate);
      return !e.available && t >= startOfToday && t <= inAWeek.getTime();
    });
    live = {
      streams: streams?.sessions?.length ?? 0,
      downloading: (queue?.items ?? []).filter((i) => ACTIVE_STATES.includes(i.state)).length,
      failed: (() => {
        const items = queue?.items ?? [];
        const n = items.filter((i) => i.state === 'failed').length;
        const finished = items.filter((i) => i.state === 'failed' || i.state === 'available').length;
        return finished >= QUEUE_HISTORY_CAP ? `${n}+` : n;
      })(),
      upcoming: upcoming.length
    };
  }

  async function loadAll() {
    // Only the first load shows the loading state; background refreshes keep
    // the current content on screen.
    if (!home) loading = true;
    try {
      void loadLive();
      const [dashboard, appStatus] = await Promise.all([api.dashboardHome(), api.status()]);
      home = dashboard;
      status = appStatus;
    }
    catch (err) { toastError(errorMessage(err)); }
    finally { loading = false; }
    try {
      privacyStatus = await api.getPrivacyStatus();
    } catch {
      // Non-fatal -- the privacy chip just doesn't render until reachable.
    }
  }

  async function requestItem(item: LibraryItem) {
    if (!item.tmdbId) return;
    const mediaType = (item.mediaType === 'tv' || item.mediaType === 'episode') ? 'tv' : 'movie';
    try {
      const result = await api.requestMedia(item.tmdbId, mediaType);
      toastSuccess(result.queued ? 'Requested — finishing up in background' : `Requested — ${result.created} item(s) added`);
      void loadAll();
    } catch (err) {
      toastError(errorMessage(err));
    }
  }

  function startCarousel(items: LibraryItem[]) {
    // Skip the restart when the trending set is unchanged — loadAll() reruns
    // on every SSE message and 120s poll tick, and without this guard each
    // rerun cleared+restarted the timer, resetting the 7s countdown so the
    // carousel could go long stretches without ever auto-advancing.
    const key = items.map((item) => item.id).join(',');
    if (key === heroCarouselKey) return;
    heroCarouselKey = key;
    heroIndex = 0;
    clearInterval(heroTimer);
    if (items.length > 1) {
      heroTimer = window.setInterval(() => {
        heroIndex = (heroIndex + 1) % items.length;
      }, 7000);
    }
  }

  const debouncedLoadAll = debounce(() => void loadAll(), 500);

  onMount(() => {
    void loadAll();
    const unsub = subscribeEvents(() => debouncedLoadAll());
    // Falls back to polling every 2 minutes (only while the tab is visible)
    // in case an SSE event is missed or the connection drops.
    const t = window.setInterval(() => {
      if (document.visibilityState === 'visible') void loadAll();
    }, 120000);
    return () => { window.clearInterval(t); window.clearInterval(heroTimer); unsub(); };
  });

  $: heroItems = [...(home?.trendingMovies ?? []), ...(home?.trendingTv ?? [])].slice(0, 10);
  // (Re)starts the hero auto-advance timer whenever the trending set changes.
  $: { if (heroItems.length) startCarousel(heroItems); }
  $: hero = heroItems[heroIndex] ?? heroItems[0];
  $: integrations = status?.integrations;
  $: heroKind = hero?.mediaType === 'episode' ? 'tv' : hero?.mediaType;
  $: heroStatus = hero?.available ? 'available' : hero?.queueState || null;
  $: heroInLibrary = !!(hero?.id);
</script>

<h1 class="sr-only">Dashboard</h1>

<svelte:head><title>Dashboard — Drakkar</title></svelte:head>

<!-- Hero carousel -->
{#if hero}
  <section class="relative mb-7 h-[420px] overflow-hidden rounded-2xl border border-white/[0.07] md:h-[500px]">
    {#if hero.backdropUrl}
      <img class="absolute inset-0 size-full object-cover" src={hero.backdropUrl} alt="" />
    {/if}
    <div
      class="absolute inset-0"
      style="background: linear-gradient(90deg, hsl(215 36% 4% / 0.95) 0%, hsl(215 36% 4% / 0.65) 50%, transparent 100%), linear-gradient(0deg, hsl(215 36% 4% / 0.6) 0%, transparent 50%);"
    ></div>
    <div class="relative z-10 flex h-full max-w-[680px] flex-col justify-end p-4 sm:p-8 sm:pl-[72px]">
      <div class="mb-3 flex gap-2">
        <Badge variant="outline" class="border-white/15 bg-white/8 uppercase tracking-wide">{heroKind}</Badge>
        {#if hero.year}<Badge variant="outline" class="border-white/15 bg-white/8 uppercase tracking-wide">{hero.year}</Badge>{/if}
        {#if heroStatus}<Badge variant="outline" class="border-white/15 bg-white/8 uppercase tracking-wide">{heroStatus}</Badge>{/if}
        {#if hero.availableCount || hero.missingCount}
          <Badge variant="outline" class="border-white/15 bg-white/8 uppercase tracking-wide">{hero.availableCount ?? 0} avail / {hero.missingCount ?? 0} miss</Badge>
        {/if}
      </div>
      <h2 class="mb-2.5 text-[clamp(1.8rem,4vw,3rem)] font-bold leading-[1.05]">{hero.title}</h2>
      {#if hero.overview}
        <p class="mb-5 line-clamp-3 max-w-[560px] text-sm leading-relaxed text-foreground/80">{hero.overview}</p>
      {/if}
      <div class="mt-0.5 flex flex-wrap gap-2.5">
        <Button href={detailsHref(hero)} size="lg" class="h-[42px] rounded-xl px-5 text-[13px] font-bold">More Info</Button>
        {#if heroInLibrary}
          <Button href={`/library/${hero.id}`} variant="outline" size="lg" class="h-[42px] rounded-xl border-white/10 bg-white/8 px-5 text-[13px] font-bold">Open Library</Button>
        {:else if hero.tmdbId}
          <Button onclick={() => hero && requestItem(hero)} variant="outline" size="lg" class="h-[42px] rounded-xl border-white/10 bg-white/8 px-5 text-[13px] font-bold">+ Request</Button>
        {/if}
      </div>
    </div>
    {#if heroItems.length > 1}
      <button
        class="absolute left-3.5 top-1/2 z-20 hidden size-10 -translate-y-1/2 place-items-center rounded-full border border-white/15 bg-black/40 text-foreground sm:grid"
        aria-label="Previous hero"
        on:click={() => { heroIndex = (heroIndex - 1 + heroItems.length) % heroItems.length; }}
      >
        <ChevronLeft size={18} />
      </button>
      <button
        class="absolute right-3.5 top-1/2 z-20 hidden size-10 -translate-y-1/2 place-items-center rounded-full border border-white/15 bg-black/40 text-foreground sm:grid"
        aria-label="Next hero"
        on:click={() => { heroIndex = (heroIndex + 1) % heroItems.length; }}
      >
        <ChevronRight size={18} />
      </button>
      <div class="absolute bottom-4 left-1/2 z-20 flex -translate-x-1/2 gap-1.5 rounded-full border border-white/10 bg-black/35 px-3 py-2">
        {#each heroItems as _, i}
          <button
            aria-label={`Hero ${i + 1}`}
            class="h-1 rounded-full bg-white/30 transition-all {i === heroIndex ? 'w-7 bg-primary' : 'w-3.5'}"
            on:click={() => (heroIndex = i)}
          ></button>
        {/each}
      </div>
    {/if}
  </section>
{:else if loading}
  <div class="mb-7 grid h-[200px] place-items-center text-sm text-muted-foreground">Loading dashboard…</div>
{/if}

<div class="flex flex-col gap-6">
  <!-- Live strip -->
  <div class="grid grid-cols-2 gap-2.5 sm:grid-cols-4">
    {#each [
      { href: '/vfs', label: 'Streaming now', value: live?.streams, icon: Play, alert: false },
      { href: '/downloads', label: 'Downloading', value: live?.downloading, icon: Download, alert: false },
      { href: '/downloads?tab=history', label: 'Failed downloads', value: live?.failed, icon: AlertTriangle, alert: !!live?.failed && live.failed !== 0 },
      { href: '/calendar', label: 'Airing this week', value: live?.upcoming, icon: CalendarDays, alert: false }
    ] as tile (tile.href + tile.label)}
      <a href={tile.href} class="flex items-center gap-3 rounded-xl border bg-card/80 p-3.5 no-underline outline-none transition-colors hover:bg-muted/40 focus-visible:ring-2 focus-visible:ring-ring/50 {tile.alert ? 'border-status-failed/30' : 'border-white/[0.07]'}">
        <svelte:component this={tile.icon} size={16} class={tile.alert ? 'text-status-failed' : 'text-primary'} aria-hidden="true" />
        <div class="min-w-0">
          <div class="font-mono text-lg font-bold leading-none tabular-nums {tile.alert ? 'text-status-failed' : 'text-foreground'}">{tile.value ?? '—'}</div>
          <div class="mt-1 truncate text-[11px] font-semibold text-muted-foreground">{tile.label}</div>
        </div>
      </a>
    {/each}
  </div>

  {#if status}
    <!-- Integration problems (everything healthy collapses to one chip) -->
    {#if integrations}
      {@const problems = Object.entries(integrations).filter(([name, info]) => name !== 'subtitleProviders' && typeof info === 'object' && info !== null && !Array.isArray(info) && 'enabled' in info && info.enabled && !info.configured).map(([name]) => name)}
      {@const privacyProblem = !!privacyStatus && privacyStatus.mode !== 'direct' && privacyStatus.status !== 'connected'}
      <div class="flex flex-wrap gap-2">
        {#each problems as name}
          <a href="/settings" class="flex items-center gap-1.5 rounded-xl border border-status-warning/30 bg-card/70 px-3 py-1.5 text-xs font-semibold no-underline">
            <AlertCircle size={12} class="text-status-warning" aria-hidden="true" />
            <span>{name}</span><span class="text-[11px] text-muted-foreground">not configured</span>
          </a>
        {/each}
        {#if privacyProblem && privacyStatus}
          <a href="/settings?tab=privacy" class="flex items-center gap-1.5 rounded-xl border border-status-warning/30 bg-card/70 px-3 py-1.5 text-xs font-semibold no-underline">
            <AlertCircle size={12} class="text-status-warning" aria-hidden="true" />
            <span>privacy routing</span><span class="text-[11px] text-muted-foreground">{privacyStatus.mode} · {privacyStatus.status}</span>
          </a>
        {/if}
        {#if problems.length === 0 && !privacyProblem}
          <a href="/services" class="flex items-center gap-1.5 rounded-xl border border-white/[0.07] bg-card/70 px-3 py-1.5 text-xs font-semibold text-muted-foreground no-underline hover:text-foreground">
            <CheckCircle size={12} class="text-status-available" aria-hidden="true" />
            All services OK{privacyStatus && privacyStatus.mode !== 'direct' ? ` · ${privacyStatus.mode} connected` : ''}
          </a>
        {/if}
      </div>
    {/if}
  {/if}

  {#if (home?.recentlyAdded ?? []).length > 0}
    <MediaRow
      title="Recently Added"
      subtitle="Latest completed media in your library."
      items={home?.recentlyAdded ?? []}
      href="/library"
      linkLabel="View Library →"
      itemWidth={140}
    />
  {/if}

  {#if (home?.trendingMovies ?? []).length > 0}
    <MediaRow
      title="Trending Movies"
      subtitle="Popular movies from TMDB."
      items={home?.trendingMovies ?? []}
      href="/discover/movie"
      linkLabel="Browse →"
      itemWidth={140}
      onRequest={requestItem}
    />
  {/if}

  {#if (home?.trendingTv ?? []).length > 0}
    <MediaRow
      title="Trending TV Shows"
      subtitle="Popular TV shows from TMDB."
      items={home?.trendingTv ?? []}
      href="/discover/tv"
      linkLabel="Browse →"
      itemWidth={140}
      onRequest={requestItem}
    />
  {/if}

  {#if !loading && !home?.recentlyAdded?.length && !(home?.trendingMovies ?? []).length}
    <div class="rounded-2xl border border-white/[0.06] bg-white/[0.02] p-8 text-center text-sm text-muted-foreground">
      No media yet. Sync Seerr requests to get started.
    </div>
  {/if}
</div>
