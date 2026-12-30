<script lang="ts">
  import { Button } from "@kenn-io/kit-ui";
  import type { DocbankRestart } from "./docbankRestart.svelte.js";

  // automatic: Docbank restarts without being asked, so the button only offers another try.
  // lead: opens the progress line where nothing else says Docbank is restarting.
  let {
    restart,
    size,
    automatic = false,
    lead = "",
  }: { restart: DocbankRestart; size?: "sm"; automatic?: boolean; lead?: string } = $props();
</script>

{#if !(automatic && restart.underway)}
  <Button
    {size}
    tone="info"
    busy={restart.restarting}
    busyLabel="Restarting"
    disabled={restart.started && !restart.timedOut}
    onclick={() => void restart.restart()}
  >
    Restart Docbank
  </Button>
{/if}
{#if restart.timedOut && restart.embedded}
  <p class="error" role="alert">Docbank is taking longer than usual to restart.</p>
{:else if restart.timedOut && restart.openedWindow}
  <p role="status">If a new window didn't open, run <code>docbank web</code>.</p>
{:else if restart.timedOut}
  <p role="status">If Docbank isn't back yet, wait a moment, then reload this page.</p>
{:else if restart.started}
  <p role="status">
    {#if restart.embedded}
      Docbank is restarting
    {:else if restart.openedWindow}
      {lead}Continuing in a new window{lead && "."}
    {:else}
      {lead}Reload this page and sign in again.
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
