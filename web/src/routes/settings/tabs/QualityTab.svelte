<script lang="ts">
  import { errorMessage } from '#lib/format.js';
  /** Quality tab: quality profiles and per-tier quality definitions, each
   * saved through their own endpoints. The profile list is shared with the
   * page (the Library tab's default-profile pickers use it). */
  import ChevronUp from '@lucide/svelte/icons/chevron-up';
  import ChevronDown from '@lucide/svelte/icons/chevron-down';
  import Plus from '@lucide/svelte/icons/plus';
  import Save from '@lucide/svelte/icons/save';
  import Star from '@lucide/svelte/icons/star';
  import Trash2 from '@lucide/svelte/icons/trash-2';
  import Button from '#lib/components/Button.svelte';
  import Panel from '#lib/components/Panel.svelte';
  import StatusPill from '#lib/components/StatusPill.svelte';
  import * as Table from '#lib/components/ui/table/index.js';
  import * as Select from '#lib/components/ui/select/index.js';
  import { api } from '#lib/api.js';
  import { toastError, toastSuccess } from '#lib/toast.js';
  import { runAction, confirmed } from '#lib/actions.js';
  import type { QualityDefinition, QualityProfile } from '#lib/types.js';
  import { profileToggle } from './shared.js';

  export let profiles: QualityProfile[];
  export let loading: boolean;
  /** Bumped by the page on every background/explicit reload; quality
   * definitions refresh alongside the rest of the settings. */
  export let refreshTick: number;

  let qualityDefs: QualityDefinition[] = [];
  let qualityDefsDirty: Set<number> = new Set();
  let qualityDefsSaving: Set<number> = new Set();
  let qualitySubTab: 'profiles' | 'definitions' = 'profiles';

  async function loadQualityDefs() {
    try {
      const qdRes = await api.listQualityDefinitions();
      // Keep rows the user is editing; refresh the rest.
      const editing = new Map(qualityDefs.filter((d) => qualityDefsDirty.has(d.id)).map((d) => [d.id, d]));
      qualityDefs = (qdRes.definitions ?? []).map((d) => editing.get(d.id) ?? d);
    } catch (e) {
      toastError(errorMessage(e));
    }
  }

  // Runs on mount and again whenever the page bumps refreshTick.
  $: if (refreshTick >= 0) void loadQualityDefs();

  // ── Quality Profiles tab state ──────────────────────────────────────────────
  const ALL_RESOLUTIONS = ['2160p', '1080p', '720p', '576p', '480p'];
  const ALL_SOURCES     = ['BluRay', 'Remux', 'WEB-DL', 'WEBRip', 'HDTV', 'DVDRip'];
  const ALL_CODECS      = ['x265', 'HEVC', 'x264', 'AVC', 'AV1', 'VP9'];
  const ALL_LANGUAGES   = ['nl', 'en', 'de', 'fr', 'es', 'pt', 'it', 'ja', 'ko', 'zh', 'multi'];
  const ALL_AUDIO       = ['Atmos', 'TrueHD', 'DTS-HD', 'DTS', 'DD+', 'AC3', 'AAC', 'FLAC', 'MP3'];
  const ALL_HDR         = ['DV', 'HDR10+', 'HDR10', 'HLG', 'SDR'];

  let selectedProfile: QualityProfile | null = null;
  let profileSaving = false;

  function blankProfile(): QualityProfile {
    return { name: 'New Profile', isDefault: false, resolutions: ['1080p', '2160p', '720p'], sources: ['WEB-DL', 'BluRay', 'WEBRip'], codecs: ['x265', 'x264'], languages: ['nl', 'en'], audioFormats: ['TrueHD', 'DTS-HD', 'DTS', 'DD+', 'AC3', 'AAC'], hdrFormats: ['HDR10', 'SDR'], excludePatterns: [], preferProper: true, preferRepack: true, rejectCam: true, allowUpgrade: false, minimumUpgradeCustomFormatScore: 0, cutoffResolution: '', minimumAgeHours: 0, minMbPerMinute: 0, maxMbPerMinute: 0 };
  }

  async function saveSelectedProfile() {
    if (!selectedProfile) return;
    profileSaving = true;
    try {
      const saved = await api.saveProfile(selectedProfile);
      toastSuccess(`Profile "${saved.name}" saved`);
      const pr = await api.listProfiles();
      profiles = pr.profiles ?? [];
      const found = profiles.find(p => p.name === saved.name);
      if (found) selectedProfile = { ...found };
    } catch (err) { toastError(errorMessage(err)); }
    finally { profileSaving = false; }
  }

  async function deleteSelectedProfile(p: QualityProfile) {
    if (!p.id || p.isDefault) return;
    if (!confirmed(`Delete profile "${p.name}"?`)) return;
    await runAction(() => api.deleteProfile(p.id!), {
      setWorking: () => {},
      successMessage: () => `Profile "${p.name}" deleted`,
      afterSuccess: async () => {
        if (selectedProfile?.id === p.id) selectedProfile = null;
        const pr = await api.listProfiles();
        profiles = pr.profiles ?? [];
      }
    });
  }

  function profileMoveUp(arr: string[], i: number): string[] { if (i === 0) return arr; const n = [...arr]; [n[i-1], n[i]] = [n[i], n[i-1]]; return n; }
  function profileMoveDown(arr: string[], i: number): string[] { if (i >= arr.length - 1) return arr; const n = [...arr]; [n[i], n[i+1]] = [n[i+1], n[i]]; return n; }

  async function saveQualityDef(d: QualityDefinition) {
    qualityDefsSaving = new Set([...qualityDefsSaving, d.id]);
    try {
      const updated = await api.updateQualityDefinition(d);
      qualityDefs = qualityDefs.map(x => x.id === updated.id ? updated : x);
      qualityDefsDirty.delete(d.id);
      qualityDefsDirty = new Set(qualityDefsDirty);
    } catch (e) {
      toastError(errorMessage(e));
    } finally {
      qualityDefsSaving.delete(d.id);
      qualityDefsSaving = new Set(qualityDefsSaving);
    }
  }
