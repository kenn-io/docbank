<script lang="ts">
  import { tick, untrack, type Snippet } from "svelte";
  import {
    Button,
    FindBar,
    IconButton,
    SelectDropdown,
    Spinner,
    overlayScrollbars,
  } from "@kenn-io/kit-ui";
  import ChevronDownIcon from "@lucide/svelte/icons/chevron-down";
  import ChevronUpIcon from "@lucide/svelte/icons/chevron-up";
  import SearchIcon from "@lucide/svelte/icons/search";
  import AppTooltip from "./AppTooltip.svelte";
  import ShieldCheckIcon from "@lucide/svelte/icons/shield-check";
  import { APIError } from "./api-transport.js";
  import { isMarkdown } from "./documentReader.js";
  import { previewEligibility, readVerifiedPreview } from "./download.js";
  import { meaningSkipsPDFsNote } from "./naturalSearch.js";
  import { parseMediaType, type HighlightTerm } from "./query.js";
  import {
    resolveRenditionText,
    readVerifiedRenditionText,
    type RenditionObservation,
    type RenditionTextResolution,
  } from "./renditionText.js";
  import type { SelectedSource } from "./selectedSource.js";
  import { markText } from "./textMarks.js";

  type HighlightChoice = { id: string; name: string; terms: HighlightTerm[] };
  let {
    session,
    source,
    authorizationRevision,
    active = true,
    processingRevision = 0,
    profileName = "",
    automaticProfile = false,
    observed,
    textSkipsPDFs = false,
    meaningSkipsPDFs = false,
    searchContext = false,
    queryKey = "",
    fallback,
    alternative,
    queryTerms = [],
    queryHighlightError = "",
    queryHighlightsPending = false,
    highlightSets = [],
    onprocess,
    onauthfailure,
  }: {
    session: string;
    source: SelectedSource;
    authorizationRevision: number;
    active?: boolean;
    processingRevision?: number;
    profileName?: string;
    automaticProfile?: boolean;
    observed?: RenditionObservation;
    textSkipsPDFs?: boolean;
    meaningSkipsPDFs?: boolean;
    searchContext?: boolean;
    queryKey?: string;
    fallback?: Snippet;
    alternative?: Snippet;
    queryTerms?: string[];
    queryHighlightError?: string;
    queryHighlightsPending?: boolean;
    highlightSets?: HighlightChoice[];
    onprocess?: () => void;
    onauthfailure: (cause: unknown) => void;
  } = $props();

  let resolution = $state<RenditionTextResolution | null>(null);
  let text = $state("");
  let loading = $state(false);
  let error = $state("");
  let originalFallback = $state(false);
  let scanFailed = $state(false);
  let find = $state("");
  let findOpen = $state(false);
  let highlightSetID = $state("");
  let activeMatch = $state(0);
  let textBox: HTMLElement | undefined = $state();
  let textFrame = $state<HTMLDivElement>();
  let searchToolbar = $state<HTMLDivElement>();
  const isPDF = $derived(parseMediaType(source.mimeType) === "application/pdf");
  // A PDF under a reader that can't read it names none, so the daemon picks its PDF text.
  const requestProfile = $derived(isPDF && textSkipsPDFs ? "" : profileName);
  const loadKey = $derived(
    [
      session,
      source.key,
      authorizationRevision,
      requestProfile,
      automaticProfile,
      observed?.configuration ?? "",
      observed?.profileFingerprint ?? "",
      observed?.generationID ?? "",
      observed?.coverageState ?? "",
      observed?.attachmentID ?? "",
      observed?.buildID ?? "",
    ].join(":"),
  );
  const highlightTerms = $derived(
    highlightSets.find((item) => item.id === highlightSetID)?.terms ?? [],
  );
  const marked = $derived(markText(text, find ? { find } : { highlightTerms, queryTerms }));
  // Keyed by the mark terms, so the same query terms arriving again keep the reader's place.
  const markKey = $derived(JSON.stringify([find, highlightSetID, queryTerms]));

  const findMatches = $derived(find ? marked.matches : []);
  const refreshKey = $derived(`${loadKey}:${active}:${processingRevision}`);
  let completedKey = "";
  let completedResolution = "";

  const canReadOriginalText = $derived.by(() => {
    try {
      return previewEligibility(source.mimeType, source.size).kind === "text";
    } catch {
      return false;
    }
  });

  function recoverOversizedReading(cause: unknown): null {
    if (
      cause instanceof APIError &&
      cause.code === "rendition_text_too_large" &&
      (!requestProfile || automaticProfile) &&
      !observed?.attachmentID &&
      !observed?.buildID &&
      canReadOriginalText
    )
      return null;
    throw cause;
  }

  function requestText(signal: AbortSignal) {
    return resolveRenditionText(
      session,
      source,
      authorizationRevision,
      requestProfile,
      observed,
      signal,
      automaticProfile,
    );
  }

  $effect(() => {
    const key = loadKey;
    void refreshKey;
    const inputs = untrack(() => ({
      active,
      session,
      source,
      authorizationRevision,
    }));
    if (!inputs.active) return;
    const controller = new AbortController();
    let current = true;
    if (key !== completedKey) {
      resolution = null;
      text = "";
      originalFallback = false;
      loading = true;
      activeMatch = 0;
    }
    error = "";
    void untrack(() => requestText(controller.signal))
      .catch(recoverOversizedReading)
      .then(async (next) => {
        if (!current) return;
        const fingerprint = JSON.stringify(next);
        if (key === completedKey && fingerprint === completedResolution) return;
        completedKey = "";
        loading = true;
        text = "";
        originalFallback = false;
        scanFailed = false;
        activeMatch = 0;
        resolution = next;
        if (next?.state === "ready") {
          const received = await readVerifiedRenditionText(
            inputs.session,
            inputs.source,
            inputs.authorizationRevision,
            next,
            controller.signal,
            () => (scanFailed = current),
          );
          if (current) text = received;
        } else if (next?.state !== "verified_empty" && canReadOriginalText) {
          const fallback = await readVerifiedPreview(
            inputs.session,
            inputs.source,
            inputs.authorizationRevision,
            controller.signal,
            () => undefined,
          );
          if (fallback.kind !== "text") URL.revokeObjectURL(fallback.url);
          else if (current) {
            originalFallback = true;
            text = fallback.text;
          }
        }
        if (current && !scanFailed) {
          completedKey = key;
          completedResolution = fingerprint;
        }
      })
      .catch((cause: unknown) => {
        if (!current || (cause instanceof DOMException && cause.name === "AbortError")) return;
        if (cause instanceof APIError && cause.status === 401) onauthfailure(cause);
        else error = cause instanceof Error ? cause.message : String(cause);
      })
      .finally(() => {
        if (current) loading = false;
      });
    return () => {
      current = false;
      controller.abort();
    };
  });

  const searchMatches = $derived(searchContext && !find ? marked.matches : []);
  // Plain-text files already display their verified original text, so an Original
  // switch would show the same raw text without highlights. Keep it for rendered
  // formats (PDF, images, Markdown, email, processed documents).
  const showAlternative = $derived(!originalFallback || isMarkdown(source));
  // A newly accepted query replaces any Find term left from the previous one.
  let findQueryKey = "";
  $effect(() => {
    if (queryKey === findQueryKey) return;
    findQueryKey = queryKey;
    find = "";
    findOpen = false;
  });
  function toggleFind(): void {
    if (findOpen) {
      find = "";
      activeMatch = 0;
      findOpen = false;
      return;
    }
    findOpen = true;
  }
  async function closeSearchFind(): Promise<void> {
    find = "";
    activeMatch = 0;
    findOpen = false;
    await tick();
    searchToolbar?.querySelector<HTMLButtonElement>("button.find-toggle")?.focus();
  }
  // A new query or Find input starts at the first match, even if text loads later.
  $effect(() => {
    void markKey;
    activeMatch = 0;
  });
  // Preview's reader also serves the Text tab; keep Preview's position across that switch,
  // waiting until Preview is visible again if the reader visited another tab in between.
  let searchScroll = 0;
  let restoreSearchScroll = false;
  $effect.pre(() => {
    if (!searchContext) {
      untrack(() => {
        searchScroll = textBox?.scrollTop ?? 0;
        restoreSearchScroll = true;
      });
    }
  });
  $effect(() => {
    if (searchContext && active && textBox && restoreSearchScroll) {
      untrack(() => {
        restoreSearchScroll = false;
        textBox!.scrollTop = searchScroll;
      });
    }
  });
  // Search context opens at the active match. Other views scroll only when the
  // reader moves between Find matches. Returning to a hidden Preview keeps the
  // reader's position when the match has not changed. A reload replaces the
  // reader element, so its text opens at the first match again.
  const centered = new WeakMap<HTMLElement, string>();
  $effect(() => {
    if (!searchContext) return;
    const index = activeMatch;
    const matches = find ? findMatches : searchMatches;
    const enabled = active;
    const box = textBox;
    const key = `${markKey}:${index}`;
    let current = true;
    void tick().then(() => {
      if (!current || !enabled || !matches.length || !box) return;
      const match = box.querySelector<HTMLElement>(`mark[data-match-index="${index}"]`);
      if (!match || centered.get(box) === key) return;
      centered.set(box, key);
      // Keep scrolling inside the text; do not move the results or the inspector.
      const top =
        box.scrollTop +
        match.getBoundingClientRect().top -
        box.getBoundingClientRect().top -
        (box.clientHeight - match.offsetHeight) / 2;
      box.scrollTo?.({ top: Math.max(0, top) });
    });
    return () => {
      current = false;
    };
  });
  function moveMatch(delta: number): void {
    const count = find ? findMatches.length : searchMatches.length;
    if (count === 0) return;
    activeMatch = (activeMatch + delta + count) % count;
    if (searchContext) return;
    void tick().then(() => {
      textBox
        ?.querySelector<HTMLElement>(`mark[data-match-index="${activeMatch}"]`)
        ?.scrollIntoView({ block: "center" });
    });
  }

  function stateMessage(state: Exclude<RenditionTextResolution["state"], "ready">): string {
    if (state === "verified_empty")
      return "Processing verified that this document has no readable text.";
    if (state === "failed") return "Text processing failed for this selected version.";
    if (state === "unprocessed" || state === "unconfigured") return "";
    if (state === "profile_required")
      return "Choose a processing profile before reading rendition text.";
    return "The rendition recorded for this historical selection is no longer available.";
  }
