<script lang="ts">
  import { onDestroy } from "svelte";
  import FileTextIcon from "@lucide/svelte/icons/file-text";
  import { Button, Checkbox, Spinner } from "@kenn-io/kit-ui";
  import FileChooser from "./FileChooser.svelte";
  import type { BatesExport } from "./generated/docbank.js";
  import type { RecipientPackageController } from "./recipientPackageController.svelte.js";
  import { maxRedactionJSON, maxRedactionMaskBytes } from "./redaction.js";
  import {
    maxRecipientPackageBytes,
    maxRecipientPackageDocuments,
    maxRecipientPackagePages,
    parseSavedRecipientReviewFiles,
    validateRecipientPackageBatch,
    type RecipientPackageEntry,
  } from "./redactionRecipientPackage.js";

  interface ReviewTriplet {
    preparation: File | null;
    masks: File | null;
    review: File | null;
  }

  let {
    controller,
    items,
    loading,
    loadError,
    onopen,
  }: {
    controller: RecipientPackageController;
    items: BatesExport[];
    loading: boolean;
    loadError: string;
    onopen: () => void;
  } = $props();

  const ownerKey = "batch";

  let open = $state(false);
  let selectedIDs = $state<string[]>([]);
  let filesByAllocation = $state<Record<string, ReviewTriplet>>({});
  let reading = $state(false);
  let localError = $state("");
  let readGeneration = 0;
  let disposed = false;

  const byID = $derived(new Map(items.map((item) => [item.allocation_id, item])));
  const selected = $derived(
    selectedIDs.map((id) => byID.get(id)).filter((item): item is BatesExport => item !== undefined),
  );
  const selectedSet = $derived(new Set(selected.map((item) => item.allocation_id)));
  const totalPages = $derived(selected.reduce((sum, item) => sum + item.page_count, 0));
  const totalBytes = $derived(selected.reduce((sum, item) => sum + item.size, 0));

  const active = $derived(controller.allocation === ownerKey);
  const building = $derived(active && controller.phase === "building");
  const releasing = $derived(active && controller.phase === "releasing");
  const cleanupFailed = $derived(active && controller.phase === "cleanup-failed");
  const expanded = $derived(open || reading || building || releasing || cleanupFailed);
  const locked = $derived(reading || controller.phase !== "idle");
  const ready = $derived(
    selected.length >= 2 &&
      selected.every((item) => {
        const files = filesByAllocation[item.allocation_id];
        return !!files?.preparation && !!files?.masks && !!files?.review;
      }),
  );

  onDestroy(() => {
    disposed = true;
    readGeneration++;
    controller.detach(ownerKey);
  });

  function rangeLabel(item: BatesExport): string {
    return `${item.pages[0]?.label}–${item.pages.at(-1)?.label}`;
  }

  function togglePanel(): void {
    open = !open;
    if (open) onopen();
  }

  function canAdd(item: BatesExport): boolean {
    if (selectedSet.has(item.allocation_id)) return true;
    return (
      selected.length < maxRecipientPackageDocuments &&
      totalPages + item.page_count <= maxRecipientPackagePages &&
      item.size < maxRecipientPackageBytes - totalBytes
    );
  }

  function toggleItem(allocationID: string, checked: boolean): void {
    localError = "";
    controller.clearCoverSheet(ownerKey);
    if (checked) {
      if (!selectedIDs.includes(allocationID)) selectedIDs = [...selectedIDs, allocationID];
    } else {
      selectedIDs = selectedIDs.filter((id) => id !== allocationID);
    }
  }

  function move(index: number, delta: -1 | 1): void {
    const next = index + delta;
    if (next < 0 || next >= selected.length) return;
    const ordered = selected.map((item) => item.allocation_id);
    const [entry] = ordered.splice(index, 1);
    ordered.splice(next, 0, entry!);
    selectedIDs = ordered;
    localError = "";
    controller.clearCoverSheet(ownerKey);
  }

  function pick(
    allocationID: string,
    kind: "preparation" | "masks" | "review",
    event: Event,
  ): void {
    const input = event.currentTarget as HTMLInputElement;
    const file = input.files?.[0] ?? null;
    input.value = "";
    if (!file) return;
    localError = "";
    controller.clearCoverSheet(ownerKey);
    const current = filesByAllocation[allocationID] ?? {
      preparation: null,
      masks: null,
      review: null,
    };
    filesByAllocation[allocationID] = { ...current, [kind]: file };
  }

  async function submit(): Promise<void> {
    if (!ready || locked) return;
    const chosen = selected.map((artifact) => ({
      artifact,
      files: { ...filesByAllocation[artifact.allocation_id]! },
    }));
    const current = ++readGeneration;
    localError = "";
    reading = true;
    try {
      const entries: RecipientPackageEntry[] = [];
      for (const { artifact, files } of chosen) {
        const label = rangeLabel(artifact);
        if (!files.preparation || !files.masks || !files.review)
          throw new Error(`${label}: Choose preparation, masks, and review files.`);
        if (files.preparation.size > maxRedactionJSON)
          throw new Error(`${label}: Preparation file exceeds the 16 MiB limit.`);
        if (files.masks.size > maxRedactionMaskBytes)
          throw new Error(`${label}: Mask file exceeds the 1 MiB limit.`);
        if (files.review.size > maxRedactionJSON)
          throw new Error(`${label}: Review file exceeds the 16 MiB limit.`);
        const [prepBytes, masksBytes, reviewBytes] = await Promise.all([
          files.preparation.arrayBuffer(),
          files.masks.arrayBuffer(),
          files.review.arrayBuffer(),
        ]);
        if (disposed || current !== readGeneration || controller.phase !== "idle") return;
        try {
          const inputs = parseSavedRecipientReviewFiles(
            {
              preparation: new Uint8Array(prepBytes),
              masks: new Uint8Array(masksBytes),
              review: new Uint8Array(reviewBytes),
            },
            artifact,
          );
          entries.push({ inputs, artifact });
        } catch (cause) {
          const detail = cause instanceof Error ? cause.message : String(cause);
          throw new Error(`${label}: ${detail}`, { cause });
        }
      }
      validateRecipientPackageBatch(entries);
      reading = false;
      await controller.startBatch(entries, ownerKey);
    } catch (cause) {
      if (!disposed && current === readGeneration)
        localError = cause instanceof Error ? cause.message : String(cause);
    } finally {
      if (!disposed && current === readGeneration) reading = false;
    }
  }
