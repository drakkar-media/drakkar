<script lang="ts">
  import { errorMessage } from '#lib/format.js';
  /** Integrations tab: NZBHydra2, Seerr (plus webhook setup), metadata keys,
   * subtitle providers, the disabled SABnzbd endpoint, and probe results.
   * Every field binds to the page's shared settings draft. */
  import Settings2 from '@lucide/svelte/icons/settings-2';
  import Copy from '@lucide/svelte/icons/copy';
  import Check from '@lucide/svelte/icons/check';
  import Webhook from '@lucide/svelte/icons/webhook';
  import Panel from '#lib/components/Panel.svelte';
  import StatusPill from '#lib/components/StatusPill.svelte';
  import { api } from '#lib/api.js';
  import { toastError } from '#lib/toast.js';
  import { copyToClipboard } from '#lib/clipboard.js';
  import type { FullSettings, IntegrationProbeReport } from '#lib/types.js';

  export let draft: FullSettings | null;
  export let secretPlaceholder: (key: string) => string;
  export let lastProbe: IntegrationProbeReport | null;

  // ── Seerr webhook ───────────────────────────────────────────────────────────
  let webhookCopied = false;
  let webhookTokenCopied = false;
  let webhookToken: string | null = null;
  let webhookTokenCreating = false;
  $: webhookUrl = (typeof window !== 'undefined' ? window.location.origin : '') + '/api/webhooks/seerr';

  async function copyWebhookUrl() {
    try {
      await copyToClipboard(webhookUrl);
      webhookCopied = true;
      setTimeout(() => { webhookCopied = false; }, 2000);
    } catch (e) {
      toastError(errorMessage(e));
    }
  }

  async function createWebhookToken() {
    webhookTokenCreating = true;
    try {
      const result = await api.createApiToken('seerr-webhook');
      webhookToken = result.token;
    } catch (e) {
      toastError(errorMessage(e));
    } finally {
      webhookTokenCreating = false;
    }
  }

  async function copyWebhookToken() {
    if (!webhookToken) return;
    try {
      await copyToClipboard(webhookToken);
      webhookTokenCopied = true;
      setTimeout(() => { webhookTokenCopied = false; }, 2000);
    } catch (e) {
      toastError(errorMessage(e));
    }
  }

  type SABCopyField =
    | 'host'
    | 'port'
    | 'url-base'
    | 'radarr-root'
    | 'sonarr-root'
    | 'docker-volume';
  let sabCopiedField: SABCopyField | null = null;
  $: sabHost = typeof window !== 'undefined' ? window.location.hostname : '';
  $: sabPort = typeof window !== 'undefined'
    ? window.location.port || (window.location.protocol === 'https:' ? '443' : '80')
    : '';
  const sabURLBase = '/sabnzbd';
  const sabRadarrRootFolder = '/mnt/drakkar/media/movies';
  const sabSonarrRootFolder = '/mnt/drakkar/media/tv';
  const sabDockerVolume = '- /mnt/drakkar:/mnt/drakkar:rslave';

  async function copySABField(field: SABCopyField, value: string) {
    try {
      await copyToClipboard(value);
      sabCopiedField = field;
      setTimeout(() => {
        if (sabCopiedField === field) sabCopiedField = null;
      }, 2000);
    } catch (e) {
      toastError(errorMessage(e));
    }
  }
</script>

