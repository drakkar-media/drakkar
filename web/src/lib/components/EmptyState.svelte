<script lang="ts">
  /**
   * Centered message box for loading, empty and "nothing matches" states.
   * `compact` uses less padding for inline sections.
   */
  export let compact = false;
  export let title = '';
</script>

<div class="rounded-xl border border-border bg-white/[0.02] text-center text-sm text-muted-foreground {compact ? 'p-5' : 'p-8'}" role="status">
  {#if title}<p class="font-medium text-foreground">{title}</p>{/if}
  <div class:mt-1={!!title}><slot /></div>
</div>
