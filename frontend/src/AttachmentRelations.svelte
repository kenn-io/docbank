<script lang="ts">
  import { Button } from "@kenn-io/kit-ui";
  import { untrack } from "svelte";
  import { APIError } from "./api-transport.js";
  import { readHistory, retryableHistoryError } from "./historyRead.js";
  import {
    appendRelationPage,
    attachmentIdentity,
    readRelationPage,
    relationDisplayLimit,
    relationKey,
    type AttachmentIdentity,
    type RelationDirection,
    type RelationPage,
  } from "./attachments.js";
  import * as api from "./generated/docbank.js";
  import type { SelectedSource } from "./selectedSource.js";

  let {
    session,
    source,
    direction,
    total = $bindable(),
    busy = $bindable(false),
    onopen,
    onauthfailure,
  }: {
    session: string;
    source: SelectedSource;
    direction: RelationDirection;
    total?: number;
    busy?: boolean;
    onopen: (target: AttachmentIdentity) => void;
    onauthfailure: (cause: unknown) => void;
  } = $props();
  let page = $state<RelationPage>();
  let loading = $state(false);
  let error = $state<string | null>(null);
  let retryable = $state(false);
  let names = $state<Record<number, string>>({});
  let controller: AbortController | undefined;
  let epoch = 0;
  const outgoing = $derived(direction === "outgoing");
  $effect(() => {
    total = page?.total;
    busy = loading;
  });

  function message(cause: unknown): string {
    if (cause instanceof APIError && cause.status === 401) onauthfailure(cause);
    return cause instanceof Error ? cause.message : String(cause);
  }
  $effect(() => {
    const selected = attachmentIdentity(source);
    void session;
    void source.key;
    void direction;
    page = undefined;
    names = {};
    untrack(() => void load(selected));
    return () => {
      ++epoch;
      controller?.abort();
    };
  });
  async function load(selected = attachmentIdentity(source), automatic = true): Promise<void> {
    controller?.abort();
    const request = ++epoch;
    const pending = new AbortController();
    controller = pending;
    loading = true;
    error = null;
    try {
      const next = await readHistory(
        () => readRelationPage(session, selected, direction, pending.signal),
        pending.signal,
        automatic,
      );
      if (request === epoch) {
        page = next;
        void loadNames(next, pending.signal);
      }
    } catch (cause) {
      if (request === epoch && !pending.signal.aborted) {
        retryable = retryableHistoryError(cause);
        error = message(cause);
      }
    } finally {
      if (request === epoch) loading = false;
    }
  }
  async function loadMore(automatic = true): Promise<void> {
    if (!page?.next || loading || !controller) return;
    const before = page,
      request = epoch,
      signal = controller.signal;
    loading = true;
    try {
      const next = await readHistory(
        () => readRelationPage(session, attachmentIdentity(source), direction, signal, before.next),
        signal,
        automatic,
      );
      if (request !== epoch) return;
      page = appendRelationPage(before, next);
      error = null;
      void loadNames(next, signal);
    } catch (cause) {
      if (request === epoch && !signal.aborted) {
        retryable = retryableHistoryError(cause);
        error = message(cause);
      }
    } finally {
      if (request === epoch) loading = false;
    }
  }
  async function loadNames(next: RelationPage, signal: AbortSignal): Promise<void> {
    if (outgoing) return;
    const ids = [...new Set(next.items.map((item) => item.relation.parent.node_id))];
    await Promise.all(
      ids.map(async (id) => {
        try {
          const node = await api.getNode(id, { session, signal });
          if (!signal.aborted) names[id] = node.name;
        } catch {
          /* The row keeps its fallback name. */
        }
      }),
    );
  }
</script>

{#if error !== null || page?.items.length}
  <section aria-label={outgoing ? "Attachments" : "Attached to"}>
    <strong>{outgoing ? "Attachments" : "Attached to"}</strong>
    {#if page}
      <ul>
        {#each page.items as item (relationKey(item.relation))}
          {@const relation = item.relation}
          {@const target = outgoing ? relation.child : relation.parent}
          {@const name = outgoing
            ? relation.filename || "Unnamed attachment"
            : (names[relation.parent.node_id] ?? "Document")}
          <li>
            {#if target}
              <button type="button" onclick={() => onopen(target)}>
                {name}
              </button>
            {:else}
              <span class="unavailable">{name}</span><span>
                {relation.outcome}
              </span>
            {/if}
          </li>
        {/each}
      </ul>
      {#if page.next && error === null}
        {#if page.items.length >= relationDisplayLimit}
          <p role="status">Showing the first {relationDisplayLimit}.</p>
        {:else}
          <Button size="sm" surface="soft" disabled={loading} onclick={() => void loadMore()}>
            Show more
          </Button>
        {/if}
      {/if}
    {/if}
    {#if error !== null}
      <div class="problem-row">
        <p class="problem" role="status">
          {outgoing
            ? "Couldn't load attachments"
            : "Couldn't load the document this file is attached to"}{#if error}: {error}{/if}
        </p>
        {#if retryable}
          <Button
            size="sm"
            surface="soft"
            disabled={loading}
            onclick={() => (page ? void loadMore(false) : void load(undefined, false))}
          >
            Try again
          </Button>
        {/if}
      </div>
    {/if}
  </section>
{/if}

<style>
  section {
    display: grid;
    gap: var(--space-2);
    min-width: 0;
    padding-block: var(--space-2);
  }
  p,
  span {
    margin: 0;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    overflow-wrap: anywhere;
  }
  ul {
    display: grid;
    padding: 0;
    margin: 0;
    list-style: none;
  }
  li {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-2);
    min-width: 0;
    padding: var(--space-2);
    border-top: 1px solid var(--border-default);
    font-size: var(--font-size-sm);
  }
  button {
    min-width: 0;
    padding: 0;
    border: 0;
    background: none;
    color: var(--text-primary);
    font: inherit;
    text-align: left;
    overflow-wrap: anywhere;
    cursor: pointer;
  }
  button:hover {
    text-decoration: underline;
  }
  .unavailable {
    color: var(--text-primary);
    font-size: var(--font-size-sm);
  }
  .problem-row {
    display: grid;
    justify-items: start;
    gap: var(--space-2);
  }
  .problem {
    color: var(--text-primary);
  }
</style>
