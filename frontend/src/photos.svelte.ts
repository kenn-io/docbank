import { SvelteSet } from "svelte/reactivity";
import { Setting } from "@kenn-io/kit-ui";
import { patchPhotoRows, photoRows, photoStacksChanged, type PhotoBrowseRow } from "./photoRows.js";
import { sha256 } from "@noble/hashes/sha2.js";
import { bytesToHex, utf8ToBytes } from "@noble/hashes/utils.js";
import { isFilterSet, photoSearchSort, rankedOrder } from "./photoSearch.js";
import { getSavedQuery, type SavedQuery } from "./savedQueries.js";
import {
  getPhotoSettings,
  setPhotoSettings,
  getNode,
  hidePhotoAsset,
  unhidePhotoAsset,
  preparePhotoPreview,
  listPhotoAssets,
  trashPhotoAsset,
  preflightPhotoRejects,
  movePhotoRejects,
  type PhotoRejectsPreflight,
  type PhotoAuthoredPatch,
  type PhotoAuthoredReceipt,
  type PhotoPreviewSlot,
  type PhotoMapRow,
  type SavedQueryV1Schema,
  type PhotoAlbumMembersRequest,
  type SavedQueryRunResult,
} from "./generated/docbank.js";
import { readVerifiedPreview } from "./download.js";
import { selectedSourceFromNode } from "./selectedSource.js";
import { APIError } from "./api-transport.js";
import { settleReads, type PhotoChange } from "./photoEvents.js";
import { randomUUID } from "./crypto.js";
import { ROW_HEIGHTS, type Density } from "./photoGrid.js";
import {
  clearSelection,
  reconcileIDSelection,
  toggleIDSelection,
  type SelectionState,
} from "./selection.js";
import { fetchPhotoTimeline, type SnapshotPage } from "./snapshots.js";
import {
  parseQuery,
  canonicalQuery,
  uuidV4Pattern,
  type Query,
  type QueryFilters,
  type QuerySort,
} from "./query.js";
import { timelineProblem, type CaptureDayFacet } from "./photoTimeline.js";
import { PhotoAuthoredEditor, type PhotoUndoState } from "./photoAuthored.svelte.js";
import type { HiddenAccess } from "./hiddenAccess.svelte.js";
import type { PhotoCull } from "./photoCullState.svelte.js";
import { fittedPhotoView, type PhotoView } from "./photoView.js";
import { PhotoFaces } from "./photoFaces.svelte.js";
import { mapPhotoLimit } from "./photoMapLimit.js";

export { mapPhotoLimit } from "./photoMapLimit.js";

export const maxComparePhotos = 8;
export const photoQuery = parseQuery(
  '{"syntax":"simple","sort":{"field":"capture_time","direction":"desc"}}',
);
// QueryV1 accepts at most 64 asset IDs per request.
export function lookupPhotoRows(
  session: string,
  ids: string[],
  signal?: AbortSignal,
  hidden?: boolean,
): Promise<PhotoBrowseRow[]>;
export function lookupPhotoRows<Row extends { asset_id: string }>(
  session: string,
  ids: string[],
  signal: AbortSignal | undefined,
  hidden: boolean,
  read: (batch: string[], signal: AbortSignal) => Promise<{ items: Row[] }>,
): Promise<Row[]>;
export async function lookupPhotoRows(
  session: string,
  ids: string[],
  signal?: AbortSignal,
  hidden = false,
  read?: (batch: string[], signal: AbortSignal) => Promise<{ items: { asset_id: string }[] }>,
): Promise<{ asset_id: string }[]> {
  const controller = new AbortController();
  signal = signal ? AbortSignal.any([signal, controller.signal]) : controller.signal;
  const rows: { asset_id: string }[] = [];
  let offset = 0;
  try {
    await Promise.all(
      Array.from({ length: Math.min(4, Math.ceil(ids.length / 64)) }, async () => {
        while (offset < ids.length) {
          signal?.throwIfAborted();
          const batch = ids.slice(offset, (offset += 64));
          let items: { asset_id: string }[];
          if (read) items = (await read(batch, signal!)).items;
          else {
            const page = await listPhotoAssets(
              {
                query: { ...photoQuery, filters: { ...photoQuery.filters, asset_ids: batch } },
                page_size: 250,
                hidden,
              },
              { session, signal },
            );
            items = page.items;
          }
          signal?.throwIfAborted();
          rows.push(...items);
        }
      }),
    );
  } catch (cause) {
    controller.abort();
    throw cause;
  }
  const byID = new Map(rows.map((row) => [row.asset_id, row]));
  return ids.flatMap((id) => (byID.has(id) ? [byID.get(id)!] : []));
}
const mapPageLimit = 20;
const photoFacets = ["camera", "lens", "location", "set", "rating", "flag", "label"] as const;
// Year also exposes capture ranges retained by saved searches.
export const datedPhotoFacets = [...photoFacets, "year"] as const;
// One move can audit-trash up to 1,000 files in a single writer transaction.
const photoRejectsTimeout = 300_000;
const densityKey = "docbank.photos.density";
const smartSetStorageKey = (session: string) =>
  `docbank.photos.smart-set.${bytesToHex(sha256(utf8ToBytes(session)))}`;
const smartSetSetting = (session: string) =>
  new Setting<string | undefined>(smartSetStorageKey(session), undefined, {
    parse: (value) => (uuidV4Pattern.test(value) ? value : undefined),
  });
const densitySetting = () =>
  new Setting<Density>(densityKey, "comfortable", {
    parse: (value) => (Object.hasOwn(ROW_HEIGHTS, value) ? (value as Density) : undefined),
  });
// Search text and these filters can change the listed photos after metadata edits.
const authoredFilters = [
  "rating_min",
  "rating_max",
  "flags",
  "labels",
  "tag_ids",
  "exclude_tag_ids",
  "no_tags",
  "modified_after",
  "modified_before",
] as const satisfies readonly (keyof QueryFilters)[];

export function loadDensity(): Density {
  return densitySetting().value;
}

// Stacks need a supported sort and more than one possible asset.
const canStack = (query: Query) =>
  query.filters.asset_ids?.length !== 1 && ["capture_time", "relevance"].includes(query.sort.field);

// A failed refresh must leave survivors visible even if their representative was removed.
const withoutRow = (items: PhotoRow[], id: string) =>
  items
    .filter((item) => item.asset_id !== id)
    .map((item) =>
      "stack" in item && item.stack?.asset_ids.includes(id) ? { ...item, stack: undefined } : item,
    );

type Captured = { capture_time?: string | null; capture_time_timezone?: string | null };
const zoned = (row: Captured) => ["utc", "offset"].includes(row.capture_time_timezone ?? "");
// Zoned times compare as instants and zoneless ones as civil times; mixed or missing times are unknown.
const capturedAfter = (row: Captured, other?: Captured) =>
  !!row.capture_time &&
  !!other?.capture_time &&
  (zoned(row) && zoned(other)
    ? Date.parse(row.capture_time) > Date.parse(other.capture_time)
    : !zoned(row) &&
      !zoned(other) &&
      Date.parse(`${row.capture_time}Z`) > Date.parse(`${other.capture_time}Z`));

let density = $state<Density>(loadDensity());

export interface MapView {
  lat: number;
  lng: number;
  zoom: number;
}
export interface PhotoReturn {
  contextID: string;
  assetID: string;
  control: "image" | "open" | "check" | "marker";
  scrollTop: number;
}

export type PhotoRow = PhotoBrowseRow | PhotoMapRow;

type PhotoTarget = Pick<PhotoBrowseRow, "asset_id" | "revision">;
interface PhotosOptions {
  projection?: "map" | undefined;
  undoState?: PhotoUndoState | undefined;
  hiddenAccess?: HiddenAccess | undefined;
}

export const capturedNewest = (sort?: QuerySort) =>
  sort?.field === "capture_time" && sort.direction === "desc";

export class Photos {
  readonly authored: PhotoAuthoredEditor;
  cullEditor = $state.raw<PhotoAuthoredEditor>();
  readonly faceEditor: PhotoFaces;
  faceAssetID = "";
  cull?: PhotoCull;
  cullVaultID = "";
  culling = $state(false);
  comparing = $state(false);
  compareIDs = $state.raw<string[]>([]);
  compareView = $state<PhotoView>({ ...fittedPhotoView });
  compareCrop = $state<PhotoView>();
  editScopeRevision = $state(0);
  private changeEditScope() {
    if (!this.authored.canChangeTarget()) return false;
    this.editScopeRevision++;
    this.authored.reset();
    return true;
  }
  readonly contextID = randomUUID();
  viewerReturn = $state.raw<PhotoReturn>();
  smartSet = $state.raw<SavedQuery>();
  frozen = $state.raw<SavedQueryRunResult>();
  frozenExpired = $state(false);
  private frozenIdentity = "";
  private frozenRevision = "";
  private frozenTimer: ReturnType<typeof setTimeout> | undefined;
  private smartSetRecoveryGeneration = 0;

