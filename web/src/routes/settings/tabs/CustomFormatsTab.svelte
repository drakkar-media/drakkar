<script lang="ts">
  /** Custom Formats tab: user-defined title scoring rules, with JSON import. */
  import { onMount } from 'svelte';
  import Plus from '@lucide/svelte/icons/plus';
  import Save from '@lucide/svelte/icons/save';
  import Trash2 from '@lucide/svelte/icons/trash-2';
  import Button from '#lib/components/Button.svelte';
  import Panel from '#lib/components/Panel.svelte';
  import { api } from '#lib/api.js';
  import { toastError, toastSuccess } from '#lib/toast.js';
  import { runAction, confirmed } from '#lib/actions.js';
  import type { CustomFormat } from '#lib/types.js';

  // ── Custom Formats tab state ────────────────────────────────────────────────
  let customFormats: CustomFormat[] = [];
  let cfSaving = false;
  let cfImportOpen = false;
  let cfImportJson = '';
  let cfImporting = false;

  function blankFormat(): CustomFormat {
    return { name: '', pattern: '', score: 0, enabled: true, source: 'custom' };
  }

  let editingFormat: CustomFormat | null = null;

  async function importCustomFormats() {
    cfImporting = true;
    try {
      const parsed = JSON.parse(cfImportJson);
      const formats: CustomFormat[] = Array.isArray(parsed) ? parsed : [parsed];
      const result = await api.importCustomFormats(formats);
      toastSuccess(`Imported ${result.imported} of ${result.total} custom formats`);
      cfImportOpen = false;
      cfImportJson = '';
      await loadCustomFormats();
    } catch (e) { toastError(e instanceof Error ? e.message : String(e)); }
    finally { cfImporting = false; }
  }

  async function loadCustomFormats() {
    try {
      const res = await api.listCustomFormats();
      customFormats = res.items ?? [];
    } catch { /* ignore */ }
  }

  async function saveFormat() {
    if (!editingFormat) return;
    cfSaving = true;
    try {
      if (editingFormat.id) {
        const updated = await api.updateCustomFormat(editingFormat);
        customFormats = customFormats.map(f => f.id === updated.id ? updated : f);
      } else {
        const created = await api.createCustomFormat(editingFormat);
        customFormats = [...customFormats, created];
      }
      editingFormat = null;
      toastSuccess('Custom format saved');
    } catch (e) { toastError(e instanceof Error ? e.message : String(e)); }
    finally { cfSaving = false; }
  }

  async function deleteFormat(id: number) {
    if (!confirmed('Delete this custom format?')) return;
    await runAction(() => api.deleteCustomFormat(id), {
      setWorking: () => {},
      successMessage: () => 'Custom format deleted',
      afterSuccess: () => {
        customFormats = customFormats.filter(f => f.id !== id);
        if (editingFormat?.id === id) editingFormat = null;
      }
    });
  }

  onMount(() => {
    void loadCustomFormats();
  });
</script>

<Panel title="Custom Formats" subtitle="User-defined scoring rules applied to release titles. Positive scores boost, negative scores penalise.">
  {#if cfImportOpen}
    <div class="settings-import-box">
      <div class="settings-import-header">
        <strong>Import Custom Formats</strong>
        <span class="field-hint">Paste a JSON array of custom format objects. Fields: name, pattern, score, enabled.</span>
      </div>
      <textarea class="settings-import-textarea" bind:value={cfImportJson} rows={8} placeholder={`[{"name":"BluRay","pattern":"(?i)bluray","score":50,"enabled":true}]`}></textarea>
      <div class="editor-actions" style="margin-top:10px">
        <Button kind="ghost" on:click={() => { cfImportOpen = false; cfImportJson = ''; }}>Cancel</Button>
        <Button kind="primary" on:click={importCustomFormats} disabled={cfImporting || !cfImportJson.trim()}>
          {cfImporting ? 'Importing…' : 'Import'}
        </Button>
      </div>
    </div>
  {/if}
  <div class="settings-list-layout">
    <div class="settings-list">
      <div class="settings-list-header">
        <span>Formats</span>
        <div class="flex gap-1.5">
          <Button kind="secondary" on:click={() => { cfImportOpen = !cfImportOpen; cfImportJson = ''; }}>
            Import
          </Button>
          <Button kind="secondary" on:click={() => { editingFormat = blankFormat(); }}>
            <Plus size={14} /> New
          </Button>
        </div>
      </div>
      {#if customFormats.length === 0}
        <div class="empty-state">No custom formats yet.</div>
      {/if}
      {#each customFormats as f (f.id)}
        <button class="settings-list-item" class:active={editingFormat?.id === f.id} on:click={() => { editingFormat = { ...f }; }}>
          <span class="settings-list-item-name">{f.name}</span>
          <div style="display:flex;align-items:center;gap:4px;flex-shrink:0">
            {#if f.source && f.source !== 'custom'}<span class="settings-badge settings-badge-info">{f.source}</span>{/if}
            <span class="settings-list-item-score" class:positive={f.score > 0} class:negative={f.score < 0}>{f.score > 0 ? '+' : ''}{f.score}</span>
            {#if !f.enabled}<span class="settings-disabled-badge">off</span>{/if}
          </div>
        </button>
      {/each}
    </div>
    <div class="settings-editor">
      {#if editingFormat}
        <div class="field">
          <label class="field-label" for="cf-name">Name</label>
          <input id="cf-name" type="text" bind:value={editingFormat.name} placeholder="e.g. BluRay Boost" />
        </div>
        <div class="field">
          <label class="field-label" for="cf-pattern">Pattern <span class="field-hint">(regex matched against release title)</span></label>
          <input id="cf-pattern" type="text" bind:value={editingFormat.pattern} placeholder="(?i)bluray" />
        </div>
        <div class="field">
          <label class="field-label" for="cf-score">Score</label>
          <input id="cf-score" type="number" bind:value={editingFormat.score} placeholder="e.g. 50 or -100" />
        </div>
        <label class="flag-row">
          <input type="checkbox" bind:checked={editingFormat.enabled} />
          <div><strong>Enabled</strong><span>Apply this format when scoring releases</span></div>
        </label>
        <div class="editor-actions" style="margin-top:16px">
          {#if editingFormat.id}
            <Button kind="danger" on:click={() => editingFormat?.id && deleteFormat(editingFormat.id)}>
              <Trash2 size={15} /> Delete
            </Button>
          {/if}
          <Button kind="ghost" on:click={() => { editingFormat = null; }}>Cancel</Button>
          <Button kind="primary" on:click={saveFormat} disabled={cfSaving}>
            <Save size={15} /> {cfSaving ? 'Saving…' : 'Save'}
          </Button>
        </div>
      {:else}
        <div class="empty-state">Select a format to edit, or create a new one.</div>
      {/if}
    </div>
  </div>
</Panel>

<style>
  .flag-row { display: flex; align-items: flex-start; gap: 12px; padding: 12px 14px; border-radius: 12px; border: 1px solid hsl(0 0% 100% / 0.06); background: hsl(0 0% 100% / 0.03); cursor: pointer; }
  .flag-row input[type=checkbox] { width: 16px; height: 16px; flex-shrink: 0; margin-top: 2px; accent-color: var(--primary); cursor: pointer; }
  .flag-row strong { display: block; font-size: 13px; margin-bottom: 2px; }
  .flag-row span { display: block; font-size: 12px; color: var(--muted-foreground); }
  .editor-actions { display: flex; justify-content: flex-end; gap: 10px; margin-top: 6px; }
</style>
