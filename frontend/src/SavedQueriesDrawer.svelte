<script module lang="ts">
  import { Drafts } from "@kenn-io/kit-ui";
  const definitionDrafts = new Drafts("docbank-definitions");
  // Saves in flight in any drawer instance, so a reopened drawer can't repeat one.
  const saving = new Set<string>();
  function forget(key: string): void {
    definitionDrafts.discard(key);
    if (definitionDrafts.get("active") === key) definitionDrafts.discard("active");
  }
</script>

<script lang="ts">
  import DrawerShell from "./DrawerShell.svelte";
  import { onMount, untrack } from "svelte";

  import PencilIcon from "@lucide/svelte/icons/pencil";
  import PlusIcon from "@lucide/svelte/icons/plus";
  import RefreshCwIcon from "@lucide/svelte/icons/refresh-cw";
  import Trash2Icon from "@lucide/svelte/icons/trash-2";
  import XIcon from "@lucide/svelte/icons/x";
  import { Disclosure, Button, IconButton, Spinner, TextInput } from "@kenn-io/kit-ui";
  import "./toolForm.css";
  import { APIError } from "./api-transport.js";
  import { showToast } from "./toast.svelte.js";
  import {
    canonicalQuery,
    parseHighlightSet,
    parseQuery,
    type HighlightTerm,
    type Query,
  } from "./query.js";
  import {
    createSavedQuery,
    deleteSavedQuery,
    listSavedQueries,
    SavedQueryReceiptError,
    subscribeSavedQueries,
    updateSavedQuery,
    type Definition,
    type SavedQuery,
    type SavedQueryKind,
  } from "./savedQueries.js";

  let {
    session,
    initialQuery,
    createSearch = false,
    onload,
    onclose,
    onauthfailure,
    onopenquery,
  }: {
    session: string;
    initialQuery: Query;
    createSearch?: boolean;
    onload: (query: Query) => void;
    onopenquery?: (query: Query) => void;
    onclose: () => void;
    onauthfailure: (cause: unknown) => void;
  } = $props();

  let items = $state<SavedQuery[]>([]);
  let total = $state(0);
  let offset = $state(0);
  let loading = $state(true);
  let pending = $state(false);
  let failure = $state("");
  let receiptFailed = $state(false);
  let conflictedID = "";
  let notice = $state("");
  let editorOpen = $state(untrack(() => createSearch));
  let selected = $state<SavedQuery | null>(null);
  let deleting = $state<SavedQuery | null>(null);
  let kind = $state<SavedQueryKind>("query");
  let name = $state("");
  let description = $state("");
  let rawQuery = $state(untrack(() => JSON.stringify(initialQuery, null, 2)));
  let terms = $state<HighlightTerm[]>([{ text: "", color: "#ffcc00" }]);
  type EditorDraft = {
    kind: SavedQueryKind;
    name: string;
    description: string;
    rawQuery: string;
    terms: HighlightTerm[];
    selected: SavedQuery | null;
  };
  let editorKey = $state(untrack(() => (createSearch ? "new:query" : "")));
  let baseline = "";
  let writtenKey = "";

  function snapshot(): EditorDraft {
    return {
      kind,
      name,
      description,
      rawQuery,
      terms: terms.map((term) => ({ ...term })),
      selected,
    };
  }

  function readDraft(key: string): EditorDraft | undefined {
    try {
      const value = JSON.parse(definitionDrafts.get(key) ?? "null");
      if (
        !value ||
        (value.kind !== "query" && value.kind !== "highlight_set") ||
        typeof value.name !== "string" ||
        typeof value.description !== "string" ||
        typeof value.rawQuery !== "string" ||
        !Array.isArray(value.terms) ||
        !value.terms.every(
          (term: HighlightTerm) =>
            term && typeof term.text === "string" && typeof term.color === "string",
        )
      )
        return;
      if (value.selected !== null) {
        const item = value.selected;
        if (
          !item ||
          typeof item.id !== "string" ||
          typeof item.name !== "string" ||
          typeof item.description !== "string" ||
          typeof item.revision !== "number" ||
          typeof item.fingerprint !== "string" ||
          typeof item.created_at !== "string" ||
          typeof item.updated_at !== "string" ||
          item.kind !== value.kind
        )
          return;
        if (item.kind === "query") parseQuery(JSON.stringify(item.payload));
        else parseHighlightSet(JSON.stringify(item.payload));
      }
      return value as EditorDraft;
    } catch {
      return;
    }
  }

  function restore(key: string): boolean {
    const value = readDraft(key);
    if (!value) return false;
    kind = value.kind;
    name = value.name;
    description = value.description;
    rawQuery = value.rawQuery;
    terms = value.terms;
    selected = value.selected;
    editorKey = key;
    editorOpen = true;
    return true;
  }

  baseline = JSON.stringify(snapshot());
  untrack(() => {
    const key = createSearch ? "new:query" : definitionDrafts.get("active");
    if (key) restore(key);
  });

  $effect(() => {
    if (!editorOpen || !editorKey) return;
    const value = JSON.stringify(snapshot());
    if (value !== baseline) {
      untrack(() => {
        definitionDrafts.set(editorKey, value);
        definitionDrafts.set("active", editorKey);
        writtenKey = editorKey;
      });
    } else if (writtenKey === editorKey) {
      untrack(() => {
        definitionDrafts.discard(editorKey);
        if (definitionDrafts.get("active") === editorKey) definitionDrafts.discard("active");
        writtenKey = "";
      });
    }
  });

  let generation = 0;
  let alive = true;

  onMount(() => {
    void refresh(0);
    // A change can finish after the user leaves Searches and opens it again.
    const unsubscribe = subscribeSavedQueries(async (changed) => {
      if (changed !== session) return;
      await refresh();
      if (failure) throw new Error(failure);
    });
    return () => {
      unsubscribe();
      alive = false;
      generation++;
    };
  });

  function fail(cause: unknown): void {
    // The app ignores a rejection from a session it no longer uses.
    if (cause instanceof APIError && cause.status === 401) {
      onauthfailure(cause);
      return;
    }
    const message = cause instanceof Error ? cause.message : String(cause);
    // The Searches page can be left while a change is pending; its outcome still needs reporting.
    if (alive) failure = message;
    else showToast(message, { tone: "danger" });
  }

  async function refresh(nextOffset = offset): Promise<void> {
    const request = ++generation;
    loading = true;
    failure = "";
    try {
      const page = await listSavedQueries(session, undefined, nextOffset);
      if (request !== generation) return;
      items = page.items;
      total = page.total;
      offset = page.offset;
    } catch (cause) {
      if (request === generation) fail(cause);
    } finally {
      if (request === generation) loading = false;
    }
  }

  function edit(item: SavedQuery): void {
    if (receiptFailed) definitionDrafts.discard(editorKey);
    editorOpen = true;
    receiptFailed = false;
    selected = item;
    deleting = null;
    kind = item.kind;
    name = item.name;
    description = item.description;
    if (item.kind === "query") rawQuery = JSON.stringify(item.payload, null, 2);
    else terms = item.payload.terms.map((term) => ({ ...term }));
    failure = "";
    notice = "";
    editorKey = `item:${item.id}`;
    baseline = JSON.stringify(snapshot());
    restore(editorKey);
    if (conflictedID === item.id && selected?.revision !== item.revision) {
      selected = item;
      conflictedID = "";
    }
  }

  function fresh(nextKind: SavedQueryKind): void {
    editorOpen = true;
    receiptFailed = false;
    selected = null;
    deleting = null;
    kind = nextKind;
    name = "";
    description = "";
    rawQuery = JSON.stringify(initialQuery, null, 2);
    terms = [{ text: "", color: "#ffcc00" }];
    failure = "";
    notice = "";
    editorKey = `new:${nextKind}`;
    baseline = JSON.stringify(snapshot());
    restore(editorKey);
  }

  function definition(): Definition {
    return kind === "query"
      ? { kind, payload: parseQuery(rawQuery) }
      : { kind, payload: parseHighlightSet(JSON.stringify({ v: 1, terms })) };
  }

  function keepDraft(): void {
    failure = "";
    notice = "";
    try {
      const query = parseQuery(rawQuery);
      onload(query);
      rawQuery = JSON.stringify(JSON.parse(canonicalQuery(query)), null, 2);
      notice = "Search draft saved.";
    } catch (cause) {
      fail(cause);
    }
  }

  async function save(asNew: boolean): Promise<void> {
    if (pending || saving.has(editorKey) || receiptFailed || (!asNew && !selected)) return;
    failure = "";
    notice = "";
    pending = true;
    const savingKey = editorKey;
    saving.add(savingKey);
    const savingDraft = JSON.stringify(snapshot());
    try {
      const value = definition();
      const saved = asNew
        ? await createSavedQuery(session, { ...value, name, description })
        : await updateSavedQuery(session, selected!, { name, description, payload: value.payload });
      if (definitionDrafts.get(savingKey) === savingDraft) forget(savingKey);
      if (!alive) {
        showToast(`Saved ${saved.name}.`);
        return;
      }
      edit(saved);
      baseline = JSON.stringify(snapshot());
      notice = `Saved ${saved.name}.`;
      await refresh(0);
    } catch (cause) {
      if (cause instanceof APIError && cause.status === 412 && selected) conflictedID = selected.id;
      await mutationFailed(cause);
      if (alive && conflictedID && cause instanceof APIError && cause.status === 412)
        failure += `${/[.!?]$/.test(failure) ? " " : ". "}Refresh searches and reopen the definition to keep your edits.`;
    } finally {
      saving.delete(savingKey);
      if (alive) pending = false;
    }
  }

  async function remove(): Promise<void> {
    if (!deleting || pending) return;
    pending = true;
    failure = "";
    notice = "";
    try {
      const removed = await deleteSavedQuery(session, deleting);
      forget(`item:${removed.id}`);
      if (!alive) return void showToast(`Deleted ${removed.name}.`);
      if (selected?.id === removed.id) {
        selected = null;
        editorOpen = false;
      }
      deleting = null;
      notice = `Deleted ${removed.name}.`;
      await refresh(0);
    } catch (cause) {
      await mutationFailed(cause);
    } finally {
      if (alive) pending = false;
    }
  }

  async function mutationFailed(cause: unknown): Promise<void> {
    if (alive && cause instanceof SavedQueryReceiptError) {
      receiptFailed = true;
      deleting = null;
      items = [];
      await refresh();
    }
    fail(cause);
  }
