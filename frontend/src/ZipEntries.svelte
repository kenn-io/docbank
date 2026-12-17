<script lang="ts">
  import { onDestroy, tick } from "svelte";
  import { Button, Spinner, copyToClipboard } from "@kenn-io/kit-ui";
  import { APIError } from "./api-transport.js";
  import { listZIPEntries, type ArchiveEntry, type ZIPEntryPage } from "./generated/docbank.js";
  import { formatBytes, formatDate } from "./format.js";
  import InspectorDetails from "./InspectorDetails.svelte";
  import OriginalPreview from "./OriginalPreview.svelte";
  import type { SelectedSource } from "./selectedSource.js";

  const pageSize = 100;

  let {
    session,
    source,
    authorizationRevision,
    onauthfailure,
  }: {
    session: string;
    source: SelectedSource;
    authorizationRevision: number;
    onauthfailure: (cause: unknown) => void;
  } = $props();

  // Everything the reader chose belongs to one archive version; a different one starts over.
  const archiveKey = $derived(`${session}:${source.key}`);
  let paging = $state({ key: "", offset: 0 });
  let result = $state<{ key: string; offset: number; page?: ZIPEntryPage; error?: string }>();
  let selection = $state<{ key: string; entry: ArchiveEntry }>();
  let verified = $state<{ key: string; path: string; sha256: string }>();
  let copyFeedback = $state<"" | "Copied" | "Couldn't copy">("");
  let listEl = $state<HTMLElement>();
  let entryEl = $state<HTMLElement>();
  let feedbackTimer: ReturnType<typeof setTimeout> | undefined;

  const offset = $derived(paging.key === archiveKey ? paging.offset : 0);
  const loaded = $derived(
    result?.key === archiveKey && result.offset === offset ? result : undefined,
  );
  const opened = $derived(selection?.key === archiveKey ? selection.entry : undefined);
  const authority = $derived(opened ? { path: opened.path, size: opened.size } : undefined);
  const entrySHA256 = $derived(
    verified?.key === archiveKey && verified.path === opened?.path ? verified.sha256 : "",
  );

  onDestroy(() => clearTimeout(feedbackTimer));

  $effect(() => {
    const key = archiveKey,
      at = offset,
      versionID = source.versionID;
    const controller = new AbortController();
    let current = true;
    void listZIPEntries(
      versionID,
      { limit: pageSize, offset: at },
      { session, signal: controller.signal },
    )
      .then((page) => {
        if (current) result = { key, offset: at, page };
      })
      .catch((cause: unknown) => {
        if (!current || (cause instanceof DOMException && cause.name === "AbortError")) return;
        if (cause instanceof APIError && cause.status === 401) onauthfailure(cause);
        else
          result = {
            key,
            offset: at,
            error: cause instanceof Error ? cause.message : String(cause),
          };
      });
    return () => {
      current = false;
      controller.abort();
    };
  });

  function unavailableReason(entry: ArchiveEntry): string {
    if (entry.directory) return "Folder";
    if (entry.ambiguous) return "Duplicate path";
    if (entry.encrypted) return "Encrypted";
    if (entry.unsupported) return "Unsupported compression";
    return "";
  }

  function go(to: number): void {
    paging = { key: archiveKey, offset: Math.max(0, to) };
  }

  async function open(entry: ArchiveEntry): Promise<void> {
    verified = undefined;
    copyFeedback = "";
    selection = { key: archiveKey, entry };
    await tick();
    entryEl?.querySelector<HTMLElement>("button")?.focus();
  }

  async function close(): Promise<void> {
    const path = opened?.path;
    selection = undefined;
    verified = undefined;
    copyFeedback = "";
    await tick();
    for (const row of listEl?.querySelectorAll<HTMLElement>("button.entry") ?? []) {
      if (row.dataset.path === path) row.focus();
    }
  }

  function citation(entry: ArchiveEntry): string {
    return JSON.stringify({ version_id: source.versionID, entry: entry.path, sha256: entrySHA256 });
  }

  async function copyCitation(): Promise<void> {
    if (!opened || !entrySHA256) return;
    const ok = await copyToClipboard(citation(opened));
    copyFeedback = ok ? "Copied" : "Couldn't copy";
    clearTimeout(feedbackTimer);
    feedbackTimer = setTimeout(() => (copyFeedback = ""), 1500);
  }
</script>