{#if draft}
  <div class="grid-2 integration-pair">
    <Panel title="NZBHydra2" subtitle="Newznab aggregator for NZB indexing.">
      <div class="form-grid">
        <label class="form-field">
          <span>URL</span>
          <input type="url" bind:value={draft.nzbhydra2.url} placeholder="http://nzbhydra2:5076" />
        </label>
        <label class="form-field">
          <span>API Key</span>
          <input type="password" bind:value={draft.nzbhydra2.apiKey} placeholder={secretPlaceholder('nzbhydra2.apiKey')} autocomplete="off" />
        </label>
        <label class="form-field">
          <span>Search Cache TTL (s)</span>
          <input type="number" bind:value={draft.nzbhydra2.searchCacheTtlSeconds} min="0" placeholder="0" />
          <small class="field-hint">How long identical searches reuse results. 0 = no caching.</small>
        </label>
        <label class="form-field">
          <span>Feed Cache TTL (s)</span>
          <input type="number" bind:value={draft.nzbhydra2.feedCacheTtlSeconds} min="0" placeholder="0" />
          <small class="field-hint">How long RSS feed results are reused. 0 = no caching.</small>
        </label>
        <label class="form-field">
          <span>Feed Max Results</span>
          <input type="number" bind:value={draft.nzbhydra2.feedMaxResults} min="0" placeholder="1200" />
          <small class="field-hint">Results read per RSS pass. 0 = default (1200).</small>
        </label>
      </div>
    </Panel>

    <Panel title="Seerr" subtitle="Request management.">
      <div class="form-grid">
        <label class="form-field">
          <span>URL</span>
          <input type="url" bind:value={draft.seerr.url} placeholder="http://seerr:5055" />
        </label>
        <label class="form-field">
          <span>API Key</span>
          <input type="password" bind:value={draft.seerr.apiKey} placeholder={secretPlaceholder('seerr.apiKey')} autocomplete="off" />
        </label>
      </div>

      <div class="webhook-setup">
        <div class="webhook-setup__header">
          <Webhook size={15} />
          <span>Webhook setup</span>
        </div>
        <p class="webhook-setup__desc">
          Configure a webhook in Seerr so Drakkar receives instant notifications when requests
          are approved — without waiting for the next 10-minute sync.
        </p>
        <ol class="webhook-setup__steps">
          <li>In Seerr, go to <strong>Settings → Notifications → Webhook</strong></li>
          <li>Enable the webhook and paste the URL below</li>
          <li>
            Under <strong>Notification Types</strong>, enable at minimum:<br />
            <code>Request Approved</code>, <code>Request Auto-Approved</code>
          </li>
          <li>Leave <strong>JSON Payload</strong> at its default (Seerr standard format)</li>
          <li>
            <strong>Required:</strong> generate a Bearer token below and add it as an
            <code>Authorization</code> header (<code>Bearer &lt;token&gt;</code>) in Seerr's
            webhook settings — Drakkar now rejects any webhook call without a valid token
          </li>
          <li>Save and use <strong>Test</strong> to verify the connection</li>
        </ol>
        <div class="webhook-url-row">
          <code class="webhook-url">{webhookUrl}</code>
          <button class="copy-btn" on:click={copyWebhookUrl} title="Copy webhook URL">
            {#if webhookCopied}
              <Check size={14} />
            {:else}
              <Copy size={14} />
            {/if}
          </button>
        </div>
        <div class="webhook-token-section">
          <div class="webhook-token-label">Bearer token (required)</div>
          {#if webhookToken}
            <p class="webhook-token-hint">Copy this token now — it will not be shown again.</p>
            <div class="webhook-url-row">
              <code class="webhook-url">{webhookToken}</code>
              <button class="copy-btn" on:click={copyWebhookToken} title="Copy token">
                {#if webhookTokenCopied}<Check size={14} />{:else}<Copy size={14} />{/if}
              </button>
            </div>
          {:else}
            <button class="copy-btn copy-btn--generate" on:click={createWebhookToken} disabled={webhookTokenCreating}>
              {webhookTokenCreating ? 'Generating…' : 'Generate API Token'}
            </button>
          {/if}
        </div>
      </div>
    </Panel>
  </div>

  <div class="grid-2 integration-pair">
    <Panel title="Metadata" subtitle="TMDB and TVDB API keys for titles, artwork and air dates.">
      <div class="form-grid">
        <label class="form-field">
          <span>TMDB API Key</span>
          <input type="password" bind:value={draft.metadata.tmdb.apiKey} placeholder={secretPlaceholder('metadata.tmdb.apiKey')} autocomplete="off" />
        </label>
        <label class="form-field">
          <span>TVDB API Key</span>
          <input type="password" bind:value={draft.metadata.tvdb.apiKey} placeholder={secretPlaceholder('metadata.tvdb.apiKey')} autocomplete="off" />
        </label>
      </div>
    </Panel>

    <Panel title="Subtitles" subtitle="Subtitle provider credentials and language preferences.">
      <div class="form-grid">
        <label class="form-field form-field--toggle">
          <span>Enabled</span>
          <input type="checkbox" bind:checked={draft.subtitles.enabled} />
        </label>
        <label class="form-field">
          <span>Languages (comma-separated)</span>
          <input
            type="text"
            value={draft.subtitles.languages.join(', ')}
            on:change={(e) => {
              if (!draft) return;
              draft.subtitles.languages = (e.currentTarget as HTMLInputElement).value
                .split(',').map(l => l.trim()).filter(Boolean);
            }}
            placeholder="en, nl"
          />
        </label>
      </div>
      {#each Object.entries(draft.subtitles.providers ?? {}) as [name, p]}
        <div class="sub-provider">
          <div class="sub-provider-head">
            <strong>{name}</strong>
            <label class="toggle-label">
              <input type="checkbox" bind:checked={draft.subtitles.providers[name].enabled} />
              <span>enabled</span>
            </label>
          </div>
          <div class="form-grid form-grid--compact">
            <label class="form-field">
              <span>API Key</span>
              <input type="password" bind:value={draft.subtitles.providers[name].apiKey} placeholder={secretPlaceholder(`subtitles.providers.${name}.apiKey`)} autocomplete="off" />
            </label>
            {#if name !== 'subdl'}
            <label class="form-field">
              <span>Username</span>
              <input type="text" bind:value={draft.subtitles.providers[name].username} />
            </label>
            <label class="form-field">
              <span>Password</span>
              <input type="password" bind:value={draft.subtitles.providers[name].password} placeholder={secretPlaceholder(`subtitles.providers.${name}.password`)} autocomplete="off" />
            </label>
            {/if}
          </div>
        </div>
      {/each}
    </Panel>
  </div>

  <div class="grid-2 integration-pair">
    <Panel title="SABnzbd API" subtitle="Optional download-client access for Sonarr and Radarr.">
      <div class="sab-api-head">
        <strong>SABnzbd-compatible endpoint</strong>
        <label class="toggle-label">
          <input id="sabnzbd-enabled" type="checkbox" disabled />
          <span>disabled</span>
        </label>
      </div>
      <div class="webhook-setup">
        <div class="webhook-setup__header">
          <Settings2 size={15} />
          <span>Sonarr / Radarr setup (disabled)</span>
        </div>
        <p class="webhook-setup__desc">
          SABnzbd access remains unavailable until Servarr ownership and zero-copy import behavior are finalized.
          Setup values below are retained for later use.
        </p>
        <ol class="webhook-setup__steps">
          <li>The endpoint cannot be enabled in this release</li>
          <li>In Sonarr or Radarr, go to <strong>Settings → Download Clients</strong> and add <strong>SABnzbd</strong></li>
          <li>Copy <strong>Host</strong> and <strong>Port</strong> below; enable SSL when Drakkar uses HTTPS</li>
          <li>Enable <strong>Advanced</strong> to reveal <strong>URL Base</strong>, then copy the value below</li>
          <li>Use category <code>tv</code> for Sonarr or <code>movies</code> for Radarr</li>
          <li>Token generation and client access remain locked while this integration is disabled</li>
          <li>Under <strong>Settings → Media Management → Root Folders</strong>, add the matching library path below</li>
          <li>For same-host Docker Compose, add the volume entry below to both services and recreate their containers</li>
        </ol>
        <div class="sab-copy-fields">
          <div class="sab-copy-field">
            <label class="webhook-token-label" for="sab-host">Host</label>
            <div class="webhook-url-row">
              <input id="sab-host" class="webhook-url sab-copy-input" type="text" value={sabHost} readonly />
              <button class="copy-btn" on:click={() => copySABField('host', sabHost)} title="Copy SABnzbd host">
                {#if sabCopiedField === 'host'}<Check size={14} />{:else}<Copy size={14} />{/if}
              </button>
            </div>
          </div>
          <div class="sab-copy-field">
            <label class="webhook-token-label" for="sab-port">Port</label>
            <div class="webhook-url-row">
              <input id="sab-port" class="webhook-url sab-copy-input" type="text" value={sabPort} readonly />
              <button class="copy-btn" on:click={() => copySABField('port', sabPort)} title="Copy SABnzbd port">
                {#if sabCopiedField === 'port'}<Check size={14} />{:else}<Copy size={14} />{/if}
              </button>
            </div>
          </div>
          <div class="sab-copy-field">
            <label class="webhook-token-label" for="sab-url-base">URL Base</label>
            <div class="webhook-url-row">
              <input id="sab-url-base" class="webhook-url sab-copy-input" type="text" value={sabURLBase} readonly />
              <button class="copy-btn" on:click={() => copySABField('url-base', sabURLBase)} title="Copy SABnzbd URL Base">
                {#if sabCopiedField === 'url-base'}<Check size={14} />{:else}<Copy size={14} />{/if}
              </button>
            </div>
          </div>
        </div>
        <div class="webhook-token-section">
          <div class="webhook-token-label">API token (required)</div>
          <button class="copy-btn copy-btn--generate" disabled title="SABnzbd API is unavailable">
            Generate API Token
          </button>
        </div>
        <div class="webhook-token-section">
          <div class="webhook-token-label">Media Manager Root Folders</div>
          <p class="webhook-setup__desc">
            Root Folders are library destinations, not SABnzbd completed-download paths. Add the matching path in
            <strong>Settings → Media Management → Root Folders</strong>.
          </p>
          <div class="sab-copy-fields">
            <div class="sab-copy-field">
              <label class="webhook-token-label" for="sab-radarr-root">Radarr Root Folder</label>
              <div class="webhook-url-row">
                <input id="sab-radarr-root" class="webhook-url sab-copy-input" type="text" value={sabRadarrRootFolder} readonly />
                <button class="copy-btn" on:click={() => copySABField('radarr-root', sabRadarrRootFolder)} title="Copy Radarr root folder">
                  {#if sabCopiedField === 'radarr-root'}<Check size={14} />{:else}<Copy size={14} />{/if}
                </button>
              </div>
            </div>
            <div class="sab-copy-field">
              <label class="webhook-token-label" for="sab-sonarr-root">Sonarr Root Folder</label>
              <div class="webhook-url-row">
                <input id="sab-sonarr-root" class="webhook-url sab-copy-input" type="text" value={sabSonarrRootFolder} readonly />
                <button class="copy-btn" on:click={() => copySABField('sonarr-root', sabSonarrRootFolder)} title="Copy Sonarr root folder">
                  {#if sabCopiedField === 'sonarr-root'}<Check size={14} />{:else}<Copy size={14} />{/if}
                </button>
              </div>
            </div>
          </div>
        </div>
        <div class="webhook-token-section">
          <div class="webhook-token-label">Docker Compose Volume</div>
          <p class="webhook-setup__desc">
            On the same Docker host, add this entry under <code>volumes:</code> for both Sonarr and Radarr.
            Keeping the same container path exposes the library folders and absolute FUSE symlink targets.
          </p>
          <div class="sab-copy-field">
            <label class="webhook-token-label" for="sab-docker-volume">Volume entry (both services)</label>
            <div class="webhook-url-row">
              <input id="sab-docker-volume" class="webhook-url sab-copy-input" type="text" value={sabDockerVolume} readonly />
              <button class="copy-btn" on:click={() => copySABField('docker-volume', sabDockerVolume)} title="Copy Docker Compose volume">
                {#if sabCopiedField === 'docker-volume'}<Check size={14} />{:else}<Copy size={14} />{/if}
              </button>
            </div>
          </div>
          <p class="sab-path-note">
            <code>rslave</code> lets FUSE mount changes propagate into each container without propagating container mounts back to the host.
            Ensure the Sonarr/Radarr user can write its media folder and traverse the FUSE path.
          </p>
        </div>
      </div>
    </Panel>

  </div>

{:else}
  <div class="empty">Loading settings…</div>
{/if}

<Panel title="Integration Probes" subtitle="Live reachability and auth checks. Click Probe above to run.">
  {#if lastProbe && lastProbe.results.length > 0}
    <div class="int-list">
      {#each lastProbe.results as item}
        <div class="int-row">
          <div class="int-info">
            <strong>{item.name}</strong>
            <span>{item.detail}</span>
          </div>
          <StatusPill tone={item.ok ? 'ok' : 'danger'}>
            {item.ok ? `${item.durationMs} ms` : 'failed'}
          </StatusPill>
        </div>
      {/each}
    </div>
  {:else}
    <div class="empty">No probe results yet. Click Probe above.</div>
  {/if}
</Panel>

<style>
  .sub-provider-head {
    display: flex;
    justify-content: space-between;
    align-items: center;
    margin-bottom: 4px;
  }
  .sub-provider-head strong { font-size: 13px; }

  .toggle-label input[type="checkbox"] { accent-color: var(--primary); width: 15px; height: 15px; cursor: pointer; }

  .int-list { display: grid; gap: 10px; }
  .int-row {
    display: flex;
    justify-content: space-between;
    align-items: start;
    gap: 12px;
    padding: 12px 14px;
    border: 1px solid hsl(0 0% 100% / 0.06);
    border-radius: 14px;
    background: hsl(0 0% 100% / 0.03);
  }
  .int-info strong { display: block; font-size: 13px; }
  .int-info span   { display: block; margin-top: 3px; color: var(--muted-foreground); font-size: 12px; overflow-wrap: anywhere; }

  .integration-pair { align-items: stretch; }
  .sab-api-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
  }
  .sab-api-head strong { font-size: 13px; }
  .sab-copy-fields { display: grid; gap: 12px; }
  .sab-copy-field { min-width: 0; }
  .sab-copy-field .webhook-token-label { display: block; margin-bottom: 6px; }
  .sab-copy-input { cursor: text; }
  .sab-path-note {
    margin: 10px 0 0;
    color: var(--muted-foreground);
    font-size: 12px;
    line-height: 1.55;
  }

  .webhook-setup__header {
    display: flex;
    align-items: center;
    gap: 7px;
    font-size: 13px;
    font-weight: 600;
    color: var(--foreground);
    margin-bottom: 8px;
  }
  .webhook-setup__desc {
    font-size: 12px;
    color: var(--muted-foreground);
    margin: 0 0 10px;
    line-height: 1.55;
  }
  .webhook-setup__steps {
    font-size: 12px;
    color: var(--muted-foreground);
    margin: 0 0 12px;
    padding-left: 18px;
    line-height: 1.8;
  }
  .webhook-setup__steps strong { color: var(--foreground); }
  .webhook-setup__steps code {
    font-family: 'JetBrains Mono', monospace;
    font-size: 11px;
    background: hsl(0 0% 100% / 0.06);
    border-radius: 4px;
    padding: 1px 5px;
  }
  .webhook-url-row {
    display: flex;
    align-items: center;
    gap: 8px;
  }
  .webhook-url {
    flex: 1;
    font-family: 'JetBrains Mono', monospace;
    font-size: 12px;
    padding: 8px 12px;
    border-radius: 8px;
    border: 1px solid hsl(0 0% 100% / 0.12);
    background: hsl(0 0% 100% / 0.05);
    color: var(--foreground);
    user-select: all;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    display: block;
  }
  .copy-btn {
    flex-shrink: 0;
    display: flex;
    align-items: center;
    justify-content: center;
    width: 32px;
    height: 32px;
    border-radius: 8px;
    border: 1px solid hsl(0 0% 100% / 0.12);
    background: hsl(0 0% 100% / 0.06);
    color: var(--muted-foreground);
    cursor: pointer;
    transition: background 0.15s, color 0.15s;
  }
  .copy-btn:hover { background: hsl(0 0% 100% / 0.1); color: var(--foreground); }

  .webhook-token-section {
    margin-top: 14px;
    padding-top: 14px;
    border-top: 1px solid hsl(0 0% 100% / 0.06);
  }

  .webhook-token-label {
    font-size: 12px;
    font-weight: 600;
    text-transform: uppercase;
    letter-spacing: 0.1em;
    color: var(--muted-foreground);
    margin-bottom: 8px;
  }

  .webhook-token-hint {
    font-size: 12px;
    color: hsl(47 100% 77%);
    margin: 0 0 8px;
  }

  .copy-btn--generate {
    padding: 6px 14px;
    font-size: 13px;
    width: auto;
    height: auto;
    border-radius: 8px;
    cursor: pointer;
  }

  .copy-btn--generate:disabled {
    opacity: 0.5;
    cursor: default;
  }

  .empty { color: var(--muted-foreground); padding: 12px 0; }

  /* restored: still used by this tab */
  .sub-provider { margin-top: 14px; padding: 12px 14px; border: 1px solid hsl(0 0% 100% / 0.06); border-radius: 12px; background: hsl(0 0% 100% / 0.02); }
  .toggle-label { display: flex; align-items: center; gap: 8px; cursor: pointer; font-size: 13px; color: var(--muted-foreground); }
  .webhook-setup { margin-top: 18px; padding: 14px 16px; border: 1px solid hsl(0 0% 100% / 0.08); border-radius: 12px; background: hsl(0 0% 100% / 0.03); }
</style>
