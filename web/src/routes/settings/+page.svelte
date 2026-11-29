<script lang="ts">
  import { errorMessage } from '#lib/format.js';
  /**
   * Central settings console. Each tab lives in its own component under
   * ./tabs; this page owns only what tabs share: the tab rail, the settings
   * draft with its single save bar, the queue policy, the quality profile
   * list, runtime status, busy flags, and the background reload loop.
   *
   * Edits use a draft/fullSettings pattern: `loadAll()` fetches the server's
   * `FullSettings` into `fullSettings` and deep-clones it into `draft`; tabs
   * that edit settings get `bind:draft` and bind their form controls to it.
   * Nothing reaches the backend until `saveSettings()` PUTs the whole `draft`
   * object and reconciles both `fullSettings` and `draft` with the server's
   * response. Because `loadAll()` is re-triggered continuously (SSE events, a
   * 30s poll), it intentionally skips overwriting `draft` whenever `draft`
   * differs from the last-loaded `fullSettings` — otherwise an unrelated
   * background event would silently discard whatever the operator was
   * mid-editing.
   *
   * Tabs that manage their own records (blocklist, profiles, formats, rules,
   * subtitle profiles, indexer policies) load and save them through their own
   * endpoints. A tab is mounted the first time it is opened and then kept
   * mounted (hidden) so switching tabs never drops in-progress edits.
   */
  import { beforeNavigate, goto } from '$app/navigation';
  import { setSearchParams } from '#lib/urlState.js';
  import { onMount } from 'svelte';
  import RefreshCw from '@lucide/svelte/icons/refresh-cw';
  import Wrench from '@lucide/svelte/icons/wrench';
  import Search from '@lucide/svelte/icons/search';
  import Save from '@lucide/svelte/icons/save';
  import Tv from '@lucide/svelte/icons/tv';
  import PlugZap from '@lucide/svelte/icons/plug-zap';
  import Wifi from '@lucide/svelte/icons/wifi';
  import Settings2 from '@lucide/svelte/icons/settings-2';
  import FolderTree from '@lucide/svelte/icons/folder-tree';
  import ShieldAlert from '@lucide/svelte/icons/shield-alert';
  import SlidersHorizontal from '@lucide/svelte/icons/sliders-horizontal';
  import Library from '@lucide/svelte/icons/library';
  import Star from '@lucide/svelte/icons/star';
  import Ban from '@lucide/svelte/icons/ban';
  import Webhook from '@lucide/svelte/icons/webhook';
  import Languages from '@lucide/svelte/icons/languages';
  import Gauge from '@lucide/svelte/icons/gauge';
  import ShieldCheck from '@lucide/svelte/icons/shield-check';
  import Button from '#lib/components/Button.svelte';
  import PageHeader from '#lib/components/PageHeader.svelte';
  import { api, subscribeEvents } from '#lib/api.js';
  import { toastError, toastSuccess } from '#lib/toast.js';
  import { debounce } from '#lib/debounce.js';
  import type { FullSettings, IntegrationProbeReport, PolicySettings, PrivacyStatus, QualityProfile, Status } from '#lib/types.js';
  import IntegrationsTab from './tabs/IntegrationsTab.svelte';
  import ProvidersTab from './tabs/ProvidersTab.svelte';
  import IndexersTab from './tabs/IndexersTab.svelte';
  import LibraryTab from './tabs/LibraryTab.svelte';
  import QualityTab from './tabs/QualityTab.svelte';
  import CustomFormatsTab from './tabs/CustomFormatsTab.svelte';
  import ReleaseFilteringTab from './tabs/ReleaseFilteringTab.svelte';
  import SubtitleProfilesTab from './tabs/SubtitleProfilesTab.svelte';
  import QueueTab from './tabs/QueueTab.svelte';
  import BlocklistTab from './tabs/BlocklistTab.svelte';
  import NotificationsTab from './tabs/NotificationsTab.svelte';
  import PrivacyTab from './tabs/PrivacyTab.svelte';
  import MediaPlayersTab from './tabs/MediaPlayersTab.svelte';
  import SpeedTestTab from './tabs/SpeedTestTab.svelte';
  import SystemTab from './tabs/SystemTab.svelte';

  type SettingsTab = 'integrations' | 'providers' | 'indexers' | 'queue' | 'library' | 'rules' | 'quality' | 'formats' | 'filtering' | 'subtitle-profiles' | 'notifications' | 'privacy' | 'media-players' | 'speed-test' | 'system';
  type TabDef = { id: SettingsTab; label: string; short: string; icon: typeof PlugZap };

  // Rail sections. `short` labels are shown when the rail collapses into a
  // compact grid on narrow screens.
  const tabGroups: { label: string; tabs: TabDef[] }[] = [
    { label: 'Sources', tabs: [
      { id: 'integrations',      label: 'Integrations',      short: 'Apps',      icon: PlugZap },
      { id: 'providers',         label: 'Providers',         short: 'Usenet',    icon: Wifi },
      { id: 'indexers',          label: 'Indexers',          short: 'Indexers',  icon: Search }
    ] },
    { label: 'Library', tabs: [
      { id: 'library',           label: 'Library',           short: 'Library',    icon: Library },
      { id: 'quality',           label: 'Quality',           short: 'Quality',   icon: SlidersHorizontal },
      { id: 'formats',           label: 'Custom Formats',    short: 'Formats',   icon: Star },
      { id: 'filtering',         label: 'Release Filtering', short: 'Filtering', icon: Ban },
      { id: 'subtitle-profiles', label: 'Subtitle Profiles', short: 'Subtitles', icon: Languages }
    ] },
    { label: 'Downloads', tabs: [
      { id: 'queue',             label: 'Queue',             short: 'Queue',     icon: Settings2 },
      { id: 'rules',             label: 'Blocklist',         short: 'Blocklist', icon: ShieldAlert }
    ] },
    { label: 'System', tabs: [
      { id: 'notifications',     label: 'Notifications',     short: 'Alerts',    icon: Webhook },
      { id: 'privacy',           label: 'Privacy Routing',   short: 'Privacy',   icon: ShieldCheck },
      { id: 'media-players',     label: 'Media Players',     short: 'Players',   icon: Tv },
      { id: 'speed-test',        label: 'Speed Test',        short: 'Speed',     icon: Gauge },
      { id: 'system',            label: 'System',            short: 'System',    icon: FolderTree }
    ] }
  ];
  const tabs: TabDef[] = tabGroups.flatMap((g) => g.tabs);

  let status: Status | null = null;
  let fullSettings: FullSettings | null = null;
  let draft: FullSettings | null = null;
  // JSON of the draft as last loaded or saved; the draft is dirty while it
  // differs. One save bar saves every changed section together.
  let draftBaseline = '';
  $: settingsDirty = !!draft && !!draftBaseline && JSON.stringify(draft) !== draftBaseline;

  // Secrets come back blank; a blank field on save keeps the stored value.
  function secretPlaceholder(key: string): string {
    return fullSettings?.secretsSet?.[key] ? 'Configured — leave blank to keep' : 'Not set';
  }

  function discardSettings() {
    if (fullSettings) {
      draft = withDefaults(fullSettings);
      draftBaseline = JSON.stringify(draft);
    }
  }
  let loading = true;
  let busy: Record<string, boolean> = {};
  // Reactive so templates re-render when `busy` changes; a plain function
  // reading it is not tracked in legacy mode and buttons never disabled.
  $: isBusy = (key: string): boolean => !!busy[key];
  function setBusy(key: string, value: boolean) {
    busy = { ...busy, [key]: value };
  }
  function anyBusy(): boolean {
    return Object.values(busy).some(Boolean);
  }
  let lastProbe: IntegrationProbeReport | null = null;
  let profiles: QualityProfile[] = [];
  let policySettings: PolicySettings | null = null;
  // Last policy state the server returned; background reloads only replace
  // policySettings while it still matches, so unsaved edits survive.
  let policyBaseline = '';
  let privacyStatus: PrivacyStatus | null = null;
  /** Enabled indexer names from NZBHydra2, for the exclusion-list picker. Empty when NZBHydra2 isn't reachable — the UI falls back to manual entry. */
  let knownIndexerNames: string[] = [];

  let lastCachePrune: { root: string; filesBefore: number; filesAfter: number; bytesBefore: number; bytesAfter: number; deletedFiles: number; deletedBytes: number; limitBytes: number } | null = null;
  let activeTab: SettingsTab = 'integrations';
  // Tabs opened so far. A tab mounts on first open and stays mounted
  // (hidden) afterwards, so its unsaved edits survive tab switches.
  let visited: Partial<Record<SettingsTab, true>> = {};
  // Bumped on every loadAll() so tabs with their own server data (quality
  // definitions) refresh alongside it.
  let refreshTick = 0;

  function readTabFromURL(): SettingsTab {
    if (typeof window === 'undefined') return 'integrations';
    const raw = new URL(window.location.href).searchParams.get('tab');
    // Tasks and Logs moved to their own pages; keep old links working.
    if (raw === 'tasks' || raw === 'logs') {
      void goto(`/${raw}`, { replace: true });
      return 'integrations';
    }
    return tabs.some((t) => t.id === raw) ? (raw as SettingsTab) : 'integrations';
  }

  function setActiveTab(tab: SettingsTab) {
    activeTab = tab;
    if (!visited[tab]) visited = { ...visited, [tab]: true };
    if (typeof window === 'undefined') return;
    setSearchParams({ tab });
  }

  // Fills fields older settings files may lack, so the form always has
  // something to bind to.
  function withDefaults(fs: FullSettings): FullSettings {
    const d = cloneSettings(fs);
    // Apply frontend defaults for fields that may be absent from older settings.json
    if (d && !d.indexer) {
      d.indexer = { tvRssSyncIntervalMinutes: 15, movieRssSyncIntervalMinutes: 30, minimumAgeMinutes: 0, retentionDays: 0, maximumSizeMB: 0, searchDelayMs: 2000, backgroundSearchWorkers: 12, releaseGraceHours: 12 };
    } else if (d?.indexer) {
      if (!d.indexer.backgroundSearchWorkers) {
        d.indexer.backgroundSearchWorkers = 12;
      }
      if (d.indexer.releaseGraceHours === undefined) {
        d.indexer.releaseGraceHours = 12;
      }
    }
    if (d && !d.jellyfin) {
      d.jellyfin = { url: '', apiKey: '' };
    }
    if (d && !d.notifications) {
      d.notifications = { discordWebhookUrl: '', genericWebhookUrl: '', onGrab: false, onAvailable: true, onFailed: false };
    }
    if (d && !d.privacy) {
      d.privacy = {
        mode: 'direct',
        socks5: { host: '', port: 1080, username: '', password: '', timeoutSeconds: 15 },
        wireguard: { configText: '', timeoutSeconds: 15 },
        excludedIndexers: [],
        syncNzbHydra2Proxy: false
      };
    } else if (d?.privacy) {
      if (!d.privacy.excludedIndexers) {
        // Older/partial settings.json (or an omitempty gap server-side) can
        // omit this array entirely -- treated as undefined/null here would
        // throw on the .join() call in the Privacy Routing tab.
        d.privacy.excludedIndexers = [];
      }
      if (d.privacy.syncNzbHydra2Proxy === undefined) {
        d.privacy.syncNzbHydra2Proxy = false;
      }
    }
    return d;
  }

  function cloneSettings(s: FullSettings): FullSettings {
    return JSON.parse(JSON.stringify(s));
  }

  async function loadAll() {
    loading = true;
    refreshTick += 1;
    try {
      const [s, pr, pol, fs] = await Promise.all([
        api.status(),
        api.listProfiles(),
        api.policies(),
        api.getSettings()
      ]);
      status = s;
      profiles = pr.profiles;
      if (!policySettings || JSON.stringify(policySettings) === policyBaseline) {
        policySettings = pol;
      }
      policyBaseline = JSON.stringify(pol);
      // loadAll() re-runs on every SSE message and 30s poll tick, not just on
      // an explicit refresh click. Overwriting `draft` unconditionally here
      // used to silently discard whatever the user was mid-editing in the
      // settings form the moment an unrelated background event fired (e.g.
      // a cache prune or someone else's library search completing). Only
      // replace `draft` when there's nothing unsaved to lose.
      fullSettings = fs;
      if (!settingsDirty) {
        draft = withDefaults(fs);
        draftBaseline = JSON.stringify(draft);
      }
      try {
        privacyStatus = await api.getPrivacyStatus();
      } catch {
        // Non-fatal -- the status panel just shows nothing until reachable.
      }
      try {
        const res = await api.listIndexerNames();
        knownIndexerNames = res.names;
      } catch {
        // Non-fatal -- the exclusion-list picker falls back to manual entry.
      }
    } catch (e) {
      toastError(errorMessage(e));
    } finally {
      loading = false;
    }
  }

  async function saveSettings() {
    if (!draft) return;
    setBusy('save-settings', true);
    try {
      const { secretsSet: _secretsSet, ...payload } = draft;
      const saved = await api.saveSettings(payload as FullSettings);
      fullSettings = saved;
      draft = withDefaults(saved);
      draftBaseline = JSON.stringify(draft);
      toastSuccess('Settings saved');
      api.getPrivacyStatus().then((s) => (privacyStatus = s)).catch(() => {});
    } catch (e) {
      toastError(errorMessage(e));
    } finally {
      setBusy('save-settings', false);
    }
  }

  async function probeIntegrations() {
    setBusy('probe-integrations', true);
    try {
      lastProbe = await api.probeIntegrations();
      const ok = lastProbe.results.filter((r) => r.ok).length;
      toastSuccess(`Probes: ${ok}/${lastProbe.results.length} OK`);
    } catch (e) {
      toastError(errorMessage(e));
    } finally {
      setBusy('probe-integrations', false);
    }
  }

  async function savePolicies() {
    if (!policySettings) return;
    setBusy('save-policies', true);
    try {
      policySettings = await api.savePolicies(policySettings);
      policyBaseline = JSON.stringify(policySettings);
      toastSuccess('Queue policy saved');
    } catch (e) {
      toastError(errorMessage(e));
    } finally {
      setBusy('save-policies', false);
    }
  }

  beforeNavigate((nav) => {
    if (settingsDirty && nav.to?.url.pathname !== '/settings' && !confirm('You have unsaved settings. Leave without saving?')) {
      nav.cancel();
    }
  });

  onMount(() => {
    const warnUnsaved = (e: BeforeUnloadEvent) => { if (settingsDirty) e.preventDefault(); };
    window.addEventListener('beforeunload', warnUnsaved);
    setActiveTab(readTabFromURL());
    void loadAll();
    const backgroundTaskToasts: Record<string, (e: Record<string, unknown>) => string> = {
      'library.fill_missing_episodes': (e) => `Fill Missing Episodes complete: processed ${e.showsProcessed} shows, created ${e.itemsCreated} new items`,
      'cache.prune': (e) => `Prune Block Cache complete: deleted ${e.deletedFiles} files`,
      'library.backfill_metadata': (e) => `Backfill Metadata complete: enriched ${e.enriched ?? 0}, failed ${e.failed ?? 0}, skipped ${e.skipped ?? 0}`,
      'library.push_library': (e) => `Push Library to Seerr complete: movies ${e.moviesPushed}, shows ${e.showsPushed}`,
      'library.search_upgrades': (e) => `Search Quality Upgrades complete: checked ${e.checked}, upgraded ${e.upgraded}, failed ${e.failed}`,
      'library.search_pending': (e) => `Backlog Search complete: processed ${e.processed}, searched ${e.searched}, selected ${e.selected}, failed ${e.failed}`,
      'library.republish_pending': (e) => `Republish Pending complete: processed ${e.processed}, republished ${e.republished}, failed ${e.failed}`,
      'library.reset_orphaned': (e) => `Reset Orphaned Available complete: found ${e.found}, reset ${e.reset}, failed ${e.failed}`,
      'health.check': (e) => `Symlink Health Check complete: checked ${e.checked}, healthy ${e.healthy}`,
      'queue.retry_failed': (e) => `Retry Failed Queue complete: retried ${e.retried ?? 0}, failed ${e.failed ?? 0}`,
      'requests.sync': (e) => `Sync Seerr Requests complete: seen ${e.seen ?? 0}, created ${e.created ?? 0}`
    };
    const debouncedLoadAll = debounce(() => void loadAll(), 500);
    const unsub = subscribeEvents((event) => {
      const kind = event?.kind as string | undefined;
      if (kind === 'cache.prune') {
        lastCachePrune = event as unknown as typeof lastCachePrune;
      }
      if (kind && backgroundTaskToasts[kind]) {
        toastSuccess(backgroundTaskToasts[kind](event as Record<string, unknown>));
      }
      if (!anyBusy()) debouncedLoadAll();
    });
    const timer = window.setInterval(() => {
      if (document.visibilityState === 'visible') void loadAll();
    }, 30000);
    return () => {
      window.removeEventListener('beforeunload', warnUnsaved);
      window.clearInterval(timer);
      unsub();
    };
  });
