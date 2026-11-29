import { redirect } from '@sveltejs/kit';

/** The queue view lives on /downloads. */
export function load() {
  throw redirect(307, '/downloads');
}
