<script lang="ts">
  import { reportAction, reportFailure } from "./action-events.js";
  import "./inspector.css";
  import { tick, untrack } from "svelte";
  import { Button, overlayScrollbars } from "@kenn-io/kit-ui";
  import { APIError } from "./api-transport.js";
  import AttachmentsTab from "./AttachmentsTab.svelte";
  import EmailViewer from "./EmailViewer.svelte";
  import { readRelatedSource, type AttachmentIdentity } from "./attachments.js";
  import DownloadButton from "./DownloadButton.svelte";
  import { hostedVaultKey, type HostedVaultTarget } from "./hostedVault.js";
  import InspectorDetails from "./InspectorDetails.svelte";
  import DuplicatesTab from "./DuplicatesTab.svelte";
  import OriginalPreview from "./OriginalPreview.svelte";
  import PageViewer from "./PageViewer.svelte";
  import { parseMediaType, type HighlightTerm } from "./query.js";
  import type { RenditionObservation } from "./renditionText.js";
  import type {
    LiveSelectedSource,
    RelatedSelectedSource,
    SelectedSource,
  } from "./selectedSource.js";
  import TabStrip from "./TabStrip.svelte";
  import VerifiedText from "./VerifiedText.svelte";
  import ZipEntries from "./ZipEntries.svelte";

  type HighlightChoice = { id: string; name: string; terms: HighlightTerm[] };
  let {
    session,
    hosted,
    source,
    authorizationRevision,
    processingRevision = 0,
    profileName = "",
    automaticProfile = false,
    observed,
    textSkipsPDFs = false,
    meaningSkipsPDFs = false,
    activeTab = $bindable("preview"),
    searchContext = false,
    queryKey = "",
    queryTerms = [],
    queryHighlightError = "",
    queryHighlightsPending = false,
    highlightSets = [],
    snapshotPosition,
    snapshotTotal,
    canPrevious = false,
    canNext = false,
    snapshotExpired = false,
    onnavigate = () => undefined,
    onreturnfocus = () => undefined,
    onprocess,
    onauthfailure,
    onhostederror,
    ondisplay,
  }: {
    session: string;
    hosted?: HostedVaultTarget;
    source: SelectedSource;
    authorizationRevision: number;
    processingRevision?: number;
    profileName?: string;
    automaticProfile?: boolean;
    activeTab?: "preview" | "text" | "duplicates" | "attachments" | "email";
    observed?: RenditionObservation;
    textSkipsPDFs?: boolean;
    meaningSkipsPDFs?: boolean;
    searchContext?: boolean;
    queryKey?: string;
    queryTerms?: string[];
    queryHighlightError?: string;
    queryHighlightsPending?: boolean;
    highlightSets?: HighlightChoice[];
    snapshotPosition?: number;
    snapshotTotal?: number;
    canPrevious?: boolean;
    canNext?: boolean;
    snapshotExpired?: boolean;
    onnavigate?: (direction: "previous" | "next") => void | Promise<void>;
    onreturnfocus?: () => void;
    onprocess?: (source: SelectedSource) => void;
    onauthfailure: (cause: unknown) => void;
    onhostederror?: (cause: APIError) => void;
    ondisplay?: (source: SelectedSource, revision: number) => void;
  } = $props();
  let visited = $state<{ key: string; tabs: string[] }>({ key: "", tabs: [] });
  let duplicateSource = $state<LiveSelectedSource | undefined>();
  let relatedSources = $state<RelatedSelectedSource[]>([]);
  let navigationPending = $state(false);
  let navigationError = $state("");
  let previewSection = $state<HTMLElement>();
  let tabContentFrame = $state<HTMLDivElement>();
  let navigationEpoch = 0;
  let navigationController: AbortController | undefined;
  let frozenKey = "";
  let originalQueryKey = "";
  let originalPreviewKey = $state("");
  const relatedSource = $derived(relatedSources.at(-1));
  const displayedSource = $derived(relatedSource ?? duplicateSource ?? source);
  const displayedObservation = $derived(duplicateSource || relatedSource ? undefined : observed);
  const isEmail = $derived(parseMediaType(displayedSource.mimeType) === "message/rfc822");
  // Search selections can read extracted email text in Preview.
  const showPreview = $derived(!isEmail || (searchContext && !duplicateSource && !relatedSource));
  const fallbackTab = $derived(showPreview ? "preview" : "email");
  const displayedTab = $derived(
    activeTab === "email" && !isEmail
      ? fallbackTab
      : activeTab === "preview" && !showPreview
        ? fallbackTab
        : activeTab,
  );
  const tabList = $derived([
    ...(showPreview ? [{ value: "preview", label: "Preview" }] : []),
    { value: "text", label: "Text" },
    { value: "duplicates", label: "Duplicates" },
    { value: "attachments", label: "Attachments" },
    ...(isEmail ? [{ value: "email", label: "Email" }] : []),
  ]);
  const displayedRevision = $derived(
    relatedSource?.mutationRevision ?? duplicateSource?.mutationRevision ?? authorizationRevision,
  );
  const contentKey = $derived(
    `${hosted ? hostedVaultKey(hosted) : "local"}:${session}:${displayedSource.key}:${displayedRevision}`,
  );
  const showSearchContext = $derived(searchContext && !duplicateSource && !relatedSource);
  // The reader's original-preview choice survives metadata edits to the selection.
  const originalChoiceKey = $derived(`${session}:${displayedSource.key}`);
  const showSearchText = $derived(showSearchContext && originalPreviewKey !== originalChoiceKey);
  const visitedTabs = $derived(visited.key === contentKey ? visited.tabs : []);
  // Search text serves both Preview and Text, so the selected version is read once.
  const panelTab = $derived(showSearchText && displayedTab === "text" ? "preview" : displayedTab);

  $effect(() => {
    const key = `${session}:${source.key}`;
    if (key !== frozenKey) {
      frozenKey = key;
      untrack(showResult);
    }
    return cancelNavigation;
  });

  $effect(() => {
    // A changed accepted query shows its context again, even for the same result.
    if (queryKey === originalQueryKey) return;
    originalQueryKey = queryKey;
    untrack(showResult);
  });

  $effect(() => {
    ondisplay?.(displayedSource, displayedRevision);
  });

  // A newly selected result or accepted query opens at its match, not the last
  // tab used or a document opened from the previous one.
  function showResult(): void {
    cancelNavigation();
    duplicateSource = undefined;
    relatedSources = [];
    navigationError = "";
    originalPreviewKey = "";
    if (searchContext) activeTab = "preview";
  }
  function cancelNavigation(): void {
    ++navigationEpoch;
    navigationController?.abort();
    navigationController = undefined;
    navigationPending = false;
  }
  function chooseTab(tab: typeof activeTab): void {
    cancelNavigation();
    navigationError = "";
    visited = { key: contentKey, tabs: [...new Set([...visitedTabs, displayedTab, panelTab])] };
    activeTab = tab;
  }
  async function focusToggleFallback(): Promise<void> {
    await tick();
    const toggle = tabContentFrame?.querySelector<HTMLButtonElement>(
      ".tab-content > div:not([hidden]) button.search-context-toggle",
    );
    if (toggle) {
      toggle.focus();
      return;
    }
    previewSection?.querySelector<HTMLElement>('[role="tab"][aria-selected="true"]')?.focus();
  }
  function showOriginalView(): void {
    if (isEmail) chooseTab("email");
    else originalPreviewKey = originalChoiceKey;
    void focusToggleFallback();
  }
  function showSearchContextView(): void {
    originalPreviewKey = "";
    void focusToggleFallback();
  }
  async function openRelated(target: AttachmentIdentity): Promise<void> {
    cancelNavigation();
    const pending = new AbortController();
    navigationController = pending;
    const request = navigationEpoch;
    navigationPending = true;
    navigationError = "";
    try {
      if (relatedSources.length >= 32)
        throw new Error(
          "Navigation depth limit reached. Return to an earlier document to continue.",
        );
      const next = await readRelatedSource(session, target, pending.signal);
      if (request !== navigationEpoch || pending.signal.aborted) return;
      relatedSources = [...relatedSources, next];
      reportAction(session, "document_opened");
      activeTab = parseMediaType(next.mimeType) === "message/rfc822" ? "attachments" : "preview";
    } catch (cause) {
      if (request !== navigationEpoch || pending.signal.aborted) return;
      reportFailure(session, "open", cause);
      if (cause instanceof APIError && cause.status === 401) onauthfailure(cause);
      else navigationError = cause instanceof Error ? cause.message : String(cause);
    } finally {
      if (request === navigationEpoch) navigationPending = false;
    }
  }
  function backRelated(): void {
    cancelNavigation();
    relatedSources = relatedSources.slice(0, -1);
    navigationError = "";
    activeTab = "attachments";
  }
  async function returnToOrigin(): Promise<void> {
    cancelNavigation();
    relatedSources = [];
    duplicateSource = undefined;
    navigationError = "";
    activeTab = "attachments";
    await tick();
    onreturnfocus();
  }

  function openDuplicate(next: LiveSelectedSource): void {
    cancelNavigation();
    relatedSources = [];
    duplicateSource = next;
    reportAction(session, "document_opened");
    activeTab = "text";
  }

  function closeDuplicate(): void {
    cancelNavigation();
    duplicateSource = undefined;
    activeTab = "duplicates";
  }
