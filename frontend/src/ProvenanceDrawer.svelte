<script lang="ts">
  import { provenanceSourceLabel, urlFetchHeader } from "./provenanceLabel.js";
  import * as generated from "./generated/docbank.js";
  import { untrack } from "svelte";
  import { Disclosure, Button, Chip, Spinner } from "@kenn-io/kit-ui";
  import DrawerShell from "./DrawerShell.svelte";
  import { CopyValue } from "@kenn-io/kit-ui";
  import { APIError } from "./api-transport.js";
  import { readHistory, retryableHistoryError } from "./historyRead.js";
  import { type Node, type ProvenancePage } from "./generated/docbank.js";
  import { basename, formatDate } from "./format.js";

  let {
    session,
    node,
    path,
    onclose,
    onauthfailure,
  }: {
    session: string;
    node: Node;
    path: string;
    onclose: () => void;
    onauthfailure: (cause: unknown) => void;
  } = $props();

  let page = $state<ProvenancePage | null>(null);
  let loading = $state(true);
  let error = $state<string | null>(null);
  let generation = 0;
  let controller: AbortController | undefined;
  let retryable = $state(false);
  const currentPath = $derived(page ? page.node.path : path);
  const documentName = $derived(
    currentPath ? basename(currentPath) : `${page?.node.name ?? node.name} (trashed)`,
  );

  $effect(() => {
    void session;
    void node.id;
    page = null;
    untrack(() => void load());
    return () => {
      generation += 1;
      controller?.abort();
    };
  });

  async function load(automatic = true): Promise<void> {
    controller?.abort();
    const pending = new AbortController();
    controller = pending;
    const request = ++generation;
    loading = true;
    error = null;
    try {
      const next = await readHistory(
        () =>
          generated.listNodeProvenance(
            node.id,
            { limit: 1000, offset: 0 },
            { session, signal: pending.signal },
          ),
        pending.signal,
        automatic,
      );
      if (request === generation) page = next;
    } catch (cause) {
      if (request !== generation) return;
      if (cause instanceof APIError && cause.status === 401) {
        onauthfailure(cause);
        onclose();
        return;
      }
      retryable = retryableHistoryError(cause);
      error = cause instanceof Error ? cause.message : String(cause);
    } finally {
      if (request === generation) loading = false;
    }
  }
</script>

<DrawerShell
  title="Document source history"
  ariaLabel={`Provenance for ${documentName}`}
  closeLabel="Close provenance"
  {onclose}
>
  <div class="provenance-history">
    <strong class="document-name">{documentName}</strong>
    {#if currentPath}<CopyValue value={currentPath} label="document path" />{/if}
    {#if loading}
      <div class="loading" role="status"><Spinner size={16} /> Loading provenance…</div>
    {:else if error !== null}
      <div class="error-block">
        <p class="error" role="alert">Couldn't load source history{#if error}: {error}{/if}</p>
        {#if retryable}<Button size="sm" onclick={() => void load(false)}>Try again</Button>{/if}
      </div>
    {:else if !page?.items.length}
      <p class="empty">No source history recorded</p>
    {:else}
      <ol aria-label="Imports">
        {#each page.items as fact (fact.identity)}
          {@const recordedAt = fact.url_fetch?.fetched_at ?? fact.ingest_started_at}
          <li>
            <div class="import-heading">
              <strong>{provenanceSourceLabel(fact.source_kind)}</strong>
              {#if !fact.active}<Chip size="xs" tone="muted">Superseded</Chip>{/if}
            </div>
            <CopyValue value={fact.original_path} label="source path" />
            <time datetime={recordedAt} title={recordedAt}>{formatDate(recordedAt)}</time>
            <Disclosure variant="plain" title="Import details">
              <dl>
                {#if fact.url_fetch}
                  <div>
                    <dt>Final URL</dt>
                    <dd><CopyValue value={fact.url_fetch.final_url} label="final URL" /></dd>
                  </div>
                  {#if fact.url_fetch.etag}
                    <div>
                      <dt>ETag</dt>
                      <dd>{urlFetchHeader(fact.url_fetch.etag)}</dd>
                    </div>
                  {/if}
                  {#if fact.url_fetch.last_modified}
                    <div>
                      <dt>Last-Modified</dt>
                      <dd>{urlFetchHeader(fact.url_fetch.last_modified)}</dd>
                    </div>
                  {/if}
                {/if}
                <div>
                  <dt>Import ID</dt>
                  <dd><CopyValue value={fact.ingest_id} label="import ID" wrap /></dd>
                </div>
                <div>
                  <dt>Record hash</dt>
                  <dd><CopyValue value={fact.identity} wrap label="record hash" /></dd>
                </div>
                <div>
                  <dt>Document ID</dt>
                  <dd><CopyValue value={String(fact.node_id)} label="document ID" wrap /></dd>
                </div>
                <div>
                  <dt>Source type</dt>
                  <dd>{fact.source_kind}</dd>
                </div>
                {#if !fact.url_fetch && fact.source_description !== fact.original_path}
                  <div>
                    <dt>Source</dt>
                    <dd>{fact.source_description}</dd>
                  </div>
                {/if}
                {#if fact.original_mtime}
                  <div>
                    <dt>Source modified</dt>
                    <dd>
                      <time datetime={fact.original_mtime} title={fact.original_mtime}>
                        {formatDate(fact.original_mtime)}
                      </time>
                    </dd>
                  </div>
                {/if}
                {#if fact.supersedes}
                  <div>
                    <dt>Replaces</dt>
                    <dd><CopyValue value={fact.supersedes} wrap label="replaced record hash" /></dd>
                  </div>
                {/if}
              </dl>
            </Disclosure>
          </li>
        {/each}
      </ol>
      {#if page.total > page.items.length}
        <p class="limit-note">
          Showing the newest {page.items.length} of {page.total} imports. Older history is available
          through the CLI or API.
        </p>
      {/if}
    {/if}
  </div>
</DrawerShell>

<style>
  .document-name {
    display: block;
    margin-bottom: var(--space-2);
    font-size: var(--font-size-sm);
    overflow-wrap: anywhere;
  }
  .provenance-history {
    min-width: 0;
    padding: var(--space-5);
  }
  ol {
    list-style: none;
    padding: 0;
    margin: var(--space-4) 0 0;
  }
  li {
    display: grid;
    gap: var(--space-2);
    min-width: 0;
    padding: var(--space-4) 0;
    border-top: 1px solid var(--border-default);
  }
  .import-heading {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: var(--space-2);
    font-size: var(--font-size-sm);
  }
  time,
  .empty,
  .limit-note {
    color: var(--text-muted);
    font-size: var(--font-size-sm);
  }
  dl {
    display: grid;
    gap: var(--space-3);
    margin: var(--space-3) 0 0;
  }
  dl > div {
    display: grid;
    grid-template-columns: 100px minmax(0, 1fr);
    align-items: start;
    gap: var(--space-3);
  }
  dt {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }
  dd {
    min-width: 0;
    margin: 0;
    overflow-wrap: anywhere;
    font-size: var(--font-size-sm);
  }
  .loading {
    display: flex;
    align-items: center;
    gap: var(--space-3);
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
  }
  .error-block {
    display: grid;
    justify-items: start;
    gap: var(--space-4);
    margin-top: var(--space-4);
  }
  .error {
    margin: 0;
    color: var(--accent-red);
    overflow-wrap: anywhere;
  }
</style>
