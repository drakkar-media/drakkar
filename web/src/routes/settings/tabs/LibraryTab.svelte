<script lang="ts">
  /** Library tab: root folders, naming formats (informational), and the
   * watch folder / default profiles from the shared settings draft. */
  import ShieldAlert from '@lucide/svelte/icons/shield-alert';
  import Panel from '#lib/components/Panel.svelte';
  import StatusPill from '#lib/components/StatusPill.svelte';
  import * as Select from '#lib/components/ui/select/index.js';
  import type { FullSettings, QualityProfile } from '#lib/types.js';

  export let draft: FullSettings | null;
  export let profiles: QualityProfile[];

  function profileOptionLabel(name: string): string {
    if (!name) return '— none —';
    const p = profiles.find((x) => x.name === name);
    return p ? `${p.name}${p.isDefault ? ' (default)' : ''}` : name;
  }
</script>

<div class="grid-2">
  <Panel title="Root Folders" subtitle="Host-side directories where Drakkar publishes media symlinks.">
    <div class="root-folders">
      <div class="root-row">
        <div class="root-path mono">/mnt/drakkar/media/movies</div>
        <StatusPill tone="ok">Movies</StatusPill>
      </div>
      <div class="root-row">
        <div class="root-path mono">/mnt/drakkar/media/tv</div>
        <StatusPill tone="ok">TV Shows</StatusPill>
      </div>
    </div>
    <div class="config-hint">
      <ShieldAlert size={14} />
      Root folder paths are compile-time defaults. Restart the container to change them via environment variables.
    </div>
  </Panel>

  <Panel title="Symlinks Instead of Copies" subtitle="How Drakkar publishes media — no disk duplication, instant availability.">
    <div class="hardlink-box">
      <div class="hardlink-icon">🔗</div>
      <div>
        <strong>Drakkar uses symlinks</strong>
        <p>Instead of copying or hardlinking files, Drakkar creates a lightweight symlink pointing to the virtual VFS path. This means <em>zero disk usage</em> for published media — the content stays remote on Usenet and is fetched on demand.</p>
        <p>Plex and Jellyfin follow the symlink into the FUSE mount transparently.</p>
      </div>
    </div>
  </Panel>
</div>

<div class="grid-2">
  <Panel title="Movie Naming" subtitle="Format used for published movie folders and files.">
    <div class="naming-section">
      <div class="naming-row">
        <span class="naming-label">Folder Format</span>
        <code class="naming-token">&#123;Movie Title&#125; (&#123;Release Year&#125;) &#123;tmdb-&#123;TmdbId&#125;&#125;</code>
      </div>
      <div class="naming-example mono">Dune (2021) &#123;tmdb-438631&#125;/</div>
      <div class="naming-row">
        <span class="naming-label">File Format</span>
        <code class="naming-token">&#123;Movie Title&#125; (&#123;Release Year&#125;).&#123;ext&#125;</code>
      </div>
      <div class="naming-example mono">Dune (2021).mkv</div>
    </div>
  </Panel>

  <Panel title="Episode Naming" subtitle="Format used for published TV show folders and episode files.">
    <div class="naming-section">
      <div class="naming-row">
        <span class="naming-label">Series Folder</span>
        <code class="naming-token">&#123;Series Title&#125; (&#123;Series Year&#125;) &#123;tvdb-&#123;TvdbId&#125;&#125;</code>
      </div>
      <div class="naming-example mono">Loki (2021) &#123;tvdb-362472&#125;/</div>
      <div class="naming-row">
        <span class="naming-label">Episode Format</span>
        <code class="naming-token">&#123;Series Title&#125; - S&#123;season:00&#125;E&#123;episode:00&#125;.&#123;ext&#125;</code>
      </div>
      <div class="naming-example mono">Loki (2021) - S02E01.mkv</div>
    </div>
  </Panel>
