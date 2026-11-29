<script lang="ts">
  /** Release Filtering tab: block/penalty rules by release group, title
   * pattern or regex, plus a title tester. */
  import { onMount } from 'svelte';
  import Plus from '@lucide/svelte/icons/plus';
  import Save from '@lucide/svelte/icons/save';
  import Trash2 from '@lucide/svelte/icons/trash-2';
  import Button from '#lib/components/Button.svelte';
  import Panel from '#lib/components/Panel.svelte';
  import * as Select from '#lib/components/ui/select/index.js';
  import { api } from '#lib/api.js';
  import { toastError, toastSuccess } from '#lib/toast.js';
  import { runAction, confirmed } from '#lib/actions.js';
  import type { BlockTestResult, ReleaseBlockRule } from '#lib/types.js';

  // ── Release block rules ──────────────────────────────────────────────────
  let blockRules: ReleaseBlockRule[] = [];
  let bfSaving = false;
  let editingRule: ReleaseBlockRule | null = null;
  let testTitle = '';
  let testMediaType: 'movie' | 'tv' | 'both' = 'both';
  let testResult: BlockTestResult | null = null;
  let testRunning = false;

  function blankRule(): ReleaseBlockRule {
    return { type: 'release_group', pattern: '', mediaType: 'both', action: 'block', scorePenalty: 0, enabled: true, source: 'custom', note: '' };
  }

  async function loadBlockRules() {
    try {
      const res = await api.listReleaseBlockRules();
      blockRules = res.items ?? [];
    } catch { /* ignore */ }
  }

  async function saveBlockRule() {
    if (!editingRule) return;
    bfSaving = true;
    try {
      let saved: ReleaseBlockRule;
      if (editingRule.id) {
        saved = await api.updateReleaseBlockRule(editingRule);
        blockRules = blockRules.map(r => r.id === saved.id ? saved : r);
      } else {
        saved = await api.createReleaseBlockRule(editingRule);
        blockRules = [...blockRules, saved];
      }
      editingRule = null;
      toastSuccess('Saved');
    } catch (err) { toastError(err instanceof Error ? err.message : String(err)); }
    finally { bfSaving = false; }
  }

  async function deleteBlockRule(id: number) {
    if (!confirmed('Delete this block rule?')) return;
    await runAction(() => api.deleteReleaseBlockRule(id), {
      setWorking: () => {},
      successMessage: () => 'Deleted',
      afterSuccess: () => {
        blockRules = blockRules.filter(r => r.id !== id);
        editingRule = null;
      }
    });
  }

  async function runBlockTest() {
    if (!testTitle.trim()) return;
    testRunning = true;
    testResult = null;
    try {
      testResult = await api.testReleaseBlockRule(testTitle.trim(), testMediaType);
    } catch (err) { toastError(err instanceof Error ? err.message : String(err)); }
    finally { testRunning = false; }
  }

  $: blockRuleGroups = {
    release_group: blockRules.filter(r => r.type === 'release_group'),
    title_pattern: blockRules.filter(r => r.type === 'title_pattern'),
    regex: blockRules.filter(r => r.type === 'regex'),
    missing_release_group: blockRules.filter(r => r.type === 'missing_release_group'),
  };

  const rfTypeLabels: Record<string, string> = { release_group: 'Release Group', title_pattern: 'Title Pattern', regex: 'Regex', missing_release_group: 'Missing Release Group' };
  const rfMediaTypeLabels: Record<string, string> = { both: 'Both', movie: 'Movie only', tv: 'TV only' };
  const rfActionLabels: Record<string, string> = { block: 'Block (reject release)', penalty: 'Penalty (reduce score)' };
  const testMediaTypeLabels: Record<string, string> = { both: 'Both', movie: 'Movie', tv: 'TV' };

  onMount(() => {
    void loadBlockRules();
  });
</script>

