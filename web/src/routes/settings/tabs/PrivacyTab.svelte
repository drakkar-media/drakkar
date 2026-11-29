<script lang="ts">
  import { errorMessage } from '#lib/format.js';
  /** Privacy Routing tab: direct / SOCKS5 / WireGuard routing for Usenet and
   * indexer traffic, edited in the page's shared settings draft. */
  import Wrench from '@lucide/svelte/icons/wrench';
  import Upload from '@lucide/svelte/icons/upload';
  import Button from '#lib/components/Button.svelte';
  import Panel from '#lib/components/Panel.svelte';
  import StatusPill from '#lib/components/StatusPill.svelte';
  import { api } from '#lib/api.js';
  import { toastError, toastSuccess } from '#lib/toast.js';
  import type { FullSettings, PrivacyStatus } from '#lib/types.js';
  import { profileToggle, type IsBusy, type SetBusy } from './shared.js';

  export let draft: FullSettings | null;
  export let secretPlaceholder: (key: string) => string;
  export let privacyStatus: PrivacyStatus | null;
  /** Enabled indexer names from NZBHydra2, for the exclusion-list picker. Empty when NZBHydra2 isn't reachable — the UI falls back to manual entry. */
  export let knownIndexerNames: string[];
  export let isBusy: IsBusy;
  export let setBusy: SetBusy;

  let privacyTestResult: { ok: boolean; error?: string } | null = null;
  let wireguardImportOpen = false;
  let wireguardImportText = '';
  let manualExcludedIndexer = '';
</script>

