<script lang="ts">
  import type { ReaderReview, ReaderReviewStatus, PDFReviewBridge } from "./pdfReview.js";
  import { onDestroy, untrack } from "svelte";
  import { Button, Spinner, overlayScrollbars } from "@kenn-io/kit-ui";
  import { reloadWithSession } from "./browser-session.js";
  import AppTooltip from "./AppTooltip.svelte";
  import ShieldCheckIcon from "@lucide/svelte/icons/shield-check";
  import { APIError } from "./api-transport.js";
  import {
    readVerifiedPreview,
    type DownloadProgress,
    type VerifiedPreview as Preview,
    type ZIPEntryAuthority,
  } from "./download.js";
  import { basename, formatBytes } from "./format.js";
  import { hostedVaultKey, isHostedBlockingError, type HostedVaultTarget } from "./hostedVault.js";
  import type { SelectedSource } from "./selectedSource.js";
  import { isMarkdown } from "./documentReader.js";

  let {
    session,
    hosted,
    source,
    authorizationRevision,
    onauthfailure,
    onhostederror,
    expanded = false,
    review,
    onstatus,
    onbridge,
    entry,
    onverified,
  }: {
    session: string;
    hosted?: HostedVaultTarget;
    source: SelectedSource;
    authorizationRevision: number;
    onauthfailure: (cause: unknown) => void;
    onhostederror?: (cause: APIError) => void;
    expanded?: boolean;
    review?: ReaderReview;
    onstatus?: (status: ReaderReviewStatus) => void;
    onbridge?: (bridge: PDFReviewBridge) => void;
    /** Shows this entry of the stored ZIP `source` instead of the source itself. */
    entry?: ZIPEntryAuthority;
    /** Reports the SHA-256 an entry's received bytes matched. */
    onverified?: (sha256: string) => void;
  } = $props();
  let confirming = $state(false);
  let preview = $state<Preview | null>(null);
  let progress = $state<DownloadProgress | null>(null);
  let loading = $state(false);
  let error = $state("");
  let previewEl = $state<HTMLDivElement>();
  let publishedURL = "";
  let verifiedKey = "";

  function revokePublishedURL(): void {
    if (!publishedURL) return;
    URL.revokeObjectURL(publishedURL);
    publishedURL = "";
  }
  onDestroy(revokePublishedURL);

  const previewKey = $derived(
    `${hosted ? hostedVaultKey(hosted) : "local"}:${session}:${source.key}${entry ? `:zip:${entry.path}` : ""}`,
  );
  const shownName = $derived(entry ? basename(entry.path) : source.name);
  const shownSize = $derived(entry?.size ?? source.size);
  $effect(() => {
    const key = previewKey,
      revision = authorizationRevision;
    return untrack(() => {
      if (preview && verifiedKey === key) {
        loading = false;
        progress = null;
        return;
      }
      const controller = new AbortController();
      let current = true;
      revokePublishedURL();
      preview = null;
      progress = { received: 0, total: shownSize };
      loading = true;
      error = "";
      void readVerifiedPreview(
        session,
        source,
        revision,
        controller.signal,
        (next) => {
          if (current) progress = next;
        },
        hosted,
        entry,
      )
        .then((next) => {
          if (!current) {
            if (next.kind !== "text") URL.revokeObjectURL(next.url);
            return;
          }
          verifiedKey = key;
          preview = next;
          if (next.kind !== "text") publishedURL = next.url;
          if (next.sha256) onverified?.(next.sha256);
        })
        .catch((cause: unknown) => {
          if (!current || (cause instanceof DOMException && cause.name === "AbortError")) return;
          if (cause instanceof APIError && cause.status === 401) onauthfailure(cause);
          else if (hosted && onhostederror && isHostedBlockingError(cause)) onhostederror(cause);
          else error = cause instanceof Error ? cause.message : String(cause);
        })
        .finally(() => {
          if (current) {
            loading = false;
            progress = null;
          }
        });
      return () => {
        current = false;
        controller.abort();
      };
    });
  });
</script>

