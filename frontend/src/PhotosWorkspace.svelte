<script module lang="ts">
  // Map keeps Library's text and filters, so search and filter counts live in Library and Hidden.
  export const searchablePhotoView = (albumID: string, mapMode: boolean) => !albumID && !mapMode;
</script>

<script lang="ts">
  import { webURL } from "./web-path.js";
  import { settingsLink } from "./settingsNavigation.js";
  import IconAction from "./IconAction.svelte";
  import PhotoSearchStatus from "./PhotoSearchStatus.svelte";
  import { reportAction, reportFailure } from "./action-events.js";
  import { type PhotoBrowseRow } from "./photoRows.js";
  import { fittedPhotoView } from "./photoView.js";
  import { APIError } from "./api-transport.js";
  import { settleReads, type PhotoChange } from "./photoEvents.js";
  import { onDestroy, onMount, tick, untrack, type Snippet } from "svelte";
  import { MediaQuery } from "svelte/reactivity";
  import {
    Button,
    ConfirmDialog,
    EmptyState,
    Menu,
    MenuTrigger,
    MenuContent,
    MenuItem,
    MenuRadioGroup,
    MenuRadioItem,
    MenuSeparator,
    MEDIA,
    Modal,
    TextInput,
    SelectDropdown,
    Chip,
    Spinner,
    Notice,
    Setting,
    overlayScrollbars,
    type ShortcutManager,
    InlineRename,
    draftKey,
  } from "@kenn-io/kit-ui";
  import StarIcon from "@lucide/svelte/icons/star";
  import InfoIcon from "@lucide/svelte/icons/info";
  import ImageIcon from "@lucide/svelte/icons/image";
  import { activeFilterCount, isFilterSet } from "./photoSearch.js";
  import {
    mapPhotoLimit,
    maxComparePhotos,
    capturedNewest,
    datedPhotoFacets,
    type Photos,
    type PhotoReturn,
  } from "./photos.svelte.js";
  import { createPhotoGrouper, ROW_HEIGHTS, type Density } from "./photoGrid.js";
  import type { PhotoPreviewCache } from "./photoPreviewCache.js";
  import { isAppShortcutSuppressed } from "./shortcuts.js";
  import PhotoSmartSet from "./PhotoSmartSet.svelte";
  import PhotoGrid from "./PhotoGrid.svelte";
  import PhotoInspector from "./PhotoInspector.svelte";
  import type {
    PhotoAuthoredPatch,
    PhotoAuthoredReceipt,
    PhotoKeywordEdit,
  } from "./generated/docbank.js";
  import PhotoLoupe from "./PhotoLoupe.svelte";
  import SlidersHorizontalIcon from "@lucide/svelte/icons/sliders-horizontal";
  import EllipsisIcon from "@lucide/svelte/icons/ellipsis";
  import PlusIcon from "@lucide/svelte/icons/plus";
  import type { PhotoMapRow } from "./generated/docbank.js";
  import FacetSidebar from "./FacetSidebar.svelte";
  import type { ExportInput } from "./exportState.js";
  import { maxPhotoExportMembers } from "./exports.js";
  import SelectionDock from "./SelectionDock.svelte";
  import PhotoAlbumPicker from "./PhotoAlbumPicker.svelte";
  import { clearSavedName, nameDrafts } from "./nameDrafts.js";
  import PhotoAlbumPending from "./PhotoAlbumPending.svelte";
  import { missingAlbum, type PhotoAlbums, type PhotoAlbumItem } from "./photoAlbums.svelte.js";
  import { PhotoCull as CullRun } from "./photoCullState.svelte.js";
  import { photoCullStorage } from "./photoCullStorage.js";
  import PhotoCull from "./PhotoCull.svelte";
  import PhotoCullConfirmation from "./PhotoCullConfirmation.svelte";
  import PhotoCompare from "./PhotoCompare.svelte";
  import PhotoRejectsModal from "./PhotoRejectsModal.svelte";
  import PanelResizer from "./PanelResizer.svelte";
  import { readPanelWidth } from "./panelWidth.js";

  import type PhotoMap from "./PhotoMap.svelte";
  import type { MapTiles } from "./photoMap.js";
  let {
    photos,
    vaultID = "",
    cache,
    shortcuts,
    tags,
    tagsError = "",
    tagsLoading = false,
    tagsTotal = 0,
    onloadtags,
    onloadmoretags,
    onmetadatachanged,
    onfaceschanged,
    onhelp,
    title = "Library",
    mapMode = false,
    tiles = { tile_url: "", host: "", attribution: "", max_zoom: 19, provider: "off" },
    albums,
    albumID = "",
    onnavigate = () => {},
    onperson,
    ontrashed,
    onhidden,
    onactionerror,
    oninvalidate,
    photoID = "",
    onphotochange = () => true,
    onexport,
    onadd,
    uploadChannelError = "",
    toolbarLead,
  }: {
    photos: Photos;
    vaultID?: string;
    cache: PhotoPreviewCache;
    shortcuts?: ShortcutManager;
    tags?: import("./generated/docbank.js").Tag[];
    tagsError?: string;
    tagsLoading?: boolean;
    tagsTotal?: number;
    onloadtags?: () => Promise<void>;
    onloadmoretags?: () => Promise<void>;
    onmetadatachanged?: (
      receipt?: PhotoAuthoredReceipt,
      tags?: import("./generated/docbank.js").Tag[],
    ) => void;
    onfaceschanged?: () => void;
    onhelp?: () => void;
    title?: string;
    mapMode?: boolean;
    tiles?: MapTiles;
    albums?: PhotoAlbums;
    albumID?: string;
    onnavigate?: (path: string) => void;
    onperson?: (id: string, name: string) => void;
    ontrashed?: (source: Photos) => void;
    onhidden?: () => void | Promise<void>;
    onactionerror?: (error: string) => void;
    oninvalidate?: () => void | Promise<void>;
    photoID?: string;
    onphotochange?: (id: string, mode: "open" | "step" | "close") => boolean;
    onexport?: (input: ExportInput) => void;
    onadd?: () => void;
    uploadChannelError?: string;
    toolbarLead?: Snippet;
  } = $props();
  const mapSettings = settingsLink("photos");
  let cull = $state.raw<CullRun>();
  let cullPhoto = $state.raw<PhotoBrowseRow>();
  const culling = $derived(photos.culling);
  const comparing = $derived(photos.comparing);
  let enteringReview = false;
  let cullConfirmation = $state<PhotoCullConfirmation>();
  let returnFocus: HTMLElement | undefined;
  $effect(() => {
    const owner = photos;
    const id = vaultID;
    const review = untrack(() => {
      if (!id) return;
      if (owner.cullVaultID !== id) {
        owner.cull?.cancel();
        owner.cullEditor?.dispose();
        owner.cullEditor = undefined;
        owner.culling = false;
        owner.cull = new CullRun(owner.session, photoCullStorage(id), owner.onauthfailure);
        owner.cullVaultID = id;
      }
      if (!owner.culling) void owner.cull!.probe();
      return owner.cull;
    });
    cull = review;
    return () => review?.cancel();
  });
  async function startCull(resume = false) {
    const review = cull;
    if (!review || enteringReview || culling || comparing || !editor.canChangeTarget()) return;
    enteringReview = true;
    returnFocus = document.activeElement as HTMLElement;
    try {
      let assetIDs: string[] | undefined;
      if (!resume && photos.snapshotID) {
        const scope = await photos.actionScope();
        if (!scope) {
          photos.actionError =
            photos.error || "Could not capture the search results. Refresh and try again.";
          onactionerror?.(photos.actionError);
          return;
        }
        assetIDs = scope.asset_ids;
      }
      const captured = resume
        ? await review.restore()
        : await review.start(
            photos.fallbackReason ? { ...photos.query, mode: "lexical" } : photos.query,
            (message) => cullConfirmation!.confirm(message, "Replace"),
            assetIDs,
          );
      if (captured && review === cull && !culling && !comparing && editor.canChangeTarget())
        photos.culling = true;
    } finally {
      enteringReview = false;
    }
  }
  function compare() {
    if (enteringReview || culling || comparing || !editor.canChangeTarget()) return;
    returnFocus = document.activeElement as HTMLElement;
    const ids = [...photos.selectedIDs];
    if (ids.length >= 2 && ids.length <= maxComparePhotos) {
      photos.compareIDs = ids;
      photos.comparing = true;
    }
  }
  async function closeReview() {
    photos.culling = photos.comparing = false;
    photos.compareIDs = [];
    photos.compareView = { ...fittedPhotoView };
    photos.compareCrop = undefined;
    photos.cullEditor?.dispose();
    photos.cullEditor = undefined;
    await cull?.flush();
    await reread();
    await editor.reload();
    await tick();
    if (returnFocus?.isConnected) returnFocus.focus({ preventScroll: true });
  }
  const album = $derived(albums?.items.find((item) => item.id === albumID));
  const editor = $derived(photos.authored);
  const metadataPreference = new Setting("docbank.photoMetadata", true, {
    parse: (value) => (value === "open" ? true : value === "closed" ? false : undefined),
    format: (value) => (value ? "open" : "closed"),
  });
  let metadataOpen = $state(metadataPreference.value);
  let detailsWidth = $state(readPanelWidth("photos"));
  $effect(() => {
    metadataPreference.set(metadataOpen);
  });
  const inspectorFaces = untrack(() => {
    const owner = photos,
      actionError = onactionerror;
    const faces = owner.faceEditor;
    faces.ondecision = (error = "", refresh = true) => {
      owner.actionError = error;
      actionError?.(error);
      if (refresh) {
        onfaceschanged?.();
        if (owner.dependsOnPeople) void reread(owner);
      }
    };
    return faces;
  });
  $effect(() => {
    const filter = photos.personFilter;
    const person = inspectorFaces.people.find((person) => person.person_id === filter?.id);
    if (filter && person && filter.name !== person.display_name)
      photos.personFilter = { id: filter.id, name: person.display_name };
  });
  let faceRefreshController: AbortController | undefined;
  $effect(() => {
    const cullID = culling ? cull?.currentID : undefined;
    const id = culling
      ? cullID
      : comparing
        ? undefined
        : photoID ||
          (metadataOpen && !photos.allResults && photos.selectedIDs.size === 1
            ? [...photos.selectedIDs][0]
            : undefined);
    const validating =
      photos.blocking || photos.error || (!culling && photoID && (detailLoading || detailError));
    const row = culling
      ? cullPhoto?.asset_id === cullID
        ? cullPhoto
        : undefined
      : photoID
        ? current
        : id
          ? photos.rowByID(id)
          : undefined;
    const concealed = untrack(() => inspectorFaces.concealed);
    void reloadRevision;
    const controller = new AbortController();
    untrack(() => {
      const target = (row: PhotoBrowseRow | undefined) => {
        const version = row?.kind === "photo" ? row.content_version_id : "";
        if (version !== inspectorFaces.version || (version && concealed))
          void inspectorFaces.load(version);
      };
      if (validating) {
        inspectorFaces.conceal();
        return;
      }
      if (!id && inspectorFaces.busy) return;
      if (id !== photos.faceAssetID) {
        faceRefreshController?.abort();
        target(undefined);
      }
      if (row && row.asset_id === id && "content_version_id" in row) target(row);
      else {
        inspectorFaces.conceal();
        if (id && !photoID && !culling && !comparing)
          void photos
            .lookup(id, controller.signal)
            .then((row) => {
              if (!controller.signal.aborted) target(row);
            })
            .catch((cause) => {
              if (!controller.signal.aborted)
                inspectorFaces.error = cause instanceof Error ? cause.message : String(cause);
            });
      }
      photos.faceAssetID = id ?? "";
    });
    return () => controller.abort();
  });
  const selectionCount = $derived(photos.selectedIDs.size);
  // A live refresh never blocks edits: every write carries revisions the server checks.
  const actionDisabled = $derived(photos.blocking || photos.hiding || photos.trashing);
  const narrow = new MediaQuery(MEDIA.compact);
  const cullDisabled = $derived(
    actionDisabled || !cull || cull.capturing || !vaultID || !photos.total,
  );
  const editCount = $derived(
    photoID ? 1 : editor.count || (photos.allResults ? photos.total : photos.selectedIDs.size),
  );
  $effect(() => {
    const id = photoID,
      active = metadataOpen,
      revision = photos.editScopeRevision;
    untrack(() => {
      void revision;
      if (editor.inspectedID !== id) {
        editor.reset();
        editor.inspectedID = id;
      }
      if (
        active &&
        !editor.targets.length &&
        !editor.loading &&
        !editor.concealed &&
        !editor.conflict
      ) {
        const scope = id ? { asset_ids: [id] } : photos.scope();
        if (scope.query || scope.asset_ids?.length)
          void editor.prepare({ ...scope, hidden: photos.hidden });
      }
    });
  });
  $effect(() => {
    editor.loadTags = onloadtags;
    editor.loadMoreTags = onloadmoretags;
    const catalog = tags;
    if (catalog) untrack(() => editor.catalog(catalog));
  });
  $effect(() => {
    editor.tagsError = tagsError;
    editor.tagsLoading = tagsLoading;
    editor.tagsTotal = tagsTotal;
  });
  $effect(() => {
    editor.onXMPChanged = async (receipt, tags = []) => {
      if (photoID) {
        detailController?.abort();
        reload = { id: photoID };
      }
      if (receipt) await metadataRefresh(receipt, tags, true);
      else {
        // A background import or status change has no receipt; sibling views still hold the old values.
        onmetadatachanged?.(undefined, tags);
        await reread();
      }
    };
  });
  async function metadataRefresh(
    receipt: PhotoAuthoredReceipt,
    tags: import("./generated/docbank.js").Tag[],
    forceRefresh = false,
    refreshList = true,
  ) {
    onmetadatachanged?.(receipt, tags);
    const refreshing = photos.loading;
    if (refreshing) photos.cancelPending();
    const rotations = photos.metadataChanged(receipt);
    const displayFileID = editor.asset?.display_file_id ?? direct?.display_file_id;
    if (photoID && receipt.after.some((target) => target.file_id === displayFileID)) {
      detailController?.abort();
      if (detailLoading) reload = { id: photoID };
    }
    if (direct && rotations.has(direct.display_file_id))
      direct = { ...direct, rotation: rotations.get(direct.display_file_id)! };
    // A lookup that has not bound its display file yet may predate any rotation in this receipt.
    if (
      photoID &&
      detailLoading &&
      (displayFileID ? rotations.has(displayFileID) : rotations.size > 0)
    ) {
      detailController?.abort();
      reload = { id: photoID };
    }
    if (
      forceRefresh ||
      (refreshList && (refreshing || (photos.started && photos.reloadsAfter(rotations))))
    )
      await reread();
  }
  async function suggestionRefresh(
    receipt?: PhotoAuthoredReceipt,
    tags: import("./generated/docbank.js").Tag[] = [],
  ) {
    if (receipt) await metadataRefresh(receipt, tags, false, false);
    await onloadtags?.();
    await reread();
  }
  function unavailable() {
    editor.unavailable(
      editor.conflict
        ? "Reload metadata before editing."
        : photos.blocking
          ? "Photos are loading. Try again when they finish."
          : photos.hiding || photos.trashing
            ? "A photo change is in progress. Try again when it finishes."
            : undefined,
    );
  }
  function edit(patch: PhotoAuthoredPatch, keywords?: PhotoKeywordEdit[], rotationDelta?: 90) {
    if (!editCount) return;
    if (actionDisabled || editor.conflict || editor.busy || editor.loading || editor.concealed) {
      unavailable();
      return;
    }
    if (photoID && !current) {
      editor.unavailable(
        detailError
          ? "Reload the photo before editing."
          : "Photo is loading. Try again when it finishes.",
      );
      return;
    }
    const scope = photoID ? { asset_ids: [photoID] } : photos.scope();
    const id = photoID;
    void editor
      .edit(scope, patch, photos.hidden, metadataRefresh, {
        keywords,
        rotationDelta,
        viewed: current && {
          content_version_id: current.content_version_id,
        },
      })
      .then(() => {
        if (!id || id !== photoID || !editor.conflict) return;
        reload = { id };
        if (!editor.dirty) void editor.reload(true);
      });
  }
  function undoShortcut() {
    if (!editor.receiptID) return;
    if (actionDisabled || editor.conflict || editor.busy || editor.loading || editor.concealed) {
      unavailable();
      return;
    }
    void editor.undo(metadataRefresh);
  }
  onMount(() => {
    if (!shortcuts || (mapMode && !tiles.tile_url)) return;
    const scope = `photos-${photos.contextID}`;
    const pop = shortcuts.pushScope(scope);
    const bindings: [string, string, () => void][] = [
      ...[0, 1, 2, 3, 4, 5].map(
        (value) =>
          [
            String(value),
            value ? `Rate ${value} star${value === 1 ? "" : "s"}` : "Clear rating",
            () => edit({ rating: value }),
          ] as [string, string, () => void],
      ),
      ...(
        [
          ["p", "pick", "Pick photo"],
          ["x", "reject", "Reject photo"],
          ["u", "", "Clear flag"],
        ] as const
      ).map(
        ([key, flag, description]) =>
          [key, description, () => edit({ flag })] as [string, string, () => void],
      ),
      ...(["red", "yellow", "green", "blue"] as const).map(
        (label, index) =>
          [String(index + 6), `Set ${label} label`, () => edit({ label })] as [
            string,
            string,
            () => void,
          ],
      ),
      ["v", "Set purple label", () => edit({ label: "purple" })],
      ["r", "Rotate selected photos 90° clockwise", () => edit({}, undefined, 90)],
      ["mod+z", "Undo last photo edit", undoShortcut],
      ...(onhelp
        ? [["shift+/", "Show keyboard shortcuts", onhelp] as [string, string, () => void]]
        : []),
    ];
    const unregister = bindings.map(([key, description, handler]) =>
      shortcuts.register(
        key,
        () => {
          if (!culling && !comparing) handler();
        },
        { scope, description, allowInInput: true },
      ),
    );
    return () => {
      unregister.forEach((remove) => remove());
      pop();
    };
  });
  let alive = true;
  onDestroy(() => {
    alive = false;
    detailController?.abort();
    faceRefreshController?.abort();
  });
  let picker = $state<{ focus: () => void; addToTarget: () => Promise<boolean> }>();
  let renaming = $state(false);
  let renameAlbum = $state<PhotoAlbumItem>();
  let modal = $state<"delete" | "duplicate" | undefined>();
  let modalError = $state("");
  let modalAlbum = $state<PhotoAlbumItem>();
  let duplicateName = $state("");
  let toolbar = $state<HTMLElement>();
  const albumSortOptions = [
    { value: "added_time", label: "Added" },
    { value: "capture_time", label: "Captured" },
    { value: "import_time", label: "Imported" },
  ];
  let map = $state<PhotoMap>();
  let visible = $state.raw<PhotoMapRow[]>([]);
  let mobileTab = $state("map");
  const shown = $derived(mapMode ? visible : photos.items);
  const shownIDs = $derived(new Set(shown.map((item) => item.asset_id)));
  let trashOpen = $state(false);
  let direct = $state<PhotoBrowseRow>();
  let detailError = $state("");
  let detailLoading = $state(false);
  let reload = $state.raw<{ id: string }>();
  let consumedReload = $state.raw<typeof reload>();
  let reloadedRow: Photos["items"][number] | undefined;
  let reloadRevision = $state(0);
  let detailController: AbortController | undefined;
  // An explicit open counts once the viewer shows that photo. Stepping to another
  // photo or closing the viewer first stays silent.
  let openIntent = $state("");
  let visitController: AbortController | undefined;
  const fromGrid = $derived(photos.viewerReturn?.contextID === photos.contextID);
  const listed = $derived(!!photoID && !!photos.rowByID(photoID));
  const membershipNote = $derived(
    photoID && fromGrid && !listed && !photos.blocking
      ? "This photo is no longer in the refreshed result."
      : "",
  );
  let localReturn: PhotoReturn | undefined;
  let openingElement: HTMLElement | undefined;
  let openingID = "";
  let restorePosition: (() => Promise<void>) | undefined;
  $effect(() => {
    if (!photoID) return;
    const controller = new AbortController();
    visitController = controller;
    return () => controller.abort();
  });
  $effect(() => {
    const id = photoID;
    detailController?.abort();
    if (!id) {
      direct = undefined;
      detailError = "";
      if (fromGrid) void restoreGrid();
      return;
    }
    if (photos.staged && photos.loading) {
      direct = undefined;
      detailLoading = true;
      return;
    }
    const controller = new AbortController();
    detailController = controller;
    const explicit =
      reload?.id === id &&
      reload !== (photos.projection ? consumedReload : untrack(() => consumedReload));
    // Map list refreshes revalidate compact rows; explicit reloads update the list themselves.
    if (photos.projection && !explicit && fromGrid) void listedRow;
    if (
      photos.projection &&
      !explicit &&
      reload?.id === id &&
      reload === consumedReload &&
      untrack(() => direct?.asset_id === id && (!fromGrid || listedRow === reloadedRow))
    ) {
      detailLoading = false;
      return () => controller.abort();
    }
    if (!explicit) {
      if (!photos.projection || untrack(() => direct?.asset_id) !== id) direct = undefined;
      detailError = "";
    }
    if (!explicit && fromGrid && listedDetail) {
      detailLoading = false;
      return () => controller.abort();
    }
    inspectorFaces.conceal();
    detailLoading = true;
    const request = reload;
    const version = untrack(() => current?.content_version_id);
    const signal = AbortSignal.any([controller.signal, AbortSignal.timeout(30_000)]);
    void (photos.projection && explicit ? photos.reload(id, signal) : photos.lookup(id, signal))
      .then((photo) => {
        if (!signal.aborted) {
          acceptDetail(id, photo);
          if (explicit) {
            if (!photos.projection || photo.content_version_id === version) reloadRevision++;
            reloadedRow = untrack(() => listedRow);
            consumedReload = request;
          }
        }
      })
      .catch((cause) => {
        if (!controller.signal.aborted) rejectDetail(id, cause);
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          detailLoading = false;
          if (metadataOpen && !editor.dirty && !editor.busy) void editor.reload(true);
        }
      });
    return () => {
      controller.abort();
      if (explicit) consumedReload = request;
    };
  });
  function acceptDetail(id: string, photo: PhotoBrowseRow) {
    // A detail read has no stack; the listed row keeps its own.
    if (!photos.projection)
      photos.items = photos.items.map((item) =>
        item.asset_id === id
          ? { ...photo, ...("stack" in item ? { stack: item.stack } : {}) }
          : item,
      );
    direct = photo;
    detailError = "";
  }
  function rejectDetail(id: string, cause: unknown) {
    if (cause instanceof APIError && cause.status === 404) {
      // The photo left this view: the viewer drops its cached image and says so.
      direct = undefined;
      photos.items = photos.items.filter((item) => item.asset_id !== id);
    }
    detailError = cause instanceof Error ? cause.message : String(cause);
    if (id === openIntent && photoID === id) {
      openIntent = "";
      if (!photos.authHandled(cause)) reportFailure(photos.session, "open", cause);
    }
  }
  // Reads the open photo again, since a change can affect it without moving its revision.
  // It takes over from any detail read in flight, so an older answer never lands after it.
  async function revalidateDetail(id: string, listRefreshed = false) {
    detailController?.abort();
    const controller = (detailController = new AbortController());
    try {
      const row =
        listRefreshed && !photos.projection
          ? photos.items.find((item) => item.asset_id === id)
          : undefined;
      const photo =
        row && "content_version_id" in row
          ? row
          : await photos.lookup(
              id,
              AbortSignal.any([controller.signal, AbortSignal.timeout(30_000)]),
            );
      if (controller.signal.aborted) return;
      acceptDetail(id, photo);
    } catch (cause) {
      if (controller.signal.aborted) return;
      rejectDetail(id, cause);
      if (!(cause instanceof APIError && cause.status === 404)) throw cause;
    } finally {
      if (!controller.signal.aborted) detailLoading = false;
    }
  }
  $effect(() =>
    photos.watch(async (change: PhotoChange) => {
      const id = photos.faceAssetID;
      faceRefreshController?.abort();
      const controller = (faceRefreshController = new AbortController());
      await settleReads([
        photoID ? revalidateDetail(photoID, change.listRefreshed) : undefined,
        // The editor retains changes until the user clears a draft.
        editor.invalidate(),
      ]);
      if (!id || culling || id !== photos.faceAssetID || controller.signal.aborted) return;
      if (photos.blocking || photos.error || (photoID && (detailLoading || detailError)))
        return inspectorFaces.conceal();
      const signal = AbortSignal.any([controller.signal, AbortSignal.timeout(30_000)]);
      let row: PhotoBrowseRow | undefined;
      try {
        row = photoID === id ? current : await photos.lookup(id, signal);
      } catch (cause) {
        if (controller.signal.aborted) return;
        inspectorFaces.conceal();
        throw cause;
      }
      if (!controller.signal.aborted && id === photos.faceAssetID)
        await inspectorFaces.load(row?.kind === "photo" ? row.content_version_id : "", true);
    }),
  );
  async function restoreGrid() {
    const record = photos.viewerReturn!;
    await tick();
    if (photoID || photos.viewerReturn !== record) return;
    await grid?.resize();
    if (record === localReturn) await restorePosition?.();
    // History can reopen a photo after the grid was rebuilt, leaving only the saved offset.
    else photos.scrollTop = record.scrollTop;
    await tick();
    if (record.control === "marker") {
      map?.focus(record.assetID);
      photos.viewerReturn = undefined;
      clearOpening();
      return;
    }
    const control =
      record.control === "check"
        ? "input[type=checkbox]"
        : record.control === "open"
          ? ".open-photo"
          : ".photo-image";
    const target =
      record === localReturn && openingElement?.isConnected
        ? openingElement
        : document.querySelector<HTMLElement>(`[data-asset="${record.assetID}"] ${control}`);
    target?.focus({ preventScroll: true });
    if (!photoID && photos.viewerReturn === record) photos.viewerReturn = undefined;
    clearOpening();
  }
  function clearOpening() {
    openingElement = undefined;
    openingID = "";
    restorePosition = undefined;
    localReturn = undefined;
  }
  export function captureReturn(element: HTMLElement = document.activeElement as HTMLElement) {
    photos.seek = "";
    openingElement = element;
    openingID =
      element.dataset.mapAsset ?? element.closest<HTMLElement>("[data-asset]")?.dataset.asset ?? "";
    restorePosition = preserve();
    photos.viewerReturn = {
      contextID: photos.contextID,
      assetID: openingID,
      control: element.dataset.mapAsset
        ? "marker"
        : element.matches(".open-photo")
          ? "open"
          : element.matches("input[type=checkbox]")
            ? "check"
            : "image",
      scrollTop: photos.scrollTop,
    };
    localReturn = photos.viewerReturn;
  }
  function open(id: string, element: HTMLElement) {
    if (!editor.canChangeTarget()) return;
    captureReturn(element);
    if (onphotochange(id, "open")) {
      openIntent = id;
      metadataOpen = true;
    }
  }
  async function move(direction: -1 | 1) {
    if (!editor.canChangeTarget()) return;
    const controller = visitController;
    if (!fromGrid || !current || !controller) return;
    const id = current.asset_id;
    const index = ordered.findIndex((item) => item.asset_id === id);
    if (index < 0) return;
    if (
      photos.cursor &&
      (!mapMode || photos.items.length < mapPhotoLimit) &&
      direction === 1 &&
      index === ordered.length - 1
    ) {
      const moved = await photos.moveGroup([id], direction, preserve);
      if (controller.signal.aborted || photoID !== id) return;
      if (moved.status === "moved") onphotochange(moved.ids[0]!, "step");
      return;
    }
    if (controller.signal.aborted || photoID !== id) return;
    const currentIndex = ordered.findIndex((item) => item.asset_id === id);
    if (currentIndex < 0) return;
    const next = ordered[currentIndex + direction];
    if (next) onphotochange(next.asset_id, "step");
  }
  async function retryNavigation() {
    await photos.retry(preserve);
  }
  function select(id: string, event: MouseEvent, touch: boolean) {
    if (touch) {
      if (photos.selectedIDs.size) photos.check(id, !photos.selectedIDs.has(id), false, orderedIDs);
      else open(id, event.currentTarget as HTMLElement);
    } else photos.select(id, event, orderedIDs);
  }
  let grid = $state<{
    currentMonth: () => string;
    preservePosition: () => () => Promise<void>;
    resize: () => Promise<void>;
  }>();
  let rejectsOpen = $state(false);
  const preserve = () => grid?.preservePosition();
  const reread = (owner = photos) =>
    owner.snapshotID
      ? owner.refresh(alive ? preserve : undefined, true).catch(() => {})
      : owner.refresh(alive ? preserve : undefined);
  export function refresh(live = false) {
    return photos.refresh(preserve, live);
  }
  async function setHidden(id: string) {
    if (photos.hiding || photos.trashing) return;
    onactionerror?.("");
    await photos.setHidden(id, preserve, onhidden, onactionerror, oninvalidate);
  }
  const selectedStack = $derived.by(() => {
    if (photos.allResults || !photos.selectedIDs.size) return;
    const selected = [...photos.selectedIDs].map((id) => photos.rowByID(id));
    const row = selected[0];
    if (!row || !("stack" in row) || !row.stack || row.stack.asset_ids.length < 2) return;
    const ids = new Set(row.stack.asset_ids);
    return selected.every((item) => item && ids.has(item.asset_id)) ? row.stack : undefined;
  });
  // Hold every member's revisions once a stack is selected, so its decision checks what was shown.
  $effect(() => {
    const stack = selectedStack;
    if (
      stack &&
      editor.needsStack(stack.asset_ids, photos.hidden) &&
      !editor.busy &&
      !editor.loading &&
      !editor.conflict
    )
      untrack(() => void editor.prepareStack(stack.asset_ids, photos.hidden));
  });
  async function reloadStack() {
    await refresh();
    if (photos.error) return;
    await editor.reload();
    await tick();
    if (selectedStack) await editor.prepareStack(selectedStack.asset_ids, photos.hidden);
  }

  async function respondBestShots(response: "accepted" | "dismissed") {
    if (!selectedStack?.proposals?.length) return;
    const members = new Set(selectedStack.asset_ids);
    await editor.decideStack(
      {
        hidden: photos.hidden,
        asset_ids: selectedStack.asset_ids,
        burst_gap_seconds: photos.burstGapSeconds,
        decision: "all",
        current_id: selectedStack.asset_ids[0]!,
        responses: (selectedStack.proposals ?? []).map((p) => ({
          asset_id: p.asset_id,
          flag: p.flag,
          response,
        })),
      },
      metadataRefresh,
      {
        observed: shown.filter(
          (row): row is PhotoBrowseRow => "display_file_id" in row && members.has(row.asset_id),
        ),
      },
    );
    if (!editor.error && selectedStack)
      await editor.prepareStack(selectedStack.asset_ids, photos.hidden, true);
  }
  async function decideStack(decision: "all" | "selected" | "representative") {
    if (!selectedStack || editor.busy || editor.loading || editor.stackLoading) return;
    const members = new Set(selectedStack.asset_ids);
    await editor.decideStack(
      {
        hidden: photos.hidden,
        asset_ids: selectedStack.asset_ids,
        burst_gap_seconds: photos.burstGapSeconds,
        decision,
        current_id: [...photos.selectedIDs][0]!,
        selected_ids: [...photos.selectedIDs],
      },
      metadataRefresh,
      {
        observed: shown.filter(
          (row): row is PhotoBrowseRow => "display_file_id" in row && members.has(row.asset_id),
        ),
      },
    );
  }
  const grouper = createPhotoGrouper();
  const grouped = $derived(
    grouper.sync(
      shown,
      photos.query.sort?.field === "relevance"
        ? "relevance"
        : albumID && photos.query.sort?.field !== "capture_time"
          ? "flat"
          : photos.grouping,
      photos.expandedStacks,
      photos.appendedFrom,
    ),
  );
  const groups = $derived(grouped.groups);
  const searchable = $derived(searchablePhotoView(albumID, mapMode));
  const activeFilters = $derived(activeFilterCount(photos.query.filters, datedPhotoFacets));
  const filtered = $derived(
    searchable &&
      (Boolean(photos.query.text.trim()) ||
        Object.values(photos.query.filters ?? {}).some(isFilterSet)),
  );
  const ordered = $derived(photos.items);
  const outsideSelection = $derived(
    mapMode ? [...photos.selectedIDs].filter((id) => !shownIDs.has(id)).length : 0,
  );
  const listedRow = $derived(photoID ? photos.rowByID(photoID) : undefined);
  const listedDetail = $derived(!!listedRow && "content_version_id" in listedRow);
  const current = $derived(
    photoID
      ? fromGrid && listedRow && "content_version_id" in listedRow
        ? listedRow
        : direct
      : undefined,
  );
  export function photoName() {
    return culling ? (cull?.complete ? "Pass complete" : cullPhoto?.name) : current?.name;
  }
  // The photo the metadata panel edits, shown by name above its fields.
  const inspected = $derived(
    photoID
      ? current
      : !photos.allResults && photos.selectedIDs.size === 1
        ? mapMode
          ? shown.find((item) => photos.selectedIDs.has(item.asset_id))
          : photos.rowByID([...photos.selectedIDs][0]!)
        : undefined,
  );
  $effect(() => {
    if (!openIntent) return;
    if (photoID && photoID !== openIntent) openIntent = "";
    else if (current?.asset_id === openIntent && !detailLoading && !detailError) {
      openIntent = "";
      reportAction(photos.session, "document_opened");
    }
  });
  const exportSelection = $derived(photos.scope());
  const exportSelectionCount = $derived(exportSelection.asset_ids?.length ?? photos.total);
  async function exportPhotos(selected = false): Promise<void> {
    const scope = await photos.actionScope(selected);
    if (!scope) return;
    onexport?.({
      label: selected ? "Selected photos" : title,
      photos: { ...scope, hidden: photos.hidden },
      total: selected ? exportSelectionCount : photos.total,
    });
  }
  const orderedIDs = $derived(
    mapMode
      ? shown.map((item) => item.asset_id)
      : groups.flatMap((group) => group.items.map((item) => item.asset_id)),
  );
  const count = $derived(mapMode ? shown.length : photos.total);
  const photoCount = $derived(
    !photos.started
      ? photos.loading
        ? "Loading…"
        : ""
      : `${count.toLocaleString()} photo${count === 1 ? "" : "s"}`,
  );
  const filtersID = $props.id();
  const densityOptions = [
    { value: "compact", label: "Compact" },
    { value: "comfortable", label: "Comfortable" },
    { value: "large", label: "Large" },
  ];
  const sortOptions = $derived([
    { value: "capture_time", label: "Capture date" },
    ...(photos.relevanceAvailable || photos.query.sort.field === "relevance"
      ? [{ value: "relevance", label: "Relevance" }]
      : []),
  ]);
  const groupingOptions = [
    { value: "months", label: "Months" },
    { value: "sessions", label: "Capture sessions" },
  ];

  onMount(() => {
    if (!mapMode || tiles.tile_url) {
      void photos.resume(preserve);
    }
    return () => {
      photos.seek = "";
      photos.cancelPending();
      openingElement = undefined;
      restorePosition = undefined;
      localReturn = undefined;
    };
  });
  function relayout(change: () => void) {
    const restore = preserve();
    change();
    void restore?.();
  }
  function escape(event: KeyboardEvent) {
    if (mapMode && !tiles.tile_url) return;
    if (
      !photoID &&
      !culling &&
      !comparing &&
      event.key.toLowerCase() === "i" &&
      !event.repeat &&
      !event.altKey &&
      !event.ctrlKey &&
      !event.metaKey &&
      !isAppShortcutSuppressed(event, false, document, ".photo-cell, .toolbar-actions button")
    ) {
      event.preventDefault();
      metadataOpen = !metadataOpen;
    }
    if (
      !photoID &&
      event.key === "Escape" &&
      !isAppShortcutSuppressed(event, false, document, ".photo-cell")
    )
      photos.clearSelection();
    if (
      albums &&
      !photoID &&
      event.key.toLowerCase() === "b" &&
      !event.repeat &&
      !event.ctrlKey &&
      !event.metaKey &&
      !event.altKey &&
      !event.shiftKey &&
      !isAppShortcutSuppressed(event, !photos.selectedIDs.size, document, ".photo-cell")
    ) {
      event.preventDefault();
      if (albums.rejectBusy()) return;
      if (albums.targetID) void picker?.addToTarget();
      else picker?.focus();
    }
  }
  async function refreshView() {
    await Promise.all([refresh(), albums?.load()]);
    // An open inspector can be showing a description that finished since it loaded.
    await photos.authored.reload();
  }
  async function remove() {
    if (!albums || !album) return;
    await albums.members(album, photos.scope(), true);
  }
  async function rename(name: string): Promise<string | false | void> {
    if (!albums || !renameAlbum || albums.busy || !name) return false;
    const inspected = renameAlbum;
    if (await albums.update(inspected, { name })) return;
    if (!alive || !renaming || renameAlbum !== inspected) return false;
    const failure = albums.error;
    albums.error = "";
    if (!albums.loadError)
      renameAlbum = albums.items.find((item) => item.id === inspected.id) ?? inspected;
    return failure || false;
  }
  function beginRename() {
    renameAlbum = album;
    renaming = true;
  }
  function openModal(kind: "delete" | "duplicate") {
    modalError = "";
    modalAlbum = album;
    modal = kind;
    duplicateName = nameDrafts.get(copyKey()) ?? `${album?.name ?? "Album"} copy`;
  }
  const copyKey = () => draftKey("copy", modalAlbum?.id ?? "");
  async function confirm() {
    if (
      !albums ||
      !modal ||
      !modalAlbum ||
      albums.busy ||
      (modal === "duplicate" && albums.unconfirmed)
    )
      return;
    modalError = "";
    const inspected = modalAlbum;
    const submitted = duplicateName;
    const result =
      modal === "delete"
        ? await albums.delete(inspected)
        : await albums.duplicate(inspected, submitted);
    if (result && modal !== "delete") clearSavedName(draftKey("copy", inspected.id), submitted);
    if (!alive || !modal) return;
    if (!result) {
      modalError = albums.error;
      albums.error = "";
      if (!albums.loadError)
        modalAlbum = albums.items.find((item) => item.id === inspected.id) ?? inspected;
    }
    if (result) {
      const deleting = modal === "delete";
      modal = undefined;
      onnavigate(deleting ? "/photos/albums" : `/photos/albums/${result.id}`);
    }
  }
