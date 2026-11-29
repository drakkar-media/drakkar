import { goto } from '$app/navigation';

/**
 * Writes (or removes, for empty/default values) query parameters on the
 * current URL without navigating, so filters and tabs survive reloads and
 * can be linked to.
 */
export function setSearchParams(values: Record<string, string | null | undefined>): void {
  const url = new URL(window.location.href);
  for (const [key, value] of Object.entries(values)) {
    if (value) url.searchParams.set(key, value);
    else url.searchParams.delete(key);
  }
  if (url.href === window.location.href) return;
  void goto(url, { replace: true, shallow: true, state: {} });
}

/** Reads a query parameter from the current URL. */
export function getSearchParam(key: string): string | null {
  return new URL(window.location.href).searchParams.get(key);
}