<Panel title="Release Filtering" subtitle="Block or penalise known low-quality releases by group, title pattern, or regex. Default rules are from TRaSH Guides LQ lists.">
  <div class="settings-list-layout">
    <!-- Rule list -->
    <div class="settings-list">
      <div class="settings-list-header">
        <span>Rules ({blockRules.filter(r => r.enabled).length}/{blockRules.length} enabled)</span>
        <Button kind="secondary" on:click={() => { editingRule = blankRule(); }}>
          <Plus size={14} /> New
        </Button>
      </div>

      {#each [['release_group','Release Groups'], ['title_pattern','Title Patterns'], ['regex','Regex'], ['missing_release_group','Missing Group']] as [typeKey, typeLabel] (typeKey)}
        {@const group = blockRules.filter(r => r.type === typeKey)}
        {#if group.length > 0}
          <div class="settings-type-header">{typeLabel} <span class="settings-count-badge">{group.filter(r => r.enabled).length}/{group.length}</span></div>
          {#each group as rule (rule.id)}
            <button class="settings-list-item" class:active={editingRule?.id === rule.id} class:disabled={!rule.enabled}
              on:click={() => { editingRule = { ...rule }; testResult = null; }}>
              <span class="settings-list-item-name">{rule.pattern || '(any)'}</span>
              <span class="settings-badge-row">
                {#if rule.mediaType !== 'both'}<span class="settings-badge settings-badge-media">{rule.mediaType}</span>{/if}
                <span class="settings-badge {rule.action === 'block' ? 'settings-badge-block' : 'settings-badge-penalty'}">
                  {rule.action === 'block' ? 'block' : `-${rule.scorePenalty}`}
                </span>
                {#if rule.source !== 'custom'}<span class="settings-badge settings-badge-info">{rule.source}</span>{/if}
                {#if !rule.enabled}<span class="settings-badge settings-disabled-badge">off</span>{/if}
              </span>
            </button>
          {/each}
        {/if}
      {/each}

      {#if blockRules.length === 0}
        <div class="empty-state">No rules yet.</div>
      {/if}
    </div>

    <!-- Editor + test tool -->
    <div class="settings-editor">
      {#if editingRule}
        <div class="field">
          <label class="field-label" for="rf-type">Type</label>
          <Select.Root type="single" value={editingRule.type} onValueChange={(v) => { if (editingRule) editingRule.type = v as ReleaseBlockRule['type']; }} disabled={editingRule.id !== undefined && editingRule.source !== 'custom'}>
            <Select.Trigger id="rf-type" class="w-full">{rfTypeLabels[editingRule.type]}</Select.Trigger>
            <Select.Content>
              <Select.Item value="release_group">Release Group</Select.Item>
              <Select.Item value="title_pattern">Title Pattern</Select.Item>
              <Select.Item value="regex">Regex</Select.Item>
              <Select.Item value="missing_release_group">Missing Release Group</Select.Item>
            </Select.Content>
          </Select.Root>
        </div>
        {#if editingRule.type !== 'missing_release_group'}
          <div class="field">
            <label class="field-label" for="rf-pattern-input">Pattern
              {#if editingRule.type === 'regex'}<span class="field-hint">(regex, case-insensitive)</span>{/if}
              {#if editingRule.type === 'title_pattern'}<span class="field-hint">(substring match, dots normalised)</span>{/if}
              {#if editingRule.type === 'release_group'}<span class="field-hint">(parsed group after last "-")</span>{/if}
            </label>
            <input id="rf-pattern-input" type="text" bind:value={editingRule.pattern}
              placeholder={editingRule.type === 'release_group' ? 'e.g. GalaxyRG' : editingRule.type === 'title_pattern' ? 'e.g. AI Upscale' : '(?i)upscal(e|ed)'}
              disabled={editingRule.id !== undefined && editingRule.source !== 'custom'} />
          </div>
        {/if}
        <div class="field">
          <label class="field-label" for="rf-mediatype">Media type</label>
          <Select.Root type="single" value={editingRule.mediaType} onValueChange={(v) => { if (editingRule) editingRule.mediaType = v as ReleaseBlockRule['mediaType']; }} disabled={editingRule.id !== undefined && editingRule.source !== 'custom'}>
            <Select.Trigger id="rf-mediatype" class="w-full">{rfMediaTypeLabels[editingRule.mediaType]}</Select.Trigger>
            <Select.Content>
              <Select.Item value="both">Both</Select.Item>
              <Select.Item value="movie">Movie only</Select.Item>
              <Select.Item value="tv">TV only</Select.Item>
            </Select.Content>
          </Select.Root>
        </div>
        <div class="field">
          <label class="field-label" for="rf-action">Action</label>
          <Select.Root type="single" value={editingRule.action} onValueChange={(v) => { if (editingRule) editingRule.action = v as ReleaseBlockRule['action']; }} disabled={editingRule.id !== undefined && editingRule.source !== 'custom'}>
            <Select.Trigger id="rf-action" class="w-full">{rfActionLabels[editingRule.action]}</Select.Trigger>
            <Select.Content>
              <Select.Item value="block">Block (reject release)</Select.Item>
              <Select.Item value="penalty">Penalty (reduce score)</Select.Item>
            </Select.Content>
          </Select.Root>
        </div>
        {#if editingRule.action === 'penalty'}
          <div class="field">
            <label class="field-label" for="rf-penalty">Score penalty <span class="field-hint">(positive = points subtracted)</span></label>
            <input id="rf-penalty" type="number" bind:value={editingRule.scorePenalty} min="0"
              disabled={editingRule.id !== undefined && editingRule.source !== 'custom'} />
          </div>
        {/if}
        <div class="field">
          <label class="field-label" for="rf-note">Note <span class="field-hint">(optional)</span></label>
          <input id="rf-note" type="text" bind:value={editingRule.note} placeholder="Why this rule exists" />
        </div>
        <label class="flag-row">
          <input type="checkbox" bind:checked={editingRule.enabled} />
          <div><strong>Enabled</strong><span>Apply this rule when scoring releases</span></div>
        </label>
        <div class="editor-actions" style="margin-top:16px">
          {#if editingRule.id && editingRule.source === 'custom'}
            <Button kind="danger" on:click={() => editingRule?.id && deleteBlockRule(editingRule.id)}>
              <Trash2 size={15} /> Delete
            </Button>
          {/if}
          <Button kind="ghost" on:click={() => { editingRule = null; testResult = null; }}>Cancel</Button>
          <Button kind="primary" on:click={saveBlockRule} disabled={bfSaving}>
            <Save size={15} /> {bfSaving ? 'Saving…' : 'Save'}
          </Button>
        </div>
        {#if editingRule.source !== 'custom'}
          <p class="settings-readonly-note">Default and TRaSH rules: only <strong>enabled</strong> and <strong>note</strong> can be changed. To customise, add a new custom rule.</p>
        {/if}
      {:else}
        <div class="empty-state">Select a rule to edit, or add a new custom rule.</div>
      {/if}

      <!-- Test tool -->
      <div class="settings-test-panel">
        <div class="settings-test-header">Test a release title</div>
        <div class="settings-test-row">
          <input type="text" bind:value={testTitle} placeholder="Movie.Title.2025.1080p.WEB-DL-GalaxyRG"
            style="flex:1" on:keydown={(e) => e.key === 'Enter' && runBlockTest()} />
          <Select.Root type="single" value={testMediaType} onValueChange={(v) => { testMediaType = v as 'movie' | 'tv' | 'both'; }}>
            <Select.Trigger style="width:100px">{testMediaTypeLabels[testMediaType]}</Select.Trigger>
            <Select.Content>
              <Select.Item value="both">Both</Select.Item>
              <Select.Item value="movie">Movie</Select.Item>
              <Select.Item value="tv">TV</Select.Item>
            </Select.Content>
          </Select.Root>
          <Button kind="secondary" on:click={runBlockTest} disabled={testRunning || !testTitle.trim()}>
            {testRunning ? '…' : 'Test'}
          </Button>
        </div>
        {#if testResult}
          <div class="settings-test-result" class:blocked={testResult.blocked} class:allowed={testResult.allowed && testResult.scorePenalty === 0}>
            <strong>{testResult.blocked ? '🚫 Blocked' : testResult.scorePenalty > 0 ? `⚠ Penalty −${testResult.scorePenalty}` : '✓ Allowed'}</strong>
            {#if testResult.matchedRules.length > 0}
              <ul class="settings-test-matches">
                {#each testResult.matchedRules as m}
                  <li><span class="settings-badge settings-badge-info">{m.type}</span> {m.reason}</li>
                {/each}
              </ul>
            {/if}
          </div>
        {/if}
      </div>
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
