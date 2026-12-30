<script module lang="ts">
  import { Drafts } from "@kenn-io/kit-ui";

  export type TagDefinitionChange =
    | { kind: "created"; tag: import("./generated/docbank.js").Tag }
    | { kind: "renamed"; tag: import("./generated/docbank.js").Tag }
    | {
        kind: "deleted";
        tag: import("./generated/docbank.js").Tag;
        removedAssignments: number;
      };

  const newTagDrafts = new Drafts("docbank-new-tag");
</script>

<script lang="ts">
  import { onDestroy, untrack } from "svelte";
  import CheckIcon from "@lucide/svelte/icons/check";
  import PencilIcon from "@lucide/svelte/icons/pencil";
  import PlusIcon from "@lucide/svelte/icons/plus";
  import Trash2Icon from "@lucide/svelte/icons/trash-2";
  import XIcon from "@lucide/svelte/icons/x";
  import {
    Button,
    IconButton,
    InlineRename,
    Modal,
    Spinner,
    TextInput,
    overlayScrollbars,
  } from "@kenn-io/kit-ui";
  import { APIError } from "./api-transport.js";
  import { createTag, deleteTag, renameTag } from "./receipts.js";
  import { type Tag } from "./generated/docbank.js";
  import TagLabel from "./TagLabel.svelte";
  import { groupTags, sortTags } from "./tagPresentation.js";

  let {
    session,
    catalog,
    catalogTotal,
    disabled,
    onclose,
    onchanged,
    onauthfailure,
  }: {
    session: string;
    catalog: Tag[];
    catalogTotal: number;
    disabled: boolean;
    onclose: () => void;
    onchanged: (change: TagDefinitionChange) => void;
    onauthfailure: (cause: unknown) => void;
  } = $props();

  let current = $state(untrack(() => sortTags(catalog)));
  let currentTotal = $state(untrack(() => catalogTotal));
  let newName = $state(newTagDrafts.get("name") ?? "");
  let editingID = $state("");
  let deleting = $state<Tag | null>(null);
  let pending = $state(false);
  let failure = $state("");
  let notice = $state("");
  let definitionListFrame = $state<HTMLDivElement>();
  const currentGroups = $derived(groupTags(current));
  const confirming = $derived(deleting !== null && deleting.assignment_count > 0);
  const renameButtons = new Map<string, HTMLButtonElement>();
  let destroyed = false;
  onDestroy(() => {
    destroyed = true;
  });

  // A reply from an ended session must not change a newer session's view.
  function stale(requestSession: string): boolean {
    return destroyed || session !== requestSession;
  }

  function close(): void {
    if (pending) return;
    if (confirming) deleting = null;
    else onclose();
  }

  function reportFailure(cause: unknown): void {
    if (cause instanceof APIError && cause.status === 401) {
      onauthfailure(cause);
      return;
    }
    failure = cause instanceof Error ? cause.message : String(cause);
  }

  function beginRename(tag: Tag): void {
    editingID = tag.id;
    deleting = null;
    failure = "";
    notice = "";
  }

  function closeRename(): void {
    editingID = "";
  }

  function trackRenameButton(button: HTMLButtonElement, id: string): () => void {
    renameButtons.set(id, button);
    return () => {
      if (renameButtons.get(id) === button) renameButtons.delete(id);
    };
  }

  async function create(): Promise<void> {
    if (disabled || pending || newName === "") return;
    const requestSession = session;
    pending = true;
    failure = "";
    notice = "";
    try {
      const submitted = newName;
      const tag = await createTag(requestSession, submitted);
      // Another tab may have stored a different name.
      if (newTagDrafts.get("name") === submitted) newTagDrafts.discard("name");
      if (stale(requestSession)) return;
      current = sortTags([...current, tag]);
      currentTotal += 1;
      newName = "";
      notice = `Created ${tag.name}.`;
      onchanged({ kind: "created", tag });
    } catch (cause) {
      if (!stale(requestSession)) reportFailure(cause);
    } finally {
      if (!destroyed) pending = false;
    }
  }

  // The catalog reports a failure below the list, so the field gets no message.
  async function saveRename(tag: Tag, name: string): Promise<false | void> {
    if (disabled || pending || !name) return false;
    const requestSession = session;
    pending = true;
    failure = "";
    notice = "";
    try {
      const renamed = await renameTag(requestSession, tag.id, tag.revision, name);
      if (stale(requestSession)) return false;
      current = sortTags(current.map((item) => (item.id === renamed.id ? renamed : item)));
      // The new name can move the row to another group, which replaces the field.
      closeRename();
      notice = `Renamed tag to ${renamed.name}.`;
      onchanged({ kind: "renamed", tag: renamed });
    } catch (cause) {
      if (!stale(requestSession)) reportFailure(cause);
      return false;
    } finally {
      if (!destroyed) pending = false;
    }
  }

  function filesLabel(count: number): string {
    return `${count.toLocaleString()} file${count === 1 ? "" : "s"}`;
  }

  // An unused tag deletes at once; a tag in use asks first, naming how many
  // files lose it.
  function requestDelete(tag: Tag): void {
    closeRename();
    deleting = tag;
    failure = "";
    notice = "";
    if (tag.assignment_count === 0) void confirmDelete();
  }

  async function confirmDelete(): Promise<void> {
    if (!deleting || disabled || pending) return;
    const target = deleting;
    const requestSession = session;
    pending = true;
    failure = "";
    notice = "";
    try {
      const receipt = await deleteTag(requestSession, target.id, target.revision);
      if (stale(requestSession)) return;
      current = current.filter((tag) => tag.id !== target.id);
      currentTotal = Math.max(0, currentTotal - 1);
      deleting = null;
      notice = receipt.removed_assignments
        ? `Deleted ${receipt.tag.name} from ${filesLabel(receipt.removed_assignments)}.`
        : `Deleted ${receipt.tag.name}.`;
      onchanged({
        kind: "deleted",
        tag: receipt.tag,
        removedAssignments: receipt.removed_assignments,
      });
    } catch (cause) {
      if (!stale(requestSession)) reportFailure(cause);
    } finally {
      if (!destroyed) pending = false;
    }
  }