</div>
{#if draft}
  <div class="grid-2 mt-4">
      <Panel title="Watch Folder" subtitle="NZB files dropped here are imported automatically (path inside the Drakkar container). Imported files move to .imported/, failures to .failed/.">
        <div class="form-grid">
          <label class="form-field">
            <span>Folder <small class="field-hint-inline">(empty = off)</small></span>
            <input type="text" bind:value={draft.library.watchDir} placeholder="/app/data/watch" autocomplete="off" />
          </label>
        </div>
      </Panel>

      <Panel title="Default Quality Profiles" subtitle="Fallback profiles used when Seerr doesn't specify one.">
        <div class="form-grid">
          <label class="form-field">
            <span>Default Movie Profile</span>
            <Select.Root type="single" bind:value={draft.library.defaultMovieProfile}>
              <Select.Trigger class="w-full">{profileOptionLabel(draft.library.defaultMovieProfile)}</Select.Trigger>
              <Select.Content>
                <Select.Item value="">— none —</Select.Item>
                {#each profiles as p}
                  <Select.Item value={p.name}>{p.name}{p.isDefault ? ' (default)' : ''}</Select.Item>
                {/each}
              </Select.Content>
            </Select.Root>
          </label>
          <label class="form-field">
            <span>Default TV Profile</span>
            <Select.Root type="single" bind:value={draft.library.defaultTvProfile}>
              <Select.Trigger class="w-full">{profileOptionLabel(draft.library.defaultTvProfile)}</Select.Trigger>
              <Select.Content>
                <Select.Item value="">— none —</Select.Item>
                {#each profiles as p}
                  <Select.Item value={p.name}>{p.name}{p.isDefault ? ' (default)' : ''}</Select.Item>
                {/each}
              </Select.Content>
            </Select.Root>
          </label>
        </div>
      </Panel>
  </div>
{/if}

<style>
  .root-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    padding: 12px 14px;
    border-radius: 12px;
    border: 1px solid hsl(0 0% 100% / 0.06);
    background: hsl(0 0% 100% / 0.03);
  }
  .root-path { font-size: 12px; color: var(--foreground); }

  .hardlink-icon { font-size: 1.8rem; flex-shrink: 0; }
  .hardlink-box strong { display: block; font-size: 14px; margin-bottom: 6px; }
  .hardlink-box p { margin: 0 0 8px; font-size: 13px; color: var(--muted-foreground); line-height: 1.6; }
  .hardlink-box em { color: color-mix(in oklch, var(--primary), white 40%); font-style: normal; font-weight: 600; }

  .naming-row { display: flex; align-items: baseline; gap: 10px; flex-wrap: wrap; }
  .naming-label { font-size: 12px; color: var(--muted-foreground); min-width: 120px; flex-shrink: 0; }
  .naming-token {
    padding: 3px 8px;
    border-radius: 7px;
    border: 1px solid hsl(0 0% 100% / 0.08);
    background: hsl(0 0% 100% / 0.05);
    font-size: 12px;
    font-family: 'JetBrains Mono', monospace;
    color: var(--foreground);
  }
  .naming-example {
    font-size: 12px;
    color: var(--muted-foreground);
    padding-left: 130px;
  }

  /* restored: still used by this tab */
  .mono { font-family: 'JetBrains Mono', monospace; }
  .root-folders { display: grid; gap: 10px; }
  .hardlink-box { display: flex; gap: 14px; padding: 14px; border-radius: 14px; border: 1px solid color-mix(in oklch, var(--primary) 20%, transparent); background: color-mix(in oklch, var(--primary) 6%, transparent); }
  .naming-section { display: grid; gap: 10px; }
  .config-hint { display: flex; align-items: center; gap: 8px; margin-top: 14px; padding: 10px 14px; border-radius: 12px; border: 1px solid hsl(38 96% 55% / 0.2); background: hsl(38 96% 55% / 0.08); color: hsl(38 100% 72%); font-size: 12px; }
</style>