  get savedPhotoQuery() {
    return parseQuery(
      canonicalQuery({
        ...this.query,
        filters: {
          ...this.query.filters,
          kinds: this.query.filters.kinds?.length ? this.query.filters.kinds : ["photo", "video"],
        },
        sort: ["capture_time", "import_time", "added_time", "relevance"].includes(
          this.query.sort.field,
        )
          ? { field: "name", direction: "asc" }
          : this.query.sort,
      }),
    );
  }
  private smartIdentity(value = this.savedPhotoQuery) {
    return canonicalQuery({ ...value, sort: { field: "name", direction: "asc" } });
  }
  get matchingSmartSet() {
    return this.smartSet?.kind === "query" &&
      this.smartIdentity(this.smartSet.payload) === this.smartIdentity()
      ? this.smartSet
      : undefined;
  }
  rememberSmartSet(saved: SavedQuery) {
    this.smartSetRecoveryGeneration++;
    this.smartSet = saved;
    smartSetSetting(this.session).set(saved.id);
  }
  async recoverSmartSet(rethrow = false) {
    if (this.hidden || this.withoutCounts) return;
    const id = this.smartSet?.id ?? smartSetSetting(this.session).value;
    if (!id) return;
    const recovering = !this.smartSet;
    const generation = ++this.smartSetRecoveryGeneration;
    const current = () =>
      !this.disposed &&
      generation === this.smartSetRecoveryGeneration &&
      (!this.smartSet || this.smartSet.id === id);
    try {
      const saved = await getSavedQuery(this.session, id);
      if (!current() || (this.smartSet?.id === id && saved.revision < this.smartSet.revision))
        return;
      if (
        recovering &&
        (saved.kind !== "query" || this.smartIdentity(saved.payload) !== this.smartIdentity())
      ) {
        const setting = smartSetSetting(this.session);
        if (setting.value === id) setting.reset();
        return;
      }
      this.smartSet = saved;
      this.reconcileFrozen();
    } catch (cause) {
      if (!current()) return;
      if (cause instanceof APIError && cause.status === 404) {
        this.smartSetRecoveryGeneration++;
        this.smartSet = undefined;
        this.clearFrozen();
        const setting = smartSetSetting(this.session);
        if (setting.value === id) setting.reset();
      } else if (!this.authFailure(cause) && rethrow) throw cause;
    }
  }
  openSmartSet(saved: SavedQuery) {
    if (saved.kind !== "query" || this.disposed || this.hiding || this.trashing) return false;
    const applied = this.setQuery({ ...saved.payload, sort: photoSearchSort(saved.payload) });
    if (!applied) return false;
    this.rememberSmartSet(saved);
    return true;
  }
  clearFrozen() {
    clearTimeout(this.frozenTimer);
    this.frozen = undefined;
    this.frozenExpired = false;
  }
  expireFrozen() {
    this.clearFrozen();
    this.frozenExpired = true;
  }
  reconcileFrozen() {
    if (this.frozen && Date.parse(this.frozen.run.expires_at) <= Date.now()) {
      this.expireFrozen();
      return;
    }
    if (
      (this.frozen || this.frozenExpired) &&
      (this.frozenIdentity !== this.smartIdentity() ||
        this.frozenRevision !== `${this.smartSet?.id}:${this.smartSet?.revision}`)
    )
      this.clearFrozen();
  }
  setFrozen(result: SavedQueryRunResult) {
    this.clearFrozen();
    this.frozenIdentity = this.smartIdentity();
    this.frozenRevision = `${this.smartSet?.id}:${this.smartSet?.revision}`;
    this.frozen = result;
    this.frozenTimer = setTimeout(
      () => this.expireFrozen(),
      Math.max(0, Date.parse(result.run.expires_at) - Date.now()),
    );
  }
  snapshotID = $state("");
  fallbackReason = $state("");
  truncated = $state(false);
  coverageIncomplete = $state(false);
  query = $state.raw<Query>(photoQuery);
  // The active jump's month stays pending while pages load. Clearing it cancels the jump.
  seek = $state("");
  from = $state("");
  private pendingJump = $state.raw<{
    items: PhotoRow[];
    total: number;
    cursor?: string;
    started: boolean;
    from: string;
    scrollTop: number;
    selection: SelectionState<string>;
    allResults: boolean;
    grouping: "months" | "sessions";
  }>();
  get displayItems() {
    return this.pendingJump?.items ?? this.items;
  }
  get jumping() {
    return !!this.pendingJump;
  }
  personFilter = $state<{ id: string; name: string }>();
  // queryResets counts accepted resetQuery calls; the search box remounts on it.
  queryResets = $state(0);
  timeline = $state<CaptureDayFacet | undefined>();
  timelineLoading = $state(false);
  timelineError = $state("");
  private timelineController = new AbortController();
  facets = $state<SnapshotPage["facets"]>([]);
  relevanceAvailable = $state(false);
  facetsLoading = $state(false);
  facetsError = $state("");
  facetsRetryable = $state(true);
  // Only the Filters panel shows counts, so they load while it is open.
  filtersOpen = $state(false);
  private rows = $state.raw<PhotoRow[]>([]);
  private rowsByID = new Map<string, PhotoRow>();
  appendedFrom = $state.raw<PhotoRow[] | undefined>();
  get items() {
    return this.rows;
  }
  set items(value: PhotoRow[]) {
    this.appendedFrom = undefined;
    this.rowsByID = new Map(value.map((row) => [row.asset_id, row]));
    this.rows = value;
  }
  rowByID(id: string) {
    // Track replacements and appends through the published rows.
    void this.rows;
    return this.rowsByID.get(id);
  }
  burstGapSeconds = $state(2);
  groupingIncomplete = $state(false);
  expandedStacks = $state<ReadonlySet<string>>(new Set());
  total = $state(0);
  private countStale = false;
  cursor = $state<string | undefined>();
  get mapCapped() {
    return (
      this.projection === "map" &&
      (this.items.length >= mapPhotoLimit || (!this.loading && !this.cursor)) &&
      this.total > this.items.length
    );
  }
  #loading = $state(false);
  private idle: (() => void)[] = [];
  get loading() {
    return this.#loading;
  }
  set loading(value: boolean) {
    this.#loading = value;
    if (!value) for (const resolve of this.idle.splice(0)) resolve();
  }
  /** A live refresh of a list that stays usable: edits and navigation do not wait for it. */
  backgroundRefresh = $state(false);
  /** Loading that blocks controls, which a background refresh does not. */
  get blocking() {
    return this.loading && !this.backgroundRefresh;
  }
  trashing = $state(false);
  rejects = $state<PhotoRejectsPreflight>();
  rejectsLoading = $state(false);
  rejectsSelectionLimit = $state(0);
  rejectsError = $state("");
  rejectsSelected = $state(false);
  hiding = $state(false);
  actionError = $state("");
  trashError = $state("");
  trashTargets = $state<PhotoTarget[]>([]);
  error = $state("");
  private refusedQueryError = "";
  scrollTop = $state(0);
  // Map remounts after every access check, so its position lives with the list, like scrollTop.
  mapView: MapView | undefined;
  grouping = $state<"months" | "sessions">("months");
  // The grouping a refresh is fetching; it replaces grouping when the rows arrive.
  private regrouping: "months" | "sessions" | undefined;
  get density() {
    return density;
  }
  selection = $state<SelectionState<string>>(clearSelection<string>());
  allResults = $state(false);
  started = $state(false);
  private expired = false;
  get refreshRequired() {
    return this.expired && this.query.mode !== "lexical";
  }
  private replacement: "refresh" | "expiry" | undefined;
  staged:
    | {
        candidate: Map<string, PhotoRow>;
        cursor?: string;
        total: number;
        relevanceAvailable: boolean;
        snapshotID: string;
        fallbackReason: string;
        truncated: boolean;
        coverageIncomplete: boolean;
        complete: boolean;
        pages: number;
      }
    | undefined;
  private readonly lifetime = new AbortController();
  private controller = new AbortController();
  private facetsController = new AbortController();
  private needsFacets = true;
  private rejectsController = new AbortController();
  private disposed = false;

  // Album views and Map show no filter counts, so those stores never request them.
  private readonly withoutCounts: boolean;

  readonly projection?: "map" | undefined;
  readonly hiddenAccess?: HiddenAccess | undefined;
  constructor(
    readonly session: string,
    readonly onauthfailure: (cause: unknown) => void,
    readonly hidden = false,
    query: Query = photoQuery,
    { projection, undoState, hiddenAccess }: PhotosOptions = {},
  ) {
    this.projection = projection;
    this.hiddenAccess = hiddenAccess;
    this.faceEditor = new PhotoFaces(session, onauthfailure, hidden, undefined, hiddenAccess);
    this.authored = new PhotoAuthoredEditor(
      session,
      (cause) => {
        this.authFailure(cause);
      },
      undoState,
      hidden ? hiddenAccess : undefined,
      () => !!this.faceEditor?.busy,
    );
    this.query = rankedOrder(query);
    this.withoutCounts = Boolean(query.filters?.set_ids?.length) || this.projection === "map";
  }

