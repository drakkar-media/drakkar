<script lang="ts">
  /** Speed Test tab: streams an already-downloaded file through the playback
   * read path and reports throughput. */
  import Gauge from '@lucide/svelte/icons/gauge';
  import Button from '#lib/components/Button.svelte';
  import Panel from '#lib/components/Panel.svelte';
  import StatusPill from '#lib/components/StatusPill.svelte';
  import { api } from '#lib/api.js';
  import { bytes } from '#lib/format.js';
  import { runAction } from '#lib/actions.js';
  import type { FullSettings, SpeedTestResult } from '#lib/types.js';
  import type { IsBusy, SetBusy } from './shared.js';

  /** Read only: shows the current connection limit next to the results. */
  export let draft: FullSettings | null;
  export let isBusy: IsBusy;
  export let setBusy: SetBusy;

  let speedTestResults: SpeedTestResult[] = [];

  async function runSpeedTest() {
    await runAction(() => api.runSpeedTest(), {
      setWorking: (w) => setBusy('speedtest', w),
      successMessage: (r) => `${r.throughputMbps.toFixed(0)} Mbps`,
      afterSuccess: (r) => {
        speedTestResults = [r, ...speedTestResults].slice(0, 10);
      }
    });
  }
</script>

<div class="grid-2">
  <Panel title="Internal Streaming Speed Test" subtitle="Streams the largest already-downloaded file through the same read path playback uses, for ~8 seconds, and reports throughput.">
    <p class="muted">
      Use this to find the best <strong>Max Download Connections</strong> value (Providers tab): run the test, adjust the setting and Save, and run it again — stop once the reported Mbps plateaus.
    </p>
    <Button kind="primary" on:click={runSpeedTest} disabled={isBusy('speedtest')}>
      <Gauge size={16} /> {isBusy('speedtest') ? 'Testing… (~8s)' : 'Run Speed Test'}
    </Button>
    {#if draft}
      <div class="kv-list" style="margin-top: 14px;">
        <div><span>Current Max Download Connections</span><strong>{draft.usenet.maxDownloadConnections}</strong></div>
      </div>
    {/if}
  </Panel>

  <Panel title="Results" subtitle="Most recent runs, newest first.">
    {#if speedTestResults.length === 0}
      <div class="empty">No speed tests run yet.</div>
    {:else}
      <div class="kv-list">
        {#each speedTestResults as r, i}
          <div>
            <span>{r.fileName}{#if i === 0} <StatusPill tone="ok">latest</StatusPill>{/if}</span>
            <strong>{r.throughputMbps.toFixed(0)} Mbps · {r.cpuPercent.toFixed(0)}% CPU · {bytes(r.bytesRead)} in {r.durationSeconds.toFixed(1)}s</strong>
          </div>
        {/each}
      </div>
    {/if}
  </Panel>
</div>

<style>
  .kv-list div { display: flex; justify-content: space-between; align-items: baseline; gap: 12px; padding: 10px 0; border-bottom: 1px solid hsl(0 0% 100% / 0.04); }
  .kv-list div:last-child { border-bottom: none; }
  .kv-list span { color: var(--muted-foreground); font-size: 13px; }
  .kv-list strong { font-size: 13px; }

  .muted { color: var(--muted-foreground); }
  .empty { color: var(--muted-foreground); padding: 12px 0; }

  /* restored: still used by this tab */
  .kv-list { display: grid; gap: 12px; }
</style>