</script>

<section class="batch-section" aria-label="Combine recipient ZIP">
  <Button
    size="sm"
    ariaExpanded={expanded}
    disabled={reading || building || releasing || cleanupFailed}
    onclick={togglePanel}
  >
    Combine recipient ZIP
  </Button>
  {#if expanded}
    <div class="batch-body">
      {#if loading}
        <p class="tool-muted" role="status"><Spinner size={14} /> Loading productions…</p>
      {:else if loadError}
        <p class="tool-error" role="alert">{loadError}</p>
        <div class="batch-actions">
          <Button size="sm" onclick={onopen}>Retry</Button>
        </div>
      {:else if items.length < 2}
        <p class="tool-muted">Need at least two completed numbered redactions.</p>
      {:else}
        <p class="tool-muted">
          Up to {maxRecipientPackageDocuments} documents and {maxRecipientPackagePages} pages.
          Private review files stay out of the ZIP.
        </p>
        <ul class="batch-picker" aria-label="Numbered redactions">
          {#each items as item (item.allocation_id)}
            {@const checked = selectedSet.has(item.allocation_id)}
            <li>
              <Checkbox
                label={`${rangeLabel(item)} · ${item.page_count} ${item.page_count === 1 ? "page" : "pages"}`}
                {checked}
                disabled={locked || (!checked && !canAdd(item))}
                onchange={(next) => toggleItem(item.allocation_id, next)}
              />
            </li>
          {/each}
        </ul>
        {#if selected.length > 0}
          <p class="tool-muted">
            {selected.length}
            {selected.length === 1 ? "document" : "documents"} · {totalPages}
            {totalPages === 1 ? "page" : "pages"}
          </p>
          <ol class="batch-selected" aria-label="Selected documents">
            {#each selected as item, index (item.allocation_id)}
              {@const range = rangeLabel(item)}
              {@const files = filesByAllocation[item.allocation_id]}
              <li class="batch-card" aria-label={range}>
                <div class="batch-card-head">
                  <span class="batch-card-title">
                    {index + 1}. {range}
                    <small>{item.page_count} {item.page_count === 1 ? "page" : "pages"}</small>
                  </span>
                  <div class="batch-card-controls">
                    <Button
                      size="sm"
                      ariaLabel={`Move ${range} up`}
                      disabled={locked || index === 0}
                      onclick={() => move(index, -1)}
                    >
                      Up
                    </Button>
                    <Button
                      size="sm"
                      ariaLabel={`Move ${range} down`}
                      disabled={locked || index === selected.length - 1}
                      onclick={() => move(index, 1)}
                    >
                      Down
                    </Button>
                    <Button
                      size="sm"
                      ariaLabel={`Remove ${range}`}
                      disabled={locked}
                      onclick={() => toggleItem(item.allocation_id, false)}
                    >
                      Remove
                    </Button>
                  </div>
                </div>
                <div class="batch-files">
                  <div class="tool-field">
                    <span class="tool-label">Preparation</span>
                    <FileChooser
                      accept=".json,application/json"
                      label="Choose preparation"
                      file={files?.preparation ?? null}
                      disabled={locked}
                      icon={FileTextIcon}
                      onchange={(event) => pick(item.allocation_id, "preparation", event)}
                    />
                  </div>
                  <div class="tool-field">
                    <span class="tool-label">Masks</span>
                    <FileChooser
                      accept=".json,application/json"
                      label="Choose masks"
                      file={files?.masks ?? null}
                      disabled={locked}
                      icon={FileTextIcon}
                      onchange={(event) => pick(item.allocation_id, "masks", event)}
                    />
                  </div>
                  <div class="tool-field">
                    <span class="tool-label">Review</span>
                    <FileChooser
                      accept=".json,application/json"
                      label="Choose review"
                      file={files?.review ?? null}
                      disabled={locked}
                      icon={FileTextIcon}
                      onchange={(event) => pick(item.allocation_id, "review", event)}
                    />
                  </div>
                </div>
              </li>
            {/each}
          </ol>
        {/if}
        <div class="batch-actions">
          {#if cleanupFailed}
            <Button size="sm" onclick={() => void controller.release()}>
              Release recipient ZIP
            </Button>
          {:else}
            <Button
              size="sm"
              tone="info"
              surface="solid"
              busy={reading || building || releasing}
              busyLabel={releasing ? "Releasing recipient ZIP" : "Preparing recipient ZIP"}
              ariaLabel="Download combined recipient ZIP"
              label="Download recipient ZIP"
              disabled={!ready || locked}
              onclick={() => void submit()}
            />
          {/if}
          {#if building}
            <Button
              size="sm"
              ariaLabel="Cancel recipient ZIP"
              onclick={() => void controller.cancel()}
            >
              Cancel
            </Button>
          {:else if active && controller.coverSheet && controller.phase === "idle"}
            <Button size="sm" onclick={() => controller.saveCoverSheet()}>Save cover sheet</Button>
          {/if}
        </div>
        {#if building}
          <p class="tool-muted" role="status">Checking the PDFs…</p>
        {:else if active && controller.message}
          <p class="tool-muted" role="status">{controller.message}</p>
        {/if}
        {#if localError}
          <p class="tool-error" role="alert">{localError}</p>
        {:else if active && controller.error}
          <p class="tool-error" role="alert">{controller.error}</p>
        {/if}
      {/if}
    </div>
  {/if}
</section>

<style>
  .batch-section {
    display: grid;
    gap: var(--space-3);
    justify-items: start;
  }
  .batch-body {
    display: grid;
    gap: var(--space-4);
    width: 100%;
    padding: var(--space-4);
    border: 1px solid var(--border-muted);
    border-radius: var(--radius-md, 6px);
    box-sizing: border-box;
  }
  .batch-picker,
  .batch-selected {
    list-style: none;
    margin: 0;
    padding: 0;
    display: grid;
    gap: var(--space-3);
  }
  .batch-card {
    display: grid;
    gap: var(--space-3);
    padding: var(--space-3);
    border: 1px solid var(--border-muted);
    border-radius: var(--radius-md, 6px);
  }
  .batch-card-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-3);
    flex-wrap: wrap;
  }
  .batch-card-title {
    font-weight: var(--font-weight-medium, 500);
    font-variant-numeric: tabular-nums;
  }
  .batch-card-title small {
    margin-left: var(--space-2);
    color: var(--text-muted);
    font-weight: normal;
  }
  .batch-card-controls,
  .batch-actions {
    display: flex;
    align-items: center;
    gap: var(--space-2);
    flex-wrap: wrap;
  }
  .batch-files {
    display: grid;
    gap: var(--space-3);
  }
  p {
    margin: 0;
  }
</style>