  // refusesChange says whether the view's query must stay, and asks the editor to explain why.
  private refusesChange(checkEditor = true) {
    return (
      this.disposed ||
      this.hiding ||
      this.trashing ||
      (checkEditor && !this.authored.canChangeTarget())
    );
  }

  get canJump() {
    return !this.refusesChange(false) && capturedNewest(this.query.sort);
  }

  jumpTo(month: string, hasMonth: boolean) {
    const shownFrom = this.pendingJump?.from ?? this.from;
    if (hasMonth && (!shownFrom || month < shownFrom)) {
      this.cancelJump();
      this.seek = month;
      return;
    }
    if (this.refusesChange()) return false;
    this.holdView();
    const newest = this.timeline?.values.reduce(
      (latest, day) => (day.key.slice(0, 7) > latest ? day.key.slice(0, 7) : latest),
      "",
    );
    this.from = month === newest ? "" : month;
    this.seek = month;
    return this.restart();
  }

  // Regrouping a jumped view re-reads the loaded rows from the same month; a refusal or failure keeps the old grouping.
  async setGrouping(
    value: "months" | "sessions",
    preserve?: () => (() => Promise<void>) | undefined,
  ) {
    if (value === this.grouping || (this.from && this.refusesChange())) return;
    if (this.from && !this.pendingJump) {
      this.regrouping = value;
      await this.refresh(preserve);
      // A refresh that interrupted this one carries the grouping on.
      if (!this.loading) this.regrouping = undefined;
      return;
    }
    const restore = this.from ? undefined : preserve?.();
    this.grouping = value;
    if (this.from) await this.jumpTo(this.from, false);
    else await restore?.();
  }

  private holdView() {
    this.resolveTargets(this.selectedIDs);
    this.pendingJump ??= {
      items: this.items,
      total: this.total,
      cursor: this.cursor,
      started: this.started,
      from: this.from,
      scrollTop: this.scrollTop,
      selection: this.selection,
      allResults: this.allResults,
      grouping: this.grouping,
    };
  }

  cancelJump() {
    const previous = this.pendingJump;
    if (!previous) return;
    this.pendingJump = undefined;
    this.controller.abort();
    this.controller = new AbortController();
    this.loading = false;
    this.backgroundRefresh = false;
    this.replacement = undefined;
    this.staged = undefined;
    this.items = previous.items;
    this.total = previous.total;
    this.cursor = previous.cursor;
    this.started = previous.started;
    this.from = previous.from;
    this.scrollTop = previous.scrollTop;
    this.selection = previous.selection;
    this.allResults = previous.allResults;
    this.grouping = previous.grouping;
    this.seek = "";
    this.error = "";
  }

  showNewer(month: string) {
    if (this.refusesChange()) return;
    this.holdView();
    this.seek = month || this.from;
    this.from = "";
    return this.restart();
  }

  setSort(sort: QuerySort) {
    if (sort.field === "relevance" && !this.relevanceAvailable) return;
    if (this.refusesChange()) return;
    this.seek = "";
    if (rankedOrder({ ...this.query, sort }).sort !== sort) return;
    this.query = { ...this.query, sort };
    this.pendingJump = undefined;
    this.from = "";
    this.clearSelection();
    return this.restart();
  }

  private restart() {
    this.controller.abort();
    this.controller = new AbortController();
    this.loading = false;
    this.backgroundRefresh = false;
    this.staged = undefined;
    this.items = [];
    this.total = 0;
    this.cursor = undefined;
    this.scrollTop = 0;
    this.started = false;
    this.expired = false;
    this.replacement = undefined;
    this.error = "";
    return this.loadMore();
  }

  async moveGroup(
    ids: string[],
    direction: -1 | 1,
    preserve?: () => (() => Promise<void>) | undefined,
  ): Promise<
    | { status: "moved"; ids: string[] }
    | { status: "boundary" }
    | { status: "failed"; error: string }
  > {
    if (this.disposed || this.blocking) return { status: "boundary" };
    const missingMember =
      "A compared photo is no longer in this query. Exit compare and select photos again.";
    while (!this.disposed) {
      const order = this.items.map((item) => item.asset_id);
      const positions = ids.map((id) => order.indexOf(id));
      if (positions.every((index) => index >= 0)) {
        if (positions.some((index) => index + direction < 0)) return { status: "boundary" };
        if (positions.every((index) => index + direction < order.length))
          return { status: "moved", ids: positions.map((index) => order[index + direction]!) };
      }
      if (this.error) {
        await this.retry(preserve);
        if (this.error) return { status: "failed", error: this.error };
        continue;
      }
      if (!this.cursor)
        return positions.some((index) => index < 0)
          ? {
              status: "failed",
              error: missingMember,
            }
          : { status: "boundary" };
      // A live replacement in flight settles first, so its continuation is the one to load.
      if (this.loading) {
        await new Promise<void>((resolve) => this.idle.push(resolve));
        continue;
      }
      const cursor = this.cursor;
      await this.loadMore(preserve);
      if (this.error) return { status: "failed", error: this.error };
      if (this.cursor === cursor && this.items.length === order.length)
        return {
          status: "failed",
          error: positions.some((index) => index < 0)
            ? missingMember
            : "Could not load more photos. Retry navigation.",
        };
    }
    return { status: "boundary" };
  }

  authHandled(cause: unknown) {
    return (
      cause instanceof APIError && (cause.status === 401 || (this.hidden && cause.status === 403))
    );
  }

  private authFailure(cause: unknown) {
    const expired = this.authHandled(cause);
    if (expired) this.onauthfailure(cause);
    return expired;
  }

  selectedIDs = $derived.by(() =>
    !this.authored.inspectedID && this.authored.targets.length
      ? new Set(this.authored.targets.map((target) => target.asset_id))
      : this.selection.selectedIDs,
  );

  private captureSelection() {
    const selectedIDs = this.selectedIDs;
    this.resolveTargets(selectedIDs);
    this.selection = { selectedIDs: new Set(selectedIDs), anchorID: this.selection.anchorID };
  }

  scope(): PhotoAlbumMembersRequest {
    if (!this.authored.inspectedID && this.authored.targets.length)
      return { asset_ids: [...this.selectedIDs] };
    if (this.allResults) {
      if (this.snapshotID) return { asset_ids: [...this.selection.selectedIDs] };
      return { query: { ...structuredClone(this.query), mode: "lexical" } };
    }
    return { asset_ids: [...this.selection.selectedIDs] };
  }

  async lookupMany(ids: string[], signal: AbortSignal) {
    try {
      return await lookupPhotoRows(this.session, ids, signal, this.hidden);
    } catch (cause) {
      if (!signal.aborted) this.authFailure(cause);
      throw cause;
    }
  }

  async lookup(assetID: string, signal: AbortSignal): Promise<PhotoBrowseRow> {
    try {
      const [row] = await lookupPhotoRows(this.session, [assetID], signal, this.hidden);
      if (!row) throw new APIError("This photo is no longer in this view.", 404, "not_found");
      return row;
    } catch (cause) {
      if (!signal.aborted) this.authFailure(cause);
      throw cause;
    }
  }

  async detail(row: PhotoRow, signal: AbortSignal): Promise<PhotoBrowseRow> {
    return "content_version_id" in row ? row : this.lookup(row.asset_id, signal);
  }

  async reload(assetID: string, signal: AbortSignal): Promise<PhotoBrowseRow> {
    const query = this.query;
    try {
      if (query.filters.asset_ids && !query.filters.asset_ids.includes(assetID))
        throw new APIError("This photo is no longer in this view.", 404, "not_found");
      const row = (
        await this.page(this.membershipQuery(query, [assetID]), signal).catch((cause) => {
          if (!signal.aborted) this.authFailure(cause);
          throw cause;
        })
      ).items[0];
      if (!row) throw new APIError("This photo is no longer in this view.", 404, "not_found");
      signal.throwIfAborted();
      if (!this.disposed && this.query === query) {
        this.cancelPending(true);
        this.items = this.items.map((item) => (item.asset_id === assetID ? row : item));
        this.trashTargets = this.trashTargets.map((item) =>
          item.asset_id === assetID ? row : item,
        );
        void this.resume();
      }
      return await this.detail(row, signal);
    } catch (cause) {
      if (
        !signal.aborted &&
        !this.disposed &&
        this.query === query &&
        cause instanceof APIError &&
        cause.status === 404
      ) {
        this.cancelPending(true);
        if (
          this.items.some((item) => item.asset_id === assetID) ||
          this.trashTargets.some((item) => item.asset_id === assetID)
        )
          this.removeTarget(assetID);
        void this.resume();
        return this.lookup(assetID, signal);
      }
      throw cause;
    }
  }