</script>

<div class="quality-sub-tabs">
  <button class="sub-tab-btn" class:active={qualitySubTab === 'profiles'} on:click={() => { qualitySubTab = 'profiles'; }} type="button">Profiles</button>
  <button class="sub-tab-btn" class:active={qualitySubTab === 'definitions'} on:click={() => { qualitySubTab = 'definitions'; }} type="button">Quality Definitions</button>
</div>

{#if qualitySubTab === 'definitions'}
  {@const movieDefs = qualityDefs.filter(d => d.mediaType === 'movie')}
  {@const episodeDefs = qualityDefs.filter(d => d.mediaType === 'episode')}
  <div class="qdef-shell">
    <Panel title="Movie Quality Definitions" subtitle="Per-tier size limits (MB/min) applied when ranking movie releases. Requires runtime metadata. Set 0 for no limit.">
      <Table.Root class="qdef-table">
        <Table.Header><Table.Row><Table.Head>Quality</Table.Head><Table.Head>Min (MB/min)</Table.Head><Table.Head>Max (MB/min)</Table.Head><Table.Head></Table.Head></Table.Row></Table.Header>
        <Table.Body>
          {#each movieDefs as d (d.id)}
            <Table.Row>
              <Table.Cell class="qdef-title">{d.title}</Table.Cell>
              <Table.Cell><input type="number" min="0" class="qdef-input" bind:value={d.minMbPerMinute} on:input={() => { qualityDefsDirty = new Set([...qualityDefsDirty, d.id]); }} /></Table.Cell>
              <Table.Cell><input type="number" min="0" class="qdef-input" bind:value={d.maxMbPerMinute} on:input={() => { qualityDefsDirty = new Set([...qualityDefsDirty, d.id]); }} /></Table.Cell>
              <Table.Cell><Button kind="ghost" disabled={!qualityDefsDirty.has(d.id) || qualityDefsSaving.has(d.id)} on:click={() => saveQualityDef(d)} type="button">{qualityDefsSaving.has(d.id) ? '…' : 'Save'}</Button></Table.Cell>
            </Table.Row>
          {/each}
        </Table.Body>
      </Table.Root>
    </Panel>
    <Panel title="TV / Episode Quality Definitions" subtitle="Per-tier size limits (MB/min) applied when ranking TV episode releases. Set 0 for no limit.">
      <Table.Root class="qdef-table">
        <Table.Header><Table.Row><Table.Head>Quality</Table.Head><Table.Head>Min (MB/min)</Table.Head><Table.Head>Max (MB/min)</Table.Head><Table.Head></Table.Head></Table.Row></Table.Header>
        <Table.Body>
          {#each episodeDefs as d (d.id)}
            <Table.Row>
              <Table.Cell class="qdef-title">{d.title}</Table.Cell>
              <Table.Cell><input type="number" min="0" class="qdef-input" bind:value={d.minMbPerMinute} on:input={() => { qualityDefsDirty = new Set([...qualityDefsDirty, d.id]); }} /></Table.Cell>
              <Table.Cell><input type="number" min="0" class="qdef-input" bind:value={d.maxMbPerMinute} on:input={() => { qualityDefsDirty = new Set([...qualityDefsDirty, d.id]); }} /></Table.Cell>
              <Table.Cell><Button kind="ghost" disabled={!qualityDefsDirty.has(d.id) || qualityDefsSaving.has(d.id)} on:click={() => saveQualityDef(d)} type="button">{qualityDefsSaving.has(d.id) ? '…' : 'Save'}</Button></Table.Cell>
            </Table.Row>
          {/each}
        </Table.Body>
      </Table.Root>
    </Panel>
  </div>
{:else}
<div class="settings-list-layout">
  <aside class="settings-list">
    {#each profiles as p (p.id ?? p.name)}
      <button class="settings-list-item" class:active={selectedProfile?.id === p.id} on:click={() => { selectedProfile = { ...p }; }} type="button">
        <div class="settings-list-item-name flex items-center gap-1.5">
          {#if p.isDefault}<Star size={12} class="text-primary" />{/if}
          {p.name}
        </div>
        <div class="settings-list-item-meta">{p.resolutions.slice(0,2).join(', ')}</div>
      </button>
    {/each}
    {#if profiles.length === 0 && !loading}<div class="empty">No profiles yet.</div>{/if}
    <Button kind="secondary" on:click={() => { selectedProfile = blankProfile(); }}>
      <Plus size={14} /> New Profile
    </Button>
  </aside>

  {#if selectedProfile}
    <div class="settings-editor">
      <Panel title={selectedProfile.id ? `Edit: ${selectedProfile.name}` : 'New Profile'} subtitle="Settings control how releases are ranked and filtered.">
        <div slot="actions">
          {#if selectedProfile.isDefault}<StatusPill tone="ok">Default</StatusPill>{/if}
        </div>

        <div class="field">
          <label class="field-label" for="pname">Profile Name</label>
          <input id="pname" class="field-input" bind:value={selectedProfile.name} placeholder="e.g. Movie HD" />
        </div>
        <div class="divider"></div>

        <!-- Resolutions ordered -->
        <div class="field">
          <div class="field-label">Resolutions <span class="field-hint">rank by priority</span></div>
          <div class="ordered-list">
            {#each selectedProfile.resolutions as res, i}
              <div class="ordered-row">
                <span class="rank">{i+1}</span>
                <span class="ordered-value">{res}</span>
                <button type="button" class="rank-btn" aria-label={`Move ${res} up`} on:click={() => { selectedProfile = { ...selectedProfile!, resolutions: profileMoveUp(selectedProfile!.resolutions, i) }; }} disabled={i===0}><ChevronUp size={13}/></button>
                <button type="button" class="rank-btn" aria-label={`Move ${res} down`} on:click={() => { selectedProfile = { ...selectedProfile!, resolutions: profileMoveDown(selectedProfile!.resolutions, i) }; }} disabled={i===selectedProfile.resolutions.length-1}><ChevronDown size={13}/></button>
                <button type="button" class="rank-btn remove" aria-label={`Remove ${res}`} on:click={() => { selectedProfile = { ...selectedProfile!, resolutions: selectedProfile!.resolutions.filter(v=>v!==res) }; }}>✕</button>
              </div>
            {/each}
            <div class="chip-row">
              {#each ALL_RESOLUTIONS.filter(r => !selectedProfile!.resolutions.includes(r)) as r}
                <button type="button" class="chip add" on:click={() => { selectedProfile = { ...selectedProfile!, resolutions: [...selectedProfile!.resolutions, r] }; }}>{r} +</button>
              {/each}
            </div>
          </div>
        </div>

        <!-- Sources ordered -->
        <div class="field">
          <div class="field-label">Sources <span class="field-hint">rank by priority</span></div>
          <div class="ordered-list">
            {#each selectedProfile.sources as src, i}
              <div class="ordered-row">
                <span class="rank">{i+1}</span><span class="ordered-value">{src}</span>
                <button type="button" class="rank-btn" aria-label={`Move ${src} up`} on:click={() => { selectedProfile = { ...selectedProfile!, sources: profileMoveUp(selectedProfile!.sources, i) }; }} disabled={i===0}><ChevronUp size={13}/></button>
                <button type="button" class="rank-btn" aria-label={`Move ${src} down`} on:click={() => { selectedProfile = { ...selectedProfile!, sources: profileMoveDown(selectedProfile!.sources, i) }; }} disabled={i===selectedProfile.sources.length-1}><ChevronDown size={13}/></button>
                <button type="button" class="rank-btn remove" aria-label={`Remove ${src}`} on:click={() => { selectedProfile = { ...selectedProfile!, sources: selectedProfile!.sources.filter(v=>v!==src) }; }}>✕</button>
              </div>
            {/each}
            <div class="chip-row">
              {#each ALL_SOURCES.filter(s => !selectedProfile!.sources.includes(s)) as s}
                <button type="button" class="chip add" on:click={() => { selectedProfile = { ...selectedProfile!, sources: [...selectedProfile!.sources, s] }; }}>{s} +</button>
              {/each}
            </div>
          </div>
        </div>

        <!-- Codecs ordered -->
        <div class="field">
          <div class="field-label">Codecs <span class="field-hint">rank by priority</span></div>
          <div class="ordered-list">
            {#each selectedProfile.codecs as c, i}
              <div class="ordered-row">
                <span class="rank">{i+1}</span><span class="ordered-value">{c}</span>
                <button type="button" class="rank-btn" aria-label={`Move ${c} up`} on:click={() => { selectedProfile = { ...selectedProfile!, codecs: profileMoveUp(selectedProfile!.codecs, i) }; }} disabled={i===0}><ChevronUp size={13}/></button>
                <button type="button" class="rank-btn" aria-label={`Move ${c} down`} on:click={() => { selectedProfile = { ...selectedProfile!, codecs: profileMoveDown(selectedProfile!.codecs, i) }; }} disabled={i===selectedProfile.codecs.length-1}><ChevronDown size={13}/></button>
                <button type="button" class="rank-btn remove" aria-label={`Remove ${c}`} on:click={() => { selectedProfile = { ...selectedProfile!, codecs: selectedProfile!.codecs.filter(v=>v!==c) }; }}>✕</button>
              </div>
            {/each}
            <div class="chip-row">
              {#each ALL_CODECS.filter(c => !selectedProfile!.codecs.includes(c)) as c}
                <button type="button" class="chip add" on:click={() => { selectedProfile = { ...selectedProfile!, codecs: [...selectedProfile!.codecs, c] }; }}>{c} +</button>
              {/each}
            </div>
          </div>
        </div>

        <div class="divider"></div>

        <!-- Audio ordered -->
        <div class="field">
          <div class="field-label">Audio Formats <span class="field-hint">rank by priority</span></div>
          <div class="ordered-list">
            {#each selectedProfile.audioFormats as a, i}
              <div class="ordered-row">
                <span class="rank">{i+1}</span><span class="ordered-value">{a}</span>
                <button type="button" class="rank-btn" aria-label={`Move ${a} up`} on:click={() => { selectedProfile = { ...selectedProfile!, audioFormats: profileMoveUp(selectedProfile!.audioFormats, i) }; }} disabled={i===0}><ChevronUp size={13}/></button>
                <button type="button" class="rank-btn" aria-label={`Move ${a} down`} on:click={() => { selectedProfile = { ...selectedProfile!, audioFormats: profileMoveDown(selectedProfile!.audioFormats, i) }; }} disabled={i===selectedProfile.audioFormats.length-1}><ChevronDown size={13}/></button>
                <button type="button" class="rank-btn remove" aria-label={`Remove ${a}`} on:click={() => { selectedProfile = { ...selectedProfile!, audioFormats: selectedProfile!.audioFormats.filter(v=>v!==a) }; }}>✕</button>
              </div>
            {/each}
            <div class="chip-row">
              {#each ALL_AUDIO.filter(a => !selectedProfile!.audioFormats.includes(a)) as a}
                <button type="button" class="chip add" on:click={() => { selectedProfile = { ...selectedProfile!, audioFormats: [...selectedProfile!.audioFormats, a] }; }}>{a} +</button>
              {/each}
            </div>
          </div>
        </div>

        <!-- HDR ordered -->
        <div class="field">
          <div class="field-label">HDR Formats <span class="field-hint">rank by priority</span></div>
          <div class="ordered-list">
            {#each selectedProfile.hdrFormats as h, i}
              <div class="ordered-row">
                <span class="rank">{i+1}</span><span class="ordered-value">{h}</span>
                <button type="button" class="rank-btn" aria-label={`Move ${h} up`} on:click={() => { selectedProfile = { ...selectedProfile!, hdrFormats: profileMoveUp(selectedProfile!.hdrFormats, i) }; }} disabled={i===0}><ChevronUp size={13}/></button>
                <button type="button" class="rank-btn" aria-label={`Move ${h} down`} on:click={() => { selectedProfile = { ...selectedProfile!, hdrFormats: profileMoveDown(selectedProfile!.hdrFormats, i) }; }} disabled={i===selectedProfile.hdrFormats.length-1}><ChevronDown size={13}/></button>
                <button type="button" class="rank-btn remove" aria-label={`Remove ${h}`} on:click={() => { selectedProfile = { ...selectedProfile!, hdrFormats: selectedProfile!.hdrFormats.filter(v=>v!==h) }; }}>✕</button>
              </div>
            {/each}
            <div class="chip-row">
              {#each ALL_HDR.filter(h => !selectedProfile!.hdrFormats.includes(h)) as h}
                <button type="button" class="chip add" on:click={() => { selectedProfile = { ...selectedProfile!, hdrFormats: [...selectedProfile!.hdrFormats, h] }; }}>{h} +</button>
              {/each}
            </div>
          </div>
        </div>

        <div class="divider"></div>

        <!-- Languages chips -->
        <div class="field">
          <div class="field-label">Languages</div>
          <div class="chip-row">
            {#each ALL_LANGUAGES as lang}
              <button type="button" class="chip" class:on={selectedProfile.languages.includes(lang)} on:click={() => { selectedProfile = { ...selectedProfile!, languages: profileToggle(selectedProfile!.languages, lang) }; }}>{lang}</button>
            {/each}
          </div>
        </div>

        <div class="divider"></div>

        <!-- Flags -->
        <div class="field">
          <div class="field-label">Release Flags</div>
          <div class="flags-grid">
            <label class="flag-row">
              <input type="checkbox" bind:checked={selectedProfile.preferProper} />
              <div><strong>Prefer Proper</strong><span>Boost score when release is marked PROPER</span></div>
            </label>
            <label class="flag-row">
              <input type="checkbox" bind:checked={selectedProfile.preferRepack} />
              <div><strong>Prefer Repack</strong><span>Boost score when release is marked REPACK</span></div>
            </label>
            <label class="flag-row">
              <input type="checkbox" bind:checked={selectedProfile.rejectCam} />
              <div><strong>Reject CAM / TS / Telecine</strong><span>Hard-reject low-quality cam captures and telesyncs</span></div>
            </label>
            <label class="flag-row">
              <input type="checkbox" bind:checked={selectedProfile.allowUpgrade} />
              <div><strong>Allow Quality Upgrade</strong><span>Periodically re-search available items for a higher-quality release</span></div>
            </label>
          </div>
        </div>

        <div class="divider"></div>

        <!-- Cutoff + minimum age -->
        <div class="field">
          <div class="field-label">Upgrade Cutoff</div>
          <div class="size-row">
            <label>
              <span>Cutoff Resolution</span>
              <Select.Root type="single" bind:value={selectedProfile.cutoffResolution}>
                <Select.Trigger class="size-input w-full">{selectedProfile.cutoffResolution || 'No cutoff'}</Select.Trigger>
                <Select.Content>
                  <Select.Item value="">No cutoff</Select.Item>
                  {#each ALL_RESOLUTIONS as r}
                    <Select.Item value={r}>{r}</Select.Item>
                  {/each}
                </Select.Content>
              </Select.Root>
            </label>
            <label>
              <span>Minimum Age (hours)</span>
              <input type="number" min="0" bind:value={selectedProfile.minimumAgeHours} class="size-input" placeholder="0 = no delay" />
            </label>
          </div>
          <p class="field-hint" style="margin-top:4px">Stop upgrading once resolution reaches cutoff. Minimum age rejects releases posted within N hours.</p>
        </div>

        <div class="divider"></div>

        <div class="field">
          <div class="field-label">Upgrade Threshold</div>
          <div class="size-row">
            <label>
              <span>Minimum CF Upgrade</span>
              <input type="number" min="0" bind:value={selectedProfile.minimumUpgradeCustomFormatScore} class="size-input" placeholder="0 = no minimum" />
            </label>
          </div>
          <p class="field-hint" style="margin-top:4px">When upgrades are enabled, the candidate must improve the custom-format subtotal by at least this amount over the current release.</p>
        </div>

        <div class="divider"></div>

        <!-- Size limits -->
        <div class="field">
          <div class="field-label">Size Limits</div>
          <div class="size-row">
            <label><span>Min (MB/min)</span><input type="number" min="0" bind:value={selectedProfile.minMbPerMinute} class="size-input" placeholder="0 = no limit" /></label>
            <label><span>Max (MB/min)</span><input type="number" min="0" bind:value={selectedProfile.maxMbPerMinute} class="size-input" placeholder="0 = no limit" /></label>
          </div>
          <p class="field-hint" style="margin-top:4px">Applied per runtime minute. If runtime metadata is missing, size limits are skipped instead of hard-rejecting the release.</p>
        </div>

        <div class="divider"></div>

        <!-- Exclude patterns -->
        <div class="field">
          <div class="field-label">Exclude Patterns <span class="field-hint">(regex, one per line — titles matching any pattern are rejected)</span></div>
          <textarea
            class="exclude-patterns-input"
            rows="4"
            placeholder="e.g. \.FRENCH\.\n\.GERMAN\.\nHardcoded"
            value={(selectedProfile.excludePatterns ?? []).join('\n')}
            on:change={(e) => { selectedProfile = { ...selectedProfile!, excludePatterns: (e.currentTarget as HTMLTextAreaElement).value.split('\n').map(s => s.trim()).filter(Boolean) }; }}
          ></textarea>
        </div>

        <div class="divider"></div>

        <div class="editor-actions">
          {#if selectedProfile.id && !selectedProfile.isDefault}
            <Button kind="danger" on:click={() => selectedProfile && deleteSelectedProfile(selectedProfile)} disabled={profileSaving}>
              <Trash2 size={15} /> Delete
            </Button>
          {/if}
          <Button kind="primary" on:click={saveSelectedProfile} disabled={profileSaving}>
            <Save size={15} /> {profileSaving ? 'Saving…' : 'Save Profile'}
          </Button>
        </div>
      </Panel>
    </div>
  {:else}
    <div class="empty-state">Select a profile to edit, or create a new one.</div>
  {/if}
</div>
{/if}

<style>
  .empty { color: var(--muted-foreground); padding: 12px 0; }

  /* responsive */

  @media (max-width: 600px) {
    .size-row { grid-template-columns: 1fr; }
  }

  .ordered-list { display: grid; gap: 6px; }
  .ordered-row { display: flex; align-items: center; gap: 8px; padding: 8px 10px; border-radius: 10px; border: 1px solid hsl(0 0% 100% / 0.06); background: hsl(0 0% 100% / 0.03); }
  .rank { min-width: 22px; font-size: 11px; font-weight: 700; font-family: 'JetBrains Mono', monospace; color: color-mix(in oklch, var(--primary), white 40%); }
  .ordered-value { flex: 1; font-size: 13px; font-family: 'JetBrains Mono', monospace; }
  .rank-btn { display: grid; place-items: center; width: 26px; height: 26px; border-radius: 7px; border: 1px solid hsl(0 0% 100% / 0.06); background: transparent; color: var(--muted-foreground); cursor: pointer; font-size: 12px; }
  .rank-btn:hover { background: hsl(0 0% 100% / 0.08); color: var(--foreground); }
  .rank-btn:disabled { opacity: 0.3; cursor: default; }
  .rank-btn.remove:hover { background: hsl(0 72% 51% / 0.15); color: hsl(0 96% 82%); }
  .chip-row { display: flex; flex-wrap: wrap; gap: 6px; margin-top: 8px; }
  .chip { padding: 5px 12px; border-radius: 10px; border: 1px solid hsl(0 0% 100% / 0.08); background: hsl(0 0% 100% / 0.04); color: var(--muted-foreground); font-size: 12px; font-family: 'JetBrains Mono', monospace; cursor: pointer; transition: all 0.12s; }
  .chip.on { background: var(--primary); border-color: var(--primary); color: var(--primary-foreground); }
  .chip.add { border-style: dashed; font-size: 11px; }
  .chip.add:hover, .chip:not(.on):hover { background: hsl(0 0% 100% / 0.08); color: var(--foreground); }
  .flags-grid { display: grid; gap: 10px; }
  .flag-row { display: flex; align-items: flex-start; gap: 12px; padding: 12px 14px; border-radius: 12px; border: 1px solid hsl(0 0% 100% / 0.06); background: hsl(0 0% 100% / 0.03); cursor: pointer; }
  .flag-row input[type=checkbox] { width: 16px; height: 16px; flex-shrink: 0; margin-top: 2px; accent-color: var(--primary); cursor: pointer; }
  .flag-row strong { display: block; font-size: 13px; margin-bottom: 2px; }
  .flag-row span { display: block; font-size: 12px; color: var(--muted-foreground); }
  .size-row { display: grid; grid-template-columns: 1fr 1fr; gap: 12px; }
  .size-row label { display: grid; gap: 6px; }
  .size-row span { font-size: 12px; color: var(--muted-foreground); }
  .size-input { width: 100%; font-family: 'JetBrains Mono', monospace; }
  .editor-actions { display: flex; justify-content: flex-end; gap: 10px; margin-top: 6px; }
  .exclude-patterns-input { width: 100%; font-family: 'JetBrains Mono', monospace; resize: vertical; }

  .qdef-shell { display: grid; gap: 20px; }
  :global(.qdef-table td) { padding: 6px 12px; }
  .qdef-input { width: 90px; font-size: 12px; font-family: 'JetBrains Mono', monospace; }

  /* restored: still used by this tab */
  .quality-sub-tabs { display: flex; gap: 4px; margin-bottom: 16px; padding: 4px; border-radius: 12px; background: hsl(0 0% 100% / 0.04); border: 1px solid hsl(0 0% 100% / 0.06); width: fit-content; }
</style>
