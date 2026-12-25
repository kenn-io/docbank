<script lang="ts">
  import type { LocalTextSkipped } from "./generated/docbank.js";
  import { conversionFailures } from "./processing-summary.js";

  let { files }: { files: LocalTextSkipped[] } = $props();
</script>

<div role="status">
  <p>Not converted:</p>
  <ul>
    {#each files as file (file.path)}
      <li>{file.path}: {conversionFailures[file.code]?.what ?? "Couldn't convert this file."}</li>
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
    max-height: 9rem;
    overflow: auto;
    padding-left: var(--space-6);
  }
</style>