</script>

<DrawerShell
  title="Searches"
  onclose={() => {
    if (!pending) onclose();
  }}
  closeOnOverlayClick={!pending}
>
  {#snippet actions()}
    <Button
      size="sm"
      disabled={pending}
      label="New highlight list"
      onclick={() => fresh("highlight_set")}><PlusIcon size="14" aria-hidden="true" /></Button
    >
    <IconButton
      size="sm"
      ariaLabel="Refresh searches"
      title="Refresh"
      disabled={pending || loading}
      onclick={() => void refresh()}><RefreshCwIcon size="14" aria-hidden="true" /></IconButton
    >
  {/snippet}
  <div class="tool-body">
    {#if failure}<p class="tool-error" role="alert">{failure}</p>{/if}
    {#if notice}<p class="tool-muted" role="status">{notice}</p>{/if}

    {#if deleting}
      <section aria-label="Delete saved definition" class="tool-section">
        <h3>Delete {deleting.name}?</h3>
        <div class="tool-actions">
          <Button
            disabled={pending}
            onclick={() => {
              deleting = null;
              failure = "";
            }}>Cancel</Button
          >
          <Button tone="danger" surface="solid" disabled={pending} onclick={() => void remove()}
            >Confirm deletion</Button
          >
        </div>
      </section>
    {:else}
      {#if editorOpen}<section class="tool-section" aria-label="Definition editor">
          <h3>
            {selected
              ? `Edit ${selected.name}`
              : kind === "query"
                ? "New search"
                : "New highlight list"}
          </h3>
          <div class="tool-grid">
            <div class="tool-field tool-span-all">
              <label for="definition-name">Name</label>
              <TextInput
                id="definition-name"
                ariaLabel="Definition name"
                bind:value={name}
                disabled={pending}
                block
              />
            </div>
            <div class="tool-field tool-span-all">
              <label for="definition-description">Description</label>
              <textarea
                id="definition-description"
                aria-label="Definition description"
                bind:value={description}
                disabled={pending}
                rows="2"
                maxlength="4096"></textarea>
            </div>
            {#if kind === "query"}
              <Disclosure variant="plain" class="tool-disclosure tool-span-all">
                {#snippet summary()}<span class="tool-label">Edit as JSON</span>{/snippet}
                <div class="tool-section">
                  <textarea
                    id="query-json"
                    aria-label="Complete query JSON"
                    bind:value={rawQuery}
                    disabled={pending}
                    rows="10"
                    maxlength="131072"
                    spellcheck="false"></textarea>
                  <div class="tool-actions tool-actions--start">
                    <Button size="sm" disabled={pending} onclick={keepDraft}
                      >Keep query draft</Button
                    >
                  </div>
                </div>
              </Disclosure>
            {:else}
              <div class="tool-field tool-span-all">
                <span class="tool-label">Terms</span>
                {#each terms as term, index}
                  <div class="term-row">
                    <TextInput
                      ariaLabel={`Term ${index + 1}`}
                      bind:value={term.text}
                      disabled={pending}
                      block
                    />
                    <TextInput
                      ariaLabel={`Color ${index + 1}`}
                      bind:value={term.color}
                      disabled={pending}
                      block
                    />
                    <span
                      >{#if terms.length > 1}<IconButton
                          size="sm"
                          ariaLabel={`Remove term ${index + 1}`}
                          title="Remove term"
                          disabled={pending}
                          onclick={() => {
                            terms = terms.filter((_, i) => i !== index);
                          }}><XIcon size="14" aria-hidden="true" /></IconButton
                        >{/if}</span
                    >
                  </div>
                {/each}
                <div class="tool-actions tool-actions--start">
                  <Button
                    size="sm"
                    disabled={pending || terms.length >= 64}
                    label="Add term"
                    onclick={() => {
                      terms = [...terms, { text: "", color: "#ffcc00" }];
                    }}><PlusIcon size="14" aria-hidden="true" /></Button
                  >
                </div>
              </div>
            {/if}
          </div>
          <div class="tool-actions">
            <Button
              disabled={pending}
              onclick={() => {
                definitionDrafts.discard(editorKey);
                if (definitionDrafts.get("active") === editorKey)
                  definitionDrafts.discard("active");
                editorOpen = false;
              }}>Cancel</Button
            >
            <Button
              tone={selected ? "neutral" : "info"}
              surface={selected ? "outline" : "solid"}
              disabled={pending || receiptFailed || !name}
              onclick={() => void save(true)}>Save as new</Button
            >
            {#if selected}<Button
                tone="info"
                surface="solid"
                disabled={pending || receiptFailed || !name}
                onclick={() => void save(false)}>Save changes</Button
              >{/if}
          </div>
        </section>{/if}

      <section aria-label="Saved definitions" class="tool-section">
        {#if loading}<p class="tool-muted"><Spinner size={14} /> Loading…</p>{/if}
        {#if items.length}
          <ul class="tool-list">
            {#each items as item (item.id)}
              <li>
                <div class="tool-row-main">
                  <strong>{item.name}</strong>
                  {#if item.description || item.kind === "highlight_set"}<span
                      >{[item.kind === "highlight_set" ? "Highlight list" : "", item.description]
                        .filter(Boolean)
                        .join(" · ")}</span
                    >{/if}
                </div>
                <div class="tool-row-actions">
                  {#if item.kind === "query" && onopenquery}<Button
                      size="sm"
                      disabled={pending}
                      ariaLabel={`Run ${item.name}`}
                      onclick={() => item.kind === "query" && onopenquery?.(item.payload)}
                      >Run</Button
                    >{/if}
                  <IconButton
                    size="sm"
                    disabled={pending}
                    onclick={() => edit(item)}
                    title="Rename"
                    ariaLabel={`Rename ${item.name}`}><PencilIcon size="14" /></IconButton
                  >
                  <IconButton
                    size="sm"
                    disabled={pending}
                    onclick={() => {
                      deleting = item;
                      failure = "";
                      notice = "";
                    }}
                    title="Delete"
                    ariaLabel={`Delete ${item.name}`}><Trash2Icon size="14" /></IconButton
                  >
                </div>
              </li>
            {/each}
          </ul>
        {:else if !loading}<p class="tool-muted">
            No searches yet. Save one from Advanced → Save….
          </p>{/if}
        {#if total > 100}<div class="tool-actions">
            <span class="tool-muted">{offset + 1}–{offset + items.length} of {total}</span>
            <Button
              size="sm"
              disabled={pending || loading || offset === 0}
              onclick={() => void refresh(Math.max(0, offset - 100))}>Previous</Button
            >
            <Button
              size="sm"
              disabled={pending || loading || offset + 100 >= total}
              onclick={() => void refresh(offset + 100)}>Next</Button
            >
          </div>{/if}
      </section>
    {/if}
  </div>
</DrawerShell>

<style>
  .term-row {
    display: grid;
    grid-template-columns: minmax(0, 1fr) 112px 28px;
    align-items: center;
    gap: var(--space-4);
  }
  textarea {
    width: 100%;
    box-sizing: border-box;
    resize: vertical;
    padding: var(--space-3) var(--space-4);
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-surface);
    color: var(--text-primary);
    font: inherit;
  }
  #query-json {
    font-family: var(--font-mono);
    font-size: var(--font-size-sm);
  }
</style>