{#if draft}
<Panel title="Privacy Routing" subtitle="Routes only Usenet and NZB indexer traffic. Plex/Jellyfin/metadata/local traffic always stays direct.">
  <div class="field">
    <div class="field-label">Routing Mode</div>
    <div class="flags-grid">
      <label class="flag-row">
        <input type="radio" name="privacy-mode" value="direct" bind:group={draft.privacy.mode} />
        <div><strong>Direct</strong><span>Usenet and indexer traffic use the normal network connection. No configuration required.</span></div>
      </label>
      <label class="flag-row">
        <input type="radio" name="privacy-mode" value="socks5" bind:group={draft.privacy.mode} />
        <div><strong>SOCKS5 Proxy</strong><span>Route through a SOCKS5 proxy. Never falls back to Direct if the proxy is unreachable.</span></div>
      </label>
      <label class="flag-row">
        <input type="radio" name="privacy-mode" value="wireguard" bind:group={draft.privacy.mode} />
        <div><strong>WireGuard VPN</strong><span>A WireGuard tunnel inside Drakkar (the container needs NET_ADMIN and /dev/net/tun). Only Usenet and indexer connections use it; never falls back to Direct. NZBHydra2's own indexer searches are not routed in this mode.</span></div>
      </label>
    </div>
    <p class="field-hint">Applies immediately after Save — no restart required.</p>
  </div>

  {#if draft.privacy.mode === 'socks5'}
    <div class="divider"></div>
    <div class="form-grid">
      <label class="form-field">
        <span>Host</span>
        <input type="text" bind:value={draft.privacy.socks5.host} placeholder="127.0.0.1" />
      </label>
      <label class="form-field">
        <span>Port</span>
        <input type="number" min="1" max="65535" bind:value={draft.privacy.socks5.port} />
      </label>
      <label class="form-field">
        <span>Username <small class="field-hint-inline">(optional)</small></span>
        <input type="text" bind:value={draft.privacy.socks5.username} autocomplete="off" />
      </label>
      <label class="form-field">
        <span>Password <small class="field-hint-inline">(leave blank to keep existing)</small></span>
        <input type="password" bind:value={draft.privacy.socks5.password} placeholder={secretPlaceholder('privacy.socks5.password')} autocomplete="off" />
      </label>
      <label class="form-field">
        <span>Timeout (seconds)</span>
        <input type="number" min="1" bind:value={draft.privacy.socks5.timeoutSeconds} />
      </label>
    </div>
    <div class="flags-grid" style="margin-top:12px">
      <label class="flag-row">
        <input type="checkbox" bind:checked={draft.privacy.syncNzbHydra2Proxy} />
        <div>
          <strong>Sync NZBHydra2 proxy settings</strong>
          <span>
            Push this SOCKS5 config into NZBHydra2's own proxy settings on save, so its own
            outbound indexer traffic is routed too — Drakkar can't route NZBHydra2's traffic
            itself, since it's a separate process with its own networking. Unchecking this
            clears NZBHydra2's proxy back to none.
          </span>
        </div>
      </label>
    </div>
  {/if}

  {#if draft.privacy.mode === 'wireguard'}
    <div class="divider"></div>
    {#if privacyStatus?.wireguard}
      <div class="field">
        <div class="field-label">Current Configuration</div>
        <div class="wg-summary-grid">
          {#if privacyStatus.wireguard.interfaceAddress?.length}<div><strong>Interface Address</strong><span class="mono">{privacyStatus.wireguard.interfaceAddress.join(', ')}</span></div>{/if}
          {#if privacyStatus.wireguard.endpoint}<div><strong>Endpoint</strong><span class="mono">{privacyStatus.wireguard.endpoint}</span></div>{/if}
          {#if privacyStatus.wireguard.allowedIps?.length}<div><strong>Allowed IPs</strong><span class="mono">{privacyStatus.wireguard.allowedIps.join(', ')}</span></div>{/if}
          {#if privacyStatus.wireguard.dns?.length}<div><strong>DNS</strong><span class="mono">{privacyStatus.wireguard.dns.join(', ')}</span></div>{/if}
          {#if privacyStatus.wireguard.persistentKeepalive}<div><strong>Keepalive</strong><span class="mono">{privacyStatus.wireguard.persistentKeepalive}s</span></div>{/if}
        </div>
        <p class="field-hint">PrivateKey/PresharedKey are never shown or sent back to the browser.</p>
      </div>
      <div class="divider"></div>
    {/if}
    <!--
      The imported .conf text is staged into `draft.privacy.wireguard.configText`
      only — it is never sent to the backend by this control. It becomes active
      only after the user hits the page-level Save button, consistent with the
      draft/fullSettings pattern documented at the top of this file.
    -->
    <div class="field">
      <label class="field-label" for="wg-import">Import Configuration</label>
      {#if !wireguardImportOpen}
        <div class="actions-row">
          <Button kind="ghost" on:click={() => { wireguardImportOpen = true; wireguardImportText = ''; }}>
            <Upload size={14} /> Paste / Upload .conf
          </Button>
          {#if privacyStatus?.wireguard}<span class="field-hint-inline">A configuration is already saved. Import a new one to replace it.</span>{/if}
        </div>
      {:else}
        <textarea id="wg-import" class="settings-import-textarea" bind:value={wireguardImportText} rows={10}
          placeholder={"[Interface]\nPrivateKey = ...\nAddress = 10.x.x.x/32\nDNS = ...\n\n[Peer]\nPublicKey = ...\nAllowedIPs = 0.0.0.0/0, ::/0\nEndpoint = vpn.example.com:51820\nPersistentKeepalive = 25"}></textarea>
        <input type="file" accept=".conf,text/plain" on:change={async (e) => {
          const file = (e.currentTarget as HTMLInputElement).files?.[0];
          if (file) wireguardImportText = await file.text();
        }} />
        <div class="editor-actions" style="margin-top:10px">
          <Button kind="ghost" on:click={() => { wireguardImportOpen = false; wireguardImportText = ''; }}>Cancel</Button>
          <Button kind="primary" on:click={() => {
            if (!draft || !wireguardImportText.trim()) return;
            draft.privacy.wireguard.configText = wireguardImportText;
            wireguardImportOpen = false;
            wireguardImportText = '';
            toastSuccess('WireGuard configuration staged — click Save to apply');
          }} disabled={!wireguardImportText.trim()}>Use This Configuration</Button>
        </div>
      {/if}
    </div>
    <div class="field">
      <label class="field-label" for="wg-timeout">Connection Timeout (seconds)</label>
      <input id="wg-timeout" type="number" min="1" bind:value={draft.privacy.wireguard.timeoutSeconds} style="max-width:120px" />
    </div>
  {/if}

  {#if draft.privacy.mode !== 'direct'}
    <div class="divider"></div>
    <div class="field">
      <div class="actions-row" style="gap:10px">
        <Button kind="secondary" on:click={async () => {
          setBusy('privacy-test', true);
          privacyTestResult = null;
          try {
            const r = await api.testPrivacyConnection({
              mode: draft!.privacy.mode,
              socks5: draft!.privacy.socks5,
              wireguard: { configText: draft!.privacy.wireguard.configText, timeoutSeconds: draft!.privacy.wireguard.timeoutSeconds }
            });
            privacyTestResult = r;
            if (r.ok) toastSuccess('Privacy route reachable');
            else toastError(r.error ?? 'Privacy route test failed');
          } catch (e) { toastError(errorMessage(e)); }
          finally { setBusy('privacy-test', false); }
        }} disabled={isBusy('privacy-test')}>
          <Wrench size={16} /> Test Connection
        </Button>
        {#if privacyTestResult}
          <StatusPill tone={privacyTestResult.ok ? 'ok' : 'danger'}>{privacyTestResult.ok ? 'Reachable' : 'Unreachable'}</StatusPill>
        {/if}
        {#if privacyStatus}
          <StatusPill tone={privacyStatus.mode === 'direct' ? 'neutral' : privacyStatus.status === 'error' ? 'danger' : privacyStatus.status === 'connected' ? 'ok' : 'warn'}>
            {privacyStatus.mode} — {privacyStatus.status}
          </StatusPill>
          {#if privacyStatus.lastHandshake}
            <span class="field-hint-inline">last handshake {new Date(privacyStatus.lastHandshake).toLocaleTimeString()}</span>
          {/if}
        {/if}
      </div>
      {#if privacyStatus?.status === 'error' && privacyStatus.error}
        <p class="field-hint text-status-failed">Route unavailable — Usenet and indexer traffic is blocked (never sent direct) until this is fixed: {privacyStatus.error}</p>
      {/if}
    </div>
  {/if}

  <div class="divider"></div>
  <!--
    Indexer names must match whatever string the search result reports
    for "indexer" (not a stable ID). Toggled from NZBHydra2's own
    enabled-indexer list when reachable; always also allows adding a
    name manually (NZBHydra2 unreachable, or a name that doesn't match
    exactly). Like every other field on this page, only takes effect
    once Save writes the draft back.
  -->
  <div class="field">
    <div class="field-label">Indexers Excluded From Privacy Routing</div>
    {#if knownIndexerNames.length > 0}
      <div class="flags-grid">
        {#each knownIndexerNames as name}
          <button type="button" class="chip" class:on={(draft.privacy.excludedIndexers ?? []).includes(name)}
            on:click={() => { if (draft) draft.privacy.excludedIndexers = profileToggle(draft.privacy.excludedIndexers ?? [], name); }}>
            {name}
          </button>
        {/each}
      </div>
    {:else}
      <p class="field-hint">NZBHydra2's indexer list isn't available (not configured or unreachable) — add names manually below.</p>
    {/if}
    <div class="actions-row" style="margin-top:10px">
      <input type="text" bind:value={manualExcludedIndexer} placeholder="Add an indexer name manually"
        on:keydown={(e) => {
          if (e.key !== 'Enter' || !draft) return;
          e.preventDefault();
          const name = manualExcludedIndexer.trim();
          if (!name) return;
          if (!(draft.privacy.excludedIndexers ?? []).includes(name)) {
            draft.privacy.excludedIndexers = [...(draft.privacy.excludedIndexers ?? []), name];
          }
          manualExcludedIndexer = '';
        }} />
      <Button kind="ghost" on:click={() => {
        if (!draft) return;
        const name = manualExcludedIndexer.trim();
        if (!name) return;
        if (!(draft.privacy.excludedIndexers ?? []).includes(name)) {
          draft.privacy.excludedIndexers = [...(draft.privacy.excludedIndexers ?? []), name];
        }
        manualExcludedIndexer = '';
      }}>Add</Button>
    </div>
    {#if (draft.privacy.excludedIndexers ?? []).some(n => !knownIndexerNames.includes(n))}
      <div class="flags-grid" style="margin-top:8px">
        {#each draft.privacy.excludedIndexers.filter(n => !knownIndexerNames.includes(n)) as name}
          <button type="button" class="chip on"
            on:click={() => { if (draft) draft.privacy.excludedIndexers = profileToggle(draft.privacy.excludedIndexers ?? [], name); }}>
            {name} ✕
          </button>
        {/each}
      </div>
    {/if}
    <p class="field-hint">NZB downloads from these indexers always use a direct connection, regardless of the routing mode above — useful for a private/trusted indexer.</p>
  </div>

</Panel>
{/if}

<style>
  .chip { padding: 5px 12px; border-radius: 10px; border: 1px solid hsl(0 0% 100% / 0.08); background: hsl(0 0% 100% / 0.04); color: var(--muted-foreground); font-size: 12px; font-family: 'JetBrains Mono', monospace; cursor: pointer; transition: all 0.12s; }
  .chip.on { background: var(--primary); border-color: var(--primary); color: var(--primary-foreground); }
  .chip:not(.on):hover { background: hsl(0 0% 100% / 0.08); color: var(--foreground); }
  .flags-grid { display: grid; gap: 10px; }
  .flag-row { display: flex; align-items: flex-start; gap: 12px; padding: 12px 14px; border-radius: 12px; border: 1px solid hsl(0 0% 100% / 0.06); background: hsl(0 0% 100% / 0.03); cursor: pointer; }
  .flag-row input[type=checkbox] { width: 16px; height: 16px; flex-shrink: 0; margin-top: 2px; accent-color: var(--primary); cursor: pointer; }
  .flag-row strong { display: block; font-size: 13px; margin-bottom: 2px; }
  .flag-row span { display: block; font-size: 12px; color: var(--muted-foreground); }
  .wg-summary-grid { display: grid; grid-template-columns: 1fr 1fr; gap: 10px; }
  .wg-summary-grid > div { padding: 10px 14px; border-radius: 12px; border: 1px solid hsl(0 0% 100% / 0.06); background: hsl(0 0% 100% / 0.03); min-width: 0; }
  .wg-summary-grid > div strong { display: block; font-size: 11px; margin-bottom: 4px; color: var(--muted-foreground); text-transform: uppercase; letter-spacing: 0.04em; }
  .wg-summary-grid > div span { display: block; font-size: 13px; word-break: break-all; }
  .editor-actions { display: flex; justify-content: flex-end; gap: 10px; margin-top: 6px; }

  /* restored: still used by this tab */
  .actions-row { display: flex; justify-content: flex-end; margin-top: 14px; }
  .mono { font-family: 'JetBrains Mono', monospace; }
</style>