  private async page(
    query: Query,
    signal: AbortSignal,
    cursor?: string,
    snapshotID = cursor ? this.snapshotID : "",
    fallbackReason = this.fallbackReason,
    jumpMonth = "",
  ) {
    if (fallbackReason && !snapshotID) query = { ...query, mode: "lexical" };
    const page = await listPhotoAssets(
      {
        query,
        projection: this.projection,
        stacks: !this.projection && canStack(query),
        hidden: this.hidden,
        facets: [],
        page_size: this.projection ? 1000 : 250,
        ...(cursor ? { cursor } : {}),
        ...(!cursor && jumpMonth
          ? { jump_month: jumpMonth, jump_grouping: this.regrouping ?? this.grouping }
          : {}),
        ...(snapshotID ? { snapshot_id: snapshotID } : {}),
      },
      { session: this.session, signal },
    );
    signal.throwIfAborted();
    if (page.burst_gap_seconds) this.burstGapSeconds = page.burst_gap_seconds;
    this.groupingIncomplete = !!page.grouping_incomplete;
    return {
      ...page,
      fallback_reason: page.fallback_reason ?? (fallbackReason || undefined),
      items: this.projection ? (page.map_items ?? []) : photoRows(page),
    };
  }

  async preview(
    photo: PhotoBrowseRow,
    size: "fit" | "large",
    signal: AbortSignal,
  ): Promise<PhotoPreviewSlot> {
    if (photo.previews[size].state !== "missing") return photo.previews[size];
    try {
      const slot = await preparePhotoPreview(
        photo.asset_id,
        { content_version_id: photo.content_version_id, size, hidden: this.hidden },
        { session: this.session, signal },
      );
      signal.throwIfAborted();
      photo.previews[size] = slot;
      return slot;
    } catch (cause) {
      if (!signal.aborted) this.authFailure(cause);
      throw cause;
    }
  }

  async original(photo: PhotoBrowseRow, signal: AbortSignal): Promise<string> {
    const conflict = () =>
      new APIError(
        "The photo changed. Reload this photo before viewing its original.",
        409,
        "photo_display_changed",
      );
    const check = async () => {
      signal.throwIfAborted();
      const current = await this.lookup(photo.asset_id, signal).catch((cause) => {
        if (cause instanceof APIError && cause.status === 404) throw conflict();
        throw cause;
      });
      if (
        current.display_file_id !== photo.display_file_id ||
        current.node_id !== photo.node_id ||
        current.content_version_id !== photo.content_version_id
      )
        throw conflict();
    };
    await check();
    let objectURL: string;
    try {
      const node = await getNode(photo.node_id, { session: this.session, signal });
      if (node.current_version_id !== photo.content_version_id) throw conflict();
      const result = await readVerifiedPreview(
        this.session,
        selectedSourceFromNode(node, photo.name),
        node.revision,
        signal,
        () => {},
      );
      if (result.kind !== "image") throw new Error("This original cannot be viewed as an image.");
      objectURL = result.url;
    } catch (cause) {
      if (!signal.aborted) this.authFailure(cause);
      throw cause;
    }
    try {
      await check();
      signal.throwIfAborted();
      return objectURL;
    } catch (cause) {
      URL.revokeObjectURL(objectURL);
      throw cause;
    }
  }

  // setQuery replaces the search, filter, or album scope. It clears the pending jump
  // and the timeline counts, which describe the previous scope.
  setQuery(query: Query, onrejected?: (cause: unknown) => void) {
    if (this.refusesChange()) return;
    this.cancelPending();
    let next: Query;
    try {
      next = rankedOrder(parseQuery(canonicalQuery(query)));
    } catch (cause) {
      this.error = cause instanceof Error ? cause.message : String(cause);
      this.refusedQueryError = this.error;
      onrejected?.(cause);
      return;
    }
    this.query = next;
    this.pendingJump = undefined;
    this.from = "";
    this.seek = "";
    this.snapshotID = "";
    this.fallbackReason = "";
    this.truncated = false;
    this.coverageIncomplete = false;
    this.reconcileFrozen();
    this.timeline = undefined;
    this.timelineError = "";
    this.items = [];
    this.facets = [];
    this.total = 0;
    this.cursor = undefined;
    this.relevanceAvailable = false;
    this.facetsError = "";
    this.needsFacets = true;
    this.started = false;
    this.error = "";
    this.expired = false;
    this.replacement = undefined;
    this.scrollTop = 0;
    this.clearSelection();
    void this.loadTimeline();
    return this.loadMore();
  }

  // resetQuery clears search text, filters, and sort, and discards unsent
  // search drafts, which an ordinary setQuery keeps.
  resetQuery() {
    const loading = this.setQuery({
      ...this.query,
      text: "",
      filters: {},
      sort: { field: "capture_time", direction: "desc" },
    });
    if (loading) this.queryResets++;
    return loading;
  }

  setDensity(value: Density) {
    density = value;
    densitySetting().set(value);
  }

  async loadMore(
    preserve?: () => (() => Promise<void>) | undefined,
  ): Promise<{ accepted: true; empty: boolean } | { accepted: false; cause: unknown } | void> {
    while (!this.disposed && this.loading && this.backgroundRefresh)
      await new Promise<void>((resolve) => this.idle.push(resolve));
    if (this.disposed || this.hiding || this.loading || this.trashing || this.error) return;
    if (this.projection && this.replacement) {
      await this.retry(preserve);
      return;
    }
    if (this.projection === "map" && this.items.length >= mapPhotoLimit) return;
    if (this.started && !this.cursor) return;
    this.loading = true;
    const controller = this.controller;
    let signal = controller.signal;
    try {
      const first = !this.started;
      if (first && this.needsFacets) void this.retryFacets();
      let pages = 0;
      do {
        signal = this.projection
          ? AbortSignal.any([controller.signal, AbortSignal.timeout(60_000)])
          : controller.signal;
        const page = await this.page(
          this.query,
          signal,
          this.cursor,
          undefined,
          undefined,
          this.from,
        );
        if (signal.aborted) throw signal.reason;
        this.snapshotID = page.snapshot_id ?? "";
        if (page.snapshot_id) {
          this.timelineController.abort();
          this.timelineLoading = false;
        }
        if (page.snapshot_id) {
          this.facets = [];
          this.timeline = undefined;
          this.needsFacets = false;
        }
        this.fallbackReason = page.fallback_reason ?? "";
        this.truncated = page.truncated ?? false;
        this.coverageIncomplete = page.coverage_incomplete ?? false;
        if (!this.started) this.relevanceAvailable = page.relevance_available;
        pages++;
        const added: PhotoRow[] = [];
        let capped = false;
        for (const item of page.items) {
          if (this.rowsByID.has(item.asset_id)) continue;
          if (this.projection === "map" && this.items.length + added.length >= mapPhotoLimit) {
            capped = true;
            break;
          }
          this.rowsByID.set(item.asset_id, item);
          added.push(item);
        }
        const restore = preserve?.();
        const previous = this.rows;
        this.rows = previous.concat(added);
        this.pendingJump = undefined;
        this.appendedFrom = previous;
        if (this.allResults) {
          // Photos owns this reactive set. Selection edits replace it.
          const selected = this.selection.selectedIDs;
          if (selected instanceof SvelteSet) {
            for (const item of added) selected.add(item.asset_id);
          } else {
            this.selection = {
              ...this.selection,
              selectedIDs: new SvelteSet(this.rows.map((item) => item.asset_id)),
            };
          }
        }
        if (!this.started || !this.projection) this.total = page.total;
        this.cursor = capped ? this.cursor : page.next_cursor;
        this.started = true;
        await restore?.();
      } while (
        this.projection &&
        this.cursor &&
        pages < mapPageLimit &&
        this.items.length < mapPhotoLimit &&
        !controller.signal.aborted
      );
      if (first && !controller.signal.aborted) {
        if (this.fallbackReason && !this.timeline) void this.loadTimeline();
        if (this.needsFacets) void this.retryFacets();
      }
      if (!controller.signal.aborted) return { accepted: true, empty: this.total === 0 };
    } catch (cause) {
      if (controller.signal.aborted) return;
      const handled = this.authFailure(cause);
      this.expired =
        cause instanceof APIError &&
        [
          "cursor_expired",
          "invalid_photo_cursor",
          "snapshot_gone",
          "invalid_cursor",
          "photo_snapshot_member_not_in_library",
        ].includes(cause.code);
      this.error =
        this.projection &&
        (signal.aborted || (cause instanceof Error && cause.name === "TimeoutError"))
          ? "Photo refresh timed out. Retry to keep browsing."
          : cause instanceof Error
            ? cause.message
            : String(cause);
      if (!handled) return { accepted: false, cause };
    } finally {
      if (!controller.signal.aborted) this.loading = false;
    }
  }