</script>

<svelte:head><title>Settings — Drakkar</title></svelte:head>

<PageHeader title="Settings" subtitle="Integrations, providers, queue policy, rules and system configuration.">
  <Button kind="secondary" on:click={loadAll} disabled={loading}>
    <RefreshCw size={16} />
    Refresh
  </Button>
  <Button kind="secondary" on:click={probeIntegrations} disabled={loading || isBusy('probe-integrations')}>
    <Wrench size={16} />
    Probe
  </Button>
</PageHeader>

<div class="settings-shell">
  <aside class="tab-rail" aria-label="Settings sections">
    {#each tabGroups as group}
      <div class="tab-group">
        <div class="tab-group-label">{group.label}</div>
        <div class="tab-group-items">
          {#each group.tabs as tab}
            <button class="tab-btn" class:active={activeTab === tab.id} aria-current={activeTab === tab.id ? 'page' : undefined} on:click={() => setActiveTab(tab.id)} type="button">
              <tab.icon size={15} />
              <span class="tab-label">{tab.label}</span>
              <span class="tab-label-short">{tab.short}</span>
            </button>
          {/each}
        </div>
      </div>
    {/each}
  </aside>

  <div class="tab-content">
    {#if visited['integrations']}
      <div class="tab-pane" class:active={activeTab === 'integrations'}>
        <IntegrationsTab bind:draft {secretPlaceholder} {lastProbe} />
      </div>
    {/if}
    {#if visited['providers']}
      <div class="tab-pane" class:active={activeTab === 'providers'}>
        <ProvidersTab bind:draft {secretPlaceholder} />
      </div>
    {/if}
    {#if visited['indexers']}
      <div class="tab-pane" class:active={activeTab === 'indexers'}>
        <IndexersTab bind:draft />
      </div>
    {/if}
    {#if visited['queue']}
      <div class="tab-pane" class:active={activeTab === 'queue'}>
        <QueueTab {draft} {status} bind:policySettings {savePolicies} {loading} {isBusy} />
      </div>
    {/if}
    {#if visited['library']}
      <div class="tab-pane" class:active={activeTab === 'library'}>
        <LibraryTab bind:draft {profiles} />
      </div>
    {/if}
    {#if visited['rules']}
      <div class="tab-pane" class:active={activeTab === 'rules'}>
        <BlocklistTab active={activeTab === 'rules'} bind:policySettings {savePolicies} {lastCachePrune} {loading} {isBusy} {setBusy} />
      </div>
    {/if}
    {#if visited['quality']}
      <div class="tab-pane" class:active={activeTab === 'quality'}>
        <QualityTab bind:profiles {loading} {refreshTick} />
      </div>
    {/if}
    {#if visited['formats']}
      <div class="tab-pane" class:active={activeTab === 'formats'}>
        <CustomFormatsTab />
      </div>
    {/if}
    {#if visited['filtering']}
      <div class="tab-pane" class:active={activeTab === 'filtering'}>
        <ReleaseFilteringTab />
      </div>
    {/if}
    {#if visited['subtitle-profiles']}
      <div class="tab-pane" class:active={activeTab === 'subtitle-profiles'}>
        <SubtitleProfilesTab />
      </div>
    {/if}
    {#if visited['notifications']}
      <div class="tab-pane" class:active={activeTab === 'notifications'}>
        <NotificationsTab bind:draft />
      </div>
    {/if}
    {#if visited['privacy']}
      <div class="tab-pane" class:active={activeTab === 'privacy'}>
        <PrivacyTab bind:draft {secretPlaceholder} {privacyStatus} {knownIndexerNames} {isBusy} {setBusy} />
      </div>
    {/if}
    {#if visited['media-players']}
      <div class="tab-pane" class:active={activeTab === 'media-players'}>
        <MediaPlayersTab bind:draft {secretPlaceholder} {settingsDirty} {isBusy} {setBusy} />
      </div>
    {/if}
    {#if visited['speed-test']}
      <div class="tab-pane" class:active={activeTab === 'speed-test'}>
        <SpeedTestTab {draft} {isBusy} {setBusy} />
      </div>
    {/if}
    {#if visited['system']}
      <div class="tab-pane" class:active={activeTab === 'system'}>
        <SystemTab {status} {privacyStatus} />
      </div>
    {/if}

    {#if settingsDirty}
      <div class="sticky bottom-20 z-10 mt-4 flex flex-wrap items-center justify-between gap-3 rounded-xl border border-primary/40 bg-card/95 px-4 py-3 shadow-lg backdrop-blur md:bottom-4" role="region" aria-label="Unsaved settings">
        <span class="text-sm font-medium">You have unsaved changes</span>
        <div class="flex gap-2">
          <Button kind="ghost" on:click={discardSettings} disabled={isBusy('save-settings')}>Discard</Button>
          <Button kind="primary" on:click={saveSettings} disabled={isBusy('save-settings')}>
            <Save size={15} /> {isBusy('save-settings') ? 'Saving…' : 'Save changes'}
          </Button>
        </div>
      </div>
    {/if}
  </div>
</div>

<style>
  /* shell */
  .settings-shell {
    display: grid;
    grid-template-columns: 220px minmax(0, 1fr);
    gap: 18px;
    align-items: start;
  }

  /* rail: labelled sections of tab buttons */
  .tab-rail { display: grid; gap: 14px; }
  .tab-group { display: grid; gap: 4px; }
  .tab-group-label {
    padding: 0 12px;
    color: var(--muted-foreground);
    font-size: 11px;
    font-weight: 600;
    letter-spacing: 0.12em;
    text-transform: uppercase;
  }
  .tab-group-items { display: grid; }
  .tab-label-short { display: none; }

  /* Every opened tab stays mounted; only the active one is laid out, and
     `contents` keeps its panels direct items of the .tab-content grid. */
  .tab-pane { display: none; }
  .tab-pane.active { display: contents; }

  /* responsive */
  @media (max-width: 1200px) {
    .settings-shell { grid-template-columns: 1fr; }
    .tab-rail { position: static; }
    .tab-group-items { grid-template-columns: repeat(auto-fill, minmax(170px, 1fr)); }
  }

  @media (max-width: 600px) {
    .tab-group-items { grid-template-columns: repeat(3, minmax(0, 1fr)); }
    .tab-btn { gap: 6px; padding: 8px; }
    .tab-label { display: none; }
    .tab-label-short { display: inline; }
  }
</style>
