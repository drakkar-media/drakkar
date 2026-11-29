<script lang="ts">
  /** Providers tab: NNTP connection budget and the Usenet provider list,
   * edited in the page's shared settings draft. */
  import X from '@lucide/svelte/icons/x';
  import Plus from '@lucide/svelte/icons/plus';
  import Panel from '#lib/components/Panel.svelte';
  import StatusPill from '#lib/components/StatusPill.svelte';
  import type { FullSettings, UsenetProvider } from '#lib/types.js';

  export let draft: FullSettings | null;
  export let secretPlaceholder: (key: string) => string;

  function emptyProvider(): UsenetProvider {
    return { name: '', host: '', port: 563, tls: true, username: '', password: '', maxConnections: 10, priority: 0, retentionDays: 0, backup: false, enabled: true };
  }

  function addProvider() {
    if (!draft) return;
    draft.usenet.providers = [...draft.usenet.providers, emptyProvider()];
  }

  function removeProvider(i: number) {
    if (!draft) return;
    draft.usenet.providers = draft.usenet.providers.filter((_, idx) => idx !== i);
  }
</script>

{#if draft}
  <Panel title="Connection Budget" subtitle="Global NNTP connection limits. Applies immediately after Save.">
    <div class="form-grid form-grid--3col">
      <label class="form-field">
        <span>Max Download Connections</span>
        <input type="number" bind:value={draft.usenet.maxDownloadConnections} min="1" max="500" />
      </label>
      <label class="form-field">
        <span>Streaming Priority %</span>
        <input type="number" bind:value={draft.usenet.streamingPriorityPercent} min="0" max="100" />
        <small class="field-hint">Share of Max Download Connections given to the read-ahead (prefetch) lane. The rest goes to the interactive playback-read lane, which always has its own guaranteed workers and is never blocked by prefetch. Applies immediately.</small>
      </label>
      <label class="form-field">
        <span>Article Buffer Size</span>
        <input type="number" bind:value={draft.usenet.articleBufferSize} min="1" max="500" />
      </label>
    </div>
  </Panel>

  <Panel title="Usenet Providers" subtitle="NNTP server credentials and per-provider connection pools.">
    <div class="provider-forms">
      {#each draft.usenet.providers as p, i}
        <div class="provider-edit-card">
          <div class="provider-edit-head">
            <div class="pec-title">
              <strong>{p.name || `Provider ${i + 1}`}</strong>
              <StatusPill tone={p.enabled ? 'ok' : 'neutral'}>{p.enabled ? 'enabled' : 'disabled'}</StatusPill>
            </div>
            <button class="icon-btn danger" on:click={() => removeProvider(i)} title="Remove provider">
              <X size={14} />
            </button>
          </div>
          <div class="form-grid form-grid--2col">
            <label class="form-field">
              <span>Name</span>
              <input type="text" bind:value={p.name} placeholder="Newshosting" />
            </label>
            <label class="form-field">
              <span>Host</span>
              <input type="text" bind:value={p.host} placeholder="news.example.com" />
            </label>
            <label class="form-field">
              <span>Port</span>
              <input type="number" bind:value={p.port} min="1" max="65535" />
            </label>
            <label class="form-field">
              <span>Max Connections</span>
              <input type="number" bind:value={p.maxConnections} min="1" max="500" />
            </label>
            <label class="form-field">
              <span>Priority <small class="field-hint-inline">(lower = higher priority)</small></span>
              <input type="number" bind:value={p.priority} min="0" />
            </label>
            <label class="form-field">
              <span>Retention (days) <small class="field-hint-inline">(0 = unlimited)</small></span>
              <input type="number" bind:value={p.retentionDays} min="0" />
            </label>
            <label class="form-field">
              <span>Username</span>
              <input type="text" bind:value={p.username} autocomplete="off" />
            </label>
            <label class="form-field">
              <span>Password</span>
              <input type="password" bind:value={p.password} placeholder={secretPlaceholder(`usenet.providers.${p.name}.password`)} autocomplete="off" />
            </label>
          </div>
          <div class="provider-edit-footer">
            <label class="toggle-label">
              <input type="checkbox" bind:checked={p.tls} />
              <span>TLS</span>
            </label>
            <label class="toggle-label">
              <input type="checkbox" bind:checked={p.backup} />
              <span>Backup server</span>
            </label>
            <label class="toggle-label">
              <input type="checkbox" bind:checked={p.enabled} />
              <span>Enabled</span>
            </label>
          </div>
        </div>
      {/each}
    </div>
    <button class="add-btn" on:click={addProvider}>
      <Plus size={15} />
      Add Provider
    </button>
  </Panel>

{:else}
  <div class="empty">Loading settings…</div>
{/if}

<style>
  .toggle-label input[type="checkbox"] { accent-color: var(--primary); width: 15px; height: 15px; cursor: pointer; }

  .provider-edit-card {
    padding: 16px;
    border: 1px solid hsl(0 0% 100% / 0.08);
    border-radius: 14px;
    background: hsl(0 0% 100% / 0.03);
  }
  .provider-edit-head {
    display: flex;
    justify-content: space-between;
    align-items: center;
    margin-bottom: 14px;
  }
  .pec-title { display: flex; align-items: center; gap: 10px; }
  .pec-title strong { font-size: 14px; }
  .provider-edit-footer {
    display: flex;
    gap: 20px;
    margin-top: 12px;
    padding-top: 12px;
    border-top: 1px solid hsl(0 0% 100% / 0.06);
  }

  .icon-btn.danger:hover { background: hsl(0 72% 51% / 0.15); color: hsl(0 96% 82%); border-color: hsl(0 72% 51% / 0.3); }

  .add-btn:hover { border-color: color-mix(in oklch, var(--primary) 50%, transparent); color: var(--primary); }

  .empty { color: var(--muted-foreground); padding: 12px 0; }

  /* restored: still used by this tab */
  .toggle-label { display: flex; align-items: center; gap: 8px; cursor: pointer; font-size: 13px; color: var(--muted-foreground); }
  .provider-forms { display: grid; gap: 16px; }
  .icon-btn { display: inline-grid; place-items: center; width: 30px; height: 30px; border-radius: 8px; border: 1px solid hsl(0 0% 100% / 0.08); background: transparent; color: var(--muted-foreground); cursor: pointer; transition: background 0.1s, color 0.1s; }
  .add-btn { display: flex; align-items: center; gap: 8px; margin-top: 12px; padding: 10px 16px; border-radius: 10px; border: 1px dashed hsl(0 0% 100% / 0.15); background: transparent; color: var(--muted-foreground); font-size: 13px; cursor: pointer; width: 100%; justify-content: center; transition: border-color 0.15s, color 0.15s; }
</style>
