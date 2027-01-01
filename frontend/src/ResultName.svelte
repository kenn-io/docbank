<script lang="ts">
  import { Chip } from "@kenn-io/kit-ui";
  import FileTypeIcon from "./FileTypeIcon.svelte";
  import { roleChipLabel, type MatchedRole } from "./personRoles.js";

  // A result's name with the folder it lives in as one muted line beneath, so a
  // long path never wraps or repeats the name. The folder keeps its end, which
  // is the part that tells siblings apart. Chips show frozen roles held by
  // positively named people and text mentions beneath the name.
  let {
    name,
    folder = "",
    mime,
    excerpt = "",
    roles = [],
    validityReason = "",
    validityReasonTitle = validityReason,
  }: {
    name: string;
    folder?: string;
    mime?: string;
    excerpt?: string;
    roles?: readonly MatchedRole[];
    validityReason?: string;
    validityReasonTitle?: string;
  } = $props();
</script>

<span class="result-name">
  <FileTypeIcon kind="file" {mime} />
  <span class="text">
    {#if roles.length}
      <span class="title-line">
        <span class="title">{name}</span><span class="roles">
          {#each roles as role (role)}
            <Chip size="xs" tone="neutral" uppercase={false}>
              {roleChipLabel(role)}
            </Chip>
          {/each}
        </span>
      </span>
    {:else}
      <span class="title">{name}</span>
    {/if}
    {#if folder}
      <span class="folder"><bdi>{folder}</bdi></span>
    {/if}
    {#if excerpt}<span class="excerpt">{excerpt}</span>{/if}
    {#if validityReason}
      <span
        class="validity-reason"
        title={
          validityReasonTitle && validityReasonTitle !== validityReason
            ? validityReasonTitle
            : undefined
        }
      >
        {validityReason}
      </span>
    {/if}
  </span>
</span>

<style>
  .result-name {
    display: flex;
    align-items: center;
    gap: var(--space-5);
    min-width: 0;
  }
  .text {
    display: grid;
    min-width: 0;
  }
  .title,
  .folder,
  .excerpt {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .title {
    color: var(--text-primary);
    font-weight: var(--font-weight-medium);
    min-width: 0;
  }
  .title-line {
    display: grid;
    gap: var(--space-1);
    min-width: 0;
  }
  .roles {
    display: flex;
    flex-wrap: wrap;
    gap: var(--space-1);
  }
  .folder,
  .excerpt,
  .validity-reason {
    color: var(--text-muted);
    font-size: var(--font-size-sm);
  }
  .validity-reason {
    color: var(--accent-amber);
    overflow-wrap: anywhere;
  }
  /* Right-to-left clips the start of the line, so the ellipsis eats the root. */
  .folder {
    direction: rtl;
    text-align: left;
  }
  .folder bdi {
    direction: ltr;
  }
</style>
