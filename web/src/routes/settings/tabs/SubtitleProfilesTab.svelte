<script lang="ts">
  import { errorMessage } from '#lib/format.js';
  /** Subtitle Profiles tab: named subtitle language preference sets. */
  import { onMount } from 'svelte';
  import Plus from '@lucide/svelte/icons/plus';
  import Save from '@lucide/svelte/icons/save';
  import Trash2 from '@lucide/svelte/icons/trash-2';
  import Button from '#lib/components/Button.svelte';
  import Panel from '#lib/components/Panel.svelte';
  import { api } from '#lib/api.js';
  import { toastError, toastSuccess } from '#lib/toast.js';
  import { runAction, confirmed } from '#lib/actions.js';
  import type { SubtitleProfile } from '#lib/types.js';

  // ── Subtitle Profiles tab state ─────────────────────────────────────────────
  let subtitleProfiles: SubtitleProfile[] = [];
  let editingSubtitleProfile: SubtitleProfile | null = null;
  let spSaving = false;

  async function loadSubtitleProfiles() {
    try {
      const res = await api.listSubtitleProfiles();
      subtitleProfiles = res.items ?? [];
    } catch { /* ignore */ }
  }

  async function saveSubtitleProfile() {
    if (!editingSubtitleProfile) return;
    spSaving = true;
    try {
      let saved: SubtitleProfile;
      if (editingSubtitleProfile.id) {
        saved = await api.updateSubtitleProfile(editingSubtitleProfile);
        subtitleProfiles = subtitleProfiles.map(p => p.id === saved.id ? saved : p);
      } else {
        saved = await api.createSubtitleProfile(editingSubtitleProfile);
        subtitleProfiles = [...subtitleProfiles, saved];
      }
      editingSubtitleProfile = null;
      toastSuccess('Saved');
    } catch (e) { toastError(errorMessage(e)); }
    finally { spSaving = false; }
  }

  async function deleteSubtitleProfile(id: number) {
    if (!confirmed('Delete this subtitle profile?')) return;
    await runAction(() => api.deleteSubtitleProfile(id), {
      setWorking: () => {},
      successMessage: () => 'Deleted',
      afterSuccess: () => {
        subtitleProfiles = subtitleProfiles.filter(p => p.id !== id);
        editingSubtitleProfile = null;
      }
    });
  }

  onMount(() => {
    void loadSubtitleProfiles();
  });
</script>

<Panel title="Subtitle Profiles" subtitle="Named language preference sets for subtitle acquisition. Assign a profile per library item to override the global language settings.">
  <div class="settings-list-layout">
    <div class="settings-list">
      <div class="settings-list-header">
        <span>Profiles</span>
        <Button kind="secondary" on:click={() => { editingSubtitleProfile = { name: '', languages: [], preferHearingImpaired: false, requireExactLanguage: false, isDefault: false }; }}>
          <Plus size={14} /> New
        </Button>
      </div>
      {#if subtitleProfiles.length === 0}
        <div class="empty-state">No subtitle profiles yet.</div>
      {/if}
      {#each subtitleProfiles as p (p.id)}
        <button class="settings-list-item" class:active={editingSubtitleProfile?.id === p.id} on:click={() => { editingSubtitleProfile = { ...p }; }}>
          <span class="settings-list-item-name">{p.name}</span>
          <div style="display:flex;align-items:center;gap:4px;flex-shrink:0">
            {#if p.isDefault}<span class="settings-badge settings-badge-info">default</span>{/if}
            {#if p.languages.length > 0}<span class="settings-disabled-badge">{p.languages.slice(0,2).join(', ')}{p.languages.length > 2 ? '…' : ''}</span>{/if}
          </div>
        </button>
      {/each}
    </div>
    <div class="settings-editor">
      {#if editingSubtitleProfile}
        <div class="field">
          <label class="field-label" for="sp-name">Profile Name</label>
          <input id="sp-name" type="text" bind:value={editingSubtitleProfile.name} placeholder="e.g. Dutch Preferred" />
        </div>
        <div class="field">
          <label class="field-label" for="sp-languages">Languages <span class="field-hint">(comma-separated ISO codes, e.g. nl, en)</span></label>
          <input id="sp-languages" type="text"
            value={editingSubtitleProfile.languages.join(', ')}
            on:change={(e) => { editingSubtitleProfile = { ...editingSubtitleProfile!, languages: (e.currentTarget as HTMLInputElement).value.split(',').map(l => l.trim()).filter(Boolean) }; }}
            placeholder="nl, en" />
        </div>
        <label class="flag-row">
          <input type="checkbox" bind:checked={editingSubtitleProfile.preferHearingImpaired} />
          <div><strong>Prefer Hearing Impaired</strong><span>Boost scores for SDH/HI subtitles</span></div>
        </label>
        <label class="flag-row">
          <input type="checkbox" bind:checked={editingSubtitleProfile.requireExactLanguage} />
          <div><strong>Require Exact Language</strong><span>Skip subtitles in a different language</span></div>
        </label>
        <label class="flag-row">
          <input type="checkbox" bind:checked={editingSubtitleProfile.isDefault} />
          <div><strong>Set as Default</strong><span>Use this profile when no per-item profile is assigned</span></div>
        </label>
        <div class="editor-actions" style="margin-top:16px">
          {#if editingSubtitleProfile.id}
            <Button kind="danger" on:click={() => editingSubtitleProfile?.id && deleteSubtitleProfile(editingSubtitleProfile.id)}>
              <Trash2 size={15} /> Delete
            </Button>
          {/if}
          <Button kind="ghost" on:click={() => { editingSubtitleProfile = null; }}>Cancel</Button>
          <Button kind="primary" on:click={saveSubtitleProfile} disabled={spSaving}>
            <Save size={15} /> {spSaving ? 'Saving…' : 'Save'}
          </Button>
        </div>
      {:else}
        <div class="empty-state">Select a profile to edit, or create a new one.</div>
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