  async setHidden(
    id: string,
    preserve?: () => (() => Promise<void>) | undefined,
    onhidden?: () => void | Promise<void>,
    onactionerror?: (error: string) => void,
    oninvalidate?: () => void | Promise<void>,
  ) {
    if (this.hiding || this.trashing || this.disposed || !this.authored.canChangeTarget()) return;
    if (this.allResults && !this.authored.targets.length && this.selectedIDs.has(id)) {
      this.actionError = "Hide changes loaded photos only. Choose Select loaded photos first.";
      onactionerror?.(this.actionError);
      return;
    }
    const ids = [...(this.selectedIDs.has(id) ? this.selectedIDs : [id])];
    this.hiding = true;
    if (!this.hidden && this.hiddenAccess) {
      const result = await this.hiddenAccess.ensureSetup(this.lifetime.signal);
      if (this.disposed || result === "cancelled" || result === "exists") {
        this.hiding = false;
        if (result === "exists") {
          this.actionError = "Hidden already has a passcode. Choose Hide again to use it.";
          onactionerror?.(this.actionError);
        } else if (this.disposed && result === "saved") {
          onactionerror?.("Hidden passcode saved. Choose Hide again.");
        }
        return;
      }
    }
    const members = this.resolveTargets(ids);
    if (!members) {
      this.hiding = false;
      this.actionError = "Load and select the photos again before changing their visibility.";
      onactionerror?.(this.actionError);
      return;
    }
    this.cancelPending();
    this.actionError = "";
    let failure = "";
    let failures = 0;
    await this.mutateBatch(
      members,
      async (member) => {
        const signal = AbortSignal.timeout(60_000);
        const receipt = await (this.hidden ? unhidePhotoAsset : hidePhotoAsset)(
          member.asset_id,
          { "If-Match": String(member.revision) },
          { session: this.session, signal },
        );
        if (signal.aborted) throw signal.reason;
        return receipt;
      },
      (cause) => {
        failures++;
        if (
          cause instanceof APIError &&
          cause.code === "hidden_not_configured" &&
          this.hiddenAccess &&
          !this.hidden
        ) {
          this.hiddenAccess.configured = false;
        }
        failure =
          cause instanceof APIError && cause.code === "hidden_not_configured"
            ? "Hidden has no passcode. Choose Hide again to set one."
            : cause instanceof APIError && cause.code === "hidden_locked" && !this.hidden
              ? "This photo is already hidden."
              : cause instanceof Error
                ? cause.message
                : String(cause);
        if (this.authFailure(cause)) return true;
        return false;
      },
      async (changed) => {
        this.actionError = failures
          ? `${failures} photo${failures === 1 ? "" : "s"} failed: ${failure}`
          : "";
        onactionerror?.(this.actionError);
        if (changed) await onhidden?.();
      },
      "hiding",
      preserve,
      oninvalidate,
    );
  }

  cancelPending(invalidateReplacement = false) {
    if (this.disposed) return;
    if (invalidateReplacement && this.replacement && !this.error)
      this.error = "Photo list changed. Retry to finish loading.";
    this.controller.abort();
    this.controller = new AbortController();
    this.facetsController.abort();
    this.facetsLoading = false;
    this.authored.validating = false;
    this.staged = undefined;
    this.loading = false;
    this.backgroundRefresh = false;
    this.timelineController.abort();
    this.timelineLoading = false;
    this.cancelRejects();
  }

  cancelRejects() {
    this.rejectsController.abort();
    this.rejectsLoading = false;
  }

  resume(preserve?: () => (() => Promise<void>) | undefined) {
    if (this.needsFacets && !this.facetsError) void this.retryFacets();
    if (!this.timeline && !this.timelineLoading && !this.timelineError) void this.loadTimeline();
    if (this.error) return;
    if (this.countStale && !this.replacement) void this.recount(preserve);
    if (this.replacement) return this.retry(preserve);
    if (!this.started || (this.projection && this.cursor)) return this.loadMore(preserve);
  }

  async retry(preserve?: () => (() => Promise<void>) | undefined) {
    if (this.replacement || this.expired)
      return this.replace(this.replacement ?? "expiry", preserve, this.projection === "map");
    this.error = "";
    this.expired = false;
    return this.loadMore(preserve);
  }

  metadataChanged(receipt: PhotoAuthoredReceipt): Map<
    string,
    PhotoAuthoredReceipt["after"][number]["values"]["rotation"]
  > & {
    stacksUnresolved?: boolean;
  } {
    const before = new Map(receipt.before.map((file) => [file.file_id, file]));
    const rotations = new Map(
      receipt.after
        .filter((file) => before.get(file.file_id)?.values.rotation !== file.values.rotation)
        .map((file) => [file.file_id, file.values.rotation]),
    );
    const stacksUnresolved =
      !this.projection &&
      photoStacksChanged(this.items as PhotoBrowseRow[], receipt, this.authored, this.cullEditor);
    this.items = patchPhotoRows(this.items, receipt);
    if (
      !this.snapshotID &&
      !this.dependsOnAuthored &&
      receipt.after.some((file) => {
        const previous = before.get(file.file_id)?.values;
        return (
          previous &&
          (previous.rating !== file.values.rating ||
            previous.flag !== file.values.flag ||
            previous.label !== file.values.label)
        );
      })
    )
      void this.reloadCounts();
    return Object.assign(rotations, { stacksUnresolved });
  }

  get dependsOnPeople() {
    return !!this.query.filters.person_ids?.length || !!this.query.text.trim();
  }

  /** Whether a metadata edit can change which photos this view lists or how it orders them. */
  get dependsOnAuthored() {
    const filters = this.query.filters ?? {};
    return (
      Boolean(this.query.text.trim()) || authoredFilters.some((key) => isFilterSet(filters[key]))
    );
  }

  /** Whether this view must reload after an edit with these display-file rotations, because compact Map rows cannot be matched to rotated files. */
  reloadsAfter(rotations: ReadonlyMap<string, number> & { stacksUnresolved?: boolean }) {
    if (this.snapshotID) return false;
    return (
      rotations.stacksUnresolved ||
      this.dependsOnAuthored ||
      (this.projection === "map" && rotations.size > 0)
    );
  }

  private readers = new Set<(change: PhotoChange) => Promise<unknown> | undefined>();
  /** Registers a view of single photos that revalidates what it shows after a live change. */
  watch(reader: (change: PhotoChange) => Promise<unknown> | undefined) {
    this.readers.add(reader);
    return () => void this.readers.delete(reader);
  }
  changed(change: PhotoChange) {
    return settleReads([...this.readers].map((reader) => reader(change)));
  }

  refreshAfterChange() {
    return this.snapshotID ? this.refresh(undefined, true).catch(() => {}) : this.refresh();
  }

  async refresh(preserve?: () => (() => Promise<void>) | undefined, live = false) {
    this.timelineController.abort();
    this.timelineLoading = false;
    const timeline = this.loadTimeline();
    const done = await this.replace("refresh", preserve, live && this.resumeStaged, live);
    if (!live) return done;
    // Live refreshes report failure, of the list or the reads that follow it, so the watcher tries again.
    await Promise.all([timeline, this.facetsRead]);
    const failure =
      (!done && this.error) || this.timelineError || (this.facetsRetryable && this.facetsError);
    if (failure) throw new Error(failure);
    return done;
  }

  async loadTimeline() {
    if (this.disposed || this.hidden || this.projection === "map") return;
    if (this.snapshotID || (this.query.mode !== "lexical" && !this.fallbackReason)) return;
    this.timelineController.abort();
    const controller = (this.timelineController = new AbortController());
    this.timelineLoading = true;
    try {
      // A failed refresh keeps the last counts and says why beside them.
      const page = await fetchPhotoTimeline(
        this.session,
        { ...this.query, mode: "lexical" },
        controller.signal,
      );
      if (controller.signal.aborted || this.snapshotID) return;
      const facet = page.facets[0];
      if (facet?.available) {
        this.timeline = facet;
        this.timelineError = "";
      } else this.timelineError = timelineProblem(facet?.reason);
    } catch (cause) {
      if (controller.signal.aborted) return;
      if (this.authFailure(cause)) return;
      if (
        cause instanceof APIError &&
        [
          "snapshot_too_large",
          "snapshot_capacity",
          "snapshot_busy",
          "snapshot_unavailable",
        ].includes(cause.code)
      )
        this.timelineError = timelineProblem(cause.code);
      else this.timelineError = cause instanceof Error ? cause.message : String(cause);
    } finally {
      if (!controller.signal.aborted) this.timelineLoading = false;
    }
  }

  private membershipQuery(query: Query, asset_ids: string[], member = !!this.snapshotID): Query {
    const filters = member ? { gps_bounds: query.filters?.gps_bounds } : query.filters;
    return { ...(member ? photoQuery : query), filters: { ...filters, asset_ids } };
  }

