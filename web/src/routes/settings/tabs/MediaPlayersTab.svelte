<script lang="ts">
  import { errorMessage } from '#lib/format.js';
  /** Media Players tab: Plex (with PIN sign-in) and Jellyfin, edited in the
   * page's shared settings draft. */
  import { onDestroy } from 'svelte';
  import RefreshCw from '@lucide/svelte/icons/refresh-cw';
  import Wrench from '@lucide/svelte/icons/wrench';
  import ExternalLink from '@lucide/svelte/icons/external-link';
  import Button from '#lib/components/Button.svelte';
  import Panel from '#lib/components/Panel.svelte';
  import { api } from '#lib/api.js';
  import { toastError, toastSuccess } from '#lib/toast.js';
  import type { FullSettings } from '#lib/types.js';
  import type { IsBusy, SetBusy } from './shared.js';

  export let draft: FullSettings | null;
  export let secretPlaceholder: (key: string) => string;
  /** Connection tests use saved settings, so they are disabled while dirty. */
  export let settingsDirty: boolean;
  export let isBusy: IsBusy;
  export let setBusy: SetBusy;

  // ── Plex OAuth state ────────────────────────────────────────────────────────
  type PlexPin = { pinId: number; code: string; authUrl: string };
  let plexPin: PlexPin | null = null;
  let plexPollInterval: number | undefined;

  async function startPlexOAuth() {
    try {
      const pin = await api.plexOauthStart();
      plexPin = pin;
      window.open(pin.authUrl, '_blank', 'noopener,noreferrer');
      window.clearInterval(plexPollInterval);
      plexPollInterval = window.setInterval(async () => {
        if (!plexPin) { window.clearInterval(plexPollInterval); return; }
        try {
          const result = await api.plexOauthPoll(plexPin.pinId);
          if (result.authorized && result.token) {
            window.clearInterval(plexPollInterval);
            plexPin = null;
            if (draft) { draft.plex.token = result.token; }
            toastSuccess('Plex token retrieved — save to apply');
          }
        } catch { /* retry next tick */ }
      }, 3000);
    } catch (e) { toastError(errorMessage(e)); }
  }

  function cancelPlexOAuth() {
    window.clearInterval(plexPollInterval);
    plexPin = null;
  }

  onDestroy(() => {
    if (typeof window !== 'undefined') window.clearInterval(plexPollInterval);
  });
</script>

