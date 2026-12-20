<script lang="ts">
  import { onMount } from "svelte";
  import FileTextIcon from "@lucide/svelte/icons/file-text";
  import RefreshCwIcon from "@lucide/svelte/icons/refresh-cw";
  import DrawerShell from "./DrawerShell.svelte";
  import { Card, Chip, IconButton, Spinner, LoadError } from "@kenn-io/kit-ui";
  import { APIError, loadErrorProps } from "./api-transport.js";
  import { errorText } from "./settingsOptions.js";
  import { renditionArtifact, type RenditionArtifact } from "./receipts.js";

  interface Props {
    session: string;
    attachmentID: string;
    path: string;
    expectedVersionID?: string;
    onclose: () => void;
    onauthfailure: (cause: unknown) => void;
  }

  let { session, attachmentID, path, expectedVersionID, onclose, onauthfailure }: Props = $props();
  let rendition = $state<RenditionArtifact | null>(null);
  let loading = $state(true);
  let failure = $state.raw<unknown>();
  let mismatch = $state("");
  const error = $derived(failure === undefined ? "" : errorText(failure));
  let generation = 0;

  onMount(() => {
    void load();
    return () => {
      generation += 1;
    };
  });

  async function load(): Promise<void> {
    const request = ++generation;
    loading = true;
    failure = undefined;
    mismatch = "";
    try {
      const next = await renditionArtifact(session, attachmentID);
      if (request !== generation) return;
      if (expectedVersionID && next.contentVersionID !== expectedVersionID) {
        mismatch = "The linked Markdown was built from a different version of this file.";
        return;
      }
      rendition = next;
    } catch (cause) {
      if (request !== generation) return;
      if (cause instanceof APIError && cause.status === 401) {
        onauthfailure(cause);
        onclose();
        return;
      }
      failure = cause;
    } finally {
      if (request === generation) loading = false;
    }
  }

  function titleCase(value: string): string {
    return value
      ? value.replaceAll("_", " ").replace(/^./, (char) => char.toUpperCase())
      : "Unknown";
  }
</script>

<DrawerShell
  title="Sanitized markdown"
  ariaLabel="Sanitized Markdown rendition"
  closeLabel="Close sanitized Markdown"
  {onclose}
