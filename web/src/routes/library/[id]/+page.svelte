<script lang="ts">
  import { errorMessage } from '#lib/format.js';
  /**
   * Redirects a legacy per-library-item URL to the merged media detail page.
   *
   * Resolves the library item ID from the route, fetches its detail record,
   * and derives the canonical merged-detail href (keyed by media type, title,
   * year, and external IDs) before replacing the current history entry.
   */
  import { goto } from '$app/navigation';
  import { page } from '$app/state';
  import { onMount } from 'svelte';
  import { api } from '#lib/api.js';
  import { detailsHref } from '#lib/detailsHref.js';
  import { toastError } from '#lib/toast.js';

  let loading = true;
  let loadErrorText = '';

  async function redirectToMergedDetail() {
    loading = true;
    loadErrorText = '';
    try {
      const libraryItemID = Number(page.params.id);
      const detail = await api.libraryDetail(libraryItemID);
      const href = detailsHref({
        mediaType: detail.mediaType,
        title: detail.title,
        year: detail.year,
        tmdbId: detail.tmdbId,
        imdbId: detail.imdbId
      });
      await goto(href, { replace: true });
    } catch (error) {
      loadErrorText = errorMessage(error);
      toastError(loadErrorText);
    } finally {
      loading = false;
    }
  }

  onMount(() => {
    void redirectToMergedDetail();
  });
</script>

<svelte:head><title>Redirecting… — Drakkar</title></svelte:head>

{#if loading}
  <div class="empty-state">Opening merged details…</div>
{:else if loadErrorText}
  <div class="empty-state">{loadErrorText}</div>
{/if}