<div class="zip-entries">
  {#if opened && authority}
    <section class="entry-view" aria-label="Archive entry" bind:this={entryEl}>
      <div class="separate-context entry-context">
        <strong>Archive entry</strong>
        <InspectorDetails
          label="Archive entry citation"
          facts={[
            { label: "Entry path", value: opened.path, copy: true, wrap: true },
            { label: "Archive version", value: source.versionID, copy: true, wrap: true },
            entrySHA256
              ? { label: "Entry SHA-256", value: entrySHA256, copy: true, wrap: true }
              : { label: "Entry SHA-256", value: "Pending verification" },
          ]}
        />
        <div class="entry-actions">
          <Button size="sm" surface="soft" onclick={() => void close()}>Back to archive</Button>
          <Button
            size="sm"
            surface="soft"
            disabled={!entrySHA256}
            onclick={() => void copyCitation()}>Copy citation</Button
          >
          <span class="copy-status" role="status">{copyFeedback}</span>
        </div>
      </div>
      <div class="entry-body">
        <OriginalPreview
          {session}
          {source}
          {authorizationRevision}
          {onauthfailure}
          entry={authority}
          onverified={(sha256) => {
            if (opened) verified = { key: archiveKey, path: opened.path, sha256 };
          }}
        />
      </div>
    </section>
  {:else if !loaded}
    <p class="status" role="status"><Spinner size={14} /> Verifying archive…</p>
  {:else if loaded.error !== undefined}
    <p class="unavailable" role="status">{loaded.error}</p>
  {:else if loaded.page && loaded.page.total === 0}
    <p class="status">This archive has no entries</p>
  {:else if loaded.page}
    {@const page = loaded.page}
    {#if page.total > pageSize}
      <nav class="pager" aria-label="Archive entries">
        <Button
          size="sm"
          surface="soft"
          disabled={offset === 0}
          onclick={() => go(offset - pageSize)}>Previous</Button
        >
        <span aria-live="polite"
          >{page.items.length
            ? `Entries ${offset + 1}–${offset + page.items.length} of ${page.total}`
            : `No entries at ${offset + 1} of ${page.total}`}</span
        >
        <Button
          size="sm"
          surface="soft"
          disabled={offset + pageSize >= page.total}
          onclick={() => go(offset + pageSize)}>Next</Button
        >
      </nav>
    {:else}
      <p class="status">{page.total} {page.total === 1 ? "entry" : "entries"}</p>
    {/if}
    <ul class="entries" aria-label="Archive entries" bind:this={listEl}>
      {#each page.items as entry}
        {@const reason = unavailableReason(entry)}
        <li class:muted={reason !== ""}>
          {#if reason}
            <div class="entry" title={entry.path}>
              <span class="path">{entry.path}</span>
              <span class="reason"
                >{entry.directory ? reason : `${reason} · ${formatBytes(entry.size)}`}</span
              >
              <span class="date">{formatDate(entry.modified)}</span>
            </div>
          {:else}
            <button
              type="button"
              class="entry"
              title={entry.path}
              data-path={entry.path}
              onclick={() => void open(entry)}
            >
              <span class="path">{entry.path}</span>
              <span class="size">{formatBytes(entry.size)}</span>
              <span class="date">{formatDate(entry.modified)}</span>
            </button>
          {/if}
        </li>
      {/each}
    </ul>
  {/if}
</div>

<style>
  .zip-entries {
    display: grid;
    align-content: start;
    gap: var(--space-3);
    min-width: 0;
    container-type: inline-size;
    color: var(--text-primary);
    font-size: var(--font-size-xs);
  }
  .status,
  .unavailable {
    display: flex;
    align-items: center;
    gap: var(--space-2);
    margin: 0;
    color: var(--text-muted);
  }
  .unavailable {
    padding: var(--space-3);
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-inset);
    overflow-wrap: anywhere;
  }
  .pager {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-2);
    color: var(--text-muted);
  }
  .entries {
    display: grid;
    margin: 0;
    padding: 0;
    list-style: none;
  }
  li {
    min-width: 0;
    border-top: 1px solid var(--border-default);
  }
  .entry {
    display: grid;
    grid-template-areas:
      "path path"
      "size date";
    grid-template-columns: auto minmax(0, 1fr);
    gap: var(--space-1) var(--space-3);
    align-items: baseline;
    box-sizing: border-box;
    width: 100%;
    min-width: 0;
    min-height: 44px;
    padding: var(--space-2) 0;
    border: 0;
    background: none;
    color: inherit;
    font: inherit;
    text-align: left;
  }
  button.entry {
    cursor: pointer;
  }
  button.entry:hover {
    background: var(--bg-inset);
  }
  button.entry:focus-visible {
    outline: var(--focus-ring);
    outline-offset: -2px;
  }
  .muted .entry {
    grid-template-areas:
      "path path"
      "reason date";
    color: var(--text-muted);
  }
  .path {
    grid-area: path;
    overflow: hidden;
    font-family: var(--font-mono);
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .size,
  .date,
  .reason {
    color: var(--text-muted);
    white-space: nowrap;
  }
  .size {
    grid-area: size;
  }
  .reason {
    grid-area: reason;
  }
  .date {
    grid-area: date;
    justify-self: end;
  }
  @container (min-width: 440px) {
    .entry,
    .muted .entry {
      grid-template-areas: "path size date";
      grid-template-columns: minmax(0, 1fr) 72px auto;
      align-items: center;
    }
    .muted .entry {
      grid-template-areas: "path reason date";
      grid-template-columns: minmax(0, 1fr) auto auto;
    }
    .size {
      justify-self: end;
    }
  }
  .entry-view {
    display: grid;
    gap: var(--space-4);
    min-width: 0;
  }
  .separate-context {
    display: flex;
    flex-direction: column;
    align-items: stretch;
    gap: var(--space-2);
    padding: var(--space-2);
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-inset);
    color: var(--text-muted);
    overflow-wrap: anywhere;
  }
  .entry-actions {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-2);
  }
  .copy-status {
    color: var(--text-muted);
  }
  .entry-body {
    min-width: 0;
  }
  .entry-body:has(> :global(.original-preview.pdf)) {
    height: min(70vh, 560px);
  }
</style>
