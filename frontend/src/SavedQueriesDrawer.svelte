<script module lang="ts">
  import { Drafts } from "@kenn-io/kit-ui";
  import { sha256 } from "@noble/hashes/sha2.js";
  import { bytesToHex } from "@noble/hashes/utils.js";
  const definitionDrafts = new Drafts("docbank-definitions");
</script>

<script lang="ts">
  import DrawerShell from "./DrawerShell.svelte";
  import { onMount, untrack } from "svelte";

  import PencilIcon from "@lucide/svelte/icons/pencil";
  import PlusIcon from "@lucide/svelte/icons/plus";
  import RefreshCwIcon from "@lucide/svelte/icons/refresh-cw";
  import Trash2Icon from "@lucide/svelte/icons/trash-2";
  import XIcon from "@lucide/svelte/icons/x";
  import {
    Disclosure,
    Button,
    IconButton,
    Notice,
    Spinner,
    TextInput,
    escapeLayer,
  } from "@kenn-io/kit-ui";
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
    refreshDefinitionViews,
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
  let notice = $state("");
  let staleDraft = $state(false);
  let editorOpen = $state(untrack(() => createSearch));
  // Each search to save has its own draft, so starting a second one keeps the first.
  function newKey(nextKind: SavedQueryKind): string {
    if (nextKind !== "query") return "new:highlight_set";
    const text = new TextEncoder().encode(JSON.stringify(initialQuery));
    return `new:query:${bytesToHex(sha256(text))}`;
  }
  let editorKey = $state(untrack(() => (createSearch ? newKey("query") : "")));
  let selected = $state<SavedQuery | null>(null);
  let deleting = $state<SavedQuery | null>(null);
  let kind = $state<SavedQueryKind>("query");
  let name = $state("");
  let description = $state("");
  let rawQuery = $state(untrack(() => JSON.stringify(initialQuery, null, 2)));
  let terms = $state<HighlightTerm[]>([{ text: "", color: "#ffcc00" }]);
  let baseline = $state("");
  let writtenKey = "";

  function snapshot(): string {
    return JSON.stringify({ name, description, rawQuery, terms });
  }

  const changed = $derived(snapshot() !== baseline);

  // A restored draft keeps the revision it was typed against.
  function storedRevision(): number | undefined {
    try {
      return JSON.parse(definitionDrafts.get(editorKey) ?? "null")?.revision;
    } catch {
      return undefined;
    }
  }

  // Typed text comes back when the same form opens again.
  function restore(): void {
    try {
      const value = JSON.parse(definitionDrafts.get(editorKey) ?? "null");
      if (
        value?.v !== 1 ||
        typeof value.name !== "string" ||
        typeof value.description !== "string" ||
        typeof value.rawQuery !== "string" ||
        !Array.isArray(value.terms) ||
        !value.terms.every(
          (term: HighlightTerm) => typeof term?.text === "string" && typeof term.color === "string",
        )
      )
        return;
      ({ name, description, rawQuery, terms } = value);
      if (selected && typeof value.revision === "number" && value.revision !== selected.revision)
        staleDraft = true;
    } catch {
      // A damaged draft is ignored.
    }
  }

  untrack(() => {
    baseline = snapshot();
    if (createSearch) restore();
  });

  $effect(() => {
    if (!editorOpen || !editorKey) return;
    const value = snapshot();
    untrack(() => {
      if (value !== baseline) {
        const revision = storedRevision() ?? selected?.revision;
        definitionDrafts.set(editorKey, JSON.stringify({ ...JSON.parse(value), v: 1, revision }));
        writtenKey = editorKey;
      } else if (writtenKey === editorKey) {
        definitionDrafts.discard(editorKey);
        writtenKey = "";
      }
    });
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
    staleDraft = false;
    editorKey = `item:${item.id}`;
    baseline = snapshot();
    restore();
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
    staleDraft = false;
    editorKey = newKey(nextKind);
    baseline = snapshot();
    restore();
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
    if (pending || receiptFailed || (!asNew && !selected)) return;
    failure = "";
    notice = "";
    pending = true;
    const savingKey = editorKey;
    const submitted = definitionDrafts.get(savingKey);
    // Text typed after a reopened form's first save started must outlive that save.
    const discardSubmitted = () => {
      if (definitionDrafts.get(savingKey) === submitted) definitionDrafts.discard(savingKey);
    };
    try {
      const value = definition();
      const saved = asNew
        ? await createSavedQuery(session, { ...value, name, description })
        : await updateSavedQuery(session, selected!, { name, description, payload: value.payload });
      discardSubmitted();
      if (!alive) {
        showToast(`Saved ${saved.name}.`);
        return;
      }
      edit(saved);
      notice = `Saved ${saved.name}.`;
      await refresh(0);
    } catch (cause) {
      // The server committed a different name, so the typed one no longer applies.
      if (cause instanceof SavedQueryReceiptError) discardSubmitted();
      await mutationFailed(cause);
    } finally {
      if (alive) pending = false;
    }
  }

  function cancelDelete(): void {
    if (pending) return;
    deleting = null;
    failure = "";
  }

  async function remove(): Promise<void> {
    if (!deleting || pending) return;
    pending = true;
    failure = "";
    notice = "";
    try {
      const removed = await deleteSavedQuery(session, deleting);
      if (!alive) {
        showToast(`Deleted ${removed.name}.`);
        return;
      }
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
      onclick={() => fresh("highlight_set")}
    >
      <PlusIcon size="14" aria-hidden="true" />
    </Button>
    <IconButton
      size="sm"
      ariaLabel="Refresh searches"
      title="Refresh"
      disabled={pending || loading}
      onclick={() => void refreshDefinitionViews(session).catch(() => {})}
    >
      <RefreshCwIcon size="14" aria-hidden="true" />
    </IconButton>
  {/snippet}
  <div class="tool-body">
    {#if failure}<p class="tool-error" role="alert">{failure}</p>{/if}
    {#if notice}<p class="tool-muted" role="status">{notice}</p>{/if}

    {#if deleting}
      <section
        aria-label="Delete saved definition"
        class="tool-section"
        {@attach (section) => escapeLayer(cancelDelete, section)}
      >
        <h3>Delete {deleting.name}?</h3>
        <div class="tool-actions">
          <Button disabled={pending} onclick={cancelDelete}>Cancel</Button>
          <Button tone="danger" surface="solid" disabled={pending} onclick={() => void remove()}>
            Confirm deletion
          </Button>
        </div>
      </section>
    {:else}
      {#if editorOpen}
        <section class="tool-section" aria-label="Definition editor">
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
                maxlength="4096"
              ></textarea>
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
                    spellcheck="false"
                  ></textarea>
                  <div class="tool-actions tool-actions--start">
                    <Button size="sm" disabled={pending} onclick={keepDraft}>
                      Keep query draft
                    </Button>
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
                    <span>
                      {#if terms.length > 1}
                        <IconButton
                          size="sm"
                          ariaLabel={`Remove term ${index + 1}`}
                          title="Remove term"
                          disabled={pending}
                          onclick={() => {
                            terms = terms.filter((_, i) => i !== index);
                          }}
                        >
                          <XIcon size="14" aria-hidden="true" />
                        </IconButton>
                      {/if}
                    </span>
                  </div>
                {/each}
                <div class="tool-actions tool-actions--start">
                  <Button
                    size="sm"
                    disabled={pending || terms.length >= 64}
                    label="Add term"
                    onclick={() => {
                      terms = [...terms, { text: "", color: "#ffcc00" }];
                    }}
                  >
                    <PlusIcon size="14" aria-hidden="true" />
                  </Button>
                </div>
              </div>
            {/if}
          </div>
          {#if staleDraft}
            <Notice
              tone="warning"
              title="Newer version saved"
              message="This edit was typed against an older version. Saving replaces the newer one."
            />
          {/if}
          <div class="tool-actions">
            {#if changed}
              <Button
                disabled={pending}
                onclick={() => {
                  definitionDrafts.discard(editorKey);
                  editorOpen = false;
                }}
              >
                Discard
              </Button>
            {/if}
            <Button disabled={pending} onclick={() => (editorOpen = false)}>Cancel</Button>
            <Button
              tone={selected ? "neutral" : "info"}
              surface={selected ? "outline" : "solid"}
              disabled={pending || receiptFailed || !name}
              onclick={() => void save(true)}
            >
              Save as new
            </Button>
            {#if selected}
              <Button
                tone="info"
                surface="solid"
                disabled={pending || receiptFailed || !name}
                onclick={() => void save(false)}
              >
                Save changes
              </Button>
            {/if}
          </div>
        </section>
      {/if}

      <section aria-label="Saved definitions" class="tool-section">
        {#if loading}
          <p class="tool-muted"><Spinner size={14} /> Loading…</p>
        {/if}
        {#if items.length}
          <ul class="tool-list">
            {#each items as item (item.id)}
              <li>
                <div class="tool-row-main">
                  <strong>{item.name}</strong>
                  {#if item.description || item.kind === "highlight_set"}
                    <span>
                      {[item.kind === "highlight_set" ? "Highlight list" : "", item.description]
                        .filter(Boolean)
                        .join(" · ")}
                    </span>
                  {/if}
                </div>
                <div class="tool-row-actions">
                  {#if item.kind === "query" && onopenquery}
                    <Button
                      size="sm"
                      disabled={pending}
                      ariaLabel={`Run ${item.name}`}
                      onclick={() => item.kind === "query" && onopenquery?.(item.payload)}
                    >
                      Run
                    </Button>
                  {/if}
                  <IconButton
                    size="sm"
                    disabled={pending}
                    onclick={() => edit(item)}
                    title="Rename"
                    ariaLabel={`Rename ${item.name}`}
                  >
                    <PencilIcon size="14" />
                  </IconButton>
                  <IconButton
                    size="sm"
                    disabled={pending}
                    onclick={() => {
                      deleting = item;
                      failure = "";
                      notice = "";
                    }}
                    title="Delete"
                    ariaLabel={`Delete ${item.name}`}
                  >
                    <Trash2Icon size="14" />
                  </IconButton>
                </div>
              </li>
            {/each}
          </ul>
        {:else if !loading}
          <p class="tool-muted">No searches yet. Save one from Filter → Save….</p>
        {/if}
        {#if total > 100}
          <div class="tool-actions">
            <span class="tool-muted">{offset + 1}–{offset + items.length} of {total}</span>
            <Button
              size="sm"
              disabled={pending || loading || offset === 0}
              onclick={() => void refresh(Math.max(0, offset - 100))}
            >
              Previous
            </Button>
            <Button
              size="sm"
              disabled={pending || loading || offset + 100 >= total}
              onclick={() => void refresh(offset + 100)}
            >
              Next
            </Button>
          </div>
        {/if}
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