</script>

<section
  bind:this={previewSection}
  class="verified-preview"
  aria-label={`Verified content of ${displayedSource.name}`}
  data-source-version={displayedSource.versionID}
>
  {#if !ondisplay}
    <div class="preview-actions">
      <DownloadButton
        {session}
        {hosted}
        source={displayedSource}
        authorizationRevision={displayedRevision}
        {onauthfailure}
        {onhostederror}
      />
    </div>
  {/if}
  {#if hosted}
    <div class="tab-content-frame" bind:this={tabContentFrame}>
      <div
        class="tab-content inspector-content"
        {@attach overlayScrollbars({ axis: "both", host: tabContentFrame })}
      >
        {#key contentKey}
          <OriginalPreview
            {session}
            {hosted}
            source={displayedSource}
            authorizationRevision={displayedRevision}
            {onauthfailure}
            {onhostederror}
          />
        {/key}
      </div>
    </div>
  {:else}
    {#if relatedSource}
      <div class="separate-context related-context" role="status">
        <strong>Attachment</strong>
        <InspectorDetails
          label="Preview file"
          facts={[
            { label: "Path", value: relatedSource.path, copy: true },
            { label: "Version", value: relatedSource.versionID, copy: true },
            { label: "SHA-256", value: relatedSource.blobHash, copy: true, wrap: true },
          ]}
        />
        <div class="related-actions">
          <Button size="sm" surface="soft" onclick={backRelated}>Back to previous document</Button>
          <Button size="sm" surface="soft" onclick={() => void returnToOrigin()}>
            Return to selected document
          </Button>
        </div>
      </div>
    {:else if duplicateSource}
      <div class="separate-context" role="status">
        <strong>Duplicate</strong>
        <InspectorDetails
          label="Preview file"
          facts={[
            { label: "Path", value: duplicateSource.path, copy: true },
            { label: "Version", value: duplicateSource.versionID, copy: true },
            { label: "SHA-256", value: duplicateSource.blobHash, copy: true, wrap: true },
          ]}
        />
        <Button size="sm" surface="soft" onclick={closeDuplicate}>
          Return to selected document
        </Button>
      </div>
    {/if}
    {#if
      !duplicateSource &&
      !relatedSource &&
      snapshotPosition !== undefined &&
      snapshotTotal !== undefined
    }
      <nav class="document-navigation" aria-label="Document navigation">
        <Button
          size="sm"
          surface="soft"
          disabled={!canPrevious || snapshotExpired}
          onclick={() => void onnavigate("previous")}
        >
          Previous
        </Button>
        <span aria-live="polite">Document {snapshotPosition + 1} of {snapshotTotal}</span>
        <Button
          size="sm"
          surface="soft"
          disabled={!canNext || snapshotExpired}
          onclick={() => void onnavigate("next")}
        >
          Next
        </Button>
      </nav>
      {#if snapshotExpired}
        <p class="expired" role="status">These results expired. Run the query again to continue.</p>
      {/if}
    {/if}
    <TabStrip
      tabs={tabList}
      value={displayedTab}
      ariaLabel="Verified content view"
      onchange={(tab) => chooseTab(tab as typeof activeTab)}
    />
    {#if navigationPending}<p role="status">Loading document…</p>{/if}
    {#if navigationError}<p role="status">Related document unavailable: {navigationError}</p>{/if}
    <div class="tab-content-frame" bind:this={tabContentFrame}>
      <div
        class="tab-content inspector-content"
        {@attach overlayScrollbars({ axis: "both", host: tabContentFrame })}
      >
        {#key contentKey}
          {#each tabList as tab (tab.value)}
            {#if tab.value === panelTab || visitedTabs.includes(tab.value)}
              <div hidden={tab.value !== panelTab}>
                {#if tab.value === "preview"}
                  {#if showSearchText}
                    <VerifiedText
                      {session}
                      active={panelTab === "preview"}
                      {processingRevision}
                      source={displayedSource}
                      authorizationRevision={displayedRevision}
                      {profileName}
                      {automaticProfile}
                      observed={displayedObservation}
                      {textSkipsPDFs}
                      {meaningSkipsPDFs}
                      {queryKey}
                      {queryTerms}
                      {queryHighlightError}
                      {queryHighlightsPending}
                      highlightSets={displayedTab === "text" ? highlightSets : []}
                      searchContext={displayedTab !== "text"}
                      onprocess={onprocess ? () => onprocess?.(displayedSource) : undefined}
                      {onauthfailure}
                    >
                      {#snippet alternative()}{@render showOriginal()}{/snippet}
                      {#snippet fallback()}
                        {#if isEmail}
                          <EmailViewer
                            {session}
                            source={displayedSource}
                            authorizationRevision={displayedRevision}
                            onattachments={() => chooseTab("attachments")}
                            {onauthfailure}
                          />
                        {:else}
                          {@render originalPreview()}
                        {/if}
                      {/snippet}
                    </VerifiedText>
                  {:else}
                    {#if showSearchContext}
                      <div class="original-preview-bar">
                        <Button
                          size="sm"
                          surface="soft"
                          class="search-context-toggle"
                          onclick={showSearchContextView}
                        >
                          Back to matches
                        </Button>
                      </div>
                    {/if}
                    {@render originalPreview()}
                  {/if}
                {:else}
                  {#if tab.value === "email"}
                    {#key `${session}:${displayedSource.key}:${displayedRevision}`}
                      <EmailViewer
                        {session}
                        source={displayedSource}
                        authorizationRevision={displayedRevision}
                        onattachments={() => chooseTab("attachments")}
                        {onauthfailure}
                      />
                    {/key}
                  {:else if tab.value === "text" && !showSearchText}
                    <VerifiedText
                      {session}
                      active={displayedTab === "text"}
                      {processingRevision}
                      source={displayedSource}
                      authorizationRevision={displayedRevision}
                      {profileName}
                      {automaticProfile}
                      observed={displayedObservation}
                      {textSkipsPDFs}
                      {meaningSkipsPDFs}
                      {queryKey}
                      {queryTerms}
                      {queryHighlightError}
                      {highlightSets}
                      onprocess={onprocess ? () => onprocess?.(displayedSource) : undefined}
                      {onauthfailure}
                    />
                  {:else if tab.value === "text"}
                    <!-- Preview's reader shows this tab. -->
                  {:else if tab.value === "attachments"}
                    <AttachmentsTab
                      {session}
                      source={displayedSource}
                      onopen={(target) => void openRelated(target)}
                      {onauthfailure}
                    />
                  {:else}
                    <DuplicatesTab
                      {session}
                      source={displayedSource}
                      onopen={openDuplicate}
                      {onauthfailure}
                    />
                  {/if}
                {/if}
              </div>
            {/if}
          {/each}
        {/key}
      </div>
    </div>
  {/if}
</section>

{#snippet showOriginal()}
  <Button size="sm" surface="soft" class="search-context-toggle" onclick={showOriginalView}>
    {isEmail ? "Email" : "Original"}
  </Button>
{/snippet}

{#snippet originalPreview()}
  {#if
    parseMediaType(displayedSource.mimeType) === "application/pdf" ||
    displayedSource.mimeType === "image/png"
  }
    <PageViewer
      {session}
      source={displayedSource}
      authorizationRevision={displayedRevision}
      {onauthfailure}
    />
  {:else if parseMediaType(displayedSource.mimeType) === "application/zip"}
    <ZipEntries
      {session}
      source={displayedSource}
      authorizationRevision={displayedRevision}
      {onauthfailure}
    />
  {:else}
    <OriginalPreview
      {session}
      source={displayedSource}
      authorizationRevision={displayedRevision}
      {onauthfailure}
    />
  {/if}
{/snippet}

<style>
  .verified-preview {
    display: grid;
    gap: var(--space-5);
    min-width: 0;
  }
  .preview-actions {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-2);
  }
  .tab-content-frame {
    position: relative;
    min-width: 0;
  }
  .tab-content {
    height: min(40vh, 480px);
    overflow: auto;
  }
  .tab-content > div:not([hidden]) {
    height: 100%;
  }
  /* The PDF reader takes what's left below anything above it. */
  .tab-content > div:not([hidden]):has(> :global(.original-preview.pdf)) {
    display: flex;
    flex-direction: column;
  }
  .tab-content :global(.original-preview pre),
  .tab-content :global(.original-preview .image-frame),
  .tab-content :global(.verified-text pre) {
    border: 0;
    padding: 0;
    border-radius: 0;
  }
  .tab-content :global(.verified-text.search-context pre) {
    padding: 0 var(--space-3) 0 0;
  }
  .original-preview-bar {
    display: flex;
    align-items: center;
    padding-bottom: var(--space-3);
    margin-bottom: var(--space-3);
    border-bottom: 1px solid var(--border-muted);
  }
  .tab-content :global(.original-preview pre) {
    padding-right: calc(14px + var(--space-3));
  }
  .tab-content :global(.original-preview pre),
  .tab-content :global(.verified-text pre),
  .tab-content :global(.page-scroll) {
    max-height: none;
  }
  .tab-content :global(.original-preview .verified) {
    top: 2px;
    right: 0;
  }
  .document-navigation {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-2);
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }
  .expired {
    margin: 0;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }
  .related-context {
    flex-direction: column;
    align-items: stretch;
    overflow-wrap: anywhere;
  }
  .related-actions {
    display: flex;
    gap: var(--space-2);
    flex-wrap: wrap;
  }
  .separate-context {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-2);
    padding: var(--space-2);
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-inset);
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }
</style>
