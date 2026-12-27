<script lang="ts">
  import type { LocalTextSkipped } from "./generated/docbank.js";
  import { characterLimitSentence, conversionFailures } from "./processing-summary.js";

  let { files }: { files: LocalTextSkipped[] } = $props();
</script>

<div role="status">
  <p>Not converted:</p>
  <ul>
    {#each files as file (file.path)}
      {@const failure = conversionFailures[file.code]}
      <li>
        {file.path}:
        {#if file.failure_characters && file.failure_character_limit}
          {characterLimitSentence(file.failure_characters, file.failure_character_limit)}
        {:else}
          {failure?.what ?? "Couldn't convert this file."}
        {/if}
        {failure?.remedy}
      </li>
    {/each}
  </ul>
</div>

<style>
  div {
    flex-basis: 100%;
    overflow-wrap: anywhere;
  }

  p,
  ul {
    margin: 0;
  }

  ul {
    max-height: 18rem;
    overflow: auto;
    padding-left: var(--space-7);
  }

  li + li {
    margin-top: var(--space-4);
  }
</style>
