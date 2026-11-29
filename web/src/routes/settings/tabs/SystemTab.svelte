<script lang="ts">
  /** System tab: runtime facts, integration readiness, and backup/restore. */
  import BackupRestorePanel from '#lib/components/BackupRestorePanel.svelte';
  import Panel from '#lib/components/Panel.svelte';
  import StatusPill from '#lib/components/StatusPill.svelte';
  import { bytes, dateTime } from '#lib/format.js';
  import type { PrivacyStatus, Status } from '#lib/types.js';

  export let status: Status | null;
  export let privacyStatus: PrivacyStatus | null;

  $: integrationEntries = status ? Object.entries(status.integrations).filter(([n]) => n !== 'subtitleProviders') : [];
  $: subtitleProviderEntries = status ? Object.entries(status.integrations.subtitleProviders) : [];
</script>

<div class="grid-2">
  <Panel title="Runtime" subtitle="Service configuration from the backend.">
    {#if status}
      <div class="kv-list">
        <div><span>Started</span><strong>{dateTime(status.startedAt)}</strong></div>
        <div><span>FUSE mount</span><strong>{status.fuseMountPath}</strong></div>
        <div><span>Disk cache limit</span><strong>{bytes(status.diskCacheLimitBytes)}</strong></div>
        <div><span>Read-ahead limit</span><strong>{bytes(status.readAheadLimitBytes)}</strong></div>
        <div><span>Hot cache</span><strong>{bytes(status.memoryHotCacheBytes)}</strong></div>
        <div><span>Queue depth</span><strong>{status.backgroundQueueDepth}</strong></div>
        <div>
          <span>Privacy routing</span>
          <strong>
            {#if privacyStatus}
              {privacyStatus.mode}{privacyStatus.mode !== 'direct' ? ` · ${privacyStatus.status}` : ''}
            {:else}
              —
            {/if}
          </strong>
        </div>
      </div>
    {:else}
      <div class="empty">Loading runtime…</div>
    {/if}
  </Panel>

  <Panel title="Integration Status" subtitle="Config-derived readiness for external services.">
    {#if status}
      <div class="int-list">
        {#each integrationEntries as [name, value]}
          <div class="int-row">
            <div class="int-info">
              <strong>{name}</strong>
              <span>{value.detail || 'no detail'}</span>
            </div>
            <StatusPill tone={value.configured ? 'ok' : value.enabled ? 'warn' : 'neutral'}>
              {value.configured ? 'configured' : value.enabled ? 'incomplete' : 'disabled'}
            </StatusPill>
          </div>
        {/each}
        {#each subtitleProviderEntries as [name, value]}
          <div class="int-row nested">
            <div class="int-info">
              <strong>subtitle: {name}</strong>
              <span>{value.detail || 'no detail'}</span>
            </div>
            <StatusPill tone={value.configured ? 'ok' : value.enabled ? 'warn' : 'neutral'}>
              {value.configured ? 'configured' : value.enabled ? 'incomplete' : 'disabled'}
            </StatusPill>
          </div>
        {/each}
      </div>
    {:else}
      <div class="empty">Loading…</div>
    {/if}
  </Panel>

  <BackupRestorePanel />
</div>

<style>
  .kv-list div { display: flex; justify-content: space-between; align-items: baseline; gap: 12px; padding: 10px 0; border-bottom: 1px solid hsl(0 0% 100% / 0.04); }
  .kv-list div:last-child { border-bottom: none; }
  .kv-list span { color: var(--muted-foreground); font-size: 13px; }
  .kv-list strong { font-size: 13px; }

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
  .int-row.nested { margin-left: 12px; }
  .int-info strong { display: block; font-size: 13px; }
  .int-info span   { display: block; margin-top: 3px; color: var(--muted-foreground); font-size: 12px; overflow-wrap: anywhere; }

  .empty { color: var(--muted-foreground); padding: 12px 0; }

  /* restored: still used by this tab */
  .kv-list { display: grid; gap: 12px; }
</style>
