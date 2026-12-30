<script lang="ts">
  import { onDestroy } from "svelte";
  import FileTextIcon from "@lucide/svelte/icons/file-text";
  import { Button } from "@kenn-io/kit-ui";
  import FileChooser from "./FileChooser.svelte";
  import type { BatesExport } from "./generated/docbank.js";
  import type { RecipientPackageController } from "./recipientPackageController.svelte.js";
  import { maxRedactionJSON, maxRedactionMaskBytes } from "./redaction.js";
  import { parseSavedRecipientReviewFiles } from "./redactionRecipientPackage.js";

  let {
    controller,
    artifact,
  }: {
    controller: RecipientPackageController;
    artifact: BatesExport;
  } = $props();

  let open = $state(false);
  let prepFile = $state<File | null>(null);
  let masksFile = $state<File | null>(null);
  let reviewFile = $state<File | null>(null);
  let reading = $state(false);
  let localError = $state("");
  let readGeneration = 0;
  let disposed = false;

  const active = $derived(controller.allocation === artifact.allocation_id);
  const building = $derived(active && controller.phase === "building");
  const releasing = $derived(active && controller.phase === "releasing");
  const cleanupFailed = $derived(active && controller.phase === "cleanup-failed");
  const expanded = $derived(open || reading || building || releasing || cleanupFailed);
  const locked = $derived(reading || controller.phase !== "idle");
  const ready = $derived(!!prepFile && !!masksFile && !!reviewFile);

  onDestroy(() => {
    disposed = true;
    readGeneration++;
    controller.detach(artifact.allocation_id);
  });

  function pick(kind: "preparation" | "masks" | "review", event: Event): void {
    const input = event.currentTarget as HTMLInputElement;
    const file = input.files?.[0] ?? null;
    input.value = "";
    if (!file) return;
    localError = "";
    controller.clearCoverSheet(artifact.allocation_id);
    if (kind === "preparation") prepFile = file;
    else if (kind === "masks") masksFile = file;
    else reviewFile = file;
  }

  async function submit(): Promise<void> {
    if (!prepFile || !masksFile || !reviewFile || locked) return;
    const selectedPrep = prepFile,
      selectedMasks = masksFile,
      selectedReview = reviewFile;
    const current = ++readGeneration;
    localError = "";
    reading = true;
    try {
      if (selectedPrep.size > maxRedactionJSON)
        throw new Error("Preparation file exceeds the 16 MiB limit.");
      if (selectedMasks.size > maxRedactionMaskBytes)
        throw new Error("Mask file exceeds the 1 MiB limit.");
      if (selectedReview.size > maxRedactionJSON)
        throw new Error("Review file exceeds the 16 MiB limit.");
      const [prepBytes, masksBytes, reviewBytes] = await Promise.all([
        selectedPrep.arrayBuffer(),
        selectedMasks.arrayBuffer(),
        selectedReview.arrayBuffer(),
      ]);
      if (disposed || current !== readGeneration || controller.phase !== "idle") return;
      const inputs = parseSavedRecipientReviewFiles(
        {
          preparation: new Uint8Array(prepBytes),
          masks: new Uint8Array(masksBytes),
          review: new Uint8Array(reviewBytes),
        },
        artifact,
      );
      reading = false;
      await controller.start(inputs, artifact);
    } catch (cause) {
      if (!disposed && current === readGeneration)
        localError = cause instanceof Error ? cause.message : String(cause);
    } finally {
      if (!disposed && current === readGeneration) reading = false;
    }
  }
</script>

<section class="recipient-section" aria-label="Recipient ZIP">
  <Button
    size="sm"
    ariaExpanded={expanded}
    disabled={reading || building || releasing || cleanupFailed}
    onclick={() => (open = !open)}
  >
    Recipient ZIP
  </Button>
  {#if expanded}
    <div class="recipient-body">
      <p class="tool-muted">
        Checks masks, text, and numbers using your saved private review files. Private files stay
        out of the ZIP.
      </p>
      <div class="recipient-files">
        <div class="tool-field">
          <span class="tool-label">Preparation</span>
          <FileChooser
            accept=".json,application/json"
            label="Choose preparation"
            file={prepFile}
            disabled={locked}
            icon={FileTextIcon}
            onchange={(event) => pick("preparation", event)}
          />
        </div>
        <div class="tool-field">
          <span class="tool-label">Masks</span>
          <FileChooser
            accept=".json,application/json"
            label="Choose masks"
            file={masksFile}
            disabled={locked}
            icon={FileTextIcon}
            onchange={(event) => pick("masks", event)}
          />
        </div>
        <div class="tool-field">
          <span class="tool-label">Review</span>
          <FileChooser
            accept=".json,application/json"
            label="Choose review"
            file={reviewFile}
            disabled={locked}
            icon={FileTextIcon}
            onchange={(event) => pick("review", event)}
          />
        </div>
      </div>
      <div class="recipient-actions">
        {#if cleanupFailed}
          <Button size="sm" onclick={() => void controller.release()}>Release recipient ZIP</Button>
        {:else}
          <Button
            size="sm"
            tone="info"
            surface="solid"
            busy={reading || building || releasing}
            busyLabel={releasing ? "Releasing recipient ZIP" : "Preparing recipient ZIP"}
            ariaLabel="Download recipient ZIP"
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
        <p class="tool-muted" role="status">Checking the PDF…</p>
      {:else if active && controller.message}
        <p class="tool-muted" role="status">{controller.message}</p>
      {/if}
      {#if localError}
        <p class="tool-error" role="alert">{localError}</p>
      {:else if active && controller.error}
        <p class="tool-error" role="alert">{controller.error}</p>
      {/if}
    </div>
  {/if}
</section>

<style>
  .recipient-section {
    display: grid;
    gap: var(--space-3);
    justify-items: start;
    padding-top: var(--space-4);
    border-top: 1px solid var(--border-muted);
  }
  .recipient-body {
    display: grid;
    gap: var(--space-4);
    width: 100%;
    padding: var(--space-4);
    border: 1px solid var(--border-muted);
    border-radius: var(--radius-md, 6px);
    box-sizing: border-box;
  }
  .recipient-files {
    display: grid;
    gap: var(--space-3);
  }
  .recipient-actions {
    display: flex;
    align-items: center;
    gap: var(--space-3);
    flex-wrap: wrap;
  }
  p {
    margin: 0;
  }
</style>
