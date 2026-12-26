<script lang="ts">
  import { Button } from "@kenn-io/kit-ui";
  import type { DocbankRestart } from "./docbankRestart.svelte.js";

  // automatic: Docbank restarts without being asked, so the button only offers another try.
  let {
    restart,
    size,
    automatic = false,
  }: { restart: DocbankRestart; size?: "sm"; automatic?: boolean } = $props();
</script>

{#if restart.hint}
  <p role="status">{restart.hint}</p>
{:else if !(automatic && restart.underway)}
  <Button
    {size}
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
  <p class="error" role="alert">
    Docbank is taking longer than usual to restart. Reload this page shortly.
  </p>
{:else if restart.started}
  <p role="status">
    {#if restart.embedded}
      Docbank is restarting
    {:else if restart.openedWindow}
      Continuing in a new window
    {:else}
      Reload this page and sign in again.
    {/if}
  </p>
{/if}
{#if restart.error}<p class="error" role="alert">{restart.error}</p>{/if}

<style>
  p {
    margin: 0;
    max-width: 72ch;
    color: var(--text-secondary);
  }
  .error {
    color: var(--accent-red);
  }
</style>