</script>

<div
  class="verified-text"
  class:search-context={searchContext}
  class:has-toolbar={searchContext && !loading && !!text}
>
  {#if searchContext}
    {#if !loading && text}
      <div class="search-toolbar" bind:this={searchToolbar}>
        {#if !find && searchMatches.length === 1}
          <span class="match-count" aria-live="polite">1 match</span>
        {:else if !find && searchMatches.length > 1}
          <nav class="search-matches" aria-label="Search matches">
            <span class="match-count" aria-live="polite">
              Match {activeMatch + 1} of {searchMatches.length}
            </span>
            <div class="match-arrows">
              <IconButton size="sm" ariaLabel="Previous match" onclick={() => moveMatch(-1)}>
                <ChevronUpIcon size={14} aria-hidden="true" />
              </IconButton>
              <IconButton size="sm" ariaLabel="Next match" onclick={() => moveMatch(1)}>
                <ChevronDownIcon size={14} aria-hidden="true" />
              </IconButton>
            </div>
          </nav>
        {:else if !find && !queryHighlightError && !queryHighlightsPending}
          <span class="match-status" role="status">
            {queryTerms.length ? "No literal matches" : "No literal highlights"}
          </span>
        {/if}
        <div class="toolbar-actions">
          <span class="verified">
            <AppTooltip text="Matches the stored SHA-256" focusable align="end">
              <ShieldCheckIcon size={14} aria-label="Verified" />
            </AppTooltip>
          </span>
          <IconButton
            size="sm"
            class="find-toggle"
            ariaLabel="Find in document"
            ariaPressed={findOpen}
            onclick={toggleFind}
          >
            <SearchIcon size={14} aria-hidden="true" />
          </IconButton>
          {#if alternative && showAlternative}{@render alternative()}{/if}
        </div>
      </div>
      {#if findOpen}
        <div class="search-find">
          <FindBar
            query={find}
            matchCount={findMatches.length}
            currentIndex={Math.min(activeMatch, Math.max(0, findMatches.length - 1))}
            autofocus={true}
            placeholder="Find in document"
            inputAriaLabel="Find in verified text"
            previousLabel="Previous text match"
            nextLabel="Next text match"
            closeLabel="Clear text search"
            oninput={(value) => {
              find = value.slice(0, 256);
              activeMatch = 0;
            }}
            onnext={() => moveMatch(1)}
            onprev={() => moveMatch(-1)}
            onclose={() => void closeSearchFind()}
          />
        </div>
      {/if}
    {:else if !loading && resolution?.state === "verified_empty"}
      <div class="text-controls">
        <span class="verified">
          <AppTooltip text="Matches the stored SHA-256" focusable align="end">
            <ShieldCheckIcon size={14} aria-label="Verified" />
          </AppTooltip>
        </span>
      </div>
    {/if}
  {:else if text || resolution?.state === "verified_empty"}
    <div class="text-controls">
      {#if text}
        <FindBar
          query={find}
          matchCount={findMatches.length}
          currentIndex={Math.min(activeMatch, Math.max(0, findMatches.length - 1))}
          autofocus={false}
          placeholder="Find"
          inputAriaLabel="Find in verified text"
          previousLabel="Previous text match"
          nextLabel="Next text match"
          closeLabel="Clear text search"
          oninput={(value) => {
            find = value.slice(0, 256);
            activeMatch = 0;
          }}
          onnext={() => moveMatch(1)}
          onprev={() => moveMatch(-1)}
          onclose={() => {
            find = "";
            activeMatch = 0;
          }}
        />
        {#if highlightSets.length}
          <SelectDropdown
            value={highlightSetID}
            title="Saved highlight set"
            options={[
              { value: "", label: "Highlights" },
              ...highlightSets.map((item) => ({ value: item.id, label: item.name })),
            ]}
            onchange={(value) => {
              highlightSetID = value;
              activeMatch = 0;
            }}
          />
        {/if}
      {/if}
      <span class="verified">
        <AppTooltip text="Matches the stored SHA-256" focusable>
          <ShieldCheckIcon size={14} aria-label="Verified" />
        </AppTooltip>
      </span>
    </div>
  {/if}
  {#if meaningSkipsPDFs && isPDF && !searchContext}<p class="setup">{meaningSkipsPDFsNote}</p>{/if}
  {#if queryHighlightError}
    <p class="notice" class:search-note={searchContext} role="status">
      Query highlights unavailable: {queryHighlightError}
    </p>
  {/if}
  {#if loading}
    <div class="loading" role="status"><Spinner size={14} /> Loading text…</div>
  {:else if error}
    <p class="notice" role="alert">{error}</p>
  {:else if text}
    {#if resolution?.state === "ready" && resolution.suppliedBy}
      <p class={searchContext ? "search-note" : "setup supplied"}>
        Text supplied by {resolution.suppliedBy}
      </p>
    {/if}
    {#if
      searchContext &&
      !find &&
      !searchMatches.length &&
      !queryHighlightError &&
      !queryHighlightsPending &&
      queryTerms.length
    }
      <p class="search-note" role="status">
        No literal matches in this text. Result may match metadata or another word form.
      </p>
    {/if}
    {#if
      originalFallback &&
      resolution &&
      ["failed", "historical_unavailable"].includes(resolution.state)
    }
      <p class="notice" class:search-note={searchContext} role="status">
        {stateMessage(resolution.state as Exclude<RenditionTextResolution["state"], "ready">)}
      </p>
    {/if}
    {#if scanFailed}
      <p class="notice" class:search-note={searchContext} role="status">
        Text from scanned pages couldn't be loaded, so some pages are missing.
      </p>
    {/if}
    <div class="verified-text-frame" bind:this={textFrame}>
      <pre
        bind:this={textBox}
        aria-label={`Verified text of ${source.name}`}
        {@attach overlayScrollbars({
          axis: "both",
          host: textFrame,
        })}
      >{#each marked.segments as segment}{#if segment.match}<mark
              class:active={(!!find || searchContext) && segment.match.index === activeMatch}
              data-match-index={segment.match.index}
              data-source={segment.match.source}
              style={`--mark-color:${segment.match.color}`}>{segment.text}</mark
            >{:else}{segment.text}{/if}{/each}</pre>
    </div>
    {#if marked.truncated}
      <p class="notice" role="status">Showing the first 5,000 non-overlapping matches.</p>
    {/if}
  {:else if resolution?.state === "unconfigured"}
    <p class="setup">
      <span>Text extraction isn't set up.</span>
      <a href="https://docbank.ai/docs/usage/document-processing/" target="_blank" rel="noreferrer">
        Set up
      </a>
    </p>
  {:else if resolution?.state === "unprocessed" || resolution?.state === "profile_required"}
    {#if resolution.state === "profile_required"}
      <p class="setup">
        {stateMessage(resolution.state)}
      </p>
    {/if}
    {#if resolution.state === "unprocessed" && (!onprocess || searchContext)}
      <p class="setup">This version hasn't been processed.</p>
    {/if}
    {#if onprocess}
      <div>
        <Button size="sm" surface="soft" onclick={onprocess}>Process…</Button>
      </div>
    {/if}
  {:else if resolution && resolution.state !== "ready"}
    <p class="notice" role="status">{stateMessage(resolution.state)}</p>
    {#if resolution.state === "failed" && onprocess}
      <div><Button size="sm" surface="soft" onclick={onprocess}>Process…</Button></div>
    {/if}
  {/if}
  {#if !loading && !text && fallback && searchContext && (resolution || error)}
    {@render fallback()}
  {/if}
</div>

<style>
  .verified-text {
    display: grid;
    grid-template-columns: minmax(0, 1fr);
    gap: var(--space-5);
  }
  /* Search context fills Preview, and its text scrolls within the remaining height. */
  .verified-text.search-context {
    display: flex;
    flex-direction: column;
    gap: var(--space-3);
    height: 100%;
    min-height: 0;
  }
  .verified-text.search-context.has-toolbar {
    gap: 0;
  }
  .search-toolbar {
    display: flex;
    align-items: center;
    gap: var(--space-2);
    min-height: 28px;
    padding-bottom: var(--space-4);
    border-bottom: 1px solid var(--border-muted);
    flex-shrink: 0;
    font-size: var(--font-size-xs);
    color: var(--text-muted);
  }
  .search-matches {
    display: flex;
    align-items: center;
    gap: var(--space-2);
    min-width: 0;
  }
  .match-count {
    color: var(--text-secondary);
    font-variant-numeric: tabular-nums;
    white-space: nowrap;
  }
  .match-arrows {
    display: flex;
    align-items: center;
    gap: 2px;
  }
  .match-status {
    color: var(--text-muted);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .toolbar-actions {
    display: flex;
    align-items: center;
    gap: var(--space-2);
    margin-left: auto;
    flex-shrink: 0;
  }
  .search-toolbar .verified {
    margin-left: 0;
  }
  .search-find {
    padding: var(--space-2) 0 0;
    flex-shrink: 0;
  }
  .search-note {
    margin: 0;
    padding: var(--space-2) 0;
    border: 0;
    border-bottom: 1px solid var(--border-muted);
    border-radius: 0;
    background: transparent;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    flex-shrink: 0;
  }
  .search-context .verified-text-frame {
    display: flex;
    flex: 1;
    flex-direction: column;
    min-height: 100px;
    margin-top: var(--space-4);
  }
  .search-context pre {
    flex: 1;
    min-height: 0;
  }
  .text-controls {
    display: flex;
    align-items: center;
    gap: var(--space-3);
    flex-wrap: wrap;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }
  /* The Find bar takes the row's spare width, so the shield stays beside it. */
  .text-controls :global(.kit-find-bar) {
    flex: 1;
    width: auto;
    min-width: 0;
  }
  .verified {
    display: flex;
    margin-left: auto;
    color: var(--accent-green);
  }
  .setup {
    margin: 0;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }
  /* The source line sits closer to the text it describes than to the notes above. */
  .supplied + .verified-text-frame {
    margin-top: calc(var(--space-2) - var(--space-5));
  }
  .setup a {
    margin-left: var(--space-1);
  }
  .loading {
    display: flex;
    align-items: center;
    gap: var(--space-2);
    min-height: 96px;
  }
  .verified-text-frame {
    position: relative;
    min-width: 0;
  }
  pre {
    max-height: 420px;
    overflow: auto;
    margin: 0;
    padding: var(--space-5);
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-inset);
    color: var(--text-primary);
    font-family: var(--font-mono);
    font-size: var(--font-size-xs);
    line-height: 1.55;
    overflow-wrap: anywhere;
    white-space: pre-wrap;
  }
  mark {
    border-radius: 3px;
    padding: 0 2px;
    background: color-mix(in srgb, var(--mark-color) 28%, transparent);
    color: inherit;
  }
  mark.active {
    background: color-mix(in srgb, var(--mark-color) 40%, transparent);
    box-shadow: 0 0 0 1px color-mix(in srgb, var(--mark-color) 75%, var(--text-primary));
  }
  .notice {
    margin: 0;
    padding: var(--space-3);
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-inset);
  }
</style>
