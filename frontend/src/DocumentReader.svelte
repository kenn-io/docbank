<script lang="ts">
  import { tick, untrack } from "svelte";
  import { Button, Modal, overlayScrollbars } from "@kenn-io/kit-ui";
  import AppTooltip from "./AppTooltip.svelte";
  import DownloadButton from "./DownloadButton.svelte";
  import OriginalPreview from "./OriginalPreview.svelte";
  import RedactionReview from "./RedactionReview.svelte";
  import { pdfRedactionAction } from "./documentReader.js";
  import type { APIError } from "./api-transport.js";
  import type { HostedVaultTarget } from "./hostedVault.js";
  import type { Node } from "./generated/docbank.js";
  import type { SelectedSource } from "./selectedSource.js";
  let {
    session,
    hosted,
    source,
    authorizationRevision,
    node,
    actionsDisabled = false,
    onauthfailure,
    onhostederror,
    onclose,
    startReview = false,
    onpublished,
    onproductions,
    redactionAvailable = false,
    navigation,
    onstep,
  }: {
    session: string;
    hosted?: HostedVaultTarget;
    source: SelectedSource;
    authorizationRevision: number;
    node?: Node;
    actionsDisabled?: boolean;
    onauthfailure: (cause: unknown) => void;
    onhostederror?: (cause: APIError) => void;
    onclose: () => void;
    startReview?: boolean;
    redactionAvailable?: boolean;
    onpublished?: () => void;
    onproductions?: () => void;
    navigation?: {
      position: number;
      total: number;
      canPrevious: boolean;
      canNext: boolean;
      expired: boolean;
      stepping: boolean;
      error: string;
    };
    onstep?: (direction: "previous" | "next") => void | Promise<void>;
  } = $props();
  let redacting = $state(untrack(() => (hosted ? false : startReview)));
  let review = $state<ReturnType<typeof RedactionReview>>();
  let reviewTrigger = $state<HTMLElement>();
  const redactionAction = $derived(
    hosted ? null : pdfRedactionAction(source, node, actionsDisabled, redactionAvailable),
  );
  const redactionDisabled = $derived(redactionAction?.disabledReason ?? "");
  const pdf = $derived(source.mimeType.split(";")[0]?.trim().toLowerCase() === "application/pdf");
</script>

<div class="reader-shell">
  <Modal
    title={redacting ? `Redact ${source.name}` : source.name}
    ariaLabel={`${redacting ? "Redact" : "Read"} ${source.name}`}
    width="calc(100vw - 32px)"
    maxWidth="none"
    maxHeight="calc(100svh - 32px)"
    footer={redacting ? undefined : readingActions}
    closable
    onclose={() => {
      if (redacting) review?.requestClose(true);
      else onclose();
    }}
  >
    {#key source.key}
      <div class="reader-content" class:pdf {@attach overlayScrollbars({ axis: "both" })}>
        {#if pdf && !hosted}
          <RedactionReview
            bind:this={review}
            active={redacting}
            {session}
            {source}
            bind:authorizationRevision
            {onauthfailure}
            {onpublished}
            {onproductions}
            onworkspaceclose={onclose}
            onclose={() => {
              redacting = false;
              void tick().then(() => reviewTrigger?.querySelector("button")?.focus());
            }}
          />
        {:else}
          <OriginalPreview
            {session}
            {hosted}
            {source}
            {authorizationRevision}
            {onauthfailure}
            {onhostederror}
            expanded
          />
        {/if}
      </div>
    {/key}
  </Modal>
</div>

{#snippet readingActions()}
  <div class="reading-actions">
    {#if navigation}
      <div class="navigation-group">
        <nav class="document-navigation" aria-label="Reader navigation">
          <Button
            size="sm"
            surface="soft"
            disabled={!navigation.canPrevious || navigation.expired}
            onclick={() => void onstep?.("previous")}
          >
            Previous
          </Button>
          <span aria-live="polite">Document {navigation.position + 1} of {navigation.total}</span>
          <Button
            size="sm"
            surface="soft"
            disabled={!navigation.canNext || navigation.expired}
            onclick={() => void onstep?.("next")}
          >
            Next
          </Button>
        </nav>
        {#if navigation.expired}
          <p class="expired" role="status">
            These results expired. Run the query again to continue.
          </p>
        {/if}
        {#if navigation.error}<p class="expired" role="alert">{navigation.error}</p>{/if}
      </div>
    {/if}
    <div class="reading-tools">
      <DownloadButton
        {session}
        {hosted}
        {source}
        {authorizationRevision}
        {onauthfailure}
        {onhostederror}
      />
      {#if redactionAction}
        <span bind:this={reviewTrigger}>
          <AppTooltip text={redactionDisabled}>
            <Button
              disabled={!!redactionDisabled || navigation?.stepping}
              onclick={() => (redacting = true)}
            >
              Redact PDF
            </Button>
          </AppTooltip>
        </span>
      {/if}
    </div>
  </div>
{/snippet}

<style>
  .reading-actions {
    display: flex;
    width: 100%;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-2);
  }
  .navigation-group {
    display: grid;
    flex: 1 1 18rem;
    max-width: 24rem;
    min-width: 0;
    gap: var(--space-1);
  }
  .reading-tools {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-2);
  }
  .document-navigation {
    display: flex;
    align-items: center;
    gap: var(--space-2);
  }
  .document-navigation > span {
    flex: 1;
    text-align: center;
    white-space: nowrap;
  }
  .document-navigation,
  .expired {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }
  .expired {
    margin: 0;
  }
  .reader-shell > :global(.kit-modal-overlay > .kit-modal-panel) {
    height: calc(100svh - 32px);
  }
  .reader-shell > :global(.kit-modal-overlay > .kit-modal-panel > .kit-modal-body) {
    display: flex;
    flex: 1;
    min-height: 0;
    overflow: hidden;
  }
  .reader-content {
    flex: 1;
    min-width: 0;
    min-height: 0;
    overflow: auto;
  }
  .reader-content.pdf {
    overflow: hidden;
  }
</style>
