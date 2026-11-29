<script lang="ts">
  /** Notifications tab: Discord / generic webhook targets and trigger events,
   * edited in the page's shared settings draft. */
  import Panel from '#lib/components/Panel.svelte';
  import type { FullSettings } from '#lib/types.js';

  export let draft: FullSettings | null;
</script>

{#if draft}
<Panel title="Notifications" subtitle="Send event notifications to Discord or a generic webhook.">
  <div class="field">
    <label class="field-label" for="notif-discord">Discord Webhook URL</label>
    <input id="notif-discord" type="url" bind:value={draft.notifications.discordWebhookUrl} placeholder="https://discord.com/api/webhooks/…" />
    <p class="field-hint">Paste a Discord channel webhook URL. Drakkar will send an embed when triggered events fire.</p>
  </div>
  <div class="divider"></div>
  <div class="field">
    <label class="field-label" for="notif-webhook">Generic Webhook URL</label>
    <input id="notif-webhook" type="url" bind:value={draft.notifications.genericWebhookUrl} placeholder="https://your-server.com/hook" />
    <p class="field-hint">Receives a JSON POST body with <code>eventType</code>, <code>title</code>, <code>resolution</code>, and other fields.</p>
  </div>
  <div class="divider"></div>
  <div class="field">
    <div class="field-label">Trigger Events</div>
    <div class="flags-grid">
      <label class="flag-row">
        <input type="checkbox" bind:checked={draft.notifications.onGrab} />
        <div><strong>On Grab</strong><span>Fire when a release is selected for download</span></div>
      </label>
      <label class="flag-row">
        <input type="checkbox" bind:checked={draft.notifications.onAvailable} />
        <div><strong>On Available</strong><span>Fire when an item finishes importing</span></div>
      </label>
      <label class="flag-row">
        <input type="checkbox" bind:checked={draft.notifications.onFailed} />
        <div><strong>On Failed</strong><span>Fire when an item permanently fails</span></div>
      </label>
    </div>
  </div>
</Panel>
{/if}

<style>
  .flags-grid { display: grid; gap: 10px; }
  .flag-row { display: flex; align-items: flex-start; gap: 12px; padding: 12px 14px; border-radius: 12px; border: 1px solid hsl(0 0% 100% / 0.06); background: hsl(0 0% 100% / 0.03); cursor: pointer; }
  .flag-row input[type=checkbox] { width: 16px; height: 16px; flex-shrink: 0; margin-top: 2px; accent-color: var(--primary); cursor: pointer; }
  .flag-row strong { display: block; font-size: 13px; margin-bottom: 2px; }
  .flag-row span { display: block; font-size: 12px; color: var(--muted-foreground); }
</style>
