<script lang="ts">
  /**
   * Stat tile: small caps label, large value, optional detail line. The
   * tone colours the value; colour is reserved for states that need
   * attention. Extra content (e.g. a progress bar) goes in the slot.
   */
  export let label = '';
  export let value: string | number = '';
  export let detail = '';
  export let tone: 'neutral' | 'ok' | 'warn' | 'danger' | 'primary' = 'neutral';
  /** Highlights the card with an accent border/background, for a standout metric. */
  export let accent = false;
  const toneClass = {
    neutral: 'text-foreground',
    ok: 'text-status-available',
    warn: 'text-status-warning',
    danger: 'text-status-failed',
    primary: 'text-primary'
  };
</script>

<div
  class="flex min-w-0 flex-col gap-1 rounded-xl border px-4 py-3.5 {accent ? 'border-primary/20 bg-primary/5' : tone === 'danger' ? 'border-status-failed/30 bg-card/80' : 'border-border bg-card/80'}"
>
  <div class="text-[10px] font-bold uppercase tracking-[0.1em] text-muted-foreground">{label}</div>
  <div class="font-mono text-[1.75rem] font-bold leading-none tracking-tight tabular-nums {toneClass[tone]}">{value}</div>
  {#if detail}
    <div class="line-clamp-2 text-[11px] text-muted-foreground">{detail}</div>
  {/if}
  <slot />
</div>
