<script lang="ts">
  import IconAction from "./IconAction.svelte";
  import { onDestroy, tick, untrack } from "svelte";
  import {
    Button,
    Spinner,
    trapFocus,
    Notice,
    isComposingKey,
    overlayScrollbars,
  } from "@kenn-io/kit-ui";
  import X from "@lucide/svelte/icons/x";
  import ChevronLeft from "@lucide/svelte/icons/chevron-left";
  import ChevronRight from "@lucide/svelte/icons/chevron-right";
  import Info from "@lucide/svelte/icons/info";
  import RotateCcw from "@lucide/svelte/icons/rotate-ccw";
  import type { Photos, PhotoRow } from "./photos.svelte.js";
  import type { PhotoBrowseRow } from "./generated/docbank.js";
  import { previewSlotsKey, type PhotoPreviewCache } from "./photoPreviewCache.js";
  import { isAppShortcutSuppressed } from "./shortcuts.js";
  import { APIError } from "./api-transport.js";
  import { previewEligibility } from "./download.js";
  import PhotoInspector from "./PhotoInspector.svelte";
  import type { PhotoAuthoredEditor } from "./photoAuthored.svelte.js";
  import type { PhotoAuthoredPatch, PhotoKeywordEdit } from "./generated/docbank.js";
  import PhotoCell from "./PhotoCell.svelte";
  import PhotoDetails from "./PhotoDetails.svelte";
  import { PhotoPreviewLoader, prefetchPreviews } from "./photoPreview.svelte.js";
  import PhotoLoupeImage from "./PhotoLoupeImage.svelte";
  import PanelResizer from "./PanelResizer.svelte";

  import type { PhotoFaces } from "./photoFaces.svelte.js";
  import { drawnPhotoFace } from "./photoRotation.js";
  import { fittedPhotoView, type PhotoView } from "./photoView.js";

  let {
    metadataOpen = $bindable(true),
    detailsWidth = $bindable(),
    editor,
    actionDisabled = false,
    onedit,
    onundo,
    onresponse,
    onperson,
    faces,
    photo,
    error,
    note = "",
    photos,
    cache,
    items,
    canLoadMore,
    onmove,
    onchoose,
    onclose,
    onretry,
    onreload,
    reloading = false,
    reloadRevision = 0,
  }: {
    metadataOpen?: boolean;
    detailsWidth?: number;
    editor?: PhotoAuthoredEditor;
    actionDisabled?: boolean;
    onedit?: (patch: PhotoAuthoredPatch, keywords?: PhotoKeywordEdit[]) => void;
    onundo?: () => void;
    onresponse?: (
      receipt?: import("./generated/docbank.js").PhotoAuthoredReceipt,
      tags?: import("./generated/docbank.js").Tag[],
    ) => Promise<void>;
    onperson?: (id: string, name: string) => void;
    faces: PhotoFaces;
    photo?: PhotoBrowseRow;
    error: string;
    note?: string;
    photos: Photos;
    cache: PhotoPreviewCache;
    items: PhotoRow[];
    canLoadMore: boolean;
    onmove: (direction: -1 | 1) => void;
    onchoose: (id: string) => void;
    onclose: () => void;
    onretry: () => void;
    onreload?: () => void;
    reloading?: boolean;
    reloadRevision?: number;
  } = $props();
  let loader = $state.raw<PhotoPreviewLoader>(untrack(() => new PhotoPreviewLoader(photos, cache)));
  const unavailable = $derived(!loader.retrying && !!(error || loader.failure));
  let addingFace = $state(false);
  let addFaceButton: HTMLButtonElement | undefined;
  $effect(() => {
    const placing = addingFace;
    void tick().then(() => {
      if (placing)
        dialog
          ?.querySelector<HTMLButtonElement>(".region-keyboard")
          ?.focus({ preventScroll: true });
      else addFaceButton?.focus({ preventScroll: true });
    });
  });
  $effect(() => {
    void photo?.content_version_id;
    addingFace = false;
  });
  $effect(() => {
    if (addingFace && !faces.pending && faces.faces.some((face) => face.face_id === pendingFaceID))
      addingFace = false;
    pendingFaceID = faces.pending?.face_id ?? "";
  });
  let pendingFaceID = $state("");
  let busy = $state(false);
  let image = $state<PhotoLoupeImage>();
  let dialog = $state<HTMLDivElement>();
  const identity = $derived(photo ? `${photo.asset_id}:${photo.content_version_id}` : "");
  // A newly published preview starts a new load but keeps the image and its zoom. The loader's own
  // slot updates change the row in place, so they leave the key alone.
  const loaderKey = $derived.by(() => {
    const row = photo;
    return untrack(() => (row ? `${identity}:${previewSlotsKey(row.previews)}` : ""));
  });
  let view = $state<PhotoView>({ ...fittedPhotoView });
  $effect(() => {
    void identity;
    view = { ...fittedPhotoView };
  });
  const index = $derived(items.findIndex((item) => item.asset_id === photo?.asset_id));
  const rail = $derived(index < 0 ? [] : items.slice(Math.max(0, index - 4), index + 5));
  const previous = $derived(index > 0);
  const next = $derived(
    index >= 0 && (index < items.length - 1 || (canLoadMore && !photos.error && !photos.blocking)),
  );
  const originalAllowed = $derived.by(() => {
    try {
      return !!photo && previewEligibility(photo.media_type, 0).kind === "image";
    } catch {
      return false;
    }
  });

  $effect(() => {
    void loaderKey;
    void reloadRevision;
    const selected = untrack(() => photo);
    busy = false;
    const active = new PhotoPreviewLoader(
      photos,
      cache,
      selected,
      untrack(() => loader),
    );
    loader = active;
    active.restoreZoom(() => image?.isZoomed());
    return () => active.retire();
  });
  onDestroy(() => loader.dispose());
  $effect(() =>
    prefetchPreviews(
      photos,
      cache,
      index < 0
        ? []
        : items
            .slice(Math.max(0, index - 2), index + 3)
            .filter((item) => item.asset_id !== photo?.asset_id),
    ),
  );
  function retry() {
    if (reloading) return;
    dialog?.focus({ preventScroll: true });
    void loader.retry();
  }
  async function original() {
    if (!photo || busy) return;
    dialog?.focus({ preventScroll: true });
    const selected = photo,
      display = loader,
      active = display.active;
    busy = true;
    try {
      const objectURL = await photos.original(
        selected,
        AbortSignal.any([active.signal, AbortSignal.timeout(30_000)]),
      );
      if (active.signal.aborted) {
        URL.revokeObjectURL(objectURL);
        return;
      }
      await display.show(objectURL, 3, "original");
    } catch (cause) {
      display.fail({
        rank: 3,
        message: cause instanceof Error ? cause.message : String(cause),
        action:
          cause instanceof APIError && cause.code === "photo_display_changed"
            ? "reload"
            : undefined,
      });
    } finally {
      if (!active.signal.aborted) busy = false;
    }
  }
  function move(direction: -1 | 1) {
    // Swipes have no disabled state, so they stop here when the buttons would.
    if (!(direction === 1 ? next : previous)) return;
    dialog?.focus({ preventScroll: true });
    onmove(direction);
  }
  let imageReady = $state(false);
  // While a face is saving, Escape waits as the Cancel face button does.
  function cancelFace() {
    if (!faces.busy) addingFace = false;
  }
  function key(event: KeyboardEvent) {
    if (event.key === "Escape" && addingFace && !isComposingKey(event)) {
      event.preventDefault();
      event.stopPropagation();
      cancelFace();
      return;
    }
    if (
      event.altKey ||
      event.ctrlKey ||
      event.metaKey ||
      isAppShortcutSuppressed(
        event,
        false,
        event.currentTarget as HTMLElement,
        ".loupe-toolbar button, .edge button, .filmstrip button, .loupe-error button",
      )
    )
      return;
    if (event.key === "Escape") {
      event.preventDefault();
      // A held key belongs to the press that already closed something.
      if (!event.repeat) onclose();
    } else if (event.key === "ArrowLeft" && previous) {
      event.preventDefault();
      move(-1);
    } else if (event.key === "ArrowRight" && next) {
      event.preventDefault();
      move(1);
    } else if (event.key.toLowerCase() === "i") {
      event.preventDefault();
      metadataOpen = !metadataOpen;
    }
  }
