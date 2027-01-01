<script lang="ts">
  import DrawerShell from "./DrawerShell.svelte";
  import * as generated from "./generated/docbank.js";
  import { onMount, tick } from "svelte";
  import FileIcon from "@lucide/svelte/icons/file";
  import FolderIcon from "@lucide/svelte/icons/folder";
  import RefreshCwIcon from "@lucide/svelte/icons/refresh-cw";
  import RotateCcwIcon from "@lucide/svelte/icons/rotate-ccw";
  import { Button, IconButton, Spinner } from "@kenn-io/kit-ui";
  import "./toolForm.css";
  import { APIError } from "./api-transport.js";
  import { undoTrash } from "./trashActions.js";
  import { showToast } from "./toast.svelte.js";
  import { type Node, type TrashPage } from "./generated/docbank.js";
  import { formatBytes, formatDate } from "./format.js";

  interface Props {
    session: string;
    currentSession: () => string;
    onclose: () => void;
    onrestored: (receipt: Node, message: string) => void;
    onauthfailure: (cause: unknown) => void;
  }

  let { session, currentSession, onclose, onrestored, onauthfailure }: Props = $props();

  let page = $state<TrashPage | null>(null);
  const pageSize = 100;
  type Cursor = { after_trashed_at: string; after_id: number };
  let cursors: (Cursor | undefined)[] = [undefined];
  let pageIndex = $state(0);
  let body: HTMLDivElement;
  let loading = $state(true);
  let error = $state("");
  let restoring = $state(0);
  let generation = 0;

  onMount(() => {
    void refresh();
    return () => {
      generation = -1;
    };
  });

  async function refresh(at = pageIndex, boundaries = cursors): Promise<void> {
    if (generation < 0) return;
    const request = ++generation;
    loading = true;
    error = "";
    try {
      const read = (cursor?: Cursor) =>
        generated.listTrash({ limit: pageSize, ...cursor }, { session });
      let next = await read(boundaries[at]);
      if (request !== generation) return;
      if (next.items.length === 0 && at > 0) {
        at = 0;
        next = await read();
        if (request !== generation) return;
      }
      const changedPage = at !== pageIndex;
      page = next;
      pageIndex = at;
      cursors = boundaries.slice(0, at + 1);
      if (changedPage) {
        await tick();
        if (request === generation) body.scrollIntoView?.({ block: "start" });
      }
    } catch (cause) {
      if (request !== generation) return;
      if (cause instanceof APIError && cause.status === 401) {
        onauthfailure(cause);
        onclose();
        return;
      }
      error = cause instanceof Error ? cause.message : String(cause);
    } finally {
      if (request === generation) loading = false;
    }
  }

  async function restore(node: Node): Promise<void> {
    if (restoring) return;
    const requestSession = session;
    restoring = node.id;
    try {
      const { receipt, notice } = await undoTrash(requestSession, node);
      // Closing Trash leaves its restore pending in the same browser session.
      if (currentSession() !== requestSession) return;
      // Restoring one item can bring back companions in other folders, so no
      // listed row is trusted until the refresh lands.
      page = null;
      onrestored(receipt, notice);
      void refresh();
    } catch (cause) {
      if (currentSession() !== requestSession) return;
      if (cause instanceof APIError && cause.status === 401) {
        onauthfailure(cause);
        return;
      }
      showToast(cause instanceof Error ? cause.message : String(cause), { tone: "danger" });
    } finally {
      restoring = 0;
    }
  }

  function nextPage(): void {
    if (!page?.next_id || !page.next_trashed_at) return;
    void refresh(pageIndex + 1, [
      ...cursors,
      { after_trashed_at: page.next_trashed_at, after_id: page.next_id },
    ]);
  }
</script>

<DrawerShell
  title="Trash"
  ariaLabel="Recoverable trash"
  closeLabel="Close recoverable trash"
  {onclose}
>
  {#snippet actions()}
    <IconButton
      size="sm"
      ariaLabel="Refresh recoverable trash"
      disabled={loading || restoring !== 0}
      onclick={() => void refresh()}
    >
      <RefreshCwIcon size="14" aria-hidden="true" />
    </IconButton>
  {/snippet}

  <div class="tool-body trash-body" bind:this={body}>
    {#if loading && !page}
      <p class="tool-muted"><Spinner size={14} /> Loading…</p>
    {:else if error && !page}
      <div class="tool-heading">
        <p class="tool-error" role="alert">{error}</p>
        <Button size="sm" onclick={() => void refresh()}>Try again</Button>
      </div>
    {:else if page}
      {#if error}<p class="tool-error page-error" role="alert">{error}</p>{/if}
      {#if page.items.length === 0}
        <p class="tool-muted">Trash is empty</p>
      {:else}
        <ul class="tool-list" aria-live="polite">
          {#each page.items as node (node.id)}
            <li>
              <div class="trash-item">
                <span class="trash-icon">
                  {#if node.kind === "dir"}
                    <FolderIcon size="16" aria-hidden="true" />
                  {:else}
                    <FileIcon size="16" aria-hidden="true" />
                  {/if}
                </span>
                <div class="tool-row-main">
                  <strong title={node.name}>{node.name}</strong>
                  <span>
                    Trashed {formatDate(node.trashed_at ?? "")}{#if node.kind === "file"}
                      {` · ${formatBytes(node.size)}`}
                    {/if}{#if node.photo_asset_id}
                      {" · "}<span>
                        {`Photo · ${node.photo_file_count} trashed file${node.photo_file_count === 1 ? "" : "s"}`}
                      </span>
                    {/if}
                  </span>
                </div>
              </div>
              <Button
                size="sm"
                disabled={loading || restoring !== 0}
                label="Restore"
                onclick={() => void restore(node)}
              >
                <RotateCcwIcon size="14" aria-hidden="true" />
              </Button>
            </li>
          {/each}
        </ul>
        {#if pageIndex > 0 || page.next_id}
          <div class="tool-actions">
            <span class="tool-muted">Page {pageIndex + 1} · {page.total} items</span>
            <Button
              size="sm"
              disabled={loading || restoring !== 0 || pageIndex === 0}
              onclick={() => void refresh(pageIndex - 1)}
            >
              Previous
            </Button>
            <Button
              size="sm"
              disabled={loading || restoring !== 0 || !page.next_id}
              onclick={nextPage}
            >
              Next
            </Button>
          </div>
        {/if}
      {/if}
    {/if}
  </div>
</DrawerShell>

<style>
  /* The Trash page scrolls its title with the list, so a page change scrolls
     past the list's top to the title. */
  .trash-body {
    scroll-margin-top: 100vh;
  }

  /* Stays in view beside Refresh at the top and Next at the bottom. */
  .page-error {
    position: sticky;
    top: 0;
    z-index: 1;
    padding: var(--space-4) 0;
    background: var(--bg-surface);
  }

  .trash-item {
    display: flex;
    align-items: center;
    gap: var(--space-5);
    min-width: 0;
  }

  .trash-icon {
    display: grid;
    flex-shrink: 0;
    place-items: center;
    width: 28px;
    height: 28px;
    border-radius: var(--radius-md);
    background: var(--bg-inset);
    color: var(--text-muted);
  }
</style>
