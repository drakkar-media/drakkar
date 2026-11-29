import { api } from './api.js';
import { errorMessage } from './format.js';
import { toastError, toastSuccess } from './toast.js';
import type { DiscoverMediaItem, LibraryItem } from './types.js';

/**
 * Adapts a TMDB discover/search result into the LibraryItem shape
 * PosterCard expects. Results the backend matched to the library keep
 * their library id and state, so the card shows status instead of a
 * request button.
 */
export function discoverAsLibraryItem(item: DiscoverMediaItem): LibraryItem {
  return {
    id: item.id ?? 0,
    mediaType: item.mediaType,
    title: item.title,
    year: item.year,
    overview: item.overview,
    posterUrl: item.posterUrl,
    backdropUrl: item.backdropUrl,
    available: item.available ?? false,
    requestedAt: '',
    queueState: item.queueState ?? '',
    failureReason: '',
    tmdbId: item.tmdbId,
    imdbId: item.imdbId,
    availableCount: item.availableCount,
    missingCount: item.missingCount
  };
}

/** Requests a title that is not in the library yet; true on success. */
export async function requestTitle(item: LibraryItem): Promise<boolean> {
  if (!item.tmdbId) return false;
  const mediaType = item.mediaType === 'tv' || item.mediaType === 'episode' ? 'tv' : 'movie';
  try {
    const result = await api.requestMedia(item.tmdbId, mediaType);
    toastSuccess(result.queued ? `Requested ${item.title} — finishing up in background` : `Requested ${item.title} — ${result.created} item(s) added`);
    return true;
  } catch (err) {
    toastError(errorMessage(err));
    return false;
  }
}