<div
  class="original-preview"
  class:expanded
  class:pdf={preview?.kind === "pdf"}
  bind:this={previewEl}
>
  {#if loading}
    <div class="preview-loading" role="status">
      <Spinner size={14} />
      <span
        >Verifying {formatBytes(progress?.received ?? 0)} / {formatBytes(
          progress?.total ?? shownSize,
        )}</span
      >
    </div>
  {:else if preview?.kind === "text"}
    {#if isMarkdown({ name: shownName, mimeType: entry ? preview.mediaType : source.mimeType })}
      {#await import("./MarkdownPreview.svelte")}
        {@render loadingReader()}
      {:then module}
        <module.default text={preview.text} />
      {:catch}
        {@render readerUnavailable()}
      {/await}
    {:else}<pre
        {@attach overlayScrollbars({ axis: "both", host: previewEl })}>{preview.text}</pre>{/if}
  {:else if preview?.kind === "pdf"}
    {#await import("./PDFReader.svelte")}
      {@render loadingReader()}
    {:then module}
      <module.default url={preview.url} name={shownName} {review} {onstatus} {onbridge} />
    {:catch}
      {@render readerUnavailable()}
    {/await}
  {:else if preview?.kind === "image"}
    <div class="image-frame" {@attach overlayScrollbars({ axis: "both", host: previewEl })}>
      <img src={preview.url} alt={`Verified preview of ${shownName}`} />
    </div>
  {:else if error}
    <p class="preview-unavailable" role="status">{error}</p>
  {/if}
  {#if preview && preview.kind !== "pdf"}<div class="verified">
      <AppTooltip text="Matches the stored SHA-256" focusable align="end"
        ><ShieldCheckIcon size={14} aria-label="Verified" /></AppTooltip
      >
    </div>{/if}
</div>

{#snippet loadingReader()}
  <div class="preview-loading" role="status"><Spinner size={14} /> Loading reader…</div>
{/snippet}
{#snippet readerUnavailable()}
  <div class="reader-error" role="alert">
    {#if confirming}
      <p>Reloading discards unsaved work in this tab.</p>
      <div class="reader-actions">
        <Button size="sm" onclick={() => (confirming = false)}>Keep working</Button>
        <Button size="sm" tone="danger" onclick={() => reloadWithSession()}>Reload anyway</Button>
      </div>
    {:else}
      <p>The reader could not load.</p>
      <Button size="sm" onclick={() => (confirming = true)}>Reload Docbank</Button>
    {/if}
  </div>
{/snippet}

<style>
  .reader-error {
    display: grid;
    align-content: start;
    justify-items: start;
    gap: var(--space-3);
  }
  .reader-error p {
    margin: 0;
  }
  .reader-actions {
    display: flex;
    gap: var(--space-2);
  }

  .original-preview {
    display: grid;
    position: relative;
    min-width: 0;
  }
  .expanded,
  .pdf {
    height: 100%;
  }
  .pdf {
    display: block;
    min-height: 0;
    overflow: hidden;
  }
  .preview-loading,
  .preview-unavailable {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }
  .preview-loading {
    display: flex;
    align-items: center;
    gap: var(--space-2);
    min-height: 96px;
  }
  .verified {
    position: absolute;
    top: var(--space-4);
    right: var(--space-4);
    display: flex;
    color: var(--accent-green);
  }
  pre,
  .image-frame {
    max-height: 320px;
    overflow: auto;
    margin: 0;
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-inset);
  }
  pre {
    padding: var(--space-4) calc(var(--space-4) * 2 + 14px) var(--space-4) var(--space-4);
    color: var(--text-primary);
    font-family: var(--font-mono);
    font-size: var(--font-size-xs);
    line-height: 1.55;
    overflow-wrap: anywhere;
    white-space: pre-wrap;
  }
  .image-frame {
    display: grid;
    min-height: 120px;
    place-items: center;
    padding: var(--space-4);
  }
  img {
    display: block;
    max-width: 100%;
    max-height: 300px;
    object-fit: contain;
  }
  .preview-unavailable {
    margin: 0;
    padding: var(--space-3);
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-inset);
  }
</style>
