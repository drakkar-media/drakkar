<script lang="ts">
  /**
   * Inline callout for errors and warnings that belong to a page section
   * (as opposed to a transient toast).
   */
  export let tone: 'danger' | 'warning' | 'info' = 'danger';
  export let title = '';
  const tones = {
    danger: 'border-status-failed/30 bg-status-failed/5',
    warning: 'border-status-warning/30 bg-status-warning/5',
    info: 'border-border bg-muted/30'
  };
</script>

<div class="rounded-xl border p-5 text-sm {tones[tone]}" role={tone === 'danger' ? 'alert' : 'status'}>
  {#if title}<p class="font-medium text-foreground">{title}</p>{/if}
  <div class="text-muted-foreground" class:mt-1={!!title}><slot /></div>
</div>
