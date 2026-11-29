/** Busy-flag helpers owned by the settings page; tabs report long-running
 * actions through them so the page can hold back background reloads. */
export type IsBusy = (key: string) => boolean;
export type SetBusy = (key: string, value: boolean) => void;

/** Adds v to arr, or removes it when already present. */
export function profileToggle(arr: string[], v: string): string[] {
  return arr.includes(v) ? arr.filter((x) => x !== v) : [...arr, v];
}
