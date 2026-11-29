<script lang="ts">
  /**
   * Prev/next (and optional first/last) pager for a numbered page range.
   * Renders nothing when there's only one page. Stateless: dispatches a
   * `change` event with the target page number and relies on the caller to
   * update the `page` prop in response.
   */
  import { createEventDispatcher } from 'svelte';
  import ChevronLeft from '@lucide/svelte/icons/chevron-left';
  import ChevronRight from '@lucide/svelte/icons/chevron-right';
  import ChevronsLeft from '@lucide/svelte/icons/chevrons-left';
  import ChevronsRight from '@lucide/svelte/icons/chevrons-right';

  export let page: number = 1;
  export let totalPages: number = 1;
  export let showFirstLast: boolean = true;
  export let label: string = 'Pagination';

  const dispatch = createEventDispatcher<{ change: number }>();

  function go(n: number) {
    const target = Math.max(1, Math.min(totalPages, n));
    if (target !== page) dispatch('change', target);
  }
</script>

{#if totalPages > 1}
  <nav class="pagination" aria-label={label}>
    {#if showFirstLast}
      <button type="button" class="pg-btn" disabled={page <= 1} aria-label="First page" on:click={() => go(1)}>
        <ChevronsLeft size={15} aria-hidden="true" />
      </button>
    {/if}
    <button type="button" class="pg-btn" disabled={page <= 1} aria-label="Previous page" on:click={() => go(page - 1)}>
      <ChevronLeft size={15} aria-hidden="true" />
    </button>
    <span class="pg-info" aria-live="polite">Page {page} of {totalPages}</span>
    <button type="button" class="pg-btn" disabled={page >= totalPages} aria-label="Next page" on:click={() => go(page + 1)}>
      <ChevronRight size={15} aria-hidden="true" />
    </button>
    {#if showFirstLast}
      <button type="button" class="pg-btn" disabled={page >= totalPages} aria-label="Last page" on:click={() => go(totalPages)}>
        <ChevronsRight size={15} aria-hidden="true" />
      </button>
    {/if}
  </nav>
{/if}

<style>
  .pagination { display: flex; align-items: center; gap: 6px; }
  .pg-btn {
    display: inline-flex; align-items: center; justify-content: center;
    min-width: 32px; height: 32px; padding: 0 8px; border-radius: var(--radius-md, 8px); font-size: 13px; cursor: pointer;
    background: var(--background); border: 1px solid var(--border);
    color: var(--foreground); transition: background 0.15s;
  }
  .pg-btn:hover:not(:disabled) { background: var(--muted); }
  .pg-btn:focus-visible { outline: 2px solid var(--ring); outline-offset: 2px; }
  .pg-btn:disabled { opacity: 0.35; cursor: default; }
  .pg-info { font-size: 13px; color: var(--muted-foreground); padding: 0 4px; }
</style>