{#if draft}
  <Panel title="Plex Media Server" subtitle="Drakkar triggers a library scan automatically after publishing new media.">
    <div class="form-grid">
      <label class="form-field">
        <span>Server URL</span>
        <input type="url" bind:value={draft.plex.url} placeholder="http://your-plex-server:32400" />
      </label>
      <label class="form-field">
        <span>X-Plex-Token</span>
        <div class="plex-token-row">
          <input type="password" bind:value={draft.plex.token} placeholder={secretPlaceholder('plex.token')} autocomplete="off" />
          {#if !plexPin}
            <Button kind="secondary" on:click={startPlexOAuth}>
              <ExternalLink size={14} /> Get token with Plex
            </Button>
          {:else}
            <div class="plex-oauth-status">
              <a href={plexPin.authUrl} target="_blank" rel="noopener noreferrer" class="plex-open-link">
                Open PIN {plexPin.code}
              </a>
              <span class="plex-oauth-hint">Waiting for approval…</span>
              <button type="button" class="plex-cancel-btn" on:click={cancelPlexOAuth}>Cancel</button>
            </div>
          {/if}
        </div>
      </label>
      <label class="form-field">
        <span>Section Key <small class="field-hint-inline">(leave empty to refresh all libraries)</small></span>
        <input type="text" bind:value={draft.plex.sectionKey} placeholder="1" />
      </label>
    </div>
    <div class="actions-row" style="margin-top:16px; gap:10px; justify-content:space-between">
      <div style="display:flex;gap:10px">
        <Button kind="secondary" title={settingsDirty ? 'Save your changes first: the test uses saved settings' : undefined} on:click={async () => {
          setBusy('plex-test', true);
          try {
            const r = await api.plexTest();
            if (r.ok) toastSuccess(`Plex connected: ${r.serverName} (${r.libraries?.length ?? 0} libraries)`);
            else toastError(r.error ?? 'Plex connection failed');
          } catch (e) { toastError(errorMessage(e)); }
          finally { setBusy('plex-test', false); }
        }} disabled={settingsDirty || isBusy('plex-test')}>
          <Wrench size={16} /> Test Connection
        </Button>
        <Button kind="secondary" on:click={async () => {
          setBusy('plex-refresh', true);
          try { await api.plexRefresh(); toastSuccess('Plex library scan triggered'); }
          catch (e) { toastError(errorMessage(e)); }
          finally { setBusy('plex-refresh', false); }
        }} disabled={isBusy('plex-refresh')}>
          <RefreshCw size={16} /> Refresh Libraries
        </Button>
      </div>
    </div>
  </Panel>

  <Panel title="Jellyfin" subtitle="Drakkar triggers a library scan automatically after publishing new media.">
    <div class="form-grid">
      <label class="form-field">
        <span>Server URL</span>
        <input type="url" bind:value={draft.jellyfin.url} placeholder="http://your-jellyfin-server:8096" />
      </label>
      <label class="form-field">
        <span>API Key</span>
        <input type="password" bind:value={draft.jellyfin.apiKey} placeholder={secretPlaceholder('jellyfin.apiKey')} autocomplete="off" />
      </label>
    </div>
    <div class="actions-row" style="margin-top:16px; gap:10px; justify-content:space-between">
      <div style="display:flex;gap:10px">
        <Button kind="secondary" title={settingsDirty ? 'Save your changes first: the test uses saved settings' : undefined} on:click={async () => {
          setBusy('jellyfin-test', true);
          try {
            const r = await api.jellyfinTest();
            if (r.ok) toastSuccess(`Jellyfin connected: ${r.serverName} v${r.version}`);
            else toastError(r.error ?? 'Jellyfin connection failed');
          } catch (e) { toastError(errorMessage(e)); }
          finally { setBusy('jellyfin-test', false); }
        }} disabled={settingsDirty || isBusy('jellyfin-test')}>
          <Wrench size={16} /> Test Connection
        </Button>
        <Button kind="secondary" on:click={async () => {
          setBusy('jellyfin-refresh', true);
          try { await api.jellyfinRefresh(); toastSuccess('Jellyfin library scan triggered'); }
          catch (e) { toastError(errorMessage(e)); }
          finally { setBusy('jellyfin-refresh', false); }
        }} disabled={isBusy('jellyfin-refresh')}>
          <RefreshCw size={16} /> Refresh Libraries
        </Button>
      </div>
    </div>
  </Panel>
{:else}
  <div class="empty">Loading settings…</div>
{/if}

<style>
  .empty { color: var(--muted-foreground); padding: 12px 0; }

  .plex-token-row input { flex: 1; }
  .plex-oauth-status { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; }
  .plex-open-link { display: inline-flex; align-items: center; gap: 6px; height: 36px; padding: 0 14px; border-radius: 12px; border: 1px solid var(--primary); background: var(--primary); color: var(--primary-foreground); font-size: 13px; font-weight: 600; text-decoration: none; }
  .plex-oauth-hint { font-size: 12px; color: var(--muted-foreground); }
  .plex-cancel-btn { height: 36px; padding: 0 12px; border-radius: 12px; border: 1px solid hsl(0 0% 100% / 0.08); background: transparent; color: var(--muted-foreground); font-size: 12px; cursor: pointer; }
  .plex-cancel-btn:hover { background: hsl(0 0% 100% / 0.08); }

  /* restored: still used by this tab */
  .actions-row { display: flex; justify-content: flex-end; margin-top: 14px; }
  .plex-token-row { display: flex; gap: 10px; align-items: center; }
</style>