>
  {#snippet actions()}
    <IconButton
      size="sm"
      ariaLabel="Refresh sanitized Markdown"
      disabled={loading}
      onclick={() => void load()}
    >
      <RefreshCwIcon size="14" aria-hidden="true" />
    </IconButton>
  {/snippet}

  <div class="rendition-shell">
    <code class="source-path">{path}</code>
    {#if loading && !rendition}
      <div class="loading"><Spinner size={16} /> Verifying retained Markdown…</div>
    {:else if mismatch}
      <p class="error" role="alert">{mismatch}</p>
    {:else if error && !rendition}
      <LoadError
        align="top"
        title="Can't load saved Markdown"
        onretry={() => void load()}
        {...loadErrorProps(failure)}
      />
    {:else if rendition}
      {#if error}<p class="error" role="alert">{error}</p>{/if}
      <div class="identity-grid">
        <Card
          level="default"
          padding="sm"
          eyebrow="Completeness"
          title={titleCase(rendition.completeness)}
        >
          {#snippet actions()}<Chip
              size="xs"
              tone={rendition?.completeness === "complete" ? "success" : "warning"}
              >{titleCase(rendition?.completeness ?? "")}</Chip
            >{/snippet}
          <p>Docbank checked the document metadata and left it out of the text below.</p>
        </Card>
        <Card
          level="default"
          padding="sm"
          eyebrow="Build identity"
          title="Immutable rendition build"
        >
          {#snippet actions()}<FileTextIcon size="18" aria-hidden="true" />{/snippet}
          <code>{rendition.buildID}</code>
          <small>Source version {rendition.contentVersionID}</small>
        </Card>
        <Card
          level="default"
          padding="sm"
          eyebrow="Source & profile"
          title={`${rendition.source.format} · ${rendition.source.mediaType}`}
        >
          <code>{rendition.profileFingerprint}</code>
          <small>Source SHA-256 <code>{rendition.source.sha256}</code></small>
        </Card>
      </div>
      {#if rendition.warnings.length > 0}
        <div class="warnings" role="status">
          <strong>Rendition warnings</strong>
          {#each rendition.warnings as warning}<span>{warning}</span>{/each}
        </div>
      {/if}
      {#if rendition.navigation.entries.length > 0}
        <section class="navigation" aria-label="Rendition navigation">
          <div>
            <strong>Body navigation</strong>
            <Chip size="xs" tone={rendition.navigation.complete ? "success" : "warning"}
              >{rendition.navigation.complete ? "Complete" : "Bounded"}</Chip
            >
          </div>
          {#each rendition.navigation.entries as entry}
            <div class="navigation-entry">
              <span>{entry.title || entry.key}</span>
              <small>{entry.kind} · line {entry.line} · body-relative byte {entry.byte}</small>
            </div>
          {/each}
        </section>
      {/if}
      <article class="rendition-document" aria-label="Sanitized Markdown document">
        {#if rendition.markdown}<pre class="rendition-body">{rendition.markdown}</pre>
        {:else}<p class="rendition-empty">
            Processing verified that this document has no readable text.
          </p>{/if}
      </article>
    {/if}
  </div>
</DrawerShell>

<style>
  .source-path {
    overflow-wrap: anywhere;
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
  }
  .identity-grid small {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }
  .identity-grid small code {
    color: inherit;
    font-size: inherit;
  }
  .rendition-shell {
    display: grid;
    grid-template-columns: minmax(0, 1fr);
    gap: var(--space-4);
    padding: var(--space-5);
  }
  .loading {
    display: flex;
    align-items: center;
    gap: var(--space-3);
    color: var(--text-secondary);
  }
  .error {
    margin: 0;
    color: var(--accent-red);
  }
  .identity-grid {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(230px, 1fr));
    gap: var(--space-3);
  }
  .identity-grid p,
  .identity-grid code {
    margin: 0;
    overflow-wrap: anywhere;
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
  }
  .identity-grid :global(.kit-card-content) {
    display: grid;
    gap: var(--space-2);
  }
  .warnings {
    display: grid;
    gap: var(--space-1);
    padding: var(--space-3);
    border: 1px solid var(--accent-amber);
    border-radius: var(--radius-md);
    color: var(--text-secondary);
  }
  .navigation {
    display: grid;
    gap: var(--space-2);
    padding: var(--space-3);
    border: 1px solid var(--border-muted);
    border-radius: var(--radius-md);
  }
  .navigation > div:first-child,
  .navigation-entry {
    display: flex;
    justify-content: space-between;
    gap: var(--space-3);
  }
  .navigation-entry {
    padding-top: var(--space-2);
    border-top: 1px solid var(--border-muted);
    color: var(--text-secondary);
  }
  .rendition-document {
    min-height: 320px;
    padding: clamp(1rem, 4vw, 3rem);
    border: 1px solid var(--border-muted);
    border-radius: var(--radius-lg);
    background: var(--bg-surface);
  }
  .rendition-body {
    margin: 0;
    overflow-wrap: anywhere;
    white-space: pre-wrap;
    color: var(--text-primary);
    font-family: var(--font-sans);
    font-size: var(--font-size-md);
    line-height: 1.65;
  }
  /* With no text, the document area matches the cards' inset above it. */
  .rendition-document:has(> .rendition-empty) {
    min-height: 0;
    padding: var(--space-4) var(--space-5);
    border-radius: var(--radius-md);
  }
  .rendition-empty {
    margin: 0;
    color: var(--text-muted);
  }
  @media (max-width: 640px) {
    .identity-grid {
      grid-template-columns: 1fr;
    }
  }
</style>