</script>

<Modal
  title={confirming ? "Delete tag?" : "Tag catalog"}
  tone={confirming ? "danger" : "info"}
  width="680px"
  maxWidth="min(680px, calc(100vw - 32px))"
  ariaLabel={confirming && deleting ? `Delete tag ${deleting.name}` : "Manage tag definitions"}
  onclose={close}
  closeOnOverlayClick={!pending}
>
  {#if confirming && deleting}
    <div class="delete-confirmation">
      <p>
        <strong>{deleting.name}</strong> is on {filesLabel(deleting.assignment_count)}. Deleting it
        removes it from them and can't be undone.
      </p>
      {#if failure}<p class="failure" data-kit-tone="danger" role="alert">{failure}</p>{/if}
    </div>
  {:else}
    <div class="tag-catalog">
      <form
        class="create-row"
        onsubmit={(event) => {
          event.preventDefault();
          void create();
        }}
      >
        <TextInput
          bind:value={newName}
          oninput={(value) => newTagDrafts.set("name", value)}
          block
          ariaLabel="New tag name"
          placeholder="New tag name"
          disabled={disabled || pending}
        />
        <Button
          size="sm"
          tone="info"
          surface="solid"
          disabled={disabled || pending || newName === ""}
          label="Create"
          onclick={() => void create()}
        >
          {#if pending && !editingID}<Spinner size={13} />{:else}<PlusIcon size="14" />{/if}
        </Button>
      </form>

      {#if current.length === 0}
        <p class="empty">No tags yet.</p>
      {:else}
        <div class="definition-list-frame" bind:this={definitionListFrame}>
          <div
            class="definition-list"
            role="group"
            aria-label="Tags"
            {@attach overlayScrollbars({ axis: "y", host: definitionListFrame })}
          >
            {#each currentGroups as group (group.name)}
              {#if group.name}
                <div class="definition-group-heading">{group.name}</div>
              {/if}
              {#each group.tags as item (item.tag.id)}
                {@const tag = item.tag}
                <div class="definition-row">
                  {#if editingID === tag.id}
                    <InlineRename
                      class="rename-row"
                      name={tag.name}
                      size="md"
                      ariaLabel={`Rename ${tag.name}`}
                      {disabled}
                      onsave={(name) => saveRename(tag, name)}
                      onclose={closeRename}
                      returnFocus={() => renameButtons.get(tag.id)}
                    >
                      {#snippet actions({ name, saving, save, cancel })}
                        <IconButton
                          size="sm"
                          ariaLabel={`Save renamed tag ${tag.name}`}
                          disabled={disabled || saving || !name.trim()}
                          onclick={save}
                        >
                          {#if saving}<Spinner size={13} />{:else}<CheckIcon size="14" />{/if}
                        </IconButton>
                        <IconButton
                          size="sm"
                          ariaLabel={`Cancel renaming ${tag.name}`}
                          disabled={saving}
                          onclick={cancel}
                        >
                          <XIcon size="14" />
                        </IconButton>
                      {/snippet}
                    </InlineRename>
                  {:else}
                    <div class="definition-authority">
                      <TagLabel {tag} size="sm" />
                      <span>{filesLabel(tag.assignment_count)}</span>
                    </div>
                    <div class="definition-actions">
                      <!-- Focusable while the list reloads, since a saved rename returns focus here. -->
                      <IconButton
                        size="sm"
                        ariaLabel={`Rename tag ${tag.name}`}
                        title={`Rename ${tag.name}`}
                        ariaDisabled={disabled || pending}
                        onclick={() => beginRename(tag)}
                        {@attach (button) => trackRenameButton(button, tag.id)}
                      >
                        <PencilIcon size="14" />
                      </IconButton>
                      <IconButton
                        size="sm"
                        ariaLabel={`Delete tag ${tag.name}`}
                        title={`Delete ${tag.name}`}
                        disabled={disabled || pending}
                        onclick={() => requestDelete(tag)}
                      >
                        <Trash2Icon size="14" />
                      </IconButton>
                    </div>
                  {/if}
                </div>
              {/each}
            {/each}
          </div>
        </div>
      {/if}
      {#if currentTotal > current.length}
        <p class="bounded">Showing the first {current.length} of {currentTotal} tags.</p>
      {/if}

      {#if notice}<p class="notice" data-kit-tone="success" role="status">{notice}</p>{/if}
      {#if failure}<p class="failure" data-kit-tone="danger" role="alert">{failure}</p>{/if}
    </div>
  {/if}
  {#snippet footer()}
    {#if confirming}
      <Button surface="soft" disabled={pending} onclick={close}>Keep tag</Button>
      <Button
        tone="danger"
        surface="solid"
        disabled={disabled || pending}
        label={pending ? "Deleting…" : "Delete tag"}
        onclick={() => void confirmDelete()}
      >
        {#if pending}<Spinner size={14} />{:else}<Trash2Icon size="14" />{/if}
      </Button>
    {:else}
      <Button surface="soft" disabled={pending} onclick={close}>Done</Button>
    {/if}
  {/snippet}
</Modal>

<style>
  .tag-catalog,
  .delete-confirmation {
    display: grid;
    gap: var(--space-4);
  }

  .create-row {
    display: grid;
    grid-template-columns: minmax(0, 1fr) auto;
    align-items: center;
    gap: var(--space-2);
  }

  .definition-list-frame {
    position: relative;
    min-width: 0;
    overflow: clip;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-inset);
  }

  .definition-list {
    display: grid;
    max-height: min(330px, 42vh);
    overflow-y: auto;
  }

  .definition-row {
    display: grid;
    grid-template-columns: minmax(0, 1fr) auto;
    align-items: center;
    gap: var(--space-3);
    min-height: 56px;
    padding: var(--space-3);
    border-bottom: 1px solid var(--border-muted);
  }

  .definition-row:last-child {
    border-bottom: 0;
  }

  .definition-group-heading {
    padding: var(--space-2) var(--space-3);
    border-bottom: 1px solid var(--border-muted);
    background: color-mix(in srgb, var(--bg-surface) 55%, transparent);
    color: var(--text-muted);
    font-size: var(--font-size-2xs);
    font-weight: var(--font-weight-medium);
    overflow-wrap: anywhere;
  }

  .definition-authority {
    display: flex;
    align-items: center;
    min-width: 0;
    gap: var(--space-4);
  }

  .definition-authority span {
    color: var(--text-muted);
  }

  .definition-actions {
    display: flex;
    gap: var(--space-1);
  }

  .definition-row :global(.rename-row) {
    grid-column: 1 / -1;
  }

  .notice,
  .failure,
  .empty,
  .bounded,
  .delete-confirmation p {
    margin: 0;
    color: var(--text-secondary);
    line-height: 1.5;
  }

  .notice {
    color: var(--kit-tone-ink);
  }

  .failure {
    padding: var(--space-3);
    border: 1px solid var(--kit-tone-border);
    border-radius: var(--radius-md);
    background: var(--kit-tone-band-bg);
    color: var(--kit-tone-ink);
  }

  .empty,
  .bounded {
    color: var(--text-muted);
  }

  @media (max-width: 640px) {
    .definition-row {
      align-items: start;
    }

    .definition-authority {
      align-items: start;
      flex-direction: column;
    }
  }
</style>