  // A photo can still follow the newest row if it is listed and not captured after it.
  private async mayFollow(
    id: string,
    newest: PhotoRow | undefined,
    query: Query,
    signal: AbortSignal,
  ) {
    const rows = await lookupPhotoRows<PhotoRow>(
      this.session,
      [id],
      signal,
      this.hidden,
      (asset_ids, signal) =>
        this.page(
          this.membershipQuery(query, asset_ids),
          AbortSignal.any([signal, AbortSignal.timeout(60_000)]),
        ),
    );
    return rows.length > 0 && !capturedAfter(rows[0]!, newest);
  }

  private async eligibleSelection(ids: Iterable<string>, query: Query, signal: AbortSignal) {
    query = this.projection ? query : photoQuery;
    const member = !!this.snapshotID || this.authored.targets.length > 0;
    const eligible = new Set(ids);
    const checked = new Set(eligible);
    const rows: PhotoRow[] = [];
    // Selection stays usable while a live refresh checks displaced photos.
    // Recheck its current inputs after each lookup before reconciling them.
    while (true) {
      const absent = [
        ...new Set([
          ...(this.allResults ? [] : this.selection.selectedIDs),
          ...this.trashTargets
            .filter((row) => this.selection.selectedIDs.has(row.asset_id))
            .map((row) => row.asset_id),
          ...this.authored.targets.map((target) => target.asset_id),
        ]),
      ].filter((id) => !checked.has(id));
      if (!absent.length) break;
      const found = await lookupPhotoRows<PhotoRow>(
        this.session,
        absent,
        signal,
        this.hidden,
        (asset_ids, signal) =>
          this.page(
            this.membershipQuery(query, asset_ids, member),
            AbortSignal.any([signal, AbortSignal.timeout(60_000)]),
          ),
      );
      signal.throwIfAborted();
      for (const id of absent) checked.add(id);
      for (const row of found) eligible.add(row.asset_id);
      rows.push(...found);
    }
    return { eligible, rows };
  }

  async revalidateAuthored(valid: () => boolean): Promise<boolean> {
    const controller = this.controller;
    this.authored.validating = true;
    try {
      const { eligible } = await this.eligibleSelection([], this.query, controller.signal);
      if (controller.signal.aborted || this.disposed || !valid()) return false;
      if (this.authored.targets.length) {
        this.captureSelection();
        this.selection = {
          ...this.selection,
          selectedIDs: new Set([...this.selection.selectedIDs].filter((id) => eligible.has(id))),
        };
      }
      this.authored.revalidate(eligible);
      return true;
    } catch (cause) {
      if (!controller.signal.aborted) this.authFailure(cause);
      if (controller.signal.aborted) return false;
      throw cause;
    }
  }

  async previewRejects(selected = false) {
    if (
      (!selected && !!this.snapshotID) ||
      this.disposed ||
      this.trashing ||
      this.hiding ||
      this.rejectsLoading ||
      !this.authored.canChangeTarget()
    )
      return;
    this.rejects = undefined;
    this.rejectsError = "";
    this.rejectsSelected = selected;
    const query = $state.snapshot(
      selected
        ? photoQuery
        : this.fallbackReason
          ? { ...this.query, mode: "lexical" as const }
          : this.query,
    );
    if (selected) {
      const ids = [...this.selectedIDs].sort();
      if (!ids.length || ids.length > this.rejectsSelectionLimit) {
        this.rejectsError = `Select between 1 and ${this.rejectsSelectionLimit} photos to preview selected rejects.`;
        return;
      }
      query.filters = { asset_ids: ids };
    }
    this.rejectsLoading = true;
    this.rejectsController.abort();
    const controller = (this.rejectsController = new AbortController());
    try {
      const result = await preflightPhotoRejects(
        { query, hidden: this.hidden },
        {
          session: this.session,
          signal: AbortSignal.any([controller.signal, AbortSignal.timeout(photoRejectsTimeout)]),
        },
      );
      if (!controller.signal.aborted) {
        this.rejects = result;
        this.rejectsSelectionLimit = result.selection_limit;
      }
    } catch (cause) {
      if (!controller.signal.aborted) this.rejectsFailure(cause);
    } finally {
      if (this.rejectsController === controller) this.rejectsLoading = false;
    }
  }

  async trashRejects(preserve?: () => (() => Promise<void>) | undefined, ontrashed?: () => void) {
    if (
      this.disposed ||
      this.trashing ||
      this.hiding ||
      !this.rejects?.targets.length ||
      !this.authored.canChangeTarget()
    )
      return false;
    const targets = this.rejects.targets;
    this.cancelPending();
    this.trashing = true;
    this.rejectsError = "";
    return this.write(async () => {
      try {
        const result = await movePhotoRejects(
          { hidden: this.hidden, targets },
          { session: this.session, signal: AbortSignal.timeout(photoRejectsTimeout) },
        );
        if (
          result.moved.length !== targets.length ||
          result.moved.some((id, i) => id !== targets[i].asset_id)
        )
          throw new Error("Invalid rejects move response");
        await this.removeConfirmed(result.moved, preserve);
        this.rejects = undefined;
        ontrashed?.();
        await this.refresh(preserve);
        return true;
      } catch (cause) {
        this.rejects = undefined;
        this.rejectsFailure(cause);
        if (
          !(cause instanceof APIError) ||
          (cause.status >= 500 && cause.code !== "maintenance_busy")
        ) {
          this.rejectsError = "The move may have completed. Refresh Photos before trying again.";
          ontrashed?.();
        }
        await this.refresh(preserve);
        return false;
      } finally {
        this.trashing = false;
      }
    });
  }

  private rejectsFailure(cause: unknown) {
    if (this.disposed) return;
    this.rejectsError = cause instanceof Error ? cause.message : String(cause);
    if (cause instanceof APIError && cause.code === "audit_mutation_unsupported")
      this.rejectsError += ` The batch stayed in Docbank. Close this dialog, select up to ${this.rejectsSelectionLimit} other photos, and choose Selected photos.`;
    this.authFailure(cause);
  }

  concealMetadata() {
    this.authored.conceal();
    this.faceEditor.conceal();
  }