</script>

<div
  bind:this={dialog}
  class="photo-loupe"
  role="dialog"
  aria-modal="true"
  aria-label={photo ? `Photo viewer, ${photo.name}` : "Photo viewer"}
  tabindex="-1"
  onkeydown={key}
  {@attach trapFocus}
>
  <header class="loupe-toolbar">
    <IconAction ariaLabel="Close photo viewer" onclick={onclose}><X size={18} /></IconAction>
    <div class="caption">
      <strong>{photo?.name ?? "Photo"}</strong>{#if index >= 0}
        <span>{index + 1} of {photos.total.toLocaleString()}</span>
      {/if}
    </div>
    <div class="mobile-navigation">
      <IconAction ariaLabel="Previous photo" disabled={!previous} onclick={() => move(-1)}>
        <ChevronLeft size={18} />
      </IconAction><IconAction ariaLabel="Next photo" disabled={!next} onclick={() => move(1)}>
        <ChevronRight size={18} />
      </IconAction>
    </div>
    <Button
      size="sm"
      disabled={!originalAllowed || busy || loader.quality === "original"}
      label="View original"
      children={busy ? spinner : undefined}
      onclick={original}
    />
    {#if photo?.kind === "photo"}
      <Button
        size="sm"
        disabled={faces.loading || faces.busy || !imageReady}
        onclick={(event) => {
          if (imageReady) {
            addFaceButton = event.currentTarget as HTMLButtonElement;
            addingFace = !addingFace;
          }
        }}
      >
        {addingFace ? "Cancel face" : "Add face"}
      </Button>
    {/if}
    {#if faces.pending}
      <Button
        size="sm"
        disabled={faces.busy || faces.loading}
        onclick={() =>
          void faces.retryAdd().then((saved) => {
            if (saved) addingFace = false;
          })
        }
      >
        Retry face
      </Button>
    {/if}
    <IconAction ariaLabel="Reset zoom" onclick={() => image?.reset()}>
      <RotateCcw size={18} />
    </IconAction>
    <IconAction
      ariaLabel="Metadata"
      ariaPressed={metadataOpen}
      onclick={() => (metadataOpen = !metadataOpen)}
    >
      <Info size={18} />
    </IconAction>
  </header>
  {#if addingFace}<span>Arrow keys to position. Enter to save. Escape to cancel.</span>{/if}
  {#if (items.length || canLoadMore) && photos.error}
    <div class="loupe-error" role="alert">
      <span>{photos.error}</span><Button
        size="sm"
        disabled={photos.blocking}
        onclick={() => {
          dialog?.focus({ preventScroll: true });
          onretry();
        }}
      >
        Retry navigation
      </Button>
    </div>
  {/if}
  {#if note || error || loader.failure}
    <div class="loupe-error" role="alert">
      {#if note}<span>{note}</span>{/if}{#if error}
        <span>
          {error}
        </span>
      {/if}{#if loader.failure}
        <span>
          {loader.failure.message}
        </span>
      {/if}{#if note || error || loader.failure?.action === "reload"}
        <Button
          size="sm"
          disabled={reloading}
          onclick={() => {
            dialog?.focus({ preventScroll: true });
            onreload?.();
          }}
        >
          Reload photo
        </Button>
      {/if}{#if (loader.failure?.action === "fit" || loader.failure?.action === "large") && photo}
        <Button size="sm" disabled={loader.retrying || reloading} onclick={retry}>
          Retry preview
        </Button>
      {/if}
    </div>
  {/if}
  {#if faces.error}<Notice tone="error" message={faces.error} />{/if}
  {#if editor?.error}<Notice tone="error" message={editor.error} />{/if}
  {#if editor?.receiptID}
    <Notice
      tone="success"
      message={editor.undoState.summary}
      actionLabel="Undo last photo edit"
      onaction={onundo}
    />
  {/if}
  {#if editor?.notice}<Notice tone={editor.noticeTone} message={editor.notice} />{/if}
  <div class="loupe-body">
    <div class="stage">
      <div class="edge previous">
        <IconAction ariaLabel="Previous photo" disabled={!previous} onclick={() => move(-1)}>
          <ChevronLeft size={24} />
        </IconAction>
      </div>
      {#key identity}
        <PhotoLoupeImage
          {view}
          onready={(ready) => (imageReady = ready)}
          onview={(value) => (view = value)}
          rotation={photo?.rotation ?? 0}
          faces={(faces.version === photo?.content_version_id ? faces.ordered : []).map((face) => ({
            id: face.face_id,
            box: face.box,
            label: faces.caption(face),
          }))}
          regionMode={photo?.kind === "photo" && addingFace}
          regionLabel={`Position face on ${photo?.name ?? "Photo"}`}
          minimumRegionDrag
          onconfirmregion={
            faces.pending
              ? () =>
                  void faces.retryAdd().then((saved) => {
                    if (saved) addingFace = false;
                  })
              : undefined
          }
          oncancelregion={cancelFace}
          onregion={(region) => {
            if (!imageReady) return;
            void faces.add(drawnPhotoFace(region, photo?.rotation ?? 0)).then((saved) => {
              if (saved) addingFace = false;
            });
          }}
          bind:this={image}
          url={loader.url}
          {unavailable}
          name={photo?.name ?? "Photo"}
          onzoom={() => loader.zoom()}
          onmove={move}
        />
      {/key}
      <div class="edge next">
        <IconAction ariaLabel="Next photo" disabled={!next} onclick={() => move(1)}>
          <ChevronRight size={24} />
        </IconAction>
      </div>
      {#if loader.quality}
        <span class="quality" aria-live="polite">
          {loader.quality === "original"
            ? "Original"
            : `${loader.quality[0]!.toUpperCase()}${loader.quality.slice(1)} preview`}
        </span>
      {/if}
    </div>
    {#if metadataOpen}
      <PanelResizer
        name="photos"
        label="Resize photo details"
        bind:width={detailsWidth}
        min={240}
        max={560}
      />
      <aside
        class="photo-info"
        aria-label="Photo details"
        style:--details-width={
          detailsWidth === undefined ? undefined : `min(${detailsWidth}px, 50vw)`
        }
        {@attach overlayScrollbars({ axis: "y" })}
      >
        {#if photo}
          <PhotoDetails {photo} session={photos.session} onauthfailure={photos.onauthfailure} />
        {/if}
        {#if editor && onedit}
          <PhotoInspector
            {cache}
            onauthfailure={photos.onauthfailure}
            {editor}
            {actionDisabled}
            {onedit}
            {onresponse}
            {faces}
            session={photos.session}
            {onperson}
          />
        {/if}
      </aside>
    {/if}
  </div>
  {#if rail.length}
    <nav class="filmstrip" aria-label="Photos in current result">
      {#each rail as item (item.asset_id)}
        <div class="thumb">
          <PhotoCell
            compact
            photo={item}
            {cache}
            selected={item.asset_id === photo?.asset_id}
            onclick={() => onchoose(item.asset_id)}
          />
        </div>
      {/each}
    </nav>
  {/if}
</div>

{#snippet spinner()}<Spinner size={14} />{/snippet}

<style>
  .photo-loupe {
    position: absolute;
    inset: 0;
    z-index: 10;
    display: flex;
    flex-direction: column;
    background: var(--bg-surface);
    color: var(--text-primary);
    outline: none;
  }
  .loupe-toolbar {
    display: flex;
    align-items: center;
    gap: var(--space-3);
    padding: var(--space-3) var(--space-4);
    border-bottom: 1px solid var(--border-default);
  }
  .caption {
    flex: 1;
    min-width: 0;
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  .caption strong {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    font-size: var(--font-size-sm);
  }
  .caption span,
  .quality {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }
  .loupe-body {
    flex: 1;
    min-height: 0;
    display: flex;
  }
  .stage {
    position: relative;
    flex: 1;
    min-width: 0;
    min-height: 0;
    display: flex;
    background: var(--bg-inset);
  }
  .edge {
    position: absolute;
    top: 50%;
    transform: translateY(-50%);
    z-index: 1;
    background: var(--bg-surface);
    border-radius: var(--radius-sm);
  }
  .previous {
    left: 12px;
  }
  .next {
    right: 12px;
  }
  .quality {
    position: absolute;
    bottom: 12px;
    left: 50%;
    transform: translateX(-50%);
    background: var(--bg-surface);
    padding: 4px 8px;
    border-radius: var(--radius-sm);
  }
  .photo-info {
    display: flex;
    flex-direction: column;
    gap: var(--space-6);
    width: var(--details-width, 320px);
    flex-shrink: 0;
    padding: var(--space-6);
    overflow-y: auto;
  }
  .filmstrip {
    display: flex;
    gap: 8px;
    padding: 12px;
    justify-content: center;
    overflow: hidden;
    border-top: 1px solid var(--border-default);
  }
  .thumb {
    flex-shrink: 0;
    width: 72px;
    height: 54px;
  }
  .loupe-error {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 12px;
    padding: 8px 16px;
    font-size: var(--font-size-sm);
    background: var(--bg-inset);
  }
  .mobile-navigation {
    display: none;
  }
  @media (max-width: 760px) {
    .loupe-toolbar {
      flex-wrap: wrap;
      gap: 8px;
      padding: 8px;
    }
    .caption {
      min-width: 100px;
    }
    .mobile-navigation {
      display: flex;
    }
    .edge,
    .filmstrip {
      display: none;
    }
    .loupe-body {
      flex-direction: column;
    }
    .stage {
      min-height: 180px;
    }
    .loupe-body > :global(.panel-resizer) {
      display: none;
    }
    .photo-info {
      width: auto;
      max-height: 35%;
      border-top: 1px solid var(--border-default);
      padding: 12px;
    }
  }
</style>
