<script lang="ts">
  import { Button } from "@kenn-io/kit-ui";
  import type { DocbankRestart } from "./docbankRestart.svelte.js";

  let {
    restart,
    size,
    surface = "soft",
  }: {
    restart: DocbankRestart;
    size?: "sm";
    surface?: "soft" | "solid";
  } = $props();
</script>

{#if restart.hint}
  <p class="status" role="status">
    {#each restart.hint.split("docbank daemon restart") as part, i}{#if i}<code
          >docbank daemon restart</code
        >{/if}{part}{/each}
  </p>
{:else}
  <Button
    {size}
    {surface}
    tone="info"
    busy={restart.restarting}
    busyLabel="Restarting"
    disabled={restart.started && !restart.timedOut}
    onclick={() => void restart.restart()}>Restart Docbank</Button
  >
{/if}
{#if restart.timedOut && restart.embedded}
  <p class="error" role="alert">Docbank is taking longer than usual to restart.</p>
{:else if restart.timedOut}
  <p class="error" role="alert">If a new window didn't open, run <code>docbank web</code>.</p>
{:else if restart.started}
  <p class="status" role="status">
    {restart.embedded ? "Docbank is restarting" : "Continuing in a new window"}
  </p>
{/if}
{#if restart.error}<p class="error" role="alert">{restart.error}</p>{/if}

<style>
  p {
    margin: 0;
    max-width: 72ch;
  }
  .status {
    color: var(--text-secondary);
  }
  .error {
    color: var(--accent-red);
  }
  code {
    padding: 0.1em 0.4em;
    border-radius: var(--radius-sm);
    background: var(--bg-surface-hover);
    font-size: 0.85em;
    white-space: nowrap;
  }
</style>