  private async replace(
    mode: "refresh" | "expiry",
    preserve?: () => (() => Promise<void>) | undefined,
    resume = false,
    live = false,
  ) {
    if (this.disposed) return false;
    const snapshotID = this.snapshotID;
    // A live refresh leaves metadata editing usable; revalidate drops targets that left.
    if (!live) this.concealMetadata();
    this.controller.abort();
    this.controller = new AbortController();
    this.facetsController.abort();
    this.facetsLoading = false;
    const controller = this.controller;
    let signal = controller.signal;
    this.replacement = mode;
    this.backgroundRefresh = live;
    const query = this.query;
    this.loading = true;
    if (!live || this.error !== this.refusedQueryError) this.error = "";
    const count = this.items.length;
    // A live refresh counts rows instead: a tail that moved to the front says nothing about the prefix.
    const tail = live && !this.regrouping ? undefined : this.items.at(-1)?.asset_id;
    const staged = (this.staged =
      resume && this.staged
        ? this.staged
        : {
            candidate: new Map<string, PhotoRow>(),
            cursor: undefined,
            total: 0,
            relevanceAvailable: false,
            snapshotID: live ? this.snapshotID : "",
            fallbackReason: "",
            truncated: false,
            coverageIncomplete: false,
            complete: false,
            pages: 0,
          });
    const candidate = staged.candidate;
    let cursor = staged.cursor;
    let total = staged.total;
    let reachedPrefix = !count;
    let tailListed: boolean | undefined;
    try {
      while (!staged.complete) {
        signal = AbortSignal.any([controller.signal, AbortSignal.timeout(60_000)]);
        const page = await this.page(
          query,
          signal,
          cursor,
          staged.snapshotID,
          cursor ? staged.fallbackReason : "",
          this.from,
        );
        staged.snapshotID = page.snapshot_id ?? "";
        staged.fallbackReason = page.fallback_reason ?? "";
        staged.truncated = page.truncated ?? false;
        staged.coverageIncomplete = page.coverage_incomplete ?? false;
        if (signal.aborted) throw signal.reason;
        if (!cursor) staged.relevanceAvailable = page.relevance_available;
        const reachedPreviously = reachedPrefix;
        staged.pages++;
        let capped = false;
        for (const item of page.items) {
          if (
            this.projection === "map" &&
            !candidate.has(item.asset_id) &&
            candidate.size >= mapPhotoLimit
          ) {
            capped = true;
            break;
          }
          candidate.set(item.asset_id, item);
        }
        // Regrouping shifts rows: only the old tail shows the loaded prefix is covered, unless it left the query.
        const found = !!tail && candidate.has(tail);
        if (!found && !reachedPrefix && candidate.size >= count && this.regrouping && tail)
          tailListed ??= await this.mayFollow(
            tail,
            candidate.values().next().value,
            query,
            controller.signal,
          );
        reachedPrefix ||= found || (candidate.size >= count && !tailListed);
        total = page.total;
        cursor = capped ? cursor : page.next_cursor;
        staged.cursor = cursor;
        staged.total = total;
        staged.complete =
          !cursor ||
          (!!this.projection &&
            (candidate.size >= mapPhotoLimit || staged.pages >= mapPageLimit)) ||
          (!this.projection && reachedPrefix && (mode === "refresh" || reachedPreviously));
      }
      const { eligible, rows } = await this.eligibleSelection(
        candidate.keys(),
        query,
        controller.signal,
      );
      if (controller.signal.aborted) return false;
      const restore = preserve?.();
      const captured = !this.authored.inspectedID && !!this.authored.targets.length;
      if (captured) this.captureSelection();
      this.authored.revalidate(eligible);
      this.editScopeRevision++;
      this.items = [...candidate.values()];
      this.grouping = this.regrouping ?? this.grouping;
      this.regrouping = undefined;
      this.pendingJump = undefined;
      this.total = total;
      this.countStale = false;
      this.relevanceAvailable = staged.relevanceAvailable;
      if (!staged.snapshotID !== !this.snapshotID) [this.timeline, this.facets] = [undefined, []];
      if (staged.snapshotID) this.timelineController.abort();
      this.timelineLoading &&= !staged.snapshotID;
      this.snapshotID = staged.snapshotID;
      this.fallbackReason = staged.fallbackReason;
      this.truncated = staged.truncated;
      this.coverageIncomplete = staged.coverageIncomplete;
      if (!live || this.countsHidden) this.facets = [];
      if (staged.snapshotID) this.timeline = undefined;
      this.facetsError = "";
      this.cursor = cursor;
      this.started = true;
      if (staged.fallbackReason && !staged.snapshotID && !this.timeline) void this.loadTimeline();
      if (!this.authored.targets.length)
        this.selection =
          this.allResults && !captured && staged.snapshotID === snapshotID
            ? { selectedIDs: new Set(candidate.keys()), anchorID: undefined }
            : reconcileIDSelection(this.selection, eligible);
      if (
        staged.snapshotID !== snapshotID ||
        (!this.authored.targets.length && !this.selection.selectedIDs.size)
      )
        this.allResults = false;
      // Selected photos beyond the window keep acting on the revisions just read.
      this.trashTargets = [
        ...new Map([...this.trashTargets, ...rows].map((row) => [row.asset_id, row])).values(),
      ].filter((item) => eligible.has(item.asset_id) && this.selectedIDs.has(item.asset_id));
      this.expired = false;
      this.replacement = undefined;
      this.staged = undefined;
      await restore?.();
      if (!controller.signal.aborted) {
        this.needsFacets = true;
        this.facetsRead = this.retryFacets();
      }
      return !controller.signal.aborted;
    } catch (cause) {
      if (controller.signal.aborted) return false;
      this.authFailure(cause);
      if (
        cause instanceof APIError &&
        [
          "cursor_expired",
          "invalid_photo_cursor",
          "snapshot_gone",
          "invalid_cursor",
          "photo_snapshot_member_not_in_library",
        ].includes(cause.code)
      )
        this.staged = undefined;
      this.error =
        signal.aborted || (cause instanceof Error && cause.name === "TimeoutError")
          ? "Photo refresh timed out. Retry to keep browsing."
          : cause instanceof Error
            ? cause.message
            : String(cause);
      return false;
    } finally {
      if (this.controller === controller) {
        this.loading = false;
        this.backgroundRefresh = false;
        this.authored.validating = false;
      }
    }
  }

  async trashSelected(preserve?: () => (() => Promise<void>) | undefined, ontrashed?: () => void) {
    if (this.trashing || this.hiding || this.disposed || !this.authored.canChangeTarget())
      return false;
    const selected = this.resolveTargets(this.scope().asset_ids ?? this.selectedIDs);
    if (!selected) {
      this.trashError = "Load and select the photos again before moving them to trash.";
      return false;
    }
    this.cancelPending();
    this.trashing = true;
    this.trashError = "";
    const successes = await this.mutateBatch(
      selected,
      (item) => {
        const options = { session: this.session, signal: AbortSignal.timeout(60_000) };
        return trashPhotoAsset(item.asset_id, { "If-Match": String(item.revision) }, options);
      },
      (cause) => {
        if (this.authFailure(cause)) return true;
        this.trashError = cause instanceof Error ? cause.message : String(cause);
        return false;
      },
      (changed) => {
        if (changed) ontrashed?.();
      },
      "trashing",
      preserve,
    );
    return successes === selected.length;
  }

  private async mutateBatch(
    targets: PhotoTarget[],
    request: (item: PhotoTarget) => Promise<{ id: string; revision: number }>,
    onerror: (cause: unknown) => boolean,
    oncomplete: (changed: boolean) => void | Promise<void>,
    action: "hiding" | "trashing",
    preserve?: () => (() => Promise<void>) | undefined,
    onconfirmed?: () => void | Promise<void>,
  ) {
    const batch = async () => {
      let successes = 0;
      let uncertain = false;
      try {
        for (const item of targets) {
          try {
            const receipt = await request(item);
            if (receipt.id !== item.asset_id || receipt.revision <= item.revision)
              throw new Error(
                `Photo${action === "trashing" ? " trash" : ""} response did not confirm the selected photo. Refresh and retry.`,
              );
            this.cancelPending();
            successes++;
            await this.removeConfirmed([item.asset_id], preserve);
            await onconfirmed?.();
          } catch (cause) {
            if (!(cause instanceof APIError) || cause.status >= 500) uncertain = true;
            if (onerror(cause)) break;
          }
        }
        await oncomplete(successes > 0 || uncertain);
        if (
          !this.projection ||
          successes !== targets.length ||
          (this.snapshotID !== "" && successes > 0)
        )
          await this.refresh(preserve);
        else if (this.countStale) await this.recount(preserve);
        return successes;
      } finally {
        this[action] = false;
        if (this.projection) void this.resume(preserve);
      }
    };
    return this.write(batch, this.hidden || action === "hiding");
  }

  private write<T>(request: () => Promise<T>, needsHidden = this.hidden): Promise<T> {
    return this.hiddenAccess && needsHidden ? this.hiddenAccess.run(request) : request();
  }

  // reloadCounts replaces counts that a change outside this listing made stale,
  // such as an album membership change, without reloading the photos.
  reloadCounts() {
    if (this.disposed || this.withoutCounts) return;
    this.facetsController.abort();
    this.facetsLoading = false;
    this.needsFacets = true;
    if (this.countsHidden) {
      this.facets = [];
      this.facetsError = "";
      this.facetsRetryable = true;
    }
    return this.retryFacets();
  }

  private facetsRead?: Promise<void>;
  /** A live pass that only retries a failed one may keep the pages it already staged. */
  resumeStaged = false;

  toggleFilters() {
    this.filtersOpen = !this.filtersOpen;
    if (this.needsFacets && !this.facetsError) void this.retryFacets();
  }

  get captureRange() {
    return (
      !this.projection &&
      Boolean(this.query.filters.capture_after || this.query.filters.capture_before)
    );
  }

  private get countsHidden() {
    return this.withoutCounts || !this.filtersOpen;
  }

  // Lexical counts don't depend on the first page, so they may start while it loads.
  async retryFacets() {
    const ready =
      this.started || ((this.loading || Boolean(this.error)) && this.query.mode === "lexical");
    if (this.disposed || !ready || this.facetsLoading || this.countsHidden) return;
    if (this.snapshotID || (this.query.mode !== "lexical" && !this.fallbackReason)) {
      this.needsFacets = false;
      return;
    }
    this.facetsController.abort();
    const controller = (this.facetsController = new AbortController());
    this.needsFacets = true;
    this.facetsLoading = true;
    this.facetsError = "";
    this.facetsRetryable = true;
    try {
      const query = parseQuery(canonicalQuery(this.query));
      query.mode = "lexical";
      query.sort = { field: "capture_time", direction: "desc" };
      const page = await listPhotoAssets(
        {
          query,
          hidden: this.hidden,
          facets: [...(this.hidden || this.captureRange ? datedPhotoFacets : photoFacets)],
          page_size: 1,
        },
        { session: this.session, signal: controller.signal },
      );
      if (controller.signal.aborted) return;
      this.facets = (page.facets ?? []) as SnapshotPage["facets"];
      this.needsFacets = false;
      const unavailable = this.facets.filter((facet) => !facet.available);
      if (unavailable.length) {
        this.facetsRetryable = unavailable.some(
          (facet) =>
            facet.reason !== "member_budget_exceeded" && facet.reason !== "byte_budget_exceeded",
        );
        this.facetsError = this.facetsRetryable
          ? "Some photo counts couldn't be loaded."
          : "Photo counts exceed the query's limits. Narrow your search or filters.";
      }
    } catch (cause) {
      if (controller.signal.aborted) return;
      this.authFailure(cause);
      this.needsFacets = false;
      this.facetsError = cause instanceof Error ? cause.message : String(cause);
    } finally {
      if (!controller.signal.aborted) this.facetsLoading = false;
    }
  }

