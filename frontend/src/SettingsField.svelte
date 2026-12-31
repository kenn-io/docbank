<script lang="ts">
  import type { Snippet } from "svelte";

  let {
    label,
    id,
    hint,
    status = "",
    error = "",
    children,
  }: {
    label: string;
    /** The control's id; groups without one are named by the label instead. */
    id?: string;
    hint?: string;
    /** The only sign an action worked, such as "Backed up …". */
    status?: string;
    error?: string;
    children: Snippet;
  } = $props();
  const labelID = $props.id();
</script>

<div class="field" role={id ? undefined : "group"} aria-labelledby={id ? undefined : labelID}>
  {#if id}
    <label class="label" for={id}>{label}</label>
  {:else}
    <span class="label" id={labelID}>
      {label}
    </span>
  {/if}
  <div class="control">
    {@render children()}
    {#if hint}<p class="hint" id={id ? `${id}-hint` : undefined}>{hint}</p>{/if}
    {#if status}<p class="status" role="status">{status}</p>{/if}
    {#if error}<p class="error" role="alert" id={id ? `${id}-error` : undefined}>{error}</p>{/if}
  </div>
</div>

<style>
  .field {
    display: grid;
    grid-template-columns: minmax(9rem, 13rem) minmax(0, 1fr);
    align-items: start;
    gap: var(--space-2) var(--space-6);
  }

  .label {
    padding-top: var(--space-2);
    color: var(--text-primary);
    font-size: var(--font-size-sm);
    font-weight: var(--font-weight-medium);
  }

  .control {
    display: grid;
    justify-items: start;
    gap: var(--space-2);
    min-width: 0;
  }

  /* Every select on Settings shares one size. */
  .control :global(.kit-select-dropdown) {
    --kit-control-height: 28px;
    width: 12rem;
    max-width: 100%;
  }

  .hint,
  .status,
  .error {
    margin: 0;
    font-size: var(--font-size-xs);
    line-height: 1.45;
  }

  .hint {
    color: var(--text-muted);
  }

  .status {
    color: var(--text-secondary);
  }

  .error {
    color: var(--accent-red);
  }

  @media (max-width: 760px) {
    .field {
      grid-template-columns: minmax(0, 1fr);
    }

    .label {
      padding-top: 0;
    }
  }
</style>