</script>

{#snippet sourceSummary(source: PhotoAlbumItem)}
  <span>
    {source.name}{#if !albums?.loadError && source.included_count !== undefined}
      {" · "}{source.included_count.toLocaleString()}
      {source.included_count === 1 ? "photo" : "photos"}
    {/if}
  </span>
{/snippet}

<svelte:window
  onkeydown={escape}
  onkeydowncapture={(event) => {
    if ((culling || comparing) && (event.ctrlKey || event.metaKey || event.altKey))
      event.stopPropagation();
  }}
/>
<PhotoCullConfirmation bind:this={cullConfirmation} />
{#if culling && cull}
  <PhotoCull
    {cull}
    {photos}
    {cache}
    {onmetadatachanged}
    onfacephoto={(row) => (cullPhoto = row)}
    onclose={() => void closeReview()}
  />
{/if}
{#if comparing}
  <PhotoCompare ids={photos.compareIDs} {photos} {cache} onclose={() => void closeReview()} />
{/if}
{#snippet searchStatus()}
  <PhotoSearchStatus
    status={{
      fallback_reason: photos.fallbackReason,
      truncated: photos.truncated,
      coverage_incomplete: photos.coverageIncomplete,
    }}
    total={photos.total}
    located={mapMode}
  />
{/snippet}
{#snippet vaultReason()}Vault identity unavailable. Reload to retry.{/snippet}
<main
  class="photos-workspace"
  aria-label={albumID ? "Photo album" : "Photo library"}
  {@attach overlayScrollbars({ axis: "both" })}
>
  {#if mapMode && !tiles.tile_url}
    <EmptyState title="Maps are disabled" class="maps-disabled">
      <p>Pick a map provider to see photos by place. <a {...mapSettings}>Set up maps</a></p>
    </EmptyState>
  {:else}
    {#if mapMode}
      <div class="map-disclosure">
        {tiles.host} receives Docbank's IP address and viewed map areas.
      </div>
      {#if photos.started}
        <div class="map-controls">
          <span>{photos.total.toLocaleString()} located photo{photos.total === 1 ? "" : "s"}</span>
        </div>
      {/if}
      {@render searchStatus()}
      {#if photos.mapCapped}
        <p class="photo-search-limit" role="status">
          Showing the {photos.query.sort?.field === "relevance" ? "best" : "newest"}
          {photos.items.length.toLocaleString()} of {photos.total.toLocaleString()}
          located photos. Narrow your search to see the rest.
        </p>
      {/if}
      <div class="map-tabs">
        <Button
          size="sm"
          surface={mobileTab === "map" ? "solid" : "outline"}
          onclick={() => (mobileTab = "map")}
        >
          Map
        </Button><Button
          size="sm"
          surface={mobileTab === "photos" ? "solid" : "outline"}
          onclick={() => (mobileTab = "photos")}
        >
          Photos
        </Button>
      </div>
    {/if}
    {#if mapMode && photos.blocking}
      <div class="photo-loading" role="status">
        <Spinner size={14} />Loading located photos: {photos.items.length.toLocaleString()} of
        {Math.min(photos.total, mapPhotoLimit).toLocaleString()}
      </div>
    {/if}
    {#if mapMode && photos.error}
      <div class="photo-error" role="alert">
        <span>{photos.error}</span><Button size="sm" onclick={() => void retryNavigation()}>
          Retry
        </Button>
      </div>
    {/if}
    <div
      class:map-layout={mapMode}
      class:show-photos={mobileTab === "photos"}
      class="photo-layout"
      inert={!!photoID || culling || comparing}
    >
      {#snippet libraryGrid()}
        <div class="library-grid">
          <div class="photo-bar browser-toolbar">
            <div class="photo-crumbs">
              {#if searchable}
                <IconAction
                  size="sm"
                  tip="Filters"
                  tone={photos.filtersOpen ? "info" : "neutral"}
                  ariaLabel={
                    activeFilters
                      ? `Filters, ${activeFilters} active filter${activeFilters === 1 ? "" : "s"}`
                      : "Filters"
                  }
                  ariaExpanded={photos.filtersOpen}
                  ariaControls={filtersID}
                  onclick={() => photos.toggleFilters()}
                >
                  <SlidersHorizontalIcon size="14" aria-hidden="true" />
                  {#if activeFilters}<Chip size="xs" tone="info">{activeFilters}</Chip>{/if}
                </IconAction>
              {/if}
              {#if albumID}
                <button
                  type="button"
                  class="album-back"
                  onclick={() => onnavigate("/photos/albums")}
                >
                  Albums
                </button><span aria-hidden="true">›</span>
              {/if}
              {#if renaming && renameAlbum}
                <div class="album-rename">
                  {@render sourceSummary(renameAlbum)}<InlineRename
                    name={renameAlbum.name}
                    ariaLabel="Album name"
                    size="md"
                    onsave={rename}
                    onclose={() => (renaming = false)}
                    returnFocus={() =>
                      toolbar?.querySelector<HTMLElement>('[aria-label="More photo actions"]')
                    }
                  >
                    {#snippet actions({ name, saving, save, cancel })}
                      <Button
                        size="sm"
                        disabled={saving || albums?.busy || !name.trim()}
                        onclick={save}
                      >
                        Save
                      </Button><Button size="sm" disabled={saving} onclick={cancel}>Cancel</Button>
                    {/snippet}
                  </InlineRename>
                </div>
              {:else}
                <h1>
                  {mapMode ? "Photos in view" : albumID ? (album?.name ?? "Album") : title}
                </h1>
              {/if}
              {#if filtered}
                <Button
                  size="sm"
                  disabled={actionDisabled}
                  onclick={() => void photos.resetQuery()}
                >
                  Clear filters
                </Button>
              {/if}
              {#if
                photos.personFilter &&
                photos.query.filters.person_ids?.includes(photos.personFilter.id)
              }
                <span>Person: {photos.personFilter.name}</span>
              {/if}
              {#if filtered && albums}<PhotoSmartSet {photos} {albums} {onnavigate} />{/if}
              {#if cull?.progress}<span role="status">{cull.progress}</span>{/if}
              {#if cull?.error}<span role="alert">{cull.error}</span>{/if}
            </div>
            <div class="toolbar-actions" bind:this={toolbar}>
              {#if toolbarLead}{@render toolbarLead()}{/if}
              <span title={photoCount}>
                <span class="photo-count-value">{photoCount}</span>
              </span>
              {#if albumID}
                <SelectDropdown
                  title="Sort photos"
                  value={photos.query.sort?.field ?? "added_time"}
                  options={albumSortOptions}
                  onchange={(value) =>
                    void photos.setSort({
                      field: value as "added_time" | "capture_time" | "import_time",
                      direction: "desc",
                    })
                  }
                />
              {:else if searchable}
                <SelectDropdown
                  title="Sort photos"
                  disabled={actionDisabled || photos.query.mode !== "lexical"}
                  value={photos.query.sort?.field}
                  options={sortOptions}
                  onchange={(value) =>
                    void photos.setSort({
                      field: value as "capture_time" | "relevance",
                      direction: "desc",
                    })
                  }
                />
              {/if}
              {#if !narrow.current && (!albumID || photos.query.sort?.field === "capture_time")}
                <SelectDropdown
                  title="Group photos"
                  disabled={photos.query.sort?.field !== "capture_time"}
                  value={photos.grouping}
                  options={groupingOptions}
                  onchange={(value) =>
                    relayout(() => (photos.grouping = value as "months" | "sessions"))
                  }
                />
              {/if}
              {#if !narrow.current}
                <SelectDropdown
                  title="Grid density"
                  value={photos.density}
                  options={densityOptions}
                  onchange={(value) => relayout(() => photos.setDensity(value as Density))}
                />
              {/if}
              {#if album && albums}
                <IconAction
                  size="sm"
                  ariaLabel={album.starred ? "Unstar album" : "Star album"}
                  tip={album.starred ? "Unstar album" : "Star album"}
                  ariaPressed={album.starred}
                  disabled={albums.busy || renaming}
                  onclick={() => void albums!.update(album!, { starred: !album!.starred })}
                >
                  <StarIcon size="14" fill={album.starred ? "currentColor" : "none"} />
                </IconAction>
              {/if}
              {#if !mapMode && !photos.hidden}
                {#if cull?.capturing}
                  <Button size="sm" onclick={() => cull?.cancel()}>Cancel capture</Button>
                {/if}
                {#if !narrow.current}
                  <Button
                    size="sm"
                    disabled={cullDisabled}
                    title={vaultID ? undefined : "Vault identity unavailable. Reload to retry."}
                    onclick={() => void startCull()}
                  >
                    Cull
                  </Button>
                  {#if cull?.saved}
                    <Button
                      size="sm"
                      disabled={actionDisabled || cull.capturing}
                      onclick={() => void startCull(true)}
                    >
                      Resume cull
                    </Button>
                  {/if}
                {/if}
              {/if}
              {#if !mapMode && !photos.hidden && !albumID}
                <Button
                  size="sm"
                  tone="info"
                  surface="solid"
                  disabled={!onadd}
                  title={uploadChannelError || undefined}
                  label="Add photos"
                  onclick={onadd}
                >
                  <PlusIcon size="14" aria-hidden="true" />
                </Button>
              {/if}
              <Menu align="end">
                <MenuTrigger ariaLabel="More photo actions"><EllipsisIcon size="16" /></MenuTrigger>
                <MenuContent ariaLabel="More photo actions">
                  {#if narrow.current}
                    {#if !mapMode && !photos.hidden}
                      <MenuItem
                        disabled={cullDisabled}
                        trailing={vaultID ? undefined : vaultReason}
                        onselect={() => void startCull()}
                      >
                        Cull
                      </MenuItem>
                      {#if cull?.saved}
                        <MenuItem
                          disabled={actionDisabled || cull.capturing}
                          onselect={() => void startCull(true)}
                        >
                          Resume cull
                        </MenuItem>
                      {/if}
                    {/if}
                    {#if !albumID || photos.query.sort?.field === "capture_time"}
                      <MenuRadioGroup
                        ariaLabel="Group photos"
                        value={photos.grouping}
                        onchange={(value) =>
                          relayout(() => (photos.grouping = value as "months" | "sessions"))
                        }
                      >
                        {#each groupingOptions as option (option.value)}
                          <MenuRadioItem
                            value={option.value}
                            disabled={photos.query.sort?.field !== "capture_time"}
                          >
                            {option.label}
                          </MenuRadioItem>
                        {/each}
                      </MenuRadioGroup>
                    {/if}
                    <MenuRadioGroup
                      ariaLabel="Grid density"
                      value={photos.density}
                      onchange={(value) => relayout(() => photos.setDensity(value as Density))}
                    >
                      {#each densityOptions as option (option.value)}
                        <MenuRadioItem value={option.value}>
                          {option.label}
                        </MenuRadioItem>
                      {/each}
                    </MenuRadioGroup>
                    <MenuSeparator />
                  {/if}
                  {#if !mapMode}
                    <MenuItem
                      disabled={
                        actionDisabled ||
                        photos.rejectsLoading ||
                        !!photos.snapshotID ||
                        (photos.query.mode !== "lexical" && !photos.fallbackReason)
                      }
                      onselect={() => {
                        if (!editor.canChangeTarget()) return;
                        rejectsOpen = true;
                        void photos.previewRejects();
                      }}
                    >
                      Trash rejected photos
                    </MenuItem>
                    <MenuItem
                      disabled={
                        photos.blocking ||
                        photos.total === 0 ||
                        photos.total > maxPhotoExportMembers
                      }
                      onselect={() => exportPhotos()}
                    >
                      {photos.total > maxPhotoExportMembers
                        ? `Export all (limit ${maxPhotoExportMembers} photos)`
                        : photos.total === 1
                          ? "Export 1 photo"
                          : `Export all ${photos.total.toLocaleString()} photos`}
                    </MenuItem>
                  {/if}
                  <MenuItem
                    disabled={actionDisabled || albums?.busy}
                    onselect={() => void refreshView()}
                  >
                    Refresh previews
                  </MenuItem>
                  {#if album && albums}
                    <MenuItem disabled={albums.busy || renaming} onselect={beginRename}>
                      Rename album
                    </MenuItem>
                    <MenuItem
                      disabled={albums.busy || renaming}
                      onselect={() => openModal("duplicate")}
                    >
                      Duplicate album…
                    </MenuItem>
                    <MenuItem
                      tone="danger"
                      disabled={albums.busy || renaming}
                      onselect={() => openModal("delete")}
                    >
                      Delete album…
                    </MenuItem>
                  {/if}
                </MenuContent>
              </Menu>
              <IconAction
                size="sm"
                ariaLabel="Metadata"
                ariaPressed={metadataOpen}
                onclick={() => (metadataOpen = !metadataOpen)}
              >
                <InfoIcon size={16} />
              </IconAction>
            </div>
          </div>
          {#if photos.actionError && !onactionerror}<p role="alert">{photos.actionError}</p>{/if}
          {#if searchable}{@render searchStatus()}{/if}
          {#if albums && modal !== "duplicate"}<PhotoAlbumPending {albums} {onnavigate} />{/if}
          {#if albums?.error}<div class="photo-error" role="alert">{albums.error}</div>{/if}
          {#if albums?.notice}
            <div class="photo-notice" role="status">
              {albums.notice}{#if albums.noticeID}
                <a
                  href={webURL(`/photos/albums/${albums.noticeID}`)}
                  onclick={(event) => {
                    event.preventDefault();
                    onnavigate(`/photos/albums/${albums!.noticeID}`);
                  }}
                >
                  Open album
                </a>
              {/if}
            </div>
          {/if}
          {#if
            !photos.snapshotID &&
            (photos.query.mode === "lexical" || photos.fallbackReason) &&
            photos.query.sort?.field === "relevance" &&
            photos.total > photos.items.length
          }
            <p class="photo-search-limit">
              Showing the best 250 of {photos.total.toLocaleString()} matches.
              {photos.fallbackReason
                ? "Choose Metadata and sort by capture date to see all."
                : "Refine the search or sort by capture date to see all."}
            </p>
          {/if}
          {#if !mapMode && photos.error}
            <div class="photo-error" role="alert">
              <span>{photos.error}</span><Button
                size="sm"
                onclick={() => void photos.retry(preserve)}
              >
                {photos.refreshRequired ? "Refresh" : "Retry"}
              </Button>
            </div>
          {/if}
          <div class="photo-browser">
            {#if searchable && photos.filtersOpen}
              <div
                id={filtersID}
                class="photo-facets"
                {@attach overlayScrollbars({ axis: "both" })}
              >
                {#if photos.facetsLoading && !photos.facets.length}
                  <div class="photo-loading" role="status">
                    <Spinner size={14} />Loading counts…
                  </div>
                {/if}
                {#if photos.facetsError}
                  <div class="photo-error" role="alert">
                    <span>{photos.facetsError}</span>{#if photos.facetsRetryable}
                      <Button size="sm" onclick={() => void photos.retryFacets()}>
                        Retry counts
                      </Button>
                    {/if}
                  </div>
                {/if}
                <FacetSidebar
                  disabled={photos.blocking || photos.hiding || photos.trashing}
                  facets={photos.facets}
                  query={photos.query}
                  unit="photos"
                  onchange={(value) => void photos.setQuery(value)}
                />
              </div>
            {/if}
            <div class="photo-results" {@attach overlayScrollbars({ axis: "both" })}>
              {#if !photoID && editor.error}<Notice tone="error" message={editor.error} />{/if}
              {#if !photoID && editor.receiptID}
                <Notice
                  tone="success"
                  message={editor.undoState.summary}
                  actionLabel="Undo last photo edit"
                  onaction={() => void editor.undo(metadataRefresh)}
                />
              {/if}
              {#if !photoID && editor.notice}
                <Notice tone={editor.noticeTone} message={editor.notice} />
              {/if}
              {#if missingAlbum(albums, albumID) && modal !== "delete"}
                <EmptyState title="Album not found">
                  <Button onclick={() => onnavigate("/photos/albums")}>Back to albums</Button>
                </EmptyState>
              {:else}
                {#if shown.length || !mapMode}
                  {#key photos.query}
                    {#if selectedStack?.proposals?.length}
                      <div class="best-shots-review">
                        <Button
                          size="sm"
                          disabled={
                            editor.busy || editor.loading || editor.stackLoading || editor.conflict
                          }
                          onclick={() => void respondBestShots("accepted")}
                        >
                          Accept all
                        </Button>
                        <Button
                          size="sm"
                          disabled={
                            editor.busy || editor.loading || editor.stackLoading || editor.conflict
                          }
                          onclick={() => void respondBestShots("dismissed")}
                        >
                          Dismiss all
                        </Button>
                      </div>
                    {/if}
                    {#if photos.from && !mapMode}
                      <div class="photo-skipped">
                        <Notice
                          variant="inline"
                          message="Newer photos are skipped."
                          actionLabel="Show newer photos"
                          onaction={() => photos.showNewer(grid?.currentMonth() || photos.from)}
                        >
                          {#snippet icon()}<InfoIcon />{/snippet}
                        </Notice>
                      </div>
                    {/if}
                    <PhotoGrid
                      bind:this={grid}
                      bind:scrollTop={photos.scrollTop}
                      {groups}
                      changedFrom={grouped.changedFrom}
                      appendedFrom={photos.appendedFrom}
                      loadedItems={shown}
                      narrow={narrow.current}
                      timeline={mapMode ? undefined : photos.timeline}
                      timelineError={mapMode ? "" : photos.timelineError}
                      timelineLoading={!mapMode && photos.timelineLoading}
                      timelineDisabled={!photos.canJump}
                      timelineHint={
                        capturedNewest(photos.query.sort)
                          ? ""
                          : `Sort by ${searchable ? "Capture date" : "Captured"}, newest first.`
                      }
                      onretrytimeline={() => void photos.loadTimeline()}
                      onjump={
                        mapMode ? undefined : (month, hasMonth) => photos.jumpTo(month, hasMonth)
                      }
                      more={!mapMode && (!photos.started || !!photos.cursor)}
                      bind:seek={photos.seek}
                      expandedStacks={photos.expandedStacks}
                      onexpand={(id) => photos.toggleStack(id)}
                      targetRowHeight={ROW_HEIGHTS[photos.density]}
                      loading={photos.loading || photos.hiding || photos.trashing || !!photoID}
                      {cache}
                      hidden={photos.hidden}
                      onhidden={(id) => void setHidden(id)}
                      selectedIDs={photos.selectedIDs}
                      onselect={select}
                      onopen={(id, element) => open(id, element)}
                      oncheck={(id, checked, range) => photos.check(id, checked, range, orderedIDs)}
                      onloadmore={() => {
                        if (!mapMode) void photos.loadMore(preserve);
                      }}
                      ondragstart={
                        albums ? (id, event) => albums?.startDrag(id, event, photos) : undefined
                      }
                      ondragend={
                        albums
                          ? () => {
                              if (albums) albums.drag = undefined;
                            }
                          : undefined
                      }
                    />
                  {/key}
                {/if}
                {#if !shown.length && !(photos.blocking || photos.error)}
                  <EmptyState
                    title={
                      mapMode
                        ? photos.items.length
                          ? "No photos in this area"
                          : "No located photos"
                        : filtered
                          ? "No matching photos"
                          : photos.hidden
                            ? "No hidden photos"
                            : albumID
                              ? "This album is empty"
                              : "Your photo library is empty"
                    }
                    description={
                      mapMode
                        ? undefined
                        : filtered
                          ? "Clear a filter or try another search."
                          : photos.hidden
                            ? "Choose Hide from a photo's actions menu in Library."
                            : albumID
                              ? "Go to Library, select photos, then choose Add to album or press B."
                              : "Choose a folder or files with Add photos. Large camera cards on the daemon's own disk import faster with docbank photos import."
                    }
                  >
                    {#snippet icon()}<ImageIcon size="24" />{/snippet}
                    {#if !mapMode && !photos.hidden && !albumID && !filtered}
                      <Button
                        disabled={!onadd}
                        title={uploadChannelError || undefined}
                        onclick={onadd}
                      >
                        Add photos
                      </Button>
                    {/if}
                    {#if albumID}
                      <Button onclick={() => onnavigate("/photos")}>Go to Library</Button>
                    {/if}
                  </EmptyState>
                {/if}
              {/if}
              <div role="status">
                {#if !mapMode && photos.blocking}
                  <div class="photo-pill kit-popover-card">
                    <Spinner size={14} />Loading photos…
                  </div>
                {/if}
              </div>
              {#if !mapMode && photos.cursor && !photos.error}
                <div class="photo-loading">
                  {#if !photos.blocking}
                    <Button size="sm" onclick={() => void photos.loadMore(preserve)}>
                      Load more
                    </Button>
                  {/if}
                </div>
              {/if}
            </div>
            {#if metadataOpen && !photoID && (selectionCount || photos.allResults)}
              <PanelResizer
                name="photos"
                label="Resize photo details"
                bind:width={detailsWidth}
                min={240}
                max={560}
              />
              <aside
                class="grid-inspector"
                aria-label="Photo details"
                style:--details-width={
                  detailsWidth === undefined ? undefined : `min(${detailsWidth}px, 50vw)`
                }
                {@attach overlayScrollbars({ axis: "both" })}
              >
                {#if editCount || editor.dirty}
                  <PhotoInspector
                    {cache}
                    session={photos.session}
                    onauthfailure={photos.onauthfailure}
                    faces={inspectorFaces}
                    {onperson}
                    {editor}
                    {actionDisabled}
                    count={editCount}
                    name={inspected?.name}
                    mime={inspected && "media_type" in inspected ? inspected.media_type : undefined}
                    onedit={edit}
                    onresponse={suggestionRefresh}
                  />
                {/if}
                {#if !mapMode && photos.groupingIncomplete}
                  <Notice
                    tone="warning"
                    message="Some camera details are missing or outdated. Stacks can change once they update."
                  />
                {/if}
              </aside>
            {/if}
          </div>
          {#if !photoID}
            <SelectionDock
              exportDisabled={
                exportSelectionCount === 0 || exportSelectionCount > maxPhotoExportMembers
              }
              exportHelp={
                exportSelectionCount > maxPhotoExportMembers
                  ? `Select up to ${maxPhotoExportMembers} photos to export. Clear the selection to choose fewer photos.`
                  : ""
              }
              onexport={() => exportPhotos(true)}
              retainOpen={editor.dirty}
              context="photos"
              selectVisible={mapMode}
              outsideCount={outsideSelection}
              selectedCount={photos.selectedIDs.size}
              visibleDocumentCount={shown.length}
              loadedSelected={
                photos.selectsAll ||
                !shown.findLast((item) => !photos.selectedIDs.has(item.asset_id))
              }
              wholeQueryCount={photos.allResults && editor.count ? editor.count : photos.total}
              allResults={photos.allResults}
              onallresults={mapMode ? undefined : () => photos.selectAllResults()}
              onclear={() => photos.clearSelection()}
              onselectvisible={() => photos.selectLoaded(mapMode ? orderedIDs : undefined)}
              ontrash={() => {
                photos.trashError = "";
                trashOpen = true;
              }}
              trashDisabled={
                !photos.selectedIDs.size ||
                photos.trashing ||
                photos.hiding ||
                (!mapMode && (photos.blocking || (photos.allResults && !editor.targets.length)))
              }
            >
              {#snippet photoActions()}
                {#if !mapMode && !photos.hidden}
                  <Button
                    size="sm"
                    disabled={
                      selectionCount < 2 || selectionCount > maxComparePhotos || photos.allResults
                    }
                    title={`Select 2–${maxComparePhotos} photos to compare`}
                    onclick={compare}
                  >
                    Compare
                  </Button>{#if selectionCount > maxComparePhotos}
                    <span>Select 2–{maxComparePhotos} photos to compare.</span>
                  {/if}
                {/if}
                {#if selectedStack}
                  <Button
                    size="sm"
                    disabled={
                      photos.blocking ||
                      editor.busy ||
                      editor.loading ||
                      editor.stackLoading ||
                      editor.conflict
                    }
                    onclick={() => void decideStack("all")}
                  >
                    Keep all
                  </Button>
                  <Button
                    size="sm"
                    disabled={
                      photos.blocking ||
                      editor.busy ||
                      editor.loading ||
                      editor.stackLoading ||
                      editor.conflict
                    }
                    onclick={() => void decideStack("selected")}
                  >
                    Keep selected
                  </Button>
                  {#if photos.selectedIDs.size === 1}
                    <Button
                      size="sm"
                      disabled={
                        photos.blocking ||
                        editor.busy ||
                        editor.loading ||
                        editor.stackLoading ||
                        editor.conflict ||
                        !editor.canChooseStackRepresentative([...photos.selectedIDs][0]!)
                      }
                      onclick={() => void decideStack("representative")}
                    >
                      Choose representative
                    </Button>
                  {/if}
                  {#if editor.conflict}
                    <Button
                      size="sm"
                      disabled={photos.blocking || editor.busy || editor.loading}
                      onclick={() => void reloadStack()}
                    >
                      Reload stack
                    </Button>
                  {:else if editor.stackError}
                    <Button
                      size="sm"
                      disabled={editor.stackLoading}
                      onclick={() =>
                        void editor.prepareStack(selectedStack!.asset_ids, photos.hidden, true)
                      }
                    >
                      Retry
                    </Button>
                  {/if}
                  {#if editor.error}<span role="alert">{editor.error}</span>{/if}
                {/if}
                {#if albums}<PhotoAlbumPicker bind:this={picker} {photos} {albums} />{/if}
                {#if album && albums}
                  <Button
                    size="sm"
                    disabled={
                      !photos.selectedIDs.size ||
                      albums.busy ||
                      (!photos.allResults && photos.selectedIDs.size > 1000)
                    }
                    onclick={() => void remove()}
                  >
                    Remove from album
                  </Button><Button
                    size="sm"
                    disabled={albums.busy || photos.allResults || photos.selectedIDs.size !== 1}
                    onclick={() => void albums!.cover(album!, [...photos.selectedIDs][0])}
                  >
                    Use as cover
                  </Button>
                {/if}
              {/snippet}
            </SelectionDock>
          {/if}
        </div>
      {/snippet}
      {#if mapMode}
        {#await import("./PhotoMap.svelte") then { default: PhotoMap }}
          <div class="map-pane">
            <PhotoMap
              bind:this={map}
              items={photos.items as PhotoMapRow[]}
              appendedFrom={photos.appendedFrom}
              {tiles}
              session={photos.session}
              onauthfailure={photos.onauthfailure}
              view={photos.mapView}
              onopen={(id, element) => open(id, element)}
              onvisible={(rows) => {
                visible = rows;
              }}
              onview={(view) => {
                photos.mapView = view;
              }}
            />
          </div>
          {@render libraryGrid()}
        {:catch}
          <EmptyState title="Map couldn't load" description="Reload this page to try again." />
        {/await}
      {:else}
        {@render libraryGrid()}
      {/if}
    </div>
  {/if}
  {#if photoID}
    <PhotoLoupe
      faces={inspectorFaces}
      {onperson}
      bind:metadataOpen
      bind:detailsWidth
      {editor}
      {actionDisabled}
      onedit={edit}
      onundo={() => void editor.undo(metadataRefresh)}
      onresponse={suggestionRefresh}
      photo={current}
      error={detailError}
      note={membershipNote}
      reloading={detailLoading}
      {reloadRevision}
      onreload={() => (reload = { id: photoID })}
      onretry={retryNavigation}
      {photos}
      {cache}
      items={fromGrid ? ordered : []}
      canLoadMore={fromGrid && (!mapMode || photos.items.length < mapPhotoLimit) && !!photos.cursor}
      onmove={move}
      onchoose={(id) => editor.canChangeTarget() && onphotochange(id, "step")}
      onclose={() => {
        openIntent = "";
        onphotochange("", "close");
      }}
    />
  {/if}
</main>
{#if modal === "delete" && modalAlbum && albums}
  <ConfirmDialog
    open
    title="Delete album"
    message={`Delete "${modalAlbum.name}"? Its ${albums.loadError || modalAlbum.included_count === undefined ? "" : `${modalAlbum.included_count.toLocaleString()} `}photos stay in your library.`}
    error={modalError || undefined}
    confirmLabel="Delete album"
    busy={albums.busy}
    onconfirm={() => void confirm()}
    oncancel={() => (modal = undefined)}
  />
{:else if modal && modalAlbum && albums}
  <Modal
    title="Duplicate album"
    onclose={() => {
      if (!albums.busy) modal = undefined;
    }}
  >
    {@render sourceSummary(modalAlbum)}<TextInput
      ariaLabel="Copy name"
      bind:value={duplicateName}
      oninput={(value) => nameDrafts.set(copyKey(), value)}
    />
    {#if modalError}<p role="alert">{modalError}</p>{/if}
    <PhotoAlbumPending
      {albums}
      onnavigate={(path) => {
        modal = undefined;
        onnavigate(path);
      }}
    />
    <div class="modal-actions">
      <Button disabled={albums.busy} onclick={() => (modal = undefined)}>Cancel</Button><Button
        tone="info"
        disabled={albums.busy || !!albums.unconfirmed || !duplicateName.trim()}
        onclick={() => void confirm()}
      >
        Duplicate album
      </Button>
    </div>
  </Modal>
{/if}

{#if rejectsOpen}
  <PhotoRejectsModal
    {photos}
    onclose={() => {
      photos.cancelRejects();
      rejectsOpen = false;
    }}
    onmove={async () => {
      const source = photos;
      if (await source.trashRejects(preserve, () => ontrashed?.(source))) rejectsOpen = false;
    }}
  />
{/if}

<ConfirmDialog
  open={trashOpen}
  title="Move selected photos to trash?"
  message={`Move ${selectionCount} selected photo${selectionCount === 1 ? "" : "s"} and every RAW, image, video, and sidecar member to recoverable trash. Stored files and album membership stay intact.`}
  hint={
    outsideSelection
      ? `${outsideSelection} selected photo${outsideSelection === 1 ? " is" : "s are"} outside this view.`
      : undefined
  }
  error={
    photos.trashError ? `${photos.trashError} Failed photos remain selected for retry.` : undefined
  }
  confirmLabel="Move to trash"
  cancelLabel="Keep in Docbank"
  busyLabel="Moving…"
  busy={photos.trashing}
  confirmDisabled={selectionCount === 0}
  onconfirm={async () => {
    const source = photos;
    if (await source.trashSelected(preserve, () => ontrashed?.(source))) trashOpen = false;
  }}
  oncancel={() => (trashOpen = false)}
/>

<style>
  /* The hint and its link sit where the description would, in its muted style. */
  :global(.maps-disabled) :global(.kit-empty-state__actions) {
    margin-top: 0;
  }

  :global(.maps-disabled) p {
    margin: 0;
    max-width: 380px;
    color: var(--text-muted);
    font-size: var(--font-size-sm);
    line-height: 1.45;
    text-wrap: balance;
  }

  :global(.maps-disabled) a {
    color: var(--accent-blue);
    font-weight: var(--font-weight-medium);
    text-underline-offset: 0.2em;
  }

  .best-shots-review {
    display: flex;
    gap: var(--space-3);
    padding: var(--space-2) var(--space-4);
    background: var(--bg-inset);
  }
  .photo-layout {
    display: flex;
    flex: 1;
    min-height: 0;
  }
  .map-layout .map-pane {
    flex: 0 0 60%;
    min-width: 0;
  }
  .map-layout .library-grid {
    width: 40%;
  }
  .map-disclosure,
  .map-controls {
    padding: 8px 16px;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }
  .map-controls {
    display: flex;
    align-items: center;
    gap: 12px;
  }
  .map-tabs {
    display: none;
  }
  @media (max-width: 900px) {
    .map-tabs {
      display: flex;
      gap: 8px;
      padding: 8px;
    }
    .map-layout .map-pane {
      flex-basis: 100%;
    }
    .map-layout .library-grid {
      display: none;
      width: 100%;
    }
    .map-layout.show-photos .map-pane {
      display: none;
    }
    .map-layout.show-photos .library-grid {
      display: flex;
    }
  }
  .library-grid {
    min-width: 0;
    display: flex;
    flex-direction: column;
    flex: 1;
    min-height: 0;
  }
  .photos-workspace {
    position: relative;
    max-height: calc(100dvh - var(--header-height));
    display: flex;
    flex-direction: column;
    flex: 1;
    min-height: 0;
    overflow: hidden;
    background: var(--bg-surface);
  }
  .photo-search-limit {
    margin: 0;
    padding: var(--space-3) var(--space-5);
    color: var(--text-muted);
    font-size: var(--font-size-sm);
  }
  .photo-browser {
    display: flex;
    flex: 1;
    min-height: 0;
    overflow: hidden;
  }
  .photo-facets {
    display: flex;
    flex-direction: column;
    width: 230px;
    flex-shrink: 0;
    overflow: auto;
  }
  .photo-facets :global(.facets) {
    flex: 1;
  }
  .grid-inspector {
    width: var(--details-width, 320px);
    flex-shrink: 0;
    padding: 16px;
    overflow: auto;
  }
  .photo-results {
    position: relative;
    display: flex;
    flex-direction: column;
    flex: 1;
    min-width: 0;
    min-height: 0;
  }
  .photo-results > :global(.kit-empty-state) {
    position: absolute;
    top: 50%;
    transform: translateY(-50%);
  }
  @media (max-width: 640px) {
    .photo-crumbs {
      flex-basis: 100%;
    }
    .photo-bar .toolbar-actions {
      flex-basis: 100%;
      flex-wrap: wrap;
    }
    .photo-bar .toolbar-actions > :global(*) {
      flex-shrink: 0;
    }
    .photo-bar .toolbar-actions > span {
      white-space: nowrap;
    }
    .photos-workspace:has(.grid-inspector) {
      overflow: auto;
    }
    .photo-browser {
      flex-direction: column;
    }
    .photo-browser > :global(.panel-resizer) {
      display: none;
    }
    .photo-browser:has(.grid-inspector) {
      flex: none;
      overflow: visible;
    }
    .photo-browser:has(.grid-inspector) .photo-results {
      flex: none;
      height: 60dvh;
      overflow: auto;
    }
    .photo-facets {
      width: auto;
      max-height: 180px;
    }
    .grid-inspector {
      width: auto;
      min-height: 0;
      max-height: 50dvh;
      flex-shrink: 0;
    }
  }
  .photo-error {
    display: flex;
    align-items: center;
    gap: var(--space-3);
    padding: var(--space-3) var(--space-5);
    color: var(--text-primary);
    background: var(--bg-inset);
  }
  .photo-notice {
    display: flex;
    flex-wrap: wrap;
    gap: var(--space-3);
    padding: var(--space-2) var(--space-5);
    font-size: var(--font-size-sm);
  }
  .photo-notice a {
    color: var(--accent-blue);
  }
  .album-rename,
  .modal-actions {
    display: flex;
    gap: var(--space-4);
    align-items: center;
    flex-wrap: wrap;
  }
  .modal-actions {
    justify-content: flex-end;
    margin-top: var(--space-4);
  }
  .photo-loading,
  .photo-pill {
    flex-shrink: 0;
    display: flex;
    gap: var(--space-2);
    align-items: center;
    justify-content: center;
    padding: var(--space-2);
    color: var(--text-muted);
    font-size: var(--font-size-sm);
  }
  .photo-loading {
    height: 38px;
  }
  .photo-pill {
    position: absolute;
    left: 50%;
    bottom: var(--space-5);
    transform: translateX(-50%);
    border-radius: 999px;
    z-index: 4;
  }
  /* The notice floats over the grid so it never changes the grid's height or a screen's scroll. It sits
     above the loading pill. */
  .photo-skipped {
    position: absolute;
    left: 50%;
    bottom: calc(var(--space-5) + 48px);
    transform: translateX(-50%);
    z-index: 4;
    width: max-content;
    max-width: calc(100% - 2 * var(--space-5));
    border-radius: var(--radius-md);
    overflow: hidden;
    box-shadow: var(--shadow-lg);
  }
  .photo-bar {
    padding-left: var(--space-5);
    padding-right: var(--space-7);
  }
  .photo-bar {
    border-bottom: 1px solid var(--border-default);
  }
  /* The shared mobile rule hides toolbar counts; here the count stays visible. */
  .photo-bar .toolbar-actions > span {
    display: inline-flex;
  }
  .photo-count-value {
    flex-shrink: 0;
    font-size: var(--font-size-md);
  }
  .photo-bar .toolbar-actions :global(.kit-select-dropdown) {
    width: auto;
    min-width: 0;
  }
  .photo-crumbs {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: var(--space-4);
    min-width: 0;
    color: var(--text-muted);
  }
  /* On a phone the field moves to its own line rather than off the screen. */
  .album-rename :global(.kit-inline-rename) {
    flex: 0 1 auto;
  }
  .album-rename :global(.kit-inline-rename__row) {
    flex-wrap: wrap;
  }
  .album-rename :global(.kit-text-input) {
    width: 180px;
  }
  .photo-crumbs h1 {
    margin: 0;
    font-size: var(--font-size-xl);
    font-weight: 600;
    color: var(--text-primary);
  }

  .album-back {
    border: 0;
    padding: 0;
    background: transparent;
    color: var(--accent-blue);
    font-size: var(--font-size-xs);
    cursor: pointer;
  }
</style>