  stackMembers(id: string) {
    const row = this.displayItems.find((item) => item.asset_id === id);
    return row && "stack" in row && row.stack && !this.expandedStacks.has(row.stack.asset_ids[0]!)
      ? row.stack.asset_ids
      : [id];
  }
  toggleStack(id: string) {
    const row = this.displayItems.find((item) => item.asset_id === id);
    if (!row || !("stack" in row) || !row.stack) return;
    const key = row.stack.asset_ids[0]!;
    const expanded = new Set(this.expandedStacks);
    if (expanded.has(key)) expanded.delete(key);
    else expanded.add(key);
    this.expandedStacks = expanded;
  }
  private selectStackMembers(id: string, checked: boolean, range: boolean, orderedIDs: string[]) {
    const selected = new Set(this.selection.selectedIDs);
    const anchor = this.selection.anchorID;
    const start = anchor ? orderedIDs.indexOf(anchor) : -1;
    const end = orderedIDs.indexOf(id);
    const affected = new Set(
      range && start >= 0 && end >= 0
        ? orderedIDs.slice(Math.min(start, end), Math.max(start, end) + 1)
        : [id],
    );
    const handled = new Set<string>();
    for (const row of this.displayItems) {
      if (
        !affected.has(row.asset_id) ||
        !("stack" in row) ||
        !row.stack ||
        this.expandedStacks.has(row.stack.asset_ids[0]!)
      )
        continue;
      const key = row.stack.asset_ids[0]!;
      if (handled.has(key)) continue;
      handled.add(key);
      for (const member of row.stack.asset_ids) {
        if (checked) selected.add(member);
        else selected.delete(member);
      }
    }
    this.selection = { ...this.selection, selectedIDs: selected };
  }
  private burstFailure(cause: unknown) {
    this.authFailure(cause);
    return cause instanceof Error ? cause.message : String(cause);
  }
  async setBurstGap(gap: number) {
    if (gap < 1 || gap > 30 || !Number.isInteger(gap)) {
      this.actionError = "burst gap must be a whole number of seconds from 1 to 30";
      return;
    }
    if (!this.authored.canChangeTarget()) return;
    this.actionError = "";
    try {
      const settings = await getPhotoSettings({ session: this.session });
      const next = await setPhotoSettings(
        { burst_gap_seconds: gap },
        { "If-Match": `"${settings.revision}"` },
        { session: this.session },
      );
      this.burstGapSeconds = next.burst_gap_seconds;
      this.expandedStacks = new Set();
      await this.refreshAfterChange();
    } catch (cause) {
      this.actionError = this.burstFailure(cause);
    }
  }
  select(id: string, event: MouseEvent, orderedIDs: string[]) {
    if (event.button !== 0) return;
    if (!this.authored.canChangeTarget()) return;
    this.captureSelection();
    this.changeEditScope();
    this.allResults = false;
    if (event.shiftKey || event.ctrlKey || event.metaKey) {
      this.selection = toggleIDSelection(
        this.selection,
        orderedIDs,
        id,
        event.shiftKey || !this.selection.selectedIDs.has(id),
        event.shiftKey,
      );
    } else this.selection = { selectedIDs: new Set(this.stackMembers(id)), anchorID: id };
    this.selectStackMembers(id, this.selection.selectedIDs.has(id), event.shiftKey, orderedIDs);
    this.pruneTrashTargets();
  }

  check(id: string, checked: boolean, range: boolean, orderedIDs: string[]) {
    if (!this.authored.canChangeTarget()) return;
    this.captureSelection();
    this.changeEditScope();
    this.allResults = false;
    this.selection = toggleIDSelection(this.selection, orderedIDs, id, checked, range);
    this.selectStackMembers(id, checked, range, orderedIDs);
    this.pruneTrashTargets();
  }

  private resolveTargets(ids: Iterable<string>): PhotoTarget[] | undefined {
    this.pruneTrashTargets();
    const rows = new Map(
      [...this.trashTargets, ...this.displayItems].map((item) => [item.asset_id, item]),
    );
    if (!this.authored.inspectedID)
      for (const target of this.authored.targets)
        rows.set(target.asset_id, { asset_id: target.asset_id, revision: target.asset_revision });
    const resolved = [...ids].map((id) => rows.get(id));
    if (!resolved.length || resolved.some((item) => !item)) return;
    const targets = resolved
      .filter((item): item is PhotoTarget => !!item)
      .map((item) => ({ ...item }));
    this.trashTargets = [
      ...new Map([...this.trashTargets, ...targets].map((item) => [item.asset_id, item])).values(),
    ];
    return targets;
  }

  private async removeConfirmed(ids: string[], preserve?: () => (() => Promise<void>) | undefined) {
    const restore = preserve?.();
    for (const id of ids) this.removeTarget(id);
    await restore?.();
  }

  private removeTarget(id: string) {
    const ids = new Set(this.selectedIDs);
    const listed = this.items.some((item) => item.asset_id === id);
    this.authored.targets = this.authored.targets.filter((target) => target.asset_id !== id);
    this.items = withoutRow(this.items, id);
    // Map checks prepared targets only against its bounds, so an unlisted one may be beyond the loaded rows or outside the result.
    if (listed || !this.projection) this.total = Math.max(0, this.total - 1);
    else this.countStale = true;
    this.trashTargets = this.trashTargets.filter((item) => item.asset_id !== id);
    ids.delete(id);
    if (!ids.size && !this.authored.targets.length) this.allResults = false;
    this.selection = { selectedIDs: ids, anchorID: undefined };
    if (this.pendingJump)
      this.pendingJump = {
        ...this.pendingJump,
        items: withoutRow(this.pendingJump.items, id),
        total: Math.max(0, this.pendingJump.total - 1),
        selection: this.selection,
        allResults: this.allResults,
      };
  }

  private async recount(preserve?: () => (() => Promise<void>) | undefined) {
    if (this.snapshotID) return;
    const controller = this.controller;
    try {
      const page = await listPhotoAssets(
        {
          query: { ...this.query, mode: "lexical" },
          projection: this.projection,
          hidden: this.hidden,
          facets: [],
          page_size: 1,
        },
        {
          session: this.session,
          signal: AbortSignal.any([controller.signal, AbortSignal.timeout(60_000)]),
        },
      );
      if (!controller.signal.aborted) {
        this.total = page.total;
        this.countStale = false;
      }
    } catch (cause) {
      if (controller.signal.aborted || this.authFailure(cause)) return;
      await this.refresh(preserve);
    }
  }

  private pruneTrashTargets() {
    this.trashTargets = this.trashTargets.filter((item) => this.selectedIDs.has(item.asset_id));
  }

  clearSelection() {
    if (!this.changeEditScope()) return;
    this.allResults = false;
    this.selection = clearSelection<string>();
    this.trashTargets = [];
  }
  selectLoaded(ids = this.items.map((item) => item.asset_id)) {
    if (!this.changeEditScope()) return;
    this.allResults = false;
    this.selection = { selectedIDs: new Set(ids), anchorID: undefined };
    this.pruneTrashTargets();
  }
  actionScope(selected = false) {
    const frozen = !!this.snapshotID;
    const scope = () => {
      const selection = {
        query: structuredClone(frozen ? photoQuery : { ...this.query, mode: "lexical" as const }),
        asset_ids: selected
          ? (this.scope().asset_ids ?? [])
          : frozen
            ? this.items.map((item) => item.asset_id)
            : [],
      };
      return frozen && !selection.asset_ids.length ? undefined : selection;
    };
    if (frozen && !selected && this.cursor)
      return this.loadRankedResults().then((loaded) => (loaded ? scope() : undefined));
    return scope();
  }
  private async loadRankedResults() {
    const snapshotID = this.snapshotID;
    while (this.cursor) {
      const previous = this.loading ? null : this.cursor;
      await (previous ? this.loadMore() : new Promise<void>((resolve) => this.idle.push(resolve)));
      if (this.error || this.cursor === previous || this.snapshotID !== snapshotID) return false;
    }
    return true;
  }
  get selectsAll() {
    return this.allResults && !this.authored.targets.length;
  }
  async selectAllResults() {
    if (!this.authored.canChangeTarget()) return;
    if (this.snapshotID) {
      if (!(await this.loadRankedResults())) return;
    }
    this.selectLoaded();
    this.selection = { ...this.selection, selectedIDs: new SvelteSet(this.selection.selectedIDs) };
    this.allResults = true;
  }
  dispose() {
    this.lifetime.abort();
    this.clearFrozen();
    this.authored.dispose();
    this.faceEditor.dispose();
    this.cullEditor?.dispose();
    this.cull?.cancel();
    this.viewerReturn = undefined;
    this.disposed = true;
    this.staged = undefined;
    this.controller.abort();
    this.timelineController.abort();
    this.facetsController.abort();
    this.rejectsController.abort();
  }
}
