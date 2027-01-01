<script lang="ts">
  import { webURL, webPath } from "./web-path.js";
  import VaultDrawer from "./VaultDrawer.svelte";
  import ToolPage from "./ToolPage.svelte";
  import SkippedFiles from "./SkippedFiles.svelte";
  import SettingsPage from "./SettingsPage.svelte";
  import RestartDocbank from "./RestartDocbank.svelte";
  import { DocbankRestart } from "./docbankRestart.svelte.js";
  import { provideSettingsNavigation } from "./settingsNavigation.js";
  import {
    outsideServices,
    settingsSectionFromHash,
    setupRestarts,
    type SearchByMeaningSetup,
  } from "./settingsOptions.js";
  import ExportMenu from "./ExportMenu.svelte";
  import { reportAction, reportFailure, reportSearch } from "./action-events.js";
  import PhotoSearch from "./PhotoSearch.svelte";
  import { isFilterSet, photoSearchSort } from "./photoSearch.js";
  import * as generated from "./generated/docbank.js";
  import { onMount, tick, untrack } from "svelte";
  import ArchiveIcon from "@lucide/svelte/icons/archive";
  import ArrowLeftIcon from "@lucide/svelte/icons/arrow-left";
  import FileIcon from "@lucide/svelte/icons/file";
  import FolderIcon from "@lucide/svelte/icons/folder";
  import HistoryIcon from "@lucide/svelte/icons/history";
  import SettingsIcon from "@lucide/svelte/icons/settings";
  import FoldersIcon from "@lucide/svelte/icons/folders";
  import ChevronRightIcon from "@lucide/svelte/icons/chevron-right";
  import HouseIcon from "@lucide/svelte/icons/house";
  import LibraryIcon from "@lucide/svelte/icons/library";
  import EyeOffIcon from "@lucide/svelte/icons/eye-off";
  import MenuIcon from "@lucide/svelte/icons/menu";
  import SlidersHorizontalIcon from "@lucide/svelte/icons/sliders-horizontal";
  import LogOutIcon from "@lucide/svelte/icons/log-out";
  import MapPinIcon from "@lucide/svelte/icons/map-pin";
  import RefreshCwIcon from "@lucide/svelte/icons/refresh-cw";
  import SearchIcon from "@lucide/svelte/icons/search";
  import StampIcon from "@lucide/svelte/icons/stamp";
  import BookmarkIcon from "@lucide/svelte/icons/bookmark";
  import TagIcon from "@lucide/svelte/icons/tag";
  import KeyboardIcon from "@lucide/svelte/icons/keyboard";
  import Trash2Icon from "@lucide/svelte/icons/trash-2";
  import {
    Button,
    Card,
    Checkbox,
    Chip,
    CopyCommand,
    EmptyState,
    LoadError,
    KbdBadge,
    Menu,
    MenuContent,
    MenuItem,
    MenuTrigger,
    Modal,
    SearchByMeaningHint,
    SearchInput,
    FormField,
    formatSize,
    SelectDropdown,
    Spinner,
    Table,
    TableHeaderCell,
    ThemeToggle,
    TopBar,
    ROOT_SCOPE,
    createShortcutManager,
    formatShortcutKeys,
    overlayScrollbars,
    type MenuAlign,
    type SortDirection,
  } from "@kenn-io/kit-ui";
  import AuditHistoryDrawer from "./AuditHistoryDrawer.svelte";
  import ActionRecoveryModal from "./ActionRecoveryModal.svelte";
  import BatesExportDrawer from "./BatesExportDrawer.svelte";
  import ExportDrawer from "./ExportDrawer.svelte";
  import TermReportDrawer from "./TermReportDrawer.svelte";
  import { copyExportMembers } from "./exports.js";
  import type { ExportInput } from "./exportState.js";
  import CollectionsDrawer from "./CollectionsDrawer.svelte";
  import FacetSidebar from "./FacetSidebar.svelte";
  import FileTypeIcon from "./FileTypeIcon.svelte";
  import { fileTypeLabel } from "./fileType.js";
  import ManageTagsModal from "./ManageTagsModal.svelte";
  import type { BatchTagReceipt } from "./batch-tags.js";
  import ProcessingDialog from "./ProcessingDialog.svelte";
  import type { ProcessingRun } from "./receipts.js";
  import SimilarDrawer from "./SimilarDrawer.svelte";
  import ScanSearchIcon from "@lucide/svelte/icons/scan-search";
  import ProvenanceDrawer from "./ProvenanceDrawer.svelte";
  import SelectionDock from "./SelectionDock.svelte";
  import { photoNavigationGuard } from "./photoNavigation.js";
  import { askToStopTransfer, transferRunning } from "./runningTransfer.js";
  import { PhotoUndoState } from "./photoAuthored.svelte.js";
  import { mapTiles } from "./photoMap.js";
  import PhotosWorkspace, { searchablePhotoView } from "./PhotosWorkspace.svelte";
  import HiddenPhotos from "./HiddenPhotos.svelte";
  import HiddenSetupModal from "./HiddenSetupModal.svelte";
  import PhotoActionError from "./PhotoActionError.svelte";
  import { HiddenAccess } from "./hiddenAccess.svelte.js";
  import PeopleView from "./People.svelte";
  import { People } from "./peopleState.svelte.js";
  import UserIcon from "@lucide/svelte/icons/user";
  import PhotoAlbumsIndex from "./PhotoAlbumsIndex.svelte";
  import { PhotoAlbums, missingAlbum, photoDragType } from "./photoAlbums.svelte.js";
  import StarIcon from "@lucide/svelte/icons/star";
  import TargetIcon from "@lucide/svelte/icons/target";
  import { Photos, type PhotoReturn } from "./photos.svelte.js";
  import { settleReads, watchPhotoEvents, type PhotoChange } from "./photoEvents.js";
  import { PhotoPreviewCache } from "./photoPreviewCache.js";
  import {
    concealPhotoWorkspace,
    recreatePhotoPreviewCache,
    revalidatePhotoWorkspace,
    type PhotoWorkspace,
  } from "./photoWorkspace.js";
  import ImageIcon from "@lucide/svelte/icons/image";
  import type { SelectionTarget } from "./selection.js";
  import ShortcutHelpModal from "./ShortcutHelpModal.svelte";
  import RenditionDrawer from "./RenditionDrawer.svelte";
  import SavedQueriesDrawer from "./SavedQueriesDrawer.svelte";
  import QueryBar from "./QueryBar.svelte";
  import { searchSyntaxOptions } from "./searchSyntax.js";
  import { collectionByID, displayName } from "./collections.js";
  import PanelResizer from "./PanelResizer.svelte";
  import { readPanelWidth, watchWidth } from "./panelWidth.js";
  import ResultName from "./ResultName.svelte";
  import { roleListLabel } from "./personRoles.js";
  import { resultColumns } from "./resultColumns.js";
  import ResultsPager from "./ResultsPager.svelte";
  import SnapshotActions from "./SnapshotActions.svelte";
  import TagRunNotice from "./TagRunNotice.svelte";
  import { canonicalQuery, parseQuery, type Query } from "./query.js";
  import { readQueryHighlights, readSearchQueryHighlights } from "./queryHighlights.js";
  import { queryFromFragment, replaceQueryURL as writeQueryURL } from "./queryURL.js";
  import TagCatalogModal, { type TagDefinitionChange } from "./TagCatalogModal.svelte";
  import TagPicker from "./TagPicker.svelte";
  import TrashDrawer from "./TrashDrawer.svelte";
  import AppTooltip from "./AppTooltip.svelte";
  import IconAction from "./IconAction.svelte";
  import Toasts from "./Toasts.svelte";
  import { clearToasts, showToast } from "./toast.svelte.js";
  import { moveToTrash, parentPath, undoTrash } from "./trashActions.js";
  import PhotoCullConfirmation from "./PhotoCullConfirmation.svelte";
  import PhotoImportDrawer from "./PhotoImportDrawer.svelte";
  import DocumentAddMenu, { type AddChoice } from "./DocumentAddMenu.svelte";
  import EmptyVaultState from "./EmptyVaultState.svelte";
  import type { PickerKind } from "./localFiles.js";
  import UploadDrawer from "./UploadDrawer.svelte";
  import VerifiedPreview from "./VerifiedPreview.svelte";
  import DocumentInspector from "./DocumentInspector.svelte";
  import DocumentReader from "./DocumentReader.svelte";
  import { hasDocumentReader, rowHasReader } from "./documentReader.js";
  import MailboxImportDrawer from "./MailboxImportDrawer.svelte";
  import LoadFileImportDrawer from "./LoadFileImportDrawer.svelte";
  import VersionHistoryDrawer from "./VersionHistoryDrawer.svelte";
  import VaultSwitcher from "./VaultSwitcher.svelte";
  import HostedVaultWorkspace from "./HostedVaultWorkspace.svelte";
  import {
    serviceName,
    discoverProviderVaults,
    hostedVaultKey,
    hostedVaultRoutePath,
    listProviders,
    parseHostedVaultRoute,
    type HostedBlockingProblem,
    type HostedVaultRoute,
    type HostedVaultTarget,
    type ProviderDiscoveryState,
    type ProviderSummary,
  } from "./hostedVault.js";
  import { parseNodeVersionLink, resolveNodeVersionLink } from "./nodeVersionLink.js";
  import {
    APIError,
    isCurrentSessionError,
    mutationsInFlight,
    loadErrorProps,
  } from "./api-transport.js";
  import { changeNodeTag, documentSearch, liveNodeTags } from "./receipts.js";
  import { rememberSession, takeFragmentSession, type BrowserSession } from "./browser-session.js";
  import { getSignInStatus, signIn, tabSession } from "./web-login.js";
  import { startTelemetryReporting } from "./app-opened.js";
  import PromoNotice from "./PromoNotice.svelte";
  import { startSessionReporting } from "./session-duration.js";
  import {
    type AuditStatus,
    type DocumentSearchReport,
    type Node,
    type ProcessingProfileSummary,
    type SearchHit,
    type Tag,
    type TagAssignmentReceipt,
  } from "./generated/docbank.js";
  import { downloadVisiblePageCSV, selectedVisibleCSVRows } from "./csv.js";
  import { formatBytes, formatDate } from "./format.js";
  import {
    columnSortField,
    orderRows,
    folderOrder,
    readSavedSort,
    reconcileSearchView,
    saveSort,
    type SortField,
  } from "./rows.js";
  import { sortTags } from "./tagPresentation.js";
  import {
    isAppShortcutSuppressed,
    isPhotoShortcutSuppressed,
    moveInspection,
  } from "./shortcuts.js";
  import {
    applySnapshotReceiptOverlay,
    snapshotTargetRevision,
    visibleSnapshotOverlay,
  } from "./snapshotOverlays.js";
  import { MissingTagError } from "./snapshotState.js";
  import { queryErrorCodes, querySelection } from "./queryPreview.js";
  import { SnapshotWorkspace, type SnapshotActionChoice } from "./snapshotWorkspace.svelte.js";
  import { type SnapshotOptions, type SnapshotRow } from "./snapshots.js";
  import {
    selectedSourceFromNode,
    selectedSourceFromSnapshot,
    type SelectedSource,
  } from "./selectedSource.js";
  import {
    listSavedQueries,
    refreshDefinitionViews,
    subscribeSavedQueries,
  } from "./savedQueries.js";
  import type { RenditionObservation } from "./renditionText.js";
  import {
    clearSelection,
    reconcileSelection,
    selectVisibleDocuments,
    selectedTargets,
    toggleDocumentSelection,
    type SelectionState,
  } from "./selection.js";
  import {
    TAG_HOTKEYS,
    isTagHotkeyVaultID,
    loadTagHotkeys,
    saveTagHotkeys,
    type TagHotkey,
    type TagHotkeyBindings,
  } from "./tag-hotkeys.js";
  import { VerifiedUploadChannel } from "./upload.js";
  import UploadChannelNotice from "./UploadChannelNotice.svelte";
  import { UploadReconnect, type UploadConnectionState } from "./uploadReconnect.js";
  import {
    evidenceKindLabels,
    meaningSkipsPDFs,
    meaningSkipsPDFsNote,
    meaningIndexDown,
    naturalSearchFallbackNote,
    naturalSearchPlaceholder,
    naturalSearchRequest,
    naturalSearchRerank,
    rerankingNote,
    selectNaturalSearchProfile,
    type NaturalSearchMode,
  } from "./naturalSearch.js";

  type Row = {
    node: Node;
    path: string;
    match?: generated.SearchHitMatch;
    excerpt?: string;
    evidence?: string[];
    validity?: generated.DocumentResultValidity;
    naturalMode?: NaturalSearchMode;
  };
  type Snapshot = {
    directory: Node;
    rows: Row[];
    selectedID?: number;
    activeQuery: string;
    activeTagID: string;
    searchQuery: string;
    tagFilterID: string;
    taggedInspected: number;
    taggedTotal: number;
    taggedTrashed: number;
    truncated: boolean;
    sortField: SortField;
    sortDirection: SortDirection;
  };

  type Panel =
    | {
        kind:
          | "history"
          | "provenance"
          | "jobs"
          | "storage"
          | "backups"
          | "bates"
          | "export"
          | "savedQueries"
          | "trash"
          | "tagCatalog"
          | "photoImport";
      }
    | {
        kind: "versions";
        linked?: Awaited<ReturnType<typeof resolveNodeVersionLink>>;
        fromLink?: boolean;
      }
    | { kind: "termReports"; documents?: generated.Identity[] }
    | { kind: "processing"; target: Row; intent: "similar" | null; scope: string[] }
    | { kind: "rendition"; target: { attachmentID: string; path: string } }
    | { kind: "upload"; target: Node; picker: PickerKind }
    | { kind: "mailbox" | "loadFile"; target: Node };

  const panelScreens: Record<Panel["kind"], generated.TelemetryEventPropertiesScreen | null> = {
    history: "history",
    versions: "versions",
    provenance: "provenance",
    jobs: "jobs",
    storage: "storage",
    backups: "backups",
    bates: "bates",
    export: "export",
    savedQueries: "saved_queries",
    trash: "trash",
    tagCatalog: "tag_catalog",
    termReports: "term_reports",
    processing: "processing",
    rendition: "rendition",
    upload: "upload",
    mailbox: "mailbox",
    loadFile: "load_file",
    photoImport: null,
  };
  const systemPanelKinds: Panel["kind"][] = ["jobs", "backups", "storage"];

  let {
    folderPageSize = 1000,
    tagPageSize = 1000,
  }: { folderPageSize?: number; tagPageSize?: number } = $props();
  let webSession = $state("");
  let hostedRoute = $state<HostedVaultRoute | null>(parseHostedVaultRoute(webPath()));
  let hostedProviders = $state<ProviderSummary[]>([]);
  let hostedProvidersLoaded = $state(false);
  let hostedProvidersError = $state<HostedBlockingProblem | null>(null);
  let hostedDiscoveries = $state<Record<string, ProviderDiscoveryState | undefined>>({});
  let hostedVaultNames = $state<Record<string, string>>({});
  let hostedRootTick = $state(0);
  let vaultSwitcherOpen = $state(false);
  let initialHostedProvider: string | null = null;
  let localVaultLoaded = false;
  let hostedProvidersController: AbortController | undefined;
  const hostedDiscoveryControllers = new Map<string, AbortController>();

  const activeHostedProvider = $derived(
    hostedRoute ? hostedProviders.find((entry) => entry.name === hostedRoute?.provider) : undefined,
  );
  const activeHostedDiscovery = $derived(
    hostedRoute ? hostedDiscoveries[hostedRoute.provider] : undefined,
  );
  const activeHostedTarget = $derived.by<HostedVaultTarget | null>(() => {
    if (!hostedRoute) return null;
    const discoveredVault = activeHostedDiscovery?.result?.vaults.find(
      (entry) => entry.id === hostedRoute?.vaultID,
    );
    const discoveryRev = activeHostedDiscovery?.result?.config_revision ?? "";
    const providerMatches =
      activeHostedProvider !== undefined &&
      (!discoveryRev || activeHostedProvider.config_revision === discoveryRev);
    const configRevision = providerMatches
      ? activeHostedProvider.config_revision
      : discoveryRev || activeHostedProvider?.config_revision || "";
    return {
      provider: hostedRoute.provider,
      vaultID: hostedRoute.vaultID,
      configRevision,
      name:
        discoveredVault?.name ||
        hostedVaultNames[`${hostedRoute.provider}:${hostedRoute.vaultID}`] ||
        hostedRoute.provider,
      service: activeHostedProvider ? serviceName(activeHostedProvider) : hostedRoute.provider,
      origin: providerMatches ? activeHostedProvider.origin : "",
      browserOrigin: providerMatches ? activeHostedProvider.browser_origin : "",
    };
  });
  const hostedWorkspaceKey = $derived(
    activeHostedTarget ? hostedVaultKey(activeHostedTarget) : "local",
  );
  const hostedDiscoveryBlocking = $derived.by<HostedBlockingProblem | null>(() => {
    if (!hostedRoute) return null;
    if (hostedProvidersError) return hostedProvidersError;
    if (hostedProvidersLoaded && !activeHostedProvider) {
      return {
        code: "provider_unknown",
        detail: `No provider is named ${hostedRoute.provider}.`,
      };
    }
    const disc = activeHostedDiscovery;
    if (disc && !disc.loading) {
      if (disc.result && !disc.result.enabled) {
        return {
          code: "storage_disabled",
          detail: `Vault storage is off on ${activeHostedTarget?.service ?? hostedRoute.provider}.`,
        };
      }
      if (disc.code === "sign_in_required" || disc.code === "access_denied") {
        return { code: disc.code, detail: disc.error };
      }
    }
    return null;
  });

  async function loadHostedProviders(session: string): Promise<void> {
    hostedProvidersController?.abort();
    const controller = new AbortController();
    hostedProvidersController = controller;
    hostedProvidersError = null;
    try {
      const next = await listProviders(session, controller.signal);
      if (controller.signal.aborted || session !== webSession) return;
      // Clear cached discoveries whose provider config_revision changed.
      const nextRevisions = new Map(next.map((entry) => [entry.name, entry.config_revision]));
      const keptDiscoveries: Record<string, ProviderDiscoveryState | undefined> = {};
      for (const [name, state] of Object.entries(hostedDiscoveries)) {
        const rev = nextRevisions.get(name);
        if (rev && (!state?.result || state.result.config_revision === rev)) {
          keptDiscoveries[name] = state;
        }
      }
      hostedDiscoveries = keptDiscoveries;
      hostedProviders = next;
      hostedProvidersLoaded = true;
      if (initialHostedProvider && !hostedRoute) {
        const target = initialHostedProvider;
        initialHostedProvider = null;
        if (next.some((entry) => entry.name === target)) {
          vaultSwitcherOpen = true;
          void discoverHostedProvider(target, false);
        }
      }
    } catch (cause) {
      if (controller.signal.aborted || session !== webSession) return;
      if (cause instanceof APIError && cause.status === 401) {
        handleFailure(cause);
        return;
      }
      hostedProviders = [];
      hostedProvidersLoaded = true;
      if (
        cause instanceof APIError &&
        (cause.code === "hosted_browser_disabled" || cause.code === "provider_config_invalid")
      ) {
        hostedProvidersError = { code: cause.code, detail: cause.message };
      } else if (cause instanceof APIError && cause.status >= 500) {
        hostedProvidersError = {
          code: cause.code || "provider_unavailable",
          detail: cause.message,
        };
      } else if (hostedRoute) {
        hostedProvidersError = {
          code:
            cause instanceof APIError
              ? cause.code || "provider_unavailable"
              : "provider_unavailable",
          detail: cause instanceof Error ? cause.message : String(cause),
        };
      }
    }
  }

  async function discoverHostedProvider(providerName: string, force = false): Promise<void> {
    const session = webSession;
    if (!session) return;
    const existing = hostedDiscoveries[providerName];
    if (!force && existing && (existing.loading || existing.result)) return;
    hostedDiscoveryControllers.get(providerName)?.abort();
    const controller = new AbortController();
    hostedDiscoveryControllers.set(providerName, controller);
    hostedDiscoveries = {
      ...hostedDiscoveries,
      [providerName]: {
        loading: true,
        result: existing?.result ?? null,
        error: "",
        code: "",
      },
    };
    try {
      const result = await discoverProviderVaults(session, providerName, controller.signal);
      if (controller.signal.aborted || session !== webSession) return;
      const currentSummary = hostedProviders.find((entry) => entry.name === providerName);
      if (
        (hostedProvidersLoaded && !currentSummary) ||
        (currentSummary && currentSummary.config_revision !== result.config_revision)
      ) {
        await loadHostedProviders(session);
        if (controller.signal.aborted || session !== webSession) return;
      }
      const updatedNames = { ...hostedVaultNames };
      for (const v of result.vaults) {
        updatedNames[`${providerName}:${v.id}`] = v.name;
      }
      hostedVaultNames = updatedNames;
      hostedDiscoveries = {
        ...hostedDiscoveries,
        [providerName]: { loading: false, result, error: "", code: "" },
      };
    } catch (cause) {
      if (controller.signal.aborted || session !== webSession) return;
      if (cause instanceof APIError && cause.status === 401) {
        handleFailure(cause);
        return;
      }
      hostedDiscoveries = {
        ...hostedDiscoveries,
        [providerName]: {
          loading: false,
          result: null,
          error: cause instanceof Error ? cause.message : String(cause),
          code: cause instanceof APIError ? cause.code : "",
        },
      };
    }
  }

  function ensureLocalVaultLoaded(session: string): void {
    if (localVaultLoaded || !session) return;
    localVaultLoaded = true;
    void loadRoot();
    void loadTagCatalog();
    void loadNaturalProfiles(session);
  }

  function selectLocalVault(): void {
    navOpen = false;
    if (!hostedRoute) return;
    hostedRoute = null;
    photoMode = false;
    docsPage = null;
    pushPhotoHistory(null, "/");
    ensureLocalVaultLoaded(webSession);
  }

  function enterHostedRoute(next: HostedVaultRoute): void {
    navOpen = false;
    activePanel = null;
    cancelReader();
    shortcutHelpOpen = false;
    manageTagsTarget = null;
    batchTagsTargets = null;
    photoMode = false;
    docsPage = null;
    hostedRoute = next;
  }

  function selectHostedVault(provider: ProviderSummary, vaultID: string, vaultName: string): void {
    if (photoMode && retainedPhotoEditor() && !retainedPhotoEditor()!.canChangeTarget()) return;
    hostedVaultNames = { ...hostedVaultNames, [`${provider.name}:${vaultID}`]: vaultName };
    const next: HostedVaultRoute = { provider: provider.name, vaultID };
    const changed =
      hostedRoute?.provider !== next.provider || hostedRoute?.vaultID !== next.vaultID;
    enterHostedRoute(next);
    if (changed) {
      pushPhotoHistory(null, hostedVaultRoutePath(provider.name, vaultID));
    } else {
      hostedRootTick += 1;
    }
  }

  async function refreshHostedVaults(): Promise<void> {
    const session = webSession;
    if (!session) return;
    await loadHostedProviders(session);
    if (session !== webSession) return;
    if (hostedRoute) {
      await discoverHostedProvider(hostedRoute.provider, true);
    }
  }

  let hasProductions = $state(false);
  let redactionAvailable = $state(false);
  let productionsDiscoveryRevision = $state(0);
  $effect(() => {
    void productionsDiscoveryRevision;
    const session = webSession;
    if (!session || hostedRoute) return;
    const controller = new AbortController();
    const live = () => !controller.signal.aborted && session === webSession;
    const onFailure = (cause: unknown) => {
      if (live() && cause instanceof APIError && cause.status === 401) handleFailure(cause);
    };
    for (const listing of [
      generated.listPackages({ limit: 1 }, { session, signal: controller.signal }),
      generated.listBatesExports({ limit: 1 }, { session, signal: controller.signal }),
    ]) {
      void listing
        .then((result) => {
          if (live()) hasProductions ||= result.items.length > 0;
        })
        .catch(onFailure);
    }
    void generated
      .pageRuntime({ session, signal: controller.signal })
      .then((runtime) => {
        if (live()) redactionAvailable = runtime.runtime_available;
      })
      .catch(onFailure);
    return () => controller.abort();
  });
  let nodeVersionHash = $state(location.hash);
  const nodeVersionSelection = $derived(parseNodeVersionLink(nodeVersionHash));
  const nodeVersionKey = $derived(
    nodeVersionSelection &&
      ("error" in nodeVersionSelection
        ? "invalid"
        : JSON.stringify([nodeVersionSelection.nodeId, nodeVersionSelection.versionId])),
  );
  const invalidNodeVersionLink =
    "Invalid node/version link. Use a positive node ID and a version UUID.";
  let nodeVersionError = $state("");
  let nodeVersionLoading = $state(false);

  $effect(() => {
    const session = webSession;
    void nodeVersionKey;
    return untrack(() => {
      const selection = nodeVersionSelection;
      const panel = activePanel?.kind === "versions" ? activePanel : null;
      nodeVersionError = "";
      nodeVersionLoading = false;
      if (!session || !selection || hostedRoute) {
        if (panel?.fromLink) activePanel = null;
        return;
      }
      if (
        !("error" in selection) &&
        panel?.linked?.node.id === selection.nodeId &&
        panel.linked.version.id === selection.versionId
      )
        return;
      const sameNode = !("error" in selection) && panel?.linked?.node.id === selection.nodeId;
      activePanel = sameNode ? panel! : { kind: "versions" as const };
      activePanel.fromLink = true;
      const target = activePanel;
      if ("error" in selection) {
        nodeVersionError = invalidNodeVersionLink;
        return;
      }
      const controller = new AbortController();
      let current = true;
      nodeVersionLoading = true;
      void resolveNodeVersionLink(session, selection, controller.signal)
        .then((resolved) => {
          if (current && activePanel === target) target.linked = resolved;
        })
        .catch((cause: unknown) => {
          if (!current || activePanel !== target) return;
          if (cause instanceof APIError && cause.status === 401) handleFailure(cause);
          else if (cause instanceof APIError && cause.status === 404)
            nodeVersionError = "The linked node or version is missing or purged.";
          else
            nodeVersionError =
              cause instanceof Error ? cause.message : "The linked version is unavailable.";
        })
        .finally(() => {
          if (current) nodeVersionLoading = false;
        });
      return () => {
        current = false;
        controller.abort();
      };
    });
  });

  const photoUndo = $derived.by(() => {
    void webSession;
    return new PhotoUndoState();
  });
  const hiddenAccess = $derived(
    webSession ? new HiddenAccess(webSession, handleFailure) : undefined,
  );
  let keySignInEnabled = $state(false);
  let keySession = $state(false);
  // A host app that marks its embedded view also signs the tab in, so the page has no session of its own to lock.
  const hostSignsIn =
    (globalThis as { __KENN_EMBEDDED_KENN_LINKS__?: unknown }).__KENN_EMBEDDED_KENN_LINKS__ ===
    true;
  const showSessionAction = $derived(keySession || !hostSignsIn);
  const sessionActionLabel = $derived(keySession ? "Sign out" : "Lock web session");
  let apiKey = $state("");
  let signInPending = $state(false);
  let disposeBrowserSession: (() => void) | undefined;
  let mounted = false;
  let telemetryReporting = $state.raw<ReturnType<typeof startTelemetryReporting>>();
  let sessionReporting: ReturnType<typeof startSessionReporting> | undefined;
  const tiles = mapTiles();
  const isMapPath = (path: string) => path === "/photos/map" || path.startsWith("/photos/map/");
  const isPhotoPath = (path: string) =>
    isMapPath(path) ||
    ["/photos", "/photos/hidden", "/photos/albums", "/photos/people"].includes(path) ||
    path.startsWith("/photos/albums/");
  let photoMode = $state(isPhotoPath(webPath()));
  let openedPhotos = false;
  $effect(() => {
    if (photoMode) openedPhotos = true;
  });
  $effect(() => {
    const access = hiddenAccess;
    if (!access) return;
    let attempted = false;
    const leave = () => {
      if (attempted || !openedPhotos) return;
      attempted = true;
      clearPhoto();
      void access.lock();
    };
    const pagehide = () => {
      if (openedPhotos) access.pagehide();
      leave();
    };
    const resume = () => {
      attempted = false;
    };
    const visibility = () => {
      if (document.visibilityState === "visible") resume();
      else leave();
    };
    document.addEventListener("visibilitychange", visibility);
    window.addEventListener("pagehide", pagehide);
    window.addEventListener("pageshow", resume);
    if (document.visibilityState === "hidden") untrack(leave);
    return () => {
      access.dispose();
      document.removeEventListener("visibilitychange", visibility);
      window.removeEventListener("pagehide", pagehide);
      window.removeEventListener("pageshow", resume);
    };
  });
  let photoPath = $state(webPath());
  $effect(() => {
    void photoPath;
    void photoMode;
    const access = hiddenAccess;
    return () => access?.cancelSetup();
  });
  const mapMode = $derived(photoMode && isMapPath(photoPath));
  const mapAlbumID = $derived(
    photoPath.startsWith("/photos/map/") ? photoPath.slice("/photos/map/".length) : "",
  );
  const hiddenMode = $derived(photoMode && photoPath === "/photos/hidden");
  const albumID = $derived(
    photoPath.startsWith("/photos/albums/") ? photoPath.slice("/photos/albums/".length) : "",
  );
  const albumScopeID = $derived(albumID || mapAlbumID);
  let photoAlbums = $state<PhotoAlbums>();
  const scopedAlbum = $derived(photoAlbums?.items.find((item) => item.id === albumScopeID));
  const missingPhotoAlbum = $derived(missingAlbum(photoAlbums, albumScopeID));
  let peopleView = $state<People>();
  let albumPhotos = $state<Photos>();
  let mapPhotos = $state<Photos>();
  let dragOver = $state("");
  const hashWithoutPhoto = () => {
    const params = new URLSearchParams(location.hash.slice(1));
    params.delete("photo");
    const fragment = params.toString();
    return fragment ? `#${fragment}` : "";
  };
  let hiddenPhotoActionError = $state("");
  let hiddenWorkspace = $state<HiddenPhotos>();
  const shortcutManager = createShortcutManager();
  let libraryWorkspace = $state<PhotosWorkspace>();
  let photoID = $state(new URLSearchParams(location.hash.slice(1)).get("photo") ?? "");
  const activePhotos = () =>
    hiddenMode
      ? hiddenWorkspace?.activePhotos()
      : albumID
        ? albumPhotos
        : mapMode
          ? mapPhotos
          : photoState?.photos;
  const retainedPhotoEditor = () =>
    hiddenMode
      ? hiddenWorkspace?.retainedEditor()
      : (activePhotos()?.cullEditor ?? activePhotos()?.authored);
  // A discarded workspace takes its draft with it, so the draft cannot hold the viewer open.
  function clearPhoto(discarded = false) {
    if (!photoID) return;
    const photos = activePhotos();
    if (changePhoto("", "close", discarded) && photos) photos.viewerReturn = undefined;
  }
  // Another vault or a linked version replaces the drawer a running upload or import belongs to.
  function leavesTransfer(url: URL): boolean {
    const next = parseHostedVaultRoute(webPath(url.pathname));
    if (next?.provider !== hostedRoute?.provider || next?.vaultID !== hostedRoute?.vaultID)
      return true;
    return !hostedRoute && url.hash !== nodeVersionHash && parseNodeVersionLink(url.hash) !== null;
  }
  const photoNavigation = photoNavigationGuard((url) => {
    if (transferRunning() && leavesTransfer(url)) {
      askToStopTransfer();
      return true;
    }
    const id = new URLSearchParams(url.hash.slice(1)).get("photo") ?? "";
    return (
      (webPath(url.pathname) !== photoPath || id !== photoID) &&
      photoMode &&
      !!retainedPhotoEditor() &&
      !retainedPhotoEditor()!.canChangeTarget()
    );
  });
  onMount(() => photoNavigation.listen());
  function pushPhotoHistory(state: Record<string, unknown> | null, url: string) {
    photoNavigation.push(state, webURL(url));
    nodeVersionHash = location.hash;
    if (!isPhotoPath(webPath())) docsPage = pageAt(webPath());
  }
  const photoDraftDirty = $derived(photoMode && retainedPhotoEditor()?.dirty);
  function guardUnload(event: BeforeUnloadEvent) {
    if (!transferRunning() && !photoDraftDirty) return;
    event.preventDefault();
    event.returnValue = "";
  }
  type DocsPage = "searches" | "productions" | "imports" | "trash" | "settings";
  const docsPageTitles: Record<DocsPage, string> = {
    searches: "Searches",
    productions: "Productions",
    imports: "Imports",
    trash: "Trash",
    settings: "Settings",
  };
  function pageAt(path: string): DocsPage | null {
    return path === "/searches" ||
      path === "/productions" ||
      path === "/imports" ||
      path === "/trash" ||
      path === "/settings"
      ? (path.slice(1) as DocsPage)
      : null;
  }
  let docsPage = $state(pageAt(webPath()));
  const docsScreens: Record<DocsPage, generated.TelemetryEventPropertiesScreen | null> = {
    searches: "saved_queries",
    productions: "bates",
    imports: "collections",
    trash: "trash",
    settings: "settings",
  };
  function openDocsPage(page: DocsPage | null) {
    navOpen = false;
    if (docsPage === page) return;
    const leavingSettings = docsPage === "settings";
    pushPhotoHistory(null, `${page ? `/${page}` : "/"}${location.search}${location.hash}`);
    // Settings replaces the fragment with its section name; the kept query returns with the page.
    if (leavingSettings && savedQueryDraft) replaceQueryURL(savedQueryDraft);
  }
  const leavePage = () => openDocsPage(null);
  let settingsSection = $state(settingsSectionFromHash(location.hash));
  function openSettings(section = "backups") {
    if (photoMode && retainedPhotoEditor() && !retainedPhotoEditor()!.canChangeTarget()) return;
    closePanel(activePanel)();
    navOpen = false;
    if (photoMode) {
      clearPhotoNotice();
      hiddenPhotoActionError = "";
      const previous = activePhotos();
      if (previous) previous.viewerReturn = undefined;
      photoID = "";
      photoMode = false;
    }
    settingsSection = settingsSectionFromHash(`#${section}`);
    pushPhotoHistory(null, `/settings${location.search}#${settingsSection}`);
  }
  provideSettingsNavigation(openSettings);
  function syncPhotoLocation() {
    if (photoNavigation.blocked()) return;
    nodeVersionHash = location.hash;
    const currentPath = webPath();
    const nextHosted = parseHostedVaultRoute(currentPath);
    if (nextHosted) {
      enterHostedRoute(nextHosted);
      if (webSession && !hostedDiscoveries[nextHosted.provider]) {
        void discoverHostedProvider(nextHosted.provider, false);
      }
      photoNavigation.accept();
      return;
    }
    if (hostedRoute) {
      hostedRoute = null;
      if (webSession) ensureLocalVaultLoaded(webSession);
    }
    if (!isPhotoPath(currentPath)) docsPage = pageAt(currentPath);
    if (docsPage === "settings") settingsSection = settingsSectionFromHash(location.hash);
    clearPhotoNotice();
    const id = new URLSearchParams(location.hash.slice(1)).get("photo") ?? "",
      path = webPath();
    const showing = photoMode && path === photoPath;
    // Album views are recreated when their path changes, so only the open album can keep a return record.
    const photos =
      path === "/photos/hidden"
        ? hiddenWorkspace?.activePhotos()
        : isMapPath(path)
          ? mapPhotos
          : path === "/photos"
            ? photoState?.photos
            : showing && albumID
              ? albumPhotos
              : undefined;
    const workspace = path === "/photos/hidden" ? hiddenWorkspace : libraryWorkspace;
    const record = history.state?.photoReturn as PhotoReturn | undefined;
    if (id && photos) {
      if (!photoID && showing && record?.contextID === photos.contextID && workspace) {
        workspace.captureReturn();
        photoNavigation.replace(
          { ...history.state, photoReturn: photos.viewerReturn },
          location.href,
        );
      } else if (!showing || id !== photoID) {
        // Back and Forward also fire hashchange. Reading the record again would replace the one
        // just captured with a copy, which loses the grid position held with it.
        photos.viewerReturn = record?.contextID === photos.contextID ? record : undefined;
        if (photos.viewerReturn) photos.scrollTop = photos.viewerReturn.scrollTop;
      }
    } else if (isPhotoPath(path) && photos?.viewerReturn)
      photos.scrollTop = photos.viewerReturn.scrollTop;
    if (path !== photoPath) revalidatedChangeID = null;
    photoMode = isPhotoPath(path);
    if (photoMode) photoPath = path;
    photoID = id;
    photoNavigation.accept();
  }
  function changePhoto(id: string, mode: "open" | "step" | "close", discarded = false) {
    if (
      !discarded &&
      id !== photoID &&
      retainedPhotoEditor() &&
      !retainedPhotoEditor()!.canChangeTarget()
    )
      return false;
    const record = history.state?.photoReturn as PhotoReturn | undefined;
    const photos = activePhotos();
    if (mode === "close" && record && photos && record.contextID === photos.contextID)
      history.back();
    else {
      const url = new URL(location.href);
      const params = new URLSearchParams(url.hash.slice(1));
      if (id) params.set("photo", id);
      else params.delete("photo");
      url.hash = params.toString();
      if (mode === "open")
        pushPhotoHistory({ photoReturn: activePhotos()?.viewerReturn }, url.href);
      else photoNavigation.replace(history.state, url.href);
    }
    nodeVersionHash = location.hash;
    photoID = id;
    return true;
  }
  let photoState = $state<PhotoWorkspace>();
  let photoValidated = $state(false);
  // Library views render only once access is validated; Hidden checks its own access.
  const photoSearchable = $derived(
    photoMode &&
      photoPath !== "/photos/albums" &&
      photoPath !== "/photos/people" &&
      searchablePhotoView(albumID, mapMode) &&
      (hiddenMode || photoValidated),
  );
  let photoAccessError = $state("");
  let photoChangeID: string | undefined;
  let photoEventError = $state("");
  let revalidatedChangeID: string | undefined | null = null;
  let photoAccessChecked = false;
  let photoConcealed = false;
  let photoAccessVersion = 0;
  const maxPhotoAccessFailures = 3;
  let checkPhotoAccess: (() => Promise<void>) | undefined;
  function discardLibrary() {
    revalidatedChangeID = null;
    photoAccessVersion++;
    photoState?.photos.dispose();
    const deleting = photoState?.cache.dispose();
    photoState = undefined;
    return deleting;
  }
  function invalidateLibrary(clearViewer = true) {
    if (clearViewer || mapPhotos?.loading || mapPhotos?.staged) revalidatedChangeID = null;
    if (clearViewer && !hiddenMode) clearPhoto();
    photoValidated = false;
    photoConcealed = true;
    photoAccessVersion++;
    albumPhotos?.cancelPending();
    albumPhotos?.concealMetadata();
    mapPhotos?.cancelPending();
    mapPhotos?.concealMetadata();
    return concealPhotoWorkspace(photoState);
  }
  // Album views share Library's preview cache, so revalidation refreshes whichever list is open.
  async function revalidateLibrary(
    state: PhotoWorkspace,
    photos: Photos | undefined,
    valid: () => boolean,
  ) {
    if (!photos) {
      return recreatePhotoPreviewCache(state, webSession, handleFailure, valid);
    }
    const view = { photos, cache: state.cache };
    const revalidated = await revalidatePhotoWorkspace(view, webSession, handleFailure, valid);
    state.cache = view.cache;
    return revalidated;
  }
  async function acceptPhotoAccess(result: generated.PhotoHiddenState, configuredVersion: number) {
    hiddenAccess?.recordConfigured(result.configured, configuredVersion);
    const changed = result.change_id !== photoChangeID;
    // The refreshed workspace reports an open photo that is no longer listed, so the viewer stays.
    if (photoState && changed) await invalidateLibrary(false);
    // Hiding or unhiding changes album counts and covers. The server omits change_id until the first hide.
    if (photoAccessChecked && changed) void photoAlbums?.load();
    photoAccessChecked = true;
    photoChangeID = result.change_id;
    if (!photoMode || hiddenMode) {
      applyPersonPhotos();
      return;
    }
    const state = photoState;
    const photos = albumID
      ? albumPhotos
      : mapMode
        ? mapPhotos
        : photoPath === "/photos/albums" || photoPath === "/photos/people"
          ? undefined
          : state?.photos;
    if (photos?.hiding || photos?.trashing || (photoConcealed && photos?.loading)) return;
    const version = photoAccessVersion;
    if (state && photoConcealed) {
      const valid = () => version === photoAccessVersion;
      if (
        photos?.projection === "map" &&
        photos.started &&
        !photos.staged &&
        !photos.loading &&
        revalidatedChangeID === result.change_id
      ) {
        if (!(await photos.revalidateAuthored(valid)) || !valid()) return;
        if (!(await recreatePhotoPreviewCache(state, webSession, handleFailure, valid))) return;
      } else {
        revalidatedChangeID = null;
        if (
          !(await revalidateLibrary(
            state,
            photos?.projection === "map" && !photos.started ? undefined : photos,
            valid,
          )) ||
          !valid()
        )
          return;
        revalidatedChangeID = result.change_id;
      }
    }
    if (version !== photoAccessVersion || document.visibilityState !== "visible") return;
    photoState ??= {
      photos: new Photos(webSession, handleFailure, false, undefined, {
        undoState: photoUndo,
        hiddenAccess,
      }),
      cache: new PhotoPreviewCache(webSession, handleFailure),
    };
    revalidatedChangeID = result.change_id;
    photoConcealed = false;
    photoValidated = true;
    photoAccessError = "";
    applyPersonPhotos();
  }

  $effect(() => {
    if (!webSession) return;
    return () => {
      hiddenPhotoActionError = "";
      pendingPerson = undefined;
      discardLibrary();
      photoValidated = false;
      photoChangeID = undefined;
      photoAccessChecked = false;
    };
  });
  $effect(() => {
    if (!webSession) return;
    const albums = new PhotoAlbums(webSession, handleFailure, (id) => photosChanged(undefined, id));
    photoAlbums = albums;
    return () => {
      albums.dispose();
      photoAlbums = undefined;
    };
  });
  $effect(() => {
    if (!webSession) return;
    const people = new People(webSession, handleFailure, hiddenAccess, onpersonchanged);
    peopleView = people;
    return () => {
      people.dispose();
      peopleView = undefined;
    };
  });
  $effect(() => {
    const people = peopleView;
    const visible =
      photoMode &&
      photoPath === "/photos/people" &&
      photoValidated &&
      !photoConcealed &&
      !hiddenAccess?.lockError;
    void hiddenAccess?.scope;
    if (!people) return;
    untrack(() => {
      people.conceal();
      if (visible) void people.load();
    });
    return () => people.conceal();
  });
  function albumQuery(id: string): Query {
    return {
      v: 1,
      syntax: "advanced",
      mode: "lexical",
      text: "",
      filters: { set_ids: [id] },
      sort: { field: "added_time", direction: "desc" },
    };
  }
  $effect(() => {
    const session = webSession;
    const id = albumScopeID;
    if (!session || !id) {
      albumPhotos = undefined;
      return;
    }
    const photos = new Photos(session, handleFailure, false, albumQuery(id), {
      undoState: photoUndo,
      hiddenAccess,
    });
    albumPhotos = photos;
    return () => photos.dispose();
  });
  $effect(() => {
    const state = photoState;
    const id = mapAlbumID;
    if (!mapMode || !tiles.tile_url || !state) {
      mapPhotos = undefined;
      return;
    }
    const inherited = untrack(() =>
      id ? (albumPhotos?.query ?? albumQuery(id)) : state.photos.query,
    );
    const photos = new Photos(
      webSession,
      handleFailure,
      false,
      {
        ...inherited,
        sort: { field: "capture_time", direction: "desc" },
        filters: {
          ...inherited.filters,
          gps_bounds: inherited.filters.gps_bounds ?? {
            south: "-90",
            west: "-180",
            north: "90",
            east: "180",
          },
        },
      },
      { projection: "map", undoState: photoUndo, hiddenAccess },
    );
    mapPhotos = photos;
    return () => photos.dispose();
  });
  $effect(() => {
    void photoPath;
    const albums = photoAlbums;
    if (photoMode && albums) untrack(() => void albums.load());
  });
  $effect(() => {
    if (!webSession || !photoMode) return;
    const session = webSession;
    const hidden = hiddenMode;
    // Library, the album index, and each album are separate views; leaving one conceals it until access is checked again.
    void photoPath;
    let current = true;
    let pending = false;
    let failures = 0;
    let controller = new AbortController();
    const conceal = () => {
      void invalidateLibrary(false);
    };
    const check = async () => {
      if (pending || hidden || document.visibilityState !== "visible") return;
      pending = true;
      controller = new AbortController();
      try {
        const requestedAt = Date.now();
        const configuredVersion = hiddenAccess!.configuredVersion;
        const result = await generated.getPhotoHiddenState({
          session,
          signal: AbortSignal.any([controller.signal, AbortSignal.timeout(2000)]),
        });
        failures = 0;
        if (current && !controller.signal.aborted) {
          hiddenAccess?.acceptState(result, requestedAt);
          await acceptPhotoAccess(result, configuredVersion);
        }
      } catch (cause) {
        if (!current || controller.signal.aborted) return;
        const denied = cause instanceof APIError && (cause.status === 401 || cause.status === 403);
        // Library photos are not secret; conceal on denial, or once transient failures persist.
        if (!denied && ++failures < maxPhotoAccessFailures && photoValidated) return;
        if (denied || !photoConcealed || !mapPhotos?.staged) void invalidateLibrary(denied);
        photoAccessError = cause instanceof Error ? cause.message : String(cause);
        if (cause instanceof APIError && cause.status === 401) handleFailure(cause);
      } finally {
        pending = false;
      }
    };
    checkPhotoAccess = check;
    const visibility = () => {
      if (document.visibilityState !== "visible") {
        controller.abort();
        conceal();
      } else void check();
    };
    document.addEventListener("visibilitychange", visibility);
    if (document.visibilityState === "visible") void check();
    else conceal();
    const poll = setInterval(() => void check(), 2000);
    return () => {
      current = false;
      checkPhotoAccess = undefined;
      controller.abort();
      clearInterval(poll);
      document.removeEventListener("visibilitychange", visibility);
      if (!hidden) void invalidateLibrary(false);
    };
  });
  // Any commit to data Photos reads refreshes every open view: lists reload their loaded prefix, and
  // single-photo viewers read their own photos again. Starting while a list is still
  // loading would abort that read, so the pass waits for it.
  async function photoChanged(change: PhotoChange) {
    // A concealed Library reloads when access is checked again, so the change waits for that.
    if (!photoValidated && !hiddenMode) return false;
    // Edits never wait for a pass; the pass waits for them.
    if (mutationsInFlight()) return false;
    const lists = [
      photoState?.photos,
      albumPhotos,
      mapPhotos,
      hiddenWorkspace?.activePhotos(),
    ].filter((photos): photos is Photos => !!photos);
    // The People directory reloads on return, so only an open one refreshes.
    const people = photoPath === "/photos/people" ? peopleView : undefined;
    if (lists.some((photos) => photos.loading) || people?.loading || people?.suggestions.loading)
      return false;
    // Documents show the same files, so they reload when the user returns to them.
    pendingPhotoDocuments = true;
    for (const photos of lists)
      if (photos.started || photos.loading) photos.resumeStaged = !!change.resume;
    let listRefreshed = false;
    try {
      await settleReads([
        photosChanged(undefined, undefined, true),
        hiddenWorkspace?.refresh(true),
        refreshDefinitions(),
        people?.refresh(),
      ]);
      listRefreshed = true;
      if (people?.suggestions.error) throw new Error(people.suggestions.error);
    } finally {
      // A viewer's unavailable result must land after any older list rows.
      await settleReads(lists.map((photos) => photos.changed({ ...change, listRefreshed })));
    }
  }
  async function refreshDefinitions() {
    const shown = albumID ? albumPhotos : mapMode ? mapPhotos : photoState?.photos;
    await settleReads([
      // Choices already on screen stay enabled, so an open keyword list survives the pass.
      loadTagCatalog(false, tagCatalog.length > 0).then(() => {
        if (tagCatalogError) throw new Error(tagCatalogError);
      }),
      shown?.authored.refreshAssignedTags(),
      hiddenWorkspace?.activePhotos()?.authored.refreshAssignedTags(),
      refreshDefinitionViews(webSession),
    ]);
  }
  $effect(() => {
    const session = webSession;
    // Concealment and access checks do not reopen the stream; that would drop changes and
    // force another full refresh after every navigation.
    if (!session || !photoMode) return;
    // A dropped stream reconnects on its own, so only a second drop in a row is shown.
    let drops = 0;
    const watcher = watchPhotoEvents(
      session,
      photoChanged,
      (cause) => {
        if (cause instanceof APIError && cause.status === 401) handleFailure(cause);
        else if (drops++) photoEventError = cause instanceof Error ? cause.message : String(cause);
      },
      () => {
        drops = 0;
        photoEventError = "";
      },
    );
    return () => {
      watcher.stop();
      photoEventError = "";
    };
  });

  function clearPhotoNotice() {
    if (photoAlbums) {
      photoAlbums.notice = "";
      photoAlbums.noticeID = "";
      photoAlbums.error = "";
    }
  }

  let pendingPerson = $state<{ id: string; name: string; hidden: boolean; scope?: number }>();
  function applyPersonPhotos() {
    if (!pendingPerson) return false;
    if (
      pendingPerson.hidden &&
      (pendingPerson.scope !== hiddenAccess?.scope || !hiddenAccess?.deadline)
    ) {
      pendingPerson = undefined;
      return false;
    }
    const photos = pendingPerson.hidden
      ? hiddenWorkspace?.activePhotos()
      : photoValidated
        ? photoState?.photos
        : undefined;
    if (!photos) return false;
    if (retainedPhotoEditor() && !retainedPhotoEditor()!.canChangeTarget()) {
      pendingPerson = undefined;
      return false;
    }
    if (
      !photos.setQuery({
        ...photos.query,
        text: "",
        sort: photoSearchSort({ text: "", syntax: photos.query.syntax }),
        filters: { person_ids: [pendingPerson.id] },
      })
    ) {
      pendingPerson = undefined;
      return false;
    }
    photos.personFilter = { id: pendingPerson.id, name: pendingPerson.name };
    pendingPerson = undefined;
    return true;
  }
  $effect(() => {
    if (
      pendingPerson?.hidden &&
      (!hiddenMode || pendingPerson.scope !== hiddenAccess?.scope || !hiddenAccess?.deadline)
    ) {
      pendingPerson = undefined;
      return;
    }
    if (hiddenMode && hiddenWorkspace?.activePhotos() && pendingPerson) untrack(applyPersonPhotos);
  });
  function openPersonPhotos(personID: string, name: string, hidden = hiddenMode) {
    const photos = activePhotos();
    if (photos?.hiding || photos?.trashing) {
      pendingPerson = undefined;
      retainedPhotoEditor()?.unavailable(
        "A photo change is in progress. Try again when it finishes.",
      );
      return;
    }
    if (retainedPhotoEditor() && !retainedPhotoEditor()!.canChangeTarget()) return;
    pendingPerson = { id: personID, name, hidden, scope: hidden ? hiddenAccess?.scope : undefined };
    // A refused filter clears pendingPerson and keeps the current view.
    if (applyPersonPhotos() || pendingPerson) navigatePhotos(hidden ? "/photos/hidden" : "/photos");
  }
  function onpersonchanged(id: string, name: string, survivorID = id) {
    const faces = activePhotos()?.faceEditor;
    if (faces?.version) void faces.load(faces.version);
    const affected = new Set([activePhotos(), ...siblingPhotoLists()]);
    for (const photos of new Set([
      photoState?.photos,
      albumPhotos,
      mapPhotos,
      hiddenWorkspace?.activePhotos(),
    ])) {
      if (!photos) continue;
      if (photos.personFilter?.id === id) photos.personFilter = { id: survivorID, name };
      if (survivorID !== id && photos.query.filters.person_ids?.includes(id)) {
        void photos.setQuery({
          ...photos.query,
          filters: {
            ...photos.query.filters,
            person_ids: [
              ...new Set(
                photos.query.filters.person_ids.map((personID) =>
                  personID === id ? survivorID : personID,
                ),
              ),
            ],
          },
        });
      } else if (affected.has(photos) && photos.dependsOnPeople) void refreshForPeople(photos);
    }
    queuePhotoDocumentsRefresh();
  }

  function navigatePhotos(path: string) {
    if (
      photoMode &&
      (path !== photoPath || photoID) &&
      retainedPhotoEditor() &&
      !retainedPhotoEditor()!.canChangeTarget()
    )
      return;
    clearPhotoNotice();
    navOpen = false;
    if (photoMode && path === photoPath && path === webPath() && !photoID) return;
    if (!photoMode || path !== photoPath) void invalidateLibrary(false);
    if (path !== photoPath) revalidatedChangeID = null;
    hiddenPhotoActionError = "";
    const previous = activePhotos();
    if (previous) previous.viewerReturn = undefined;
    photoMode = true;
    photoPath = path;
    photoID = "";
    pushPhotoHistory(null, `${path}${location.search}${hashWithoutPhoto()}`);
    if (path === "/photos/albums")
      void tick().then(() =>
        document.querySelector<HTMLButtonElement>("[data-albums-nav]")?.focus(),
      );
  }

  function switchWorkspace(photos: boolean) {
    if (!photos && photoMode && retainedPhotoEditor() && !retainedPhotoEditor()!.canChangeTarget())
      return;
    if (photos) {
      navigatePhotos(
        photoMode || photoPath === "/photos/hidden" || !photoPath.startsWith("/photos")
          ? "/photos"
          : photoPath,
      );
      return;
    }
    clearPhotoNotice();
    navOpen = false;
    if (!photoMode) {
      leavePage();
      return;
    }
    hiddenPhotoActionError = "";
    const previous = activePhotos();
    if (previous) previous.viewerReturn = undefined;
    photoID = "";
    photoMode = false;
    pushPhotoHistory(
      null,
      `${docsPage ? `/${docsPage}` : "/"}${location.search}${hashWithoutPhoto()}`,
    );
  }
  let uploadChannel = $state<VerifiedUploadChannel | null>(null);
  let uploadChannelError = $state("");
  let uploadConnectionState = $state<UploadConnectionState>("connecting");
  let uploadReconnect: UploadReconnect | undefined;
  let reconnectFocus: Element | null = null;
  let reconnectFocusPending = false;
  const reconnectUpload = (): void => {
    reconnectFocus = document.activeElement?.closest('[role="dialog"]') ?? null;
    reconnectFocusPending = !!document.activeElement?.matches(".notice button");
    uploadReconnect?.retry();
  };
  let directory = $state<Node | null>(null);
  let rows = $state<Row[]>([]);
  let stack = $state<Snapshot[]>([]);
  let selectedID = $state<number | undefined>();
  let bulkSelection = $state<SelectionState>(clearSelection());
  let searchQuery = $state("");
  let activeQuery = $state("");
  let activeSearchProfileName = $state("");
  let submittedSearchQuery = $state("");
  let tagFilterID = $state("");
  let activeTagID = $state("");
  let taggedInspected = $state(0);
  let taggedTotal = $state(0);
  let taggedTrashed = $state(0);
  let tagCatalog = $state<Tag[]>([]);
  let tagCatalogTotal = $state(0);
  let tagCatalogListed = $state(0);
  let tagCatalogLoading = $state(false);
  let tagCatalogError = $state("");
  let vaultID = $state("");
  function applyVaultID(id: string | undefined) {
    const next = isTagHotkeyVaultID(id) ? id : "";
    if (vaultID === next) return;
    vaultID = next;
    tagHotkeys = next ? loadTagHotkeys(next) : {};
  }

  $effect(() => {
    const session = webSession;
    if (!session || !photoMode || untrack(() => !!vaultID)) return;
    const controller = new AbortController();
    void generated
      .auditStatus({}, { session, signal: controller.signal })
      .then((status) => {
        if (controller.signal.aborted) return;
        applyVaultID(status.vault_id);
      })
      .catch((cause) => {
        if (!controller.signal.aborted) handleFailure(cause);
      });
    return () => controller.abort();
  });

  let tagHotkeys = $state<TagHotkeyBindings>({});
  let removingTag = $state(false);
  let pendingTagHotkey = $state<TagHotkey | "">("");
  let shortcutNotice = $state("");
  let searchFocused = $state(false);
  // The inspector keeps its width, so a narrow table drops Modified, then Type.
  let browserWidth = $state(1000);
  // Advanced results sit beside their filters, so the table has less room.
  let snapshotResultsWidth = $state(700);
  let shortcutError = $state("");
  let shortcutHelpOpen = $state(false);
  let searchInputEl = $state<HTMLInputElement>();
  let selectedTags = $state<Tag[]>([]);
  let selectedTagsTotal = $state(0);
  let selectedTagsLoading = $state(false);
  let selectedTagsError = $state("");
  let selectedLiveNode = $state<Node | null>(null);
  let selectedLiveSourceKey = $state("");
  let inspectorGeneration = $state(0);
  let reader = $state<{ source: SelectedSource; revision: number }>();
  let readerRequest = 0;
  let readerStep = $state<AbortController>();
  // The page error that predates the reader's latest step, which that step's result replaces.
  let readerStaleError = $state<unknown>();
  let loading = $state(false);
  // The load in progress rereads the list on screen.
  let reloading = $state(false);
  let searchPending = $state(false);
  // The search to run again: the pending one, else the one shown. The box may hold an unsent draft.
  const submittedQuery = $derived(searchPending ? submittedSearchQuery : activeQuery);
  let naturalProfiles = $state<ProcessingProfileSummary[]>([]);
  let naturalSearchMode = $state<NaturalSearchMode>("names");
  let searchSyntax = $state<Query["syntax"]>("simple");
  let naturalRerank = $state(false);
  let naturalSearchNote = $state("");
  let naturalProfilesError = $state("");
  let naturalProfilesLoaded = $state(false);
  // Shown as the shared Turn on hint rather than as text.
  const searchByMeaningOff = "Search by meaning is off";
  // Setup can outlast the Settings page, so its request and result belong to the session.
  let localText = $state<SearchByMeaningSetup>({
    reading: false,
    readError: "",
    pending: false,
    error: "",
  });
  let localTextRead: AbortController | undefined;
  let restartOwed = $state(false);
  let setupConfirmation = $state<PhotoCullConfirmation>();
  // One restart serves the search hint and Settings, so a restart started in one is disabled in the other.
  const restart = new DocbankRestart(
    (globalThis as { __KENN_EMBEDDED_KENN_LINKS__?: unknown }).__KENN_EMBEDDED_KENN_LINKS__ ===
      true,
    () => webSession,
    (cause) => handleFailure(cause),
  );
  let naturalRerankPending = $state(false);
  let naturalProfileDefaultPending = $state<{ request: number; session: string } | null>(null);
  let profileGeneration = 0;
  let error = $state("");
  // A failed load that left no files on screen, and how to run it again. Other failures use `error`.
  // `rereadOnReturn` is set when reading the open folder or tag on window return repeats that load.
  let loadFailure = $state.raw<{
    cause: unknown;
    retry: () => void;
    rereadOnReturn: boolean;
    title: string;
  } | null>(null);
  let truncated = $state(false);
  // A count beside a failed load would read as a real zero.
  const countUnknown = $derived(rows.length === 0 && loadFailure !== null);
  let sortField = $state<SortField>("name");
  let sortDirection = $state<SortDirection>("asc");
  // The order folders and tags open in, kept even when browser storage fails.
  let keptSort = readSavedSort();
  // Whether the user changed Sort by in the search being edited.
  let pickedSort: Query["sort"] | null = null;
  let selectedAudit = $state<AuditStatus | null>(null);
  let auditError = $state("");

  let activePanel = $state<Panel | null>(null);
  let vault = $state<VaultDrawer>();
  let exportHasJob = $state(false);
  let exportInput = $state<ExportInput | null>(null);
  let exportNotice = $state("");
  $effect(() => {
    if (!webSession) {
      activePanel = null;
      exportInput = null;
      exportHasJob = false;
    }
  });

  let queryBarOpen = $state(false);
  let querySettingsApplied = $state(false);
  // Filters run as a names-and-text snapshot, so a meaning search that took them lost its meaning.
  let filtersReplacedMeaningSearch = $state(false);
  let queryDraftChanged = $state(false);
  let queryEditorVersion = $state(0);
  let queryDraftFromDefinition = $state(false);
  let queryDraftRevision = 0;
  // What Advanced holds that the query itself doesn't: run options, and whether it can run.
  let queryDraftSettings = $state<{ invalid: boolean; options: SnapshotOptions } | null>(null);
  let savedQueryDraft = $state<Query | null>(null);
  let queryEditorInitial = $state<Query>(parseQuery("{}"));
  let queryURLError = $state("");
  const snapshot = new SnapshotWorkspace(() => webSession, handleFailure, applySnapshotReceipt);

  let manageTagsTarget = $state<Row | null>(null);
  let batchTagsTargets = $state<SelectionTarget[] | null>(null);
  let snapshotActionsSnapshotID: string | undefined;
  let snapshotActionsEpoch = 0;

  let generation = 0;
  let auditGeneration = 0;
  let tagGeneration = 0;
  let tagCatalogGeneration = 0;
  let tagHotkeyGeneration = 0;
  let naturalSearchController: AbortController | undefined;
  let pendingSelectionRange = false;
  let inspectorHighlightSets = $state<
    { id: string; name: string; terms: import("./query.js").HighlightTerm[] }[]
  >([]);
  let queryTerms = $state<string[]>([]);
  let queryHighlightError = $state("");
  let queryHighlightsPending = $state(false);
  let inspectorContentTab = $state<"preview" | "text" | "duplicates" | "attachments" | "email">(
    "preview",
  );

  const selected = $derived(rows.find((row) => row.node.id === selectedID));
  const snapshotActive = $derived(snapshot.state.status !== "idle");
  const liveSearchContext = $derived(!snapshotActive && activeQuery !== "");
  const tagBrowse = $derived(activeTagID !== "" && activeQuery === "");
  const panelScreen = $derived(activePanel ? panelScreens[activePanel.kind] : null);
  const importDrawerOpen = $derived(
    activePanel !== null &&
      ["photoImport", "upload", "mailbox", "loadFile"].includes(activePanel.kind),
  );
  // Upload drawers show their own channel notice, so the page banner would repeat it.
  const uploadBannerVisible = $derived(
    (uploadConnectionState === "failed" ||
      uploadConnectionState === "manual" ||
      uploadConnectionState === "fatal") &&
      !importDrawerOpen,
  );
  const visibleScreen = $derived<generated.TelemetryEventPropertiesScreen>(
    shortcutHelpOpen
      ? "help"
      : snapshot.actionsOpen
        ? "snapshot_actions"
        : (panelScreen ??
          (!photoMode && docsPage ? docsScreens[docsPage] : null) ??
          (snapshotActive
            ? "snapshot"
            : activeQuery || queryBarOpen
              ? "search"
              : tagBrowse
                ? "tags"
                : "browse")),
  );
  $effect(() => {
    telemetryReporting?.reportScreen(visibleScreen);
  });
  const snapshotPage = $derived(snapshot.state.page);
  const snapshotQuery = $derived(snapshot.state.query);
  const selectedSnapshot = $derived(
    snapshotPage?.rows.find((row) => row.node_id === snapshot.selectedID),
  );
  const selectedSnapshotPageIndex = $derived(
    snapshotPage?.rows.findIndex((row) => row.node_id === snapshot.selectedID) ?? -1,
  );
  const selectedSnapshotPosition = $derived(
    selectedSnapshotPageIndex < 0 ? undefined : snapshot.state.offset + selectedSnapshotPageIndex,
  );
  const snapshotQueryHighlightKey = $derived(
    snapshot.state.firstPage
      ? `${webSession}:${snapshot.state.firstPage.snapshot_id}:${snapshot.state.firstPage.query_fingerprint}`
      : "",
  );
  const selectedRenditionObservation = $derived<RenditionObservation | undefined>(
    selectedSnapshot && snapshotPage
      ? {
          configuration: snapshotPage.coverage.configuration,
          ...(snapshotPage.coverage.profile_fingerprint
            ? { profileFingerprint: snapshotPage.coverage.profile_fingerprint }
            : {}),
          ...(snapshotPage.generation.kind === "rendition" && snapshotPage.generation.generation_id
            ? { generationID: snapshotPage.generation.generation_id }
            : {}),
          ...(selectedSnapshot.coverage_state
            ? { coverageState: selectedSnapshot.coverage_state }
            : {}),
          ...(selectedSnapshot.coverage_attachment_id
            ? { attachmentID: selectedSnapshot.coverage_attachment_id }
            : {}),
          ...(selectedSnapshot.coverage_build_id
            ? { buildID: selectedSnapshot.coverage_build_id }
            : {}),
        }
      : undefined,
  );
  const selectedSource = $derived(
    snapshotActive
      ? selectedSnapshot
        ? selectedSourceFromSnapshot(selectedSnapshot, snapshotPage?.observed_at ?? "")
        : undefined
      : selected?.node.kind === "file"
        ? selectedSourceFromNode(selected.node, selected.path)
        : undefined,
  );
  const currentInspectorNode = $derived(
    selectedSource
      ? selectedLiveSourceKey === selectedSource.key
        ? selectedLiveNode
        : undefined
      : !snapshotActive
        ? selected?.node
        : undefined,
  );
  const currentInspectorPath = $derived(
    currentInspectorNode?.path ?? (!snapshotActive ? selected?.path : undefined) ?? "",
  );
  const liveSelectionNeedsRefresh = $derived(
    selectedSource?.kind === "live" &&
      (selectedTagsError !== "" ||
        (currentInspectorNode != null &&
          (selectedSource.versionID !== currentInspectorNode.current_version_id ||
            selectedSource.blobHash !== currentInspectorNode.blob_hash ||
            selectedSource.size !== currentInspectorNode.size))),
  );
  let inspectorWidth = $state(readPanelWidth("documents"));
  let collectionNames = $state<Record<string, string>>({});
  $effect(() => {
    const session = webSession;
    const ids = new Set(
      snapshotPage?.rows.flatMap((row) =>
        row.display_collection_id ? [row.display_collection_id] : [],
      ),
    );
    let current = true;
    collectionNames = {};
    if (session) {
      for (const id of ids) {
        void collectionByID(session, id)
          .then((collection) => {
            if (current) collectionNames = { ...collectionNames, [id]: displayName(collection) };
          })
          .catch(() => {
            // Unnamed imports show their short ID.
          });
      }
    }
    return () => {
      current = false;
    };
  });
  const selectedSnapshotOverlay = $derived(
    selectedSnapshot ? snapshotOverlay(selectedSnapshot) : undefined,
  );
  const selectedSnapshotRows = $derived(
    snapshotPage?.rows.filter((row) => snapshot.selection.has(row.node_id)) ?? [],
  );
  const snapshotTargets = $derived(
    selectedSnapshotRows.map((row) => ({
      node_id: row.node_id,
      revision: snapshotTargetRevision(row, snapshot.overlays),
      name: row.path,
    })),
  );
  const allVisibleSnapshotRowsSelected = $derived(
    Boolean(snapshotPage?.rows.length) && selectedSnapshotRows.length === snapshotPage?.rows.length,
  );
  const membership = $derived(selectedAudit?.membership);
  const tagPickerTitle = $derived(
    tagCatalogError
      ? `Tags unavailable: ${tagCatalogError}`
      : tagCatalogTotal > tagCatalogListed
        ? `Browse or filter: showing ${tagCatalogListed} of ${tagCatalogTotal} tags`
        : "Browse or filter by tag",
  );
  const activeTag = $derived(tagCatalog.find((tag) => tag.id === activeTagID));
  const naturalProfile = $derived(selectNaturalSearchProfile(naturalProfiles));
  const naturalSkipsPDFs = $derived(meaningSkipsPDFs(naturalProfile));
  const pdfCoverageShown = $derived(naturalSkipsPDFs && !!activeQuery && !snapshotActive);
  function textSkipsPDFs(profileName: string | undefined): boolean {
    const profile = profileName
      ? naturalProfiles.find((item) => item.name === profileName)
      : naturalProfile;
    return !!profile?.text_skips_pdfs;
  }
  const similarAvailable = $derived(
    naturalProfiles.some((profile) => profile.embedding_bindings.length > 0),
  );
  const sortedRows = $derived(orderRows(rows, sortField, sortDirection));
  // Large result lists mount in steps so the first rows show sooner; the selected row is always mounted.
  const ROW_STEP = 50;
  let mountLimit = $state(ROW_STEP);
  const mountedCount = $derived(
    Math.max(mountLimit, sortedRows.findIndex((row) => row.node.id === selectedID) + 1),
  );
  $effect(() => {
    if (mountedCount >= sortedRows.length) return;
    const frame = requestAnimationFrame(() => (mountLimit = mountedCount + ROW_STEP));
    return () => cancelAnimationFrame(frame);
  });
  const visibleDocumentCount = $derived(
    sortedRows.filter((row) => row.node.kind === "file").length,
  );
  const showingResults = $derived(activeQuery !== "" || tagBrowse);
  const emptyRoot = $derived(!showingResults && directory?.path === "/");
  // True only while the documents page shows the empty-vault onboarding.
  const emptyVault = $derived(
    !hostedRoute &&
      !photoMode &&
      !docsPage &&
      !snapshotActive &&
      !loading &&
      !loadFailure &&
      emptyRoot &&
      rows.length === 0,
  );
  // A terminal, a coding agent, or a watched folder can add documents without notifying this
  // page, so the list is checked again after each return to the window.
  let returns = $state(0);
  let handledReturns = 0;
  function noteReturn(): void {
    returns += 1;
  }
  // The empty vault also checks when it comes back into view on a listing loaded before the
  // person left (Settings, Photos, a search). Only a root that gained entries reloads, so an
  // unchanged empty vault never flashes the loading state.
  let emptyVaultListing: Node | null = null;
  $effect(() => {
    const session = webSession;
    const returned = returns;
    if (!emptyVault || !directory || !session) return;
    const rootID = directory.id;
    const returning = directory === emptyVaultListing;
    emptyVaultListing = directory;
    if (!returning && returned === handledReturns) return;
    if (document.visibilityState !== "visible") return;
    handledReturns = returned;
    const controller = new AbortController();
    void generated
      .listChildren(rootID, { limit: 1, offset: 0 }, { session })
      .then((page) => {
        if (!controller.signal.aborted && page.items.length > 0) void loadDirectory(rootID, false);
      })
      .catch((cause: unknown) => {
        // Other failures leave the empty vault in place; the next return checks again.
        if (!controller.signal.aborted && cause instanceof APIError && cause.status === 401)
          handleFailure(cause);
      });
    return () => controller.abort();
  });
  // An open folder or tag updates in place. A newer return, a navigation, a selection change, or a
  // local row change drops the pending read's answer and starts another. Neither check cancels its
  // request, because canceling can get the replacement for the same URL rejected.
  $effect(() => {
    const session = webSession;
    const returned = returns;
    const folder = directory;
    const tagID = activeTagID;
    void rows;
    void selected;
    if (returned === handledReturns || !session || !folder || loading || emptyVault) return;
    if (hostedRoute || photoMode || docsPage || snapshotActive || activeQuery) return;
    // Reading the view behind another failed load would replace it with an empty one.
    if (loadFailure && !loadFailure.rereadOnReturn) return;
    if (document.visibilityState !== "visible") return;
    const controller = new AbortController();
    const options = { session };
    const update = tagID ? updateTagList(tagID, options) : updateFolderList(folder, options);
    void update
      .then((apply) => {
        if (controller.signal.aborted) return;
        handledReturns = returned;
        error = "";
        loadFailure = null;
        apply();
        void loadTagCatalog(false, true);
      })
      .catch((cause: unknown) => {
        if (controller.signal.aborted) return;
        handledReturns = returned;
        void loadTagCatalog(false, true);
        handleReturnFailure(cause);
      });
    return () => controller.abort();
  });

  // A removed folder or tag ends where Refresh would. Other failures keep a list in place
  // under the error, or replace an empty one; the next return reads it again.
  function handleReturnFailure(cause: unknown): void {
    if (!(cause instanceof APIError && cause.status === 404))
      handleLoadFailure(cause, refreshCurrentView, true);
    else if (rows.length > 0 || (!error && !loadFailure)) refreshCurrentView();
  }

  async function updateFolderList(folder: Node, options: { session: string }): Promise<() => void> {
    const { page, kept, checked, params } = await folderPage(folder.id, options);
    return () => {
      const path = page.directory.path!;
      if (page.directory.revision !== folder.revision || path !== folder.path)
        directory = page.directory;
      // After a new order is chosen the whole page shows, and the selection follows it.
      const reordered = listedOrder !== JSON.stringify(params);
      const follows =
        reordered || rows.findIndex((row) => row.node.id === checked) >= folderPageSize;
      const items = !kept
        ? page.items
        : follows
          ? [...page.items, kept]
          : [kept, ...page.items.slice(0, folderPageSize - 1)];
      const nextRows = folderRows(path, items);
      if (page.total > page.items.length) {
        // A document opened from a collection is listed after the first page, so it stays.
        // A file that only followed a new order goes once another one is selected.
        const placed = new Set([checked, followedOrder, ...page.items.map((item) => item.id)]);
        nextRows.push(...rows.slice(folderPageSize).filter((row) => !placed.has(row.node.id)));
      }
      if (reordered || followedOrder !== checked) followedOrder = reordered ? kept?.id : undefined;
      updateRows(nextRows, undefined);
      truncated = page.total > rows.length;
      noteFolderOrder(params);
    };
  }

  async function updateTagList(tagID: string, options: { session: string }): Promise<() => void> {
    const { page, kept } = await tagPage(tagID, options);
    return () => {
      if (kept) page.items.push({ node: kept, path: kept.path });
      const nextRows = tagRows(page.items);
      updateRows(nextRows, nextRows[0]?.node.id);
      taggedInspected = rows.length;
      taggedTotal = page.total;
      taggedTrashed = page.omitted_trashed ?? 0;
      truncated = page.total > rows.length;
    };
  }

  // New entries can push the selected document off the first page, so it is read by ID and
  // stays listed while it is still in the folder or tag.
  async function folderPage(folderID: number, options: { session: string }) {
    const params = folderPageParams();
    const page = await generated.listChildren(folderID, params, options);
    const row = selected;
    let kept: Node | undefined;
    if (row && page.total > page.items.length) {
      const node = await readUnlisted(row.node.id, page.items, options);
      if (node?.parent_id === folderID) kept = node;
    }
    return { page, kept, checked: row?.node.id, params };
  }

  // The order that the listed folder was read in. A cut list holds the first entries of that
  // order only, so choosing another order while it was being read needs one more read.
  let listedOrder = "";
  let followedOrder: number | undefined;
  function noteFolderOrder(params: ReturnType<typeof folderPageParams>): void {
    listedOrder = JSON.stringify(params);
    if (truncated && listedOrder !== JSON.stringify(folderPageParams())) returns += 1;
  }

  // A folder list shows the kept order, so that is the order it is read in.
  function folderPageParams() {
    const order = folderOrder(keptSort?.field ?? "name", keptSort?.direction ?? "asc");
    return { limit: folderPageSize, offset: 0, ...order };
  }

  async function tagPage(tagID: string, options: { session: string }) {
    const params = { limit: 1000, offset: 0, live_only: true };
    const page = await generated.listTagNodes(tagID, params, options);
    const row = selected;
    let kept: Node | undefined;
    if (row && page.total > page.items.length) {
      const listed = page.items.map((item) => item.node);
      const node = await readUnlisted(row.node.id, listed, options);
      if (node) {
        const tags = await liveNodeTags(options.session, node.id);
        if (tags.items.some((tag) => tag.id === tagID)) kept = node;
      }
    }
    return { page, kept };
  }

  // The node, when the page omits it and it is still live.
  async function readUnlisted(
    nodeID: number,
    listed: Node[],
    options: { session: string },
  ): Promise<Node | undefined> {
    if (listed.some((node) => node.id === nodeID)) return undefined;
    const node = await generated.getNode(nodeID, options);
    return node.trashed_at ? undefined : node;
  }

  // Unchanged rows keep their objects, so the preview and details do not reload.
  // Rows with search evidence or validity are always replaced, so neither goes stale.
  function reuseRows(nextRows: Row[]): Row[] {
    const listed = new Map(rows.map((row) => [row.node.id, row]));
    return nextRows.map((row) => {
      const old = listed.get(row.node.id);
      return old &&
        old.node.revision === row.node.revision &&
        old.path === row.path &&
        old.match === row.match &&
        old.excerpt === row.excerpt &&
        old.naturalMode === row.naturalMode &&
        !old.evidence &&
        !row.evidence &&
        !old.validity &&
        !row.validity
        ? old
        : row;
    });
  }

  function updateRows(nextRows: Row[], replacementID: number | undefined): void {
    const previous = selected;
    const wasEmpty = rows.length === 0;
    replaceRows(reuseRows(nextRows), true);
    const current = selected;
    if (previous && !current) selectNode(replacementID);
    else if (wasEmpty && rows.length > 0) selectNode(rows[0]!.node.id);
    else if (current?.node.kind === "dir" && current !== previous) selectNode(current.node.id);
  }
  const addDisabledReason = $derived(
    !directory || loading
      ? "Waiting for the folder to load"
      : uploadChannelError || (!uploadChannel ? "Connecting upload channel" : ""),
  );
  function openAddChoice(choice: AddChoice) {
    if (!directory || loading || !uploadChannel || uploadChannelError) return;
    activePanel =
      choice === "files" || choice === "folder"
        ? { kind: "upload", target: directory, picker: choice }
        : { kind: choice, target: directory };
  }
  const columns = $derived(
    snapshotActive
      ? resultColumns(snapshotResultsWidth, { match: false, actions: false })
      : showingResults
        ? resultColumns(browserWidth, { match: activeQuery !== "", actions: similarAvailable })
        : { modified: browserWidth >= 700, match: false, type: browserWidth >= 540 },
  );
  // Previous and Next walk the files of a live results list.
  const loadedFiles = $derived(sortedRows.filter((row) => row.node.kind === "file"));
  const resultFiles = $derived(showingResults ? loadedFiles : []);
  const readerLiveIndex = $derived(loadedFiles.findIndex((row) => row.node.id === selectedID));
  const readerNavigation = $derived.by(() => {
    const source = reader?.source;
    if (!source || source.nodeID !== selectedSource?.nodeID) return;
    if (source.kind === "snapshot" && snapshotPage && selectedSnapshotPosition !== undefined) {
      return {
        position: selectedSnapshotPosition,
        total: snapshotPage.total,
        canPrevious: snapshot.canNavigate("previous", rowHasReader),
        canNext: snapshot.canNavigate("next", rowHasReader),
        expired: snapshot.state.status === "expired",
        stepping: !!readerStep,
        error:
          error ||
          (snapshot.state.error === readerStaleError ? "" : snapshot.state.error?.message) ||
          "",
      };
    }
    if (source.kind === "live" && !snapshotActive && readerLiveIndex >= 0) {
      return {
        position: readerLiveIndex,
        total: loadedFiles.length,
        canPrevious: !!liveReaderTarget("previous"),
        canNext: !!liveReaderTarget("next"),
        expired: false,
        stepping: !!readerStep,
        error,
      };
    }
  });
  const selectedResultIndex = $derived(showingResults ? readerLiveIndex : -1);
  const selectedCount = $derived(bulkSelection.selectedIDs.size);
  const bulkTargets = $derived(selectedTargets(sortedRows, bulkSelection.selectedIDs));
  const allVisibleDocumentsSelected = $derived(
    visibleDocumentCount > 0 && selectedCount === visibleDocumentCount,
  );

  $effect(() => {
    void inspectorGeneration;
    const source = selectedSource;
    const session = webSession;
    if (!source || !session || hostedRoute) return;
    // This live observation already matches the selected row.
    if (
      source.kind === "live" &&
      untrack(
        () =>
          selectedLiveSourceKey === source.key &&
          selectedLiveNode?.revision === source.mutationRevision,
      )
    )
      return;
    selectedLiveNode = source.kind === "live" ? (selected?.node ?? null) : null;
    selectedLiveSourceKey = source.kind === "live" ? source.key : "";
    selectedAudit = null;
    selectedTags = [];
    selectedTagsTotal = 0;
    selectedTagsError = "";
    void loadSelectedTags(source.nodeID, source.key);
    void loadAuditStatus(source.nodeID, source.key);
  });

  $effect(() => {
    const session = webSession;
    inspectorHighlightSets = [];
    if (!session || hostedRoute) return;
    let generation = 0;
    async function refresh(changed: string) {
      if (changed !== session) return;
      const request = ++generation;
      try {
        const page = await listSavedQueries(changed, "highlight_set", 0, 1000);
        if (request !== generation) return;
        inspectorHighlightSets = page.items.flatMap((item) =>
          item.kind === "highlight_set"
            ? [{ id: item.id, name: item.name, terms: item.payload.terms }]
            : [],
        );
      } catch (cause) {
        if (request !== generation) return;
        if (cause instanceof APIError && cause.status === 401) handleFailure(cause);
      }
    }
    void refresh(session);
    const unsubscribe = subscribeSavedQueries(refresh);
    return () => {
      generation++;
      unsubscribe();
    };
  });

  // Frozen results read highlights from their snapshot receipt; live results
  // compile the accepted plain words.
  const queryHighlightKey = $derived(
    snapshotActive
      ? snapshotQueryHighlightKey
      : activeQuery
        ? `${webSession}:live:${activeQuery}`
        : "",
  );
  $effect(() => {
    const key = queryHighlightKey;
    const inputs = untrack(() => ({
      session: webSession,
      snapshot: snapshotActive ? snapshot.state.firstPage : undefined,
      query: activeQuery,
    }));
    const controller = new AbortController();
    let current = true;
    queryTerms = [];
    queryHighlightError = "";
    queryHighlightsPending = !!key && !!inputs.session && !hostedRoute;
    if (!key || !inputs.session || hostedRoute) return () => controller.abort();
    void (
      inputs.snapshot
        ? readQueryHighlights(inputs.session, inputs.snapshot, controller.signal)
        : readSearchQueryHighlights(inputs.session, inputs.query, controller.signal)
    )
      .then((terms) => {
        if (current) queryTerms = terms;
      })
      .catch((cause: unknown) => {
        if (!current || (cause instanceof DOMException && cause.name === "AbortError")) return;
        if (cause instanceof APIError && cause.status === 401) handleFailure(cause);
        else queryHighlightError = cause instanceof Error ? cause.message : String(cause);
      })
      .finally(() => {
        if (current) queryHighlightsPending = false;
      });
    return () => {
      current = false;
      controller.abort();
    };
  });

  onMount(() => {
    try {
      savedQueryDraft = queryFromFragment(location.hash);
      queryDraftChanged = savedQueryDraft !== null;
      queryDraftFromDefinition = savedQueryDraft !== null;
      if (savedQueryDraft) {
        searchQuery = savedQueryDraft.text;
        searchSyntax = savedQueryDraft.syntax;
      }
    } catch (cause) {
      queryURLError = cause instanceof Error ? cause.message : String(cause);
    }
    const unregister = [
      shortcutManager.register("/", focusSearch, {
        description: "Focus search",
      }),
      shortcutManager.register("j", () => void inspectRelative(1), {
        description: "Inspect next loaded row",
      }),
      shortcutManager.register("k", () => void inspectRelative(-1), {
        description: "Inspect previous loaded row",
      }),
      shortcutManager.register("space", toggleInspectedSelection, {
        description: "Toggle inspected file selection",
      }),
      shortcutManager.register("enter", activateInspected, {
        description: "Open inspected row",
      }),
      shortcutManager.register("escape", clearShortcutSelection, {
        description: "Clear page selection",
      }),
      shortcutManager.register("shift+/", openShortcutHelp, {
        description: "Show keyboard shortcuts",
      }),
      ...TAG_HOTKEYS.map((key) =>
        shortcutManager.register(key, (event) => void toggleInspectedTag(key, event), {
          description: `Toggle configured tag ${key}`,
        }),
      ),
    ];
    const handleShortcut = (event: KeyboardEvent): void => {
      if (hostedRoute) return;
      if (photoMode) {
        if (isPhotoShortcutSuppressed(event)) return;
        const rootHelpShortcut = event.shiftKey && (event.key === "/" || event.key === "?");
        if (shortcutManager.activeScope() === ROOT_SCOPE && !rootHelpShortcut) return;
        if (!event.shiftKey && !/^[0-9]$/.test(event.key) && /^Digit[0-9]$/.test(event.code)) {
          const normalized = new KeyboardEvent(event.type, {
            key: event.code.slice(-1),
            code: event.code,
            ctrlKey: event.ctrlKey,
            metaKey: event.metaKey,
            altKey: event.altKey,
            shiftKey: event.shiftKey,
            bubbles: true,
            cancelable: true,
          });
          if (shortcutManager.handleKeydown(normalized)) event.preventDefault();
          return;
        }
      } else if (
        isAppShortcutSuppressed(
          event,
          !webSession ||
            (!docsPage && (loading || searchPending || (snapshotActive && event.key !== "Escape"))),
          document,
          // A ticked row keeps focus on its checkbox, and Escape must still clear it.
          event.key === "Escape" ? ".selection-column, .selection-dock" : undefined,
        )
      ) {
        return;
      }
      if (!photoMode && docsPage && event.key !== "/" && !(event.shiftKey && event.key === "?"))
        return;
      shortcutManager.handleKeydown(event);
    };
    window.addEventListener("keydown", handleShortcut);
    const detachShortcuts = (): void => {
      window.removeEventListener("keydown", handleShortcut);
      unregister.forEach((remove) => remove());
    };

    mounted = true;
    const session = takeFragmentSession();
    if (!hostedRoute && location.hash) {
      const hashParams = new URLSearchParams(location.hash.replace(/^#/, ""));
      const requestedProvider = hashParams.get("hosted_provider");
      if (requestedProvider !== null) {
        if (/^[a-z0-9][a-z0-9._-]{0,63}$/.test(requestedProvider)) {
          initialHostedProvider = requestedProvider;
        }
        hashParams.delete("hosted_provider");
        const remaining = hashParams.toString();
        history.replaceState(
          history.state,
          "",
          `${location.pathname}${location.search}${remaining ? `#${remaining}` : ""}`,
        );
      }
    }
    if (hostedRoute) {
      // Clear unsupported #node or query fragments on hosted routes after
      // taking the launcher session fragment, preserving /vaults/{provider}/{vault_id}.
      savedQueryDraft = null;
      queryDraftChanged = false;
      queryDraftFromDefinition = false;
      searchQuery = "";
      if (location.hash) {
        const clean = new URL(location.href);
        clean.hash = "";
        history.replaceState(history.state, "", clean.href);
      }
    }
    nodeVersionHash = location.hash;
    if (!hostedRoute && !nodeVersionSelection && photoMode && photoID) {
      const url = new URL(location.href);
      url.hash = `photo=${encodeURIComponent(photoID)}`;
      photoNavigation.replace(history.state, url.href);
    } else if (!hostedRoute && !nodeVersionSelection && savedQueryDraft)
      replaceQueryURL(savedQueryDraft);
    nodeVersionHash = location.hash;
    settingsSection = settingsSectionFromHash(location.hash);
    photoNavigation.accept();
    if (session) activateBrowserSession(session);
    else
      void getSignInStatus()
        .then((status) => {
          if (!mounted) return;
          keySignInEnabled = status.enabled;
        })
        .catch((cause) => {
          if (mounted) error = cause instanceof Error ? cause.message : String(cause);
        });
    return () => {
      mounted = false;
      disposeBrowserSession?.();
      detachShortcuts();
      snapshot.reset();
    };
  });

  function activateBrowserSession(session: BrowserSession, keyLogin = false): void {
    rememberSession(keyLogin ? null : session);
    disposeBrowserSession?.();
    webSession = session.token;
    hasProductions = false;
    redactionAvailable = false;
    keySession = keyLogin;
    error = "";
    uploadChannelError = "";
    localVaultLoaded = false;
    hostedProvidersLoaded = false;
    hostedProvidersError = null;
    if (!keyLogin || hostedRoute) {
      void loadHostedProviders(session.token);
    } else {
      hostedProvidersLoaded = true;
    }
    if (hostedRoute) {
      void discoverHostedProvider(hostedRoute.provider, true);
    } else {
      if (savedQueryDraft) queryBarOpen = true;
      ensureLocalVaultLoaded(session.token);
    }
    const reporter = startTelemetryReporting(session.token);
    telemetryReporting = reporter;
    sessionReporting = startSessionReporting(reporter);
    uploadConnectionState = "connecting";
    reconnectFocusPending = false;
    reconnectFocus = null;
    const reconnect = new UploadReconnect(session, (state, channel, cause) => {
      if (!mounted || webSession !== session.token) return;
      uploadConnectionState = state;
      if (state === "connected" && channel) {
        uploadChannel = channel;
        uploadChannelError = "";
        if (reconnectFocusPending) {
          const target = reconnectFocus;
          reconnectFocus = null;
          reconnectFocusPending = false;
          void tick().then(() => {
            if (!mounted || webSession !== session.token) return;
            if (!target) {
              if (document.querySelector('[role="dialog"]')) return;
              document.querySelector<HTMLElement>(".document-add-trigger")?.focus();
              return;
            }
            if (!target.isConnected) return;
            target
              .querySelector<HTMLElement>(
                ".chooser button:not(:disabled), .controls button:not(:disabled), .tool-body button:not(:disabled)",
              )
              ?.focus();
          });
        }
      } else if (state === "fatal") {
        if (cause instanceof APIError && (cause.status === 401 || cause.status === 403)) {
          handleFailure(new APIError("Browser session rejected", 401, ""));
        } else uploadChannelError = cause instanceof Error ? cause.message : String(cause);
      } else if (state === "failed" || state === "manual") {
        uploadChannelError = "Upload channel disconnected. Choose Reconnect.";
      } else if (state === "reconnecting") uploadChannelError = "Reconnecting upload channel";
    });
    uploadReconnect = reconnect;
    reconnect.start();
    const reporting = sessionReporting;
    disposeBrowserSession = () => {
      reporting.stop();
      reporter.stop();
      telemetryReporting = undefined;
      reconnect.close();
      if (uploadReconnect === reconnect) uploadReconnect = undefined;
    };
  }

  async function submitSignIn(event: SubmitEvent): Promise<void> {
    event.preventDefault();
    if (signInPending) return;
    const credential = apiKey;
    apiKey = "";
    signInPending = true;
    error = "";
    try {
      const status = await signIn(credential);
      const session = tabSession(status);
      if (!session) throw new Error("The daemon did not issue a browser session.");
      if (mounted) activateBrowserSession(session, true);
    } catch (cause) {
      if (mounted) error = cause instanceof Error ? cause.message : String(cause);
    } finally {
      signInPending = false;
    }
  }

  function clearBulkSelection(): void {
    bulkSelection = clearSelection();
    pendingSelectionRange = false;
  }

  async function loadNaturalProfiles(session: string): Promise<void> {
    const request = ++profileGeneration;
    try {
      const profiles = await generated.listDocumentProcessingProfiles(undefined, { session });
      if (request !== profileGeneration || session !== webSession) return;
      naturalProfiles = profiles;
      naturalProfilesError = "";
      naturalProfilesLoaded = true;
      const selected = selectNaturalSearchProfile(profiles);
      const defaultMode: NaturalSearchMode = selected ? "auto" : "names";
      if (snapshotActive) {
        naturalProfileDefaultPending = { request, session };
        return;
      }
      if (naturalSearchMode !== defaultMode && (activeQuery || searchPending) && !snapshotActive) {
        if (searchPending) {
          naturalProfileDefaultPending = { request, session };
          return;
        }
        if (loading && activeQuery) return;
        naturalProfileDefaultPending = null;
        naturalSearchMode = defaultMode;
        naturalRerank = false;
        if (activeQuery) void runSearch(activeQuery);
        return;
      }
      naturalProfileDefaultPending = null;
      naturalSearchMode = defaultMode;
      naturalRerank = false;
    } catch (cause) {
      if (request !== profileGeneration || session !== webSession) return;
      naturalProfileDefaultPending = null;
      naturalProfiles = [];
      naturalProfilesLoaded = false;
      if (cause instanceof APIError && cause.status === 401) handleFailure(cause);
      else
        naturalProfilesError = naturalSearchFallbackNote(
          cause instanceof Error ? cause.message : String(cause),
        );
    }
  }

  function invalidateTagHotkeyMutation(): void {
    tagHotkeyGeneration += 1;
    pendingTagHotkey = "";
  }

  function clearShortcutFeedback(): void {
    shortcutNotice = "";
    shortcutError = "";
  }

  function focusSearch(): void {
    clearShortcutFeedback();
    searchInputEl?.focus();
  }

  async function revealInspectedRow(nodeID: number): Promise<void> {
    await tick();
    const row = document.querySelector<HTMLElement>(`tr[data-node-id="${nodeID}"]`);
    if (!row) return;
    row.focus({ preventScroll: true });
    row.scrollIntoView({ block: "nearest" });
    const dock = document.querySelector<HTMLElement>(".selection-dock");
    const scroller = row.closest<HTMLElement>(".kit-table-viewport");
    if (!dock || !scroller) return;
    const rowBounds = row.getBoundingClientRect();
    const dockBounds = dock.getBoundingClientRect();
    const overlap = rowBounds.bottom - dockBounds.top;
    if (overlap > 0) scroller.scrollBy({ top: overlap + 8, behavior: "auto" });
  }

  async function inspectRelative(direction: -1 | 1): Promise<void> {
    clearShortcutFeedback();
    const move = moveInspection(
      sortedRows.map((row) => ({ id: row.node.id })),
      selectedID,
      direction,
    );
    if (move.boundary === "empty") {
      shortcutNotice = "No rows are loaded.";
      return;
    }
    if (move.id !== undefined && move.id !== selectedID) selectNode(move.id);
    if (move.id !== undefined) await revealInspectedRow(move.id);
    if (move.boundary === "first") shortcutNotice = "First loaded row reached.";
    else if (move.boundary === "last") shortcutNotice = "Last loaded row reached.";
  }

  function toggleInspectedSelection(): void {
    clearShortcutFeedback();
    if (!selected) {
      shortcutNotice = "No row is inspected.";
      return;
    }
    if (selected.node.kind !== "file") {
      shortcutNotice = "The inspected row is a folder; only files can be selected.";
      return;
    }
    toggleBulkSelection(selected, !bulkSelection.selectedIDs.has(selected.node.id));
  }

  function activateInspected(): void {
    clearShortcutFeedback();
    if (!selected) {
      shortcutNotice = "No row is inspected.";
      return;
    }
    activate(selected);
  }

  function clearShortcutSelection(): void {
    clearShortcutFeedback();
    if (snapshotActive) snapshot.selectVisible(false);
    else clearBulkSelection();
    shortcutNotice = "Page selection cleared.";
  }

  function openShortcutHelp(): void {
    clearShortcutFeedback();
    shortcutHelpOpen = true;
  }

  function changeTagHotkeyBinding(key: TagHotkey, tagID: string): void {
    if (!vaultID) return;
    const next = { ...tagHotkeys };
    if (tagID) next[key] = tagID;
    else delete next[key];
    if (!saveTagHotkeys(vaultID, next)) {
      shortcutError = "This browser blocked saving tag shortcut preferences.";
      return;
    }
    tagHotkeys = next;
    clearShortcutFeedback();
    shortcutNotice = tagID
      ? `Tag shortcut ${key} saved for this vault.`
      : `Tag shortcut ${key} cleared for this vault.`;
  }

  async function toggleInspectedTag(key: TagHotkey, event: KeyboardEvent): Promise<void> {
    if (event.repeat || pendingTagHotkey || removingTag) return;
    clearShortcutFeedback();
    const tagID = tagHotkeys[key];
    if (!tagID) {
      shortcutNotice = `No tag is assigned to shortcut ${key}.`;
      return;
    }
    const target = selected;
    if (!target || target.node.kind !== "file") {
      shortcutNotice = "Inspect a file before using a tag shortcut.";
      return;
    }
    if (liveSelectionNeedsRefresh) {
      shortcutNotice = "Refresh the current view before using tag shortcuts on this document.";
      return;
    }
    const tag = tagCatalog.find((item) => item.id === tagID);
    if (!tag) {
      shortcutNotice = `Tag shortcut ${key} is unavailable because its saved tag is not in the loaded catalog.`;
      return;
    }
    if (
      selectedTagsLoading ||
      Boolean(selectedTagsError) ||
      selectedTagsTotal !== selectedTags.length
    ) {
      shortcutNotice =
        "Tag shortcuts are unavailable until all assigned tags for this file are known.";
      return;
    }

    const session = webSession;
    const expectedNodeID = target.node.id;
    const expectedRevision = target.node.revision;
    const assigned = selectedTags.some((item) => item.id === tagID);
    const request = ++tagHotkeyGeneration;
    pendingTagHotkey = key;
    try {
      const receipt = await changeNodeTag(
        session,
        expectedNodeID,
        expectedRevision,
        tagID,
        !assigned,
      );
      const current = rows.find((row) => row.node.id === expectedNodeID);
      if (
        request !== tagHotkeyGeneration ||
        session !== webSession ||
        selectedID !== expectedNodeID ||
        current?.node.revision !== expectedRevision
      ) {
        return;
      }
      handleTagChanged(receipt, !assigned, expectedRevision);
      shortcutNotice = assigned
        ? `Removed ${receipt.tag.name} from ${target.node.name}.`
        : `Added ${receipt.tag.name} to ${target.node.name}.`;
    } catch (cause) {
      if (
        request !== tagHotkeyGeneration ||
        session !== webSession ||
        selectedID !== expectedNodeID
      ) {
        return;
      }
      if (cause instanceof APIError && cause.status === 401) {
        handleFailure(cause);
        return;
      }
      shortcutError = cause instanceof Error ? cause.message : String(cause);
    } finally {
      if (request === tagHotkeyGeneration) pendingTagHotkey = "";
    }
  }

  function replaceRows(nextRows: Row[], reconcile: boolean): void {
    rows = nextRows;
    if (!reconcile) mountLimit = ROW_STEP;
    bulkSelection = reconcile ? reconcileSelection(bulkSelection, nextRows) : clearSelection();
    pendingSelectionRange = false;
  }

  function toggleBulkSelection(row: Row, checked: boolean): void {
    bulkSelection = toggleDocumentSelection(
      bulkSelection,
      sortedRows,
      row.node.id,
      checked,
      pendingSelectionRange,
    );
    pendingSelectionRange = false;
  }

  function selectAllVisibleDocuments(checked = true): void {
    bulkSelection = checked ? selectVisibleDocuments(sortedRows) : clearSelection();
    pendingSelectionRange = false;
  }

  function exportPageCSV(): void {
    const selectedRows = selectedVisibleCSVRows(sortedRows, bulkSelection.selectedIDs);
    if (selectedRows.length > 0) downloadVisiblePageCSV(selectedRows);
  }

  function resetLocalSessionUI(): void {
    restartOwed = false;
    setupConfirmation?.dismiss();
    rememberSession(null);
    cancelReader();
    clearToasts();
    leaveSnapshotMode();
    activePanel = null;
    savedQueryDraft = null;
    querySettingsApplied = false;
    queryDraftChanged = false;
    queryDraftSettings = null;
    queryDraftFromDefinition = false;
    queryDraftRevision++;
    pickedSort = null;
    const url = new URL(location.href);
    const params = new URLSearchParams(url.hash.slice(1));
    url.hash = new URLSearchParams(
      [...params].filter(([key]) => key === "node" || key === "version"),
    ).toString();
    history.replaceState(history.state, "", url.href);
    nodeVersionHash = location.hash;
    generation += 1;
    auditGeneration += 1;
    tagGeneration += 1;
    tagCatalogGeneration += 1;
    invalidateTagHotkeyMutation();
    disposeBrowserSession?.();
    disposeBrowserSession = undefined;
    hostedProvidersController?.abort();
    hostedProvidersController = undefined;
    for (const c of hostedDiscoveryControllers.values()) c.abort();
    hostedDiscoveryControllers.clear();
    hostedProviders = [];
    hostedProvidersLoaded = false;
    hostedProvidersError = null;
    hostedDiscoveries = {};
    hostedVaultNames = {};
    localVaultLoaded = false;
    sessionReporting = undefined;
    uploadChannel?.close();
    uploadChannel = null;
    webSession = "";
    directory = null;
    replaceRows([], false);
    stack = [];
    selectedID = undefined;
    selectedAudit = null;
    selectedTags = [];
    selectedTagsTotal = 0;
    selectedTagsLoading = false;
    selectedTagsError = "";
    tagCatalog = [];
    tagCatalogTotal = 0;
    tagCatalogListed = 0;
    tagCatalogLoading = false;
    tagCatalogError = "";
    vaultID = "";
    tagHotkeys = {};
    shortcutNotice = "";
    shortcutError = "";
    auditError = "";
    manageTagsTarget = null;
    batchTagsTargets = null;
    shortcutHelpOpen = false;
    activeQuery = "";
    activeSearchProfileName = "";
    activeTagID = "";
    naturalProfiles = [];
    naturalProfilesLoaded = false;
    localTextRead?.abort();
    localText = { reading: false, readError: "", pending: false, error: "" };
    naturalSearchMode = "names";
    naturalRerank = false;
    submittedSearchQuery = "";
    naturalProfileDefaultPending = null;
    taggedInspected = 0;
    taggedTotal = 0;
    taggedTrashed = 0;
    searchPending = false;
    searchQuery = "";
    searchSyntax = "simple";
    tagFilterID = "";
    clearBulkSelection();
    error = "";
  }

  function handleFailure(cause: unknown): void {
    if (cause instanceof APIError && cause.status === 401) {
      if (!isCurrentSessionError(cause, webSession)) return;
      const wasKeySession = keySession;
      resetLocalSessionUI();
      error = wasKeySession
        ? "The browser session expired or was rejected. Sign in again."
        : "The browser session expired or was rejected.";
      return;
    }
    error = cause instanceof Error ? cause.message : String(cause);
  }

  function handleLoadFailure(
    cause: unknown,
    retry: () => void,
    rereadOnReturn = false,
    title = "Can't load documents",
  ): void {
    if ((cause instanceof APIError && cause.status === 401) || rows.length > 0)
      handleFailure(cause);
    else loadFailure = { cause, retry, rereadOnReturn, title };
  }

  // A kept listing gets the explanation above it; an empty one gets the failed-load view.
  function handleRemovedFolder(cause: APIError, nodeID: number, member: boolean): void {
    if (rows.length > 0) {
      error = member
        ? "This collection member moved or was removed. Reload the collection."
        : "This directory was moved to trash or removed. Go back or reload the vault.";
      return;
    }
    // Asking for the removed folder again cannot work, so retry reads the open one.
    handleLoadFailure(
      cause,
      () =>
        void (directory && directory.id !== nodeID
          ? loadDirectory(directory.id, false)
          : loadRoot()),
      true,
      member ? "This collection item was moved or removed" : "This folder was moved or removed",
    );
  }

  // Settings and the search hint share one read; closing either leaves it to land. A session reset aborts it.
  function readLocalTextStatus(): void {
    localTextRead?.abort();
    const controller = (localTextRead = new AbortController());
    const session = webSession;
    localText.readError = "";
    localText.reading = true;
    void generated
      .getLocalTextStatus({ session, signal: controller.signal })
      .then((status) => {
        if (controller.signal.aborted || session !== webSession) return;
        localText.status = status;
        localText.reading = false;
        if (status.active || status.restart_required) localText.error = "";
      })
      .catch((cause: unknown) => {
        if (controller.signal.aborted || session !== webSession) return;
        localText.reading = false;
        if (cause instanceof APIError && cause.status === 401) handleFailure(cause);
        else localText.readError = cause instanceof Error ? cause.message : String(cause);
      });
  }

  // Turn on and Turn off each save a choice that the next start applies.
  async function saveLocalText(
    save: (session: string) => Promise<boolean>,
    onfailure?: () => void,
  ): Promise<void> {
    const session = webSession;
    localText.error = "";
    localText.skipped = [];
    let error = "";
    try {
      if (!(await save(session))) return;
    } catch (cause) {
      if (session !== webSession) return;
      if (cause instanceof APIError && cause.status === 401) return handleFailure(cause);
      error = cause instanceof Error ? cause.message : String(cause);
    }
    if (session !== webSession) return;
    localText.pending = false;
    localText.turningOff = false;
    localText.error = error;
    if (error) return onfailure?.();
    // Saving always leaves a restart pending. A read still in flight predates the save, and
    // another would reach Docbank as it shuts down.
    localTextRead?.abort();
    localText.reading = false;
    localText.readError = "";
    if (localText.status) localText.status.restart_required = true;
    restartOwed = true;
  }

  // Clicking Turn on is the consent to the download on screen and to processing on this
  // computer. A larger download, or a service the profile already sends files to, needs another.
  async function turnOnLocalText(): Promise<void> {
    const shown = localText.status?.download_bytes ?? 0;
    localText.pending = true;
    await saveLocalText(async (session) => {
      if (localText.status?.reason === "turned_off") {
        await generated.setLocalTextEnabled({ enabled: true }, { session });
        return true;
      }
      const plan = await generated.planLocalText({ server: "auto" }, { session });
      if (session !== webSession) return false;
      const bytes = plan.download_bytes ?? 0;
      if (bytes > shown) {
        localText.pending = false;
        if (localText.status) localText.status.download_bytes = bytes;
        return false;
      }
      const services = outsideServices(plan.flow);
      if (services.length) {
        const approved = await setupConfirmation?.confirm(
          "Let Docbank use these services?",
          "Turn on",
          `This vault's setup also uses ${services.join(" and ")}. ` +
            "Docbank can send your files and searches there.",
        );
        if (session !== webSession) return false;
        if (!approved) {
          localText.pending = false;
          return false;
        }
      }
      const applied = await generated.applyLocalText(
        { server: "auto", plan_fingerprint: plan.fingerprint, consent: true },
        { session },
      );
      if (session === webSession) localText.skipped = applied.skipped ?? [];
      return true;
    }, readLocalTextStatus);
  }

  async function turnOffLocalText(): Promise<void> {
    localText.turningOff = true;
    // Search is still on after a failure, so reading the status again would clear the error.
    await saveLocalText(async (session) => {
      await generated.setLocalTextEnabled({ enabled: false }, { session });
      return true;
    });
  }

  // Hosted vaults manage their own upload drawer, so wait until the local vault is back.
  $effect(() => {
    if (!restartOwed || importDrawerOpen || photoDraftDirty || hostedRoute !== null) return;
    restartOwed = false;
    untrack(() => {
      if (!restart.underway) void restart.restart(true);
    });
  });

  // The hint needs the download size, and only Settings reads the status otherwise.
  // Each search reads again; Turn on stays hidden until that read lands.
  $effect(() => {
    if (webSession && naturalSearchNote === searchByMeaningOff) untrack(readLocalTextStatus);
  });
  $effect(() => {
    if (!restart.notRequired) return;
    untrack(() => {
      // The server says nothing is pending; if the re-read fails, the hint must not offer a restart that can only repeat that reply.
      if (localText.status) localText.status.restart_required = false;
      readLocalTextStatus();
    });
  });

  async function loadRoot(): Promise<void> {
    invalidateTagHotkeyMutation();
    leaveSnapshotMode();
    clearBulkSelection();
    const request = ++generation;
    const session = webSession;
    loading = true;
    error = "";
    loadFailure = null;
    try {
      const root = await generated.resolvePath({ path: "/" }, { session });
      if (request !== generation || session !== webSession) return;
      await loadDirectory(root.id, false);
    } catch (cause) {
      if (request !== generation || session !== webSession) return;
      handleLoadFailure(cause, () => void loadRoot());
      loading = false;
    }
  }

  function folderRows(path: string, items: Node[]): Row[] {
    return items.map((item) => ({
      node: item,
      path: path === "/" ? `/${item.name}` : `${path}/${item.name}`,
    }));
  }

  function tagRows(items: generated.TaggedNode[]): Row[] {
    return items.map((item) => ({ node: item.node, path: item.path! }));
  }

  // A row the user picked while a reload was pending, if the reload still lists it.
  function newerSelection(selectedAtStart: number | undefined, nextRows: Row[]) {
    return selectedID !== selectedAtStart && nextRows.some((row) => row.node.id === selectedID)
      ? selectedID
      : undefined;
  }

  async function loadDirectory(
    nodeID: number,
    remember: boolean,
    preferredSelectedID?: number,
    preferredRow?: Row,
  ): Promise<void> {
    invalidateTagHotkeyMutation();
    leaveSnapshotMode();
    const selectedAtStart = selectedID;
    naturalProfileDefaultPending = null;
    submittedSearchQuery = "";
    const refreshing = !remember && directory?.id === nodeID && !activeQuery && !activeTagID;
    const request = ++generation;
    naturalSearchController?.abort();
    searchPending = false;
    naturalSearchNote = "";
    naturalRerankPending = false;
    reloading = refreshing;
    loading = true;
    error = "";
    loadFailure = null;
    try {
      const params = folderPageParams();
      const page = await generated.listChildren(nodeID, params, { session: webSession });
      if (request !== generation) return;
      if (preferredRow && !page.items.some((item) => item.id === preferredSelectedID)) {
        const current = await generated.resolvePath(
          { path: preferredRow.path },
          { session: webSession },
        );
        if (request !== generation) return;
        if (
          current.id !== preferredSelectedID ||
          current.parent_id !== nodeID ||
          current.path !== preferredRow.path ||
          current.path !==
            `${page.directory.path === "/" ? "" : page.directory.path}/${current.name}`
        ) {
          throw new Error("This collection member changed while opening. Reload the collection.");
        }
        preferredRow = { node: current, path: preferredRow.path };
      }
      if (remember && directory) {
        stack = [
          ...stack,
          {
            directory,
            rows,
            selectedID,
            activeQuery,
            activeTagID,
            searchQuery,
            tagFilterID,
            taggedInspected,
            taggedTotal,
            taggedTrashed,
            truncated,
            sortField,
            sortDirection,
          },
        ];
      }
      directory = page.directory;
      const path = page.directory.path;
      if (!path) throw new Error("The selected directory is no longer live.");
      const nextRows = folderRows(path, page.items);
      if (
        preferredRow &&
        preferredRow.node.id === preferredSelectedID &&
        !nextRows.some((row) => row.node.id === preferredSelectedID)
      ) {
        nextRows.push(preferredRow);
      }
      replaceRows(refreshing ? reuseRows(nextRows) : nextRows, refreshing);
      applyKeptSort(false);
      selectNode(
        (refreshing ? newerSelection(selectedAtStart, rows) : undefined) ??
          (rows.some((row) => row.node.id === preferredSelectedID)
            ? preferredSelectedID
            : preferredSelectedID === undefined
              ? sortedRows[0]?.node.id
              : undefined),
      );
      activeQuery = "";
      activeSearchProfileName = "";
      activeTagID = "";
      taggedInspected = 0;
      taggedTotal = 0;
      taggedTrashed = 0;
      truncated = page.total > rows.length;
      noteFolderOrder(params);
    } catch (cause) {
      if (request === generation) {
        if (cause instanceof APIError && cause.status === 404) {
          if (directory?.id === nodeID) {
            replaceRows([], false);
            selectedID = undefined;
          }
          handleRemovedFolder(cause, nodeID, preferredRow !== undefined);
        } else {
          handleLoadFailure(
            cause,
            () => void loadDirectory(nodeID, remember, preferredSelectedID, preferredRow),
            directory?.id === nodeID && !activeTagID,
          );
        }
      }
    } finally {
      if (request === generation) loading = false;
    }
  }

  function recordMiss(receipt: generated.MissLogRequest, session = webSession): void {
    void generated
      .recordMiss(receipt, { session, signal: AbortSignal.timeout(1000) })
      .catch(() => {});
  }

  async function runSearch(
    queryText: string,
    preferredSelectedID = selectedID,
    submitted = false,
    requestedSort?: Query["sort"],
    showSpinner = submitted,
  ): Promise<{ type: string; empty: boolean; receipt: generated.MissLogRequest } | undefined> {
    invalidateTagHotkeyMutation();
    leaveSnapshotMode();
    const selectedAtStart = selectedID;
    const query = queryText.trim();
    if (!query) {
      submittedSearchQuery = "";
      naturalSearchController?.abort();
      naturalSearchNote = "";
      naturalRerankPending = false;
      if (tagFilterID) await loadTaggedNodes(tagFilterID);
      else if (directory) await loadDirectory(directory.id, false);
      return;
    }
    const request = ++generation;
    submittedSearchQuery = query;
    const requestedTagID = tagFilterID;
    const refreshing = activeQuery === query && activeTagID === requestedTagID;
    naturalSearchController?.abort();
    const controller = new AbortController();
    naturalSearchController = controller;
    const session = webSession;
    const mode = naturalSearchMode;
    const rerank = naturalRerank;
    const draftRevision = queryDraftRevision;
    const profile = naturalProfile;
    let accepted = false;
    searchPending = true;
    reloading = refreshing && !showSpinner;
    loading = true;
    error = "";
    loadFailure = null;
    // A failed meaning search falls back to names, so retry restores what was asked.
    const retry = () => {
      naturalSearchMode = mode;
      naturalRerank = rerank;
      const again = runSearch(query, preferredSelectedID, submitted, requestedSort, showSpinner);
      void again.then((outcome) => {
        if (submitted) reportSubmittedSearch(outcome);
      });
    };
    naturalSearchNote = "";
    naturalRerankPending = false;
    try {
      if (mode === "names" || !profile) {
        const outcome = await runLegacySearch(
          query,
          requestedTagID,
          request,
          preferredSelectedID,
          selectedAtStart,
          refreshing,
          session,
          controller.signal,
          profile ? "" : searchByMeaningOff,
        );
        accepted = !!outcome;
        if (accepted && request === generation && requestedSort) applyResultSort(requestedSort);
        return outcome;
      }
      const mapped = naturalSearchRequest(mode, profile);
      if (!mapped) throw new Error(`${mode} search requires an embedding binding.`);
      const baseRequest: generated.DocumentSearchRequest = {
        query,
        mode: mapped.mode,
        limit: 100,
        profile: profile.name,
        ...(mapped.binding_id ? { binding_id: mapped.binding_id } : {}),
        scope: {
          kind: "all_live",
          ...(requestedTagID ? { filters: { tag_id: requestedTagID } } : {}),
        },
        explain: true,
      };
      const baseReport = await documentSearch(session, baseRequest, controller.signal);
      if (request !== generation || session !== webSession || controller.signal.aborted) return;
      const nodes = new Map<number, Node | undefined>();
      const { rows: baseRows, failed: baseFailed } = await hydrateProcessingRows(
        baseReport,
        session,
        request,
        controller.signal,
        mode,
        nodes,
      );
      if (request !== generation || session !== webSession || controller.signal.aborted) return;
      const nameReport = await generated.search(
        { q: query, limit: 1000, ...(requestedTagID ? { tag_id: requestedTagID } : {}) },
        { session, signal: controller.signal },
      );
      if (request !== generation || session !== webSession || controller.signal.aborted) return;
      if ((nameReport.tag_id ?? "") !== requestedTagID)
        throw new Error("Search results did not honor the selected tag filter.");
      const nameRows: Row[] = nameReport.hits
        .filter((hit) => hit.match === "name")
        .map((hit) => ({
          node: hit.node,
          path: hit.path,
          match: hit.match,
        }));
      const withNames = (processingRows: Row[]): Row[] => [
        ...processingRows,
        ...nameRows.filter((row) => !processingRows.some((other) => other.node.id === row.node.id)),
      ];
      // A name hit already lists its document, so its failed lookup loses nothing.
      const unlisted = (failed: { id: number; cause: unknown }[]) =>
        failed.find((lookup) => !listsDocument(nameRows, lookup.id));
      const lost = unlisted(baseFailed);
      // With nothing to list, this is a failed search rather than an empty one.
      if (lost && baseRows.length === 0 && nameRows.length === 0) {
        handleLoadFailure(lost.cause, retry);
        if (submitted) reportFailure(session, "search", lost.cause);
        return;
      }
      applySearchRows(
        withNames(baseRows),
        query,
        requestedTagID,
        baseReport.truncated || nameReport.truncated,
        preferredSelectedID,
        selectedAtStart,
        refreshing,
        false,
        profile.name,
      );
      accepted = true;
      if (requestedSort) applyResultSort(requestedSort);
      naturalSearchNote =
        baseReport.degradations.length > 0
          ? `Search note: ${baseReport.degradations.join(", ")}`
          : baseRows.length === 0 &&
              nameRows.length === 0 &&
              baseReport.coverage.state === "complete" &&
              baseReport.coverage.scoped_documents === 0
            ? "No documents match the current filter."
            : "";
      loading = false;
      searchPending = false;
      if (lost) error = incompleteSearch;
      // The base results are accepted, so the search counts however reranking ends.
      let outcome: { type: string; empty: boolean; receipt: generated.MissLogRequest } = {
        type: baseReport.actual_mode,
        receipt: {
          query,
          profile: profile.name,
          requested_mode: baseReport.requested_mode as generated.MissLogRequestRequestedMode,
          actual_mode: baseReport.actual_mode as generated.MissLogRequestActualMode,
          ...(requestedTagID ? { filters: { tag_id: requestedTagID } } : {}),
        },
        empty: baseRows.length === 0 && nameRows.length === 0,
      };
      if (baseReport.results.length === 0 || !naturalSearchRerank(profile, mode, naturalRerank))
        return outcome;
      naturalRerankPending = true;
      try {
        const reranked = await documentSearch(
          session,
          { ...baseRequest, rerank: true },
          controller.signal,
        );
        if (
          request !== generation ||
          session !== webSession ||
          controller.signal.aborted ||
          naturalSearchMode !== mode ||
          !naturalRerank
        )
          return outcome;
        if (reranked.reranking?.outcome !== "applied") {
          naturalSearchNote = rerankingNote(
            reranked.reranking?.outcome ?? "failed",
            reranked.reranking?.cause,
          );
          return outcome;
        }
        const { rows: rerankedRows, failed: rerankFailed } = await hydrateProcessingRows(
          reranked,
          session,
          request,
          controller.signal,
          mode,
          new Map<number, Node | undefined>(),
        );
        if (
          request !== generation ||
          session !== webSession ||
          controller.signal.aborted ||
          naturalSearchMode !== mode ||
          !naturalRerank
        )
          return outcome;
        const rerankLost = unlisted(rerankFailed);
        const dropped = unlisted(rerankFailed.filter(({ id }) => listsDocument(baseRows, id)));
        if (dropped || (rerankLost && !rerankedRows.length)) throw (dropped ?? rerankLost)!.cause;
        error = rerankLost ? incompleteSearch : error === incompleteSearch ? "" : error;
        applySearchRows(
          withNames(rerankedRows),
          query,
          requestedTagID,
          reranked.truncated || nameReport.truncated,
          preferredSelectedID,
          selectedAtStart,
          true,
          true,
          profile.name,
        );
        naturalSearchNote = rerankingNote("applied");
        outcome = {
          type: reranked.actual_mode,
          receipt: {
            query,
            profile: profile.name,
            requested_mode: reranked.requested_mode as generated.MissLogRequestRequestedMode,
            actual_mode: reranked.actual_mode as generated.MissLogRequestActualMode,
            ...(requestedTagID ? { filters: { tag_id: requestedTagID } } : {}),
          },
          empty: rerankedRows.length === 0 && nameRows.length === 0,
        };
      } catch (cause) {
        if (cause instanceof APIError && cause.status === 401) {
          handleFailure(cause);
          return;
        }
        if (
          request === generation &&
          session === webSession &&
          !controller.signal.aborted &&
          naturalSearchMode === mode &&
          naturalRerank
        ) {
          naturalSearchNote = `Reranking failed: ${cause instanceof Error ? cause.message : String(cause)}. Base results remain.`;
        }
      }
      return outcome;
    } catch (cause) {
      if (request !== generation || session !== webSession || controller.signal.aborted) return;
      if (cause instanceof APIError && cause.status === 401) handleFailure(cause);
      else if (mode === "names" || !profile) {
        handleLoadFailure(cause, retry);
        if (submitted) reportFailure(session, "search", cause);
      } else {
        // Where search by meaning skips PDFs, asking to build an index doesn't help.
        const unbuilt =
          meaningSkipsPDFs(profile) &&
          cause instanceof APIError &&
          cause.code === "index_unavailable";
        const note = naturalSearchFallbackNote(
          unbuilt ? meaningIndexDown : cause instanceof Error ? cause.message : String(cause),
        );
        naturalSearchMode = "names";
        naturalRerank = false;
        naturalRerankPending = false;
        try {
          const outcome = await runLegacySearch(
            query,
            requestedTagID,
            request,
            preferredSelectedID,
            selectedAtStart,
            refreshing,
            session,
            controller.signal,
            note,
            naturalSearchRequest(mode, profile)?.mode ?? "lexical",
          );
          if (outcome) outcome.receipt.profile = profile.name;
          accepted = !!outcome;
          if (accepted && request === generation && requestedSort) applyResultSort(requestedSort);
          return outcome;
        } catch (fallbackCause) {
          if (request === generation && session === webSession && !controller.signal.aborted) {
            handleLoadFailure(fallbackCause, retry);
            if (submitted) reportFailure(session, "search", fallbackCause);
          }
        }
      }
    } finally {
      const deferredProfileDefault =
        request === generation &&
        naturalProfileDefaultPending?.request === profileGeneration &&
        naturalProfileDefaultPending.session === webSession;
      const acceptedQuery = accepted ? query : "";
      if (request === generation) {
        if (accepted && submitted && !queryBarOpen && draftRevision === queryDraftRevision)
          closeQueryDraft();
        searchPending = false;
        loading = false;
        naturalRerankPending = false;
      }
      if (naturalSearchController === controller) naturalSearchController = undefined;
      if (deferredProfileDefault) {
        naturalProfileDefaultPending = null;
        if (acceptedQuery) {
          const defaultMode: NaturalSearchMode = naturalProfile ? "auto" : "names";
          const rerun = naturalSearchMode !== defaultMode;
          naturalSearchMode = defaultMode;
          naturalRerank = false;
          if (rerun) void runSearch(acceptedQuery);
        }
      }
    }
  }

  async function runLegacySearch(
    query: string,
    requestedTagID: string,
    request: number,
    preferredSelectedID: number | undefined,
    selectedAtStart: number | undefined,
    refreshing: boolean,
    session: string,
    signal: AbortSignal,
    note = "",
    requestedMode: generated.MissLogRequest["requested_mode"] = "lexical",
  ): Promise<{ type: string; empty: boolean; receipt: generated.MissLogRequest } | undefined> {
    const report = await generated.search(
      { q: query, limit: 1000, ...(requestedTagID ? { tag_id: requestedTagID } : {}) },
      { session, signal },
    );
    if (request !== generation || session !== webSession || signal.aborted) return;
    if ((report.tag_id ?? "") !== requestedTagID)
      throw new Error("Search results did not honor the selected tag filter.");
    const nextRows = report.hits.map((hit: SearchHit) => ({
      node: hit.node,
      path: hit.path,
      match: hit.match,
    }));
    applySearchRows(
      nextRows,
      query,
      requestedTagID,
      report.truncated,
      preferredSelectedID,
      selectedAtStart,
      refreshing,
    );
    naturalSearchNote = note;
    loading = false;
    return {
      type: "text",
      empty: nextRows.length === 0,
      receipt: {
        query,
        requested_mode: requestedMode,
        actual_mode: "lexical",
        ...(requestedTagID ? { filters: { tag_id: requestedTagID } } : {}),
      },
    };
  }

  function applySearchRows(
    nextRows: Row[],
    query: string,
    requestedTagID: string,
    isTruncated: boolean,
    preferredSelectedID: number | undefined,
    selectedAtStart: number | undefined,
    refreshing: boolean,
    preserveCurrentSelection = false,
    profileName = "",
  ): void {
    const selectedBefore = preserveCurrentSelection
      ? selectedID
      : ((refreshing ? newerSelection(selectedAtStart, nextRows) : undefined) ??
        preferredSelectedID);
    replaceRows(refreshing ? reuseRows(nextRows) : nextRows, refreshing);
    const view = reconcileSearchView(
      nextRows,
      query,
      refreshing ? query : "",
      sortField,
      sortDirection,
      selectedBefore,
    );
    activeQuery = query;
    activeSearchProfileName = profileName;
    activeTagID = requestedTagID;
    taggedInspected = 0;
    taggedTotal = 0;
    taggedTrashed = 0;
    truncated = isTruncated;
    sortField = view.sortField;
    sortDirection = view.sortDirection;
    selectNode(view.selectedID);
  }

  const incompleteSearch = "Some matching documents couldn't be loaded. Search again to retry.";

  function listsDocument(rows: Row[], id: number): boolean {
    return rows.some((row) => row.node.id === id);
  }

  async function hydrateProcessingRows(
    report: DocumentSearchReport,
    session: string,
    request: number,
    signal: AbortSignal,
    naturalMode: NaturalSearchMode,
    nodes: Map<number, Node | undefined>,
  ): Promise<{ rows: Row[]; failed: { id: number; cause: unknown }[] }> {
    const hydrated: Row[] = [];
    const failed: { id: number; cause: unknown }[] = [];
    for (const result of report.results) {
      if (request !== generation || session !== webSession || signal.aborted) break;
      let node = nodes.get(result.node_id);
      try {
        if (!nodes.has(result.node_id)) {
          node = await generated.getNode(result.node_id, { session, signal });
          nodes.set(result.node_id, node);
        }
      } catch (cause) {
        if (cause instanceof APIError && cause.status === 401) throw cause;
        // A document that no longer exists is not a result; any other error hides one.
        if (!(cause instanceof APIError && cause.status === 404))
          failed.push({ id: result.node_id, cause });
        nodes.set(result.node_id, undefined);
        continue;
      }
      if (
        !node ||
        node.kind !== "file" ||
        node.trashed_at ||
        node.current_version_id !== result.content_version_id
      )
        continue;
      const row: Row = {
        node,
        path: node.path || result.path,
        excerpt: result.excerpt || "",
        evidence: evidenceKindLabels(result.evidence.map((item) => item.kind)),
        naturalMode,
        validity: result.validity,
      };
      hydrated.push(row);
    }
    // Every caller rechecks that its search is still current before using these.
    return { rows: hydrated, failed };
  }

  function validityReason(
    validity: generated.DocumentResultValidity | undefined,
    fullPaths = false,
  ): string {
    switch (validity?.state) {
      case "superseded":
        return `superseded by ${validity.superseded_by.map((next) => (fullPaths ? next.path : next.path.slice(next.path.lastIndexOf("/") + 1))).join(", ")}`;
      case "expired":
        return "expired";
      case "not_yet_effective":
        return "not yet effective";
      default:
        return "";
    }
  }

  async function loadTaggedNodes(tagID: string, preferredSelectedID?: number): Promise<void> {
    invalidateTagHotkeyMutation();
    leaveSnapshotMode();
    const selectedAtStart = selectedID;
    naturalProfileDefaultPending = null;
    submittedSearchQuery = "";
    if (!directory) return;
    const request = ++generation;
    const refreshing = activeQuery === "" && activeTagID === tagID;
    const selectedToPreserve = preferredSelectedID ?? (refreshing ? selectedID : undefined);
    naturalSearchController?.abort();
    searchPending = false;
    naturalSearchNote = "";
    naturalRerankPending = false;
    reloading = refreshing;
    loading = true;
    error = "";
    loadFailure = null;
    try {
      const page = await generated.listTagNodes(
        tagID,
        { limit: 1000, offset: 0, live_only: true },
        { session: webSession },
      );
      if (request !== generation) return;
      const liveRows = tagRows(page.items);
      replaceRows(refreshing ? reuseRows(liveRows) : liveRows, refreshing);
      activeQuery = "";
      activeSearchProfileName = "";
      activeTagID = tagID;
      taggedInspected = liveRows.length;
      taggedTotal = page.total;
      taggedTrashed = page.omitted_trashed ?? 0;
      truncated = page.total > liveRows.length;
      applyKeptSort(true);
      selectNode(
        (refreshing ? newerSelection(selectedAtStart, liveRows) : undefined) ??
          (liveRows.some((row) => row.node.id === selectedToPreserve)
            ? selectedToPreserve
            : sortedRows[0]?.node.id),
      );
    } catch (cause) {
      if (request === generation) {
        tagFilterID = activeTagID;
        const gone = cause instanceof APIError && cause.status === 404;
        const retry = () => {
          // A deleted tag cannot load again, so drop it and read the open folder.
          tagFilterID = gone ? "" : tagID;
          if (!gone) return void loadTaggedNodes(tagID, preferredSelectedID);
          void loadTagCatalog();
          void loadDirectory(directory!.id, false);
        };
        handleLoadFailure(cause, retry, tagID === activeTagID);
      }
    } finally {
      if (request === generation) loading = false;
    }
  }

  function goBack(): void {
    invalidateTagHotkeyMutation();
    leaveSnapshotMode();
    generation += 1;
    searchPending = false;
    const previous = stack.at(-1);
    if (!previous) return;
    const preferredSelectedID = previous.selectedID;
    clearBulkSelection();
    selectNode(undefined);
    directory = previous.directory;
    replaceRows([], false);
    stack = stack.slice(0, -1);
    activeQuery = previous.activeQuery;
    activeTagID = previous.activeTagID;
    searchQuery = previous.searchQuery;
    tagFilterID = previous.tagFilterID;
    taggedInspected = 0;
    taggedTotal = 0;
    taggedTrashed = 0;
    truncated = false;
    sortField = previous.sortField;
    sortDirection = previous.sortDirection;
    error = "";
    loading = false;
    void loadTagCatalog();
    if (activeQuery) void runSearch(activeQuery, preferredSelectedID);
    else if (activeTagID) {
      void loadTaggedNodes(activeTagID, preferredSelectedID);
    } else {
      void loadDirectory(directory.id, false, preferredSelectedID);
    }
  }

  function clearSearch(): void {
    const wasSnapshot = snapshotActive;
    if (wasSnapshot) {
      leaveSnapshotMode();
      querySettingsApplied = false;
      discardQueryDraft();
    }
    searchQuery = "";
    if (!wasSnapshot && !activeQuery && !searchPending && !loadFailure) return;
    if (tagFilterID) void loadTaggedNodes(tagFilterID);
    else if (directory) void loadDirectory(directory.id, false);
    else void loadRoot();
  }

  function reportSubmittedSearch(outcome: Awaited<ReturnType<typeof runSearch>>): void {
    if (!outcome) return;
    reportSearch(webSession, outcome.type, outcome.empty);
    if (outcome.empty) recordMiss(outcome.receipt);
  }

  async function submitDocumentSearch(): Promise<void> {
    // A draft sorted only keeps an ordinary search; its sort is applied to the results.
    const draft = currentQueryDraft();
    const sortOnly =
      !querySettingsApplied &&
      queryDraftChanged &&
      !queryDraftSettings?.invalid &&
      keepsNaturalSearch(draft, queryDraftSettings?.options)
        ? draft.sort
        : undefined;
    if (!sortOnly && (searchSyntax === "advanced" || querySettingsApplied || queryDraftChanged)) {
      // A draft Advanced can't run yet must show its error instead of running the last valid one.
      if (queryDraftSettings?.invalid) {
        openQueryEditor();
        return;
      }
      keepRunSort();
      querySettingsApplied ||= queryDraftChanged;
      leavePage();
      await submitSnapshot(
        draft,
        queryDraftSettings?.options ?? snapshot.state.options ?? { page_size: 100 },
      );
      return;
    }
    if (docsPage && !draft.text.trim()) return;
    keepRunSort();
    leavePage();
    queryBarOpen = false;
    naturalSearchMode = naturalProfile ? "auto" : "names";
    reportSubmittedSearch(await runSearch(searchQuery, undefined, true, sortOnly));
  }

  // Whether the draft is the plain-words search plus an order, which the ranked search can run.
  // The ranked search always asks for 100 results from its own profile.
  function keepsNaturalSearch(query: Query, options?: SnapshotOptions): boolean {
    return !!(
      naturalProfile &&
      searchSyntax === "simple" &&
      query.sort.field !== "document_date" &&
      query.text.trim() &&
      (options?.page_size ?? 100) === 100 &&
      (!options?.profile || options.profile === naturalProfile.name) &&
      differsOnlyBySort(query)
    );
  }

  // Whether the draft is the ordinary query for this view, apart from its order.
  function differsOnlyBySort(query: Query): boolean {
    const ordinary = { ...ordinaryQuery(), text: query.text };
    return canonicalQuery({ ...query, sort: ordinary.sort }) === canonicalQuery(ordinary);
  }

  async function runNaturalSearchSorted(query: Query): Promise<void> {
    if (!snapshotActive && !searchPending && query.text === activeQuery) {
      applyResultSort(query.sort);
      discardQueryDraft();
      return;
    }
    queryBarOpen = false;
    searchQuery = query.text;
    naturalSearchMode = "auto";
    reportSubmittedSearch(await runSearch(query.text, undefined, true, query.sort));
  }

  function applyResultSort(sort: Query["sort"]): void {
    sortField = columnSortField(sort.field) ?? "relevance";
    sortDirection = sort.direction;
  }

  // A folder or tag opens in the kept order; the Document column sorts by path in a tag.
  function applyKeptSort(tag: boolean): void {
    const field = keptSort?.field ?? "name";
    sortField = tag && field === "name" ? "path" : field;
    sortDirection = keptSort?.direction ?? "asc";
  }

  function keepSort(field: SortField | undefined, direction: SortDirection): void {
    pickedSort = null;
    if (!field || field === "relevance") return;
    keptSort = { field: field === "path" ? "name" : field, direction };
    saveSort(keptSort);
  }

  // A search keeps its order only when the user changed Sort by for it.
  function keepRunSort(): void {
    if (pickedSort) keepSort(columnSortField(pickedSort.field), pickedSort.direction);
  }

  function changeSearchSyntax(value: string): void {
    searchSyntax = value as Query["syntax"];
    if (savedQueryDraft)
      keepQueryDraft({ ...savedQueryDraft, text: searchQuery, syntax: searchSyntax });
    if (searchQuery.trim()) void submitDocumentSearch();
  }

  function changeNaturalRerank(checked: boolean): void {
    naturalProfileDefaultPending = null;
    naturalRerank = checked;
    if (!submittedQuery) return;
    leavePage();
    void runSearch(submittedQuery, selectedID, false, undefined, true);
  }

  function changeTagFilter(tagID: string): void {
    tagFilterID = tagID;
    if (submittedQuery) void runSearch(submittedQuery);
    else if (tagID) void loadTaggedNodes(tagID);
    else if (directory) void loadDirectory(directory.id, false);
  }

  function activate(row: Row, alreadySelected = false): void {
    if (!alreadySelected) openDocument(row.node.id);
    if (row.node.kind === "dir") void loadDirectory(row.node.id, true);
    else openReader(selectedSourceFromNode(row.node, row.path), row.node.revision);
  }

  async function openReader(
    source: SelectedSource | undefined,
    revision: number | undefined,
  ): Promise<void> {
    if (!source || !hasDocumentReader(source)) return;
    const request = ++readerRequest;
    readerStaleError = undefined;
    const session = webSession;
    try {
      const authorizedRevision =
        revision ?? (await generated.getNode(source.nodeID, { session })).revision;
      if (request === readerRequest && session === webSession && selectedSource?.key === source.key)
        reader = { source, revision: authorizedRevision };
    } catch (cause) {
      if (request === readerRequest && session === webSession) handleFailure(cause);
    }
  }

  function cancelReader(): void {
    readerRequest++;
    readerStep?.abort();
    readerStep = undefined;
    readerStaleError = undefined;
    reader = undefined;
  }

  function liveReaderTarget(direction: "previous" | "next"): Row | undefined {
    if (readerLiveIndex < 0) return;
    const readable = (row: Row) => rowHasReader(row.node);
    return direction === "next"
      ? loadedFiles.slice(readerLiveIndex + 1).find(readable)
      : loadedFiles.slice(0, readerLiveIndex).findLast(readable);
  }

  async function stepReader(direction: "previous" | "next"): Promise<void> {
    const from = reader;
    if (!from || !readerNavigation || readerStep) return;
    const operation = new AbortController();
    readerStep = operation;
    readerStaleError = snapshot.state.error;
    error = "";
    const request = ++readerRequest;
    const session = webSession;
    const current = () => request === readerRequest && session === webSession && reader === from;
    try {
      if (from.source.kind === "live") {
        const target = liveReaderTarget(direction);
        if (!target) return;
        const source = selectedSourceFromNode(target.node, target.path);
        const { revision } = await generated.getNode(source.nodeID, {
          session,
          signal: operation.signal,
        });
        if (!current()) return;
        openDocument(target.node.id);
        reader = { source, revision };
      } else if (from.source.kind === "snapshot") {
        const step = await snapshot.stepDocument(direction, rowHasReader, operation.signal);
        if (!step || !current()) return;
        const source = selectedSourceFromSnapshot(step.row, step.observedAt);
        const { revision } = await generated.getNode(source.nodeID, {
          session,
          signal: operation.signal,
        });
        if (current() && step.apply()) reader = { source, revision };
      }
    } catch (cause) {
      if (current()) handleFailure(cause);
    } finally {
      if (readerStep === operation) readerStep = undefined;
    }
  }

  function closeReader(): void {
    cancelReader();
    tick().then(() =>
      document
        .querySelector<HTMLElement>(
          snapshotActive
            ? `tr[data-snapshot-node="${snapshot.selectedID}"]`
            : `tr[data-live-node="${selectedID}"]`,
        )
        ?.focus(),
    );
  }

  // The matched text, when it says more than the name the row already shows.
  function matchExcerpt(row: Row): string {
    const text = row.excerpt?.trim() ?? "";
    return row.naturalMode && text !== row.node.name && text !== row.path ? text : "";
  }

  function navigateResults(direction: "previous" | "next"): void {
    const target = resultFiles[selectedResultIndex + (direction === "next" ? 1 : -1)];
    if (target) openDocument(target.node.id);
  }

  function openDocument(nodeID: number): void {
    // Reselecting a folder keeps its metadata, including any load already in flight.
    if (selectedID === nodeID && selected?.node.kind === "dir" && !selectedTagsError && !auditError)
      return;
    if (rows.some((row) => row.node.id === nodeID && row.node.kind === "file"))
      reportAction(webSession, "document_opened");
    selectNode(nodeID);
  }

  function selectNode(nodeID: number | undefined): void {
    // Reclicking a live file keeps its resolved inspector and pending tag action.
    if (selectedID === nodeID && pendingTagHotkey) return;
    if (selectedID === nodeID && selectedSource?.kind === "live") {
      if (selectedTagsError) {
        selectedTagsError = "";
        void loadSelectedTags(selectedSource.nodeID, selectedSource.key);
      }
      if (auditError) {
        auditError = "";
        void loadAuditStatus(selectedSource.nodeID, selectedSource.key);
      }
      return;
    }
    inspectorGeneration += 1;
    if (selectedID !== nodeID) {
      invalidateTagHotkeyMutation();
      if (
        activePanel &&
        ["history", "versions", "provenance", "processing", "rendition"].includes(
          activePanel.kind,
        ) &&
        !(activePanel.kind === "versions" && activePanel.fromLink)
      )
        closePanel(activePanel)();
    }
    selectedID = nodeID;
    selectedLiveNode = null;
    selectedLiveSourceKey = "";
    selectedAudit = null;
    selectedTags = [];
    selectedTagsTotal = 0;
    selectedTagsError = "";
    auditError = "";
    auditGeneration += 1;
    tagGeneration += 1;
    const row = rows.find((candidate) => candidate.node.id === nodeID);
    if (webSession && row?.node.kind !== "file") void loadAuditStatus(nodeID);
    if (nodeID !== undefined && webSession && row?.node.kind === "dir") {
      void loadSelectedTags(nodeID);
    }
  }

  // A background refresh rereads every page the user has loaded, so none of their options vanish.
  async function listLoadedTagPages(session: string, listed: number) {
    const pages: Awaited<ReturnType<typeof generated.listTags>>[] = [];
    for (let offset = 0; offset === 0 || offset < listed; offset += tagPageSize)
      pages.push(await generated.listTags({ limit: tagPageSize, offset }, { session }));
    return { items: pages.flatMap((page) => page.items), total: pages.at(-1)!.total };
  }
  async function loadTagCatalog(append = false, quiet = false): Promise<void> {
    const request = ++tagCatalogGeneration;
    const session = webSession;
    const selectedTagID = tagFilterID;
    if (!quiet) {
      tagCatalogLoading = true;
      tagCatalogError = "";
    }
    try {
      const page =
        quiet && !append
          ? await listLoadedTagPages(session, tagCatalogListed)
          : await generated.listTags(
              { limit: tagPageSize, offset: append ? tagCatalogListed : 0 },
              { session },
            );
      if (request !== tagCatalogGeneration || session !== webSession) return;
      let items = append
        ? [...new Map([...tagCatalog, ...page.items].map((tag) => [tag.id, tag])).values()]
        : page.items;
      let selectedMissing = false;
      if (
        selectedTagID &&
        selectedTagID === tagFilterID &&
        !items.some((tag) => tag.id === selectedTagID)
      ) {
        if (page.total > page.items.length) {
          try {
            const selectedTag = await generated.getTag(selectedTagID, { session });
            if (request !== tagCatalogGeneration || session !== webSession) return;
            items = [selectedTag, ...items];
          } catch (cause) {
            if (request !== tagCatalogGeneration || session !== webSession) return;
            if (cause instanceof APIError && cause.status === 404) selectedMissing = true;
            else throw cause;
          }
        } else {
          selectedMissing = true;
        }
      }
      if (request !== tagCatalogGeneration || session !== webSession) return;
      tagCatalogError = "";
      const current = new Map(tagCatalog.map((tag) => [tag.id, tag]));
      tagCatalog = sortTags(
        (append || selectedTagID === tagFilterID ? items : page.items).map((tag) =>
          (current.get(tag.id)?.revision ?? 0) > tag.revision ? current.get(tag.id)! : tag,
        ),
      );
      tagCatalogTotal = page.total;
      tagCatalogListed = (append ? tagCatalogListed : 0) + page.items.length;
      if (selectedMissing && tagFilterID === selectedTagID) {
        const leaveTagBrowse = activeQuery === "" && activeTagID === selectedTagID;
        // The next load must not count as a reload and keep the deleted tag's rows.
        if (activeTagID === selectedTagID) replaceRows([], false);
        else clearBulkSelection();
        tagFilterID = "";
        activeTagID = "";
        taggedInspected = 0;
        taggedTotal = 0;
        taggedTrashed = 0;
        if (submittedQuery) void runSearch(submittedQuery);
        else if (leaveTagBrowse && directory) void loadDirectory(directory.id, false);
      }
    } catch (cause) {
      if (request !== tagCatalogGeneration || session !== webSession) return;
      if (cause instanceof APIError && cause.status === 401) {
        handleFailure(cause);
        return;
      }
      tagCatalogError = cause instanceof Error ? cause.message : String(cause);
    } finally {
      if (request === tagCatalogGeneration) tagCatalogLoading = false;
    }
  }

  function inspectorRequestCurrent(
    request: number,
    generationValue: number,
    session: string,
    nodeID: number | undefined,
    sourceKey?: string,
  ): boolean {
    if (request !== generationValue || session !== webSession) return false;
    if (sourceKey) return selectedSource?.key === sourceKey && selectedSource.nodeID === nodeID;
    return selectedID === nodeID && !selectedSnapshot;
  }

  async function loadSelectedTags(nodeID: number, sourceKey?: string): Promise<void> {
    const request = ++tagGeneration;
    const session = webSession;
    selectedTagsLoading = true;
    try {
      const listing = await liveNodeTags(session, nodeID);
      if (!inspectorRequestCurrent(request, tagGeneration, session, nodeID, sourceKey)) return;
      selectedLiveNode = listing.node;
      selectedLiveSourceKey = sourceKey ?? "";
      selectedTagsError = "";
      selectedTags = sortTags(listing.items);
      selectedTagsTotal = listing.total;
      const source = selectedSource;
      if (
        source?.kind === "live" &&
        source.versionID === listing.node.current_version_id &&
        source.blobHash === listing.node.blob_hash &&
        source.size === listing.node.size
      ) {
        replaceRows(
          rows.map((row) =>
            row.node.id === nodeID
              ? { ...row, node: listing.node, path: listing.node.path ?? row.path }
              : row,
          ),
          true,
        );
      }
    } catch (cause) {
      if (!inspectorRequestCurrent(request, tagGeneration, session, nodeID, sourceKey)) return;
      if (cause instanceof APIError && cause.status === 401) {
        handleFailure(cause);
        return;
      }
      selectedTagsError = cause instanceof Error ? cause.message : String(cause);
    } finally {
      if (request === tagGeneration) selectedTagsLoading = false;
    }
  }

  async function loadAuditStatus(nodeID?: number, sourceKey?: string): Promise<void> {
    const request = ++auditGeneration;
    const session = webSession;
    try {
      const status = await generated.auditStatus({ node_id: nodeID }, { session });
      if (!inspectorRequestCurrent(request, auditGeneration, session, nodeID, sourceKey)) return;
      selectedAudit = status;
      applyVaultID(status.vault_id);
    } catch (cause) {
      if (!inspectorRequestCurrent(request, auditGeneration, session, nodeID, sourceKey)) return;
      if (cause instanceof APIError && cause.status === 401) {
        handleFailure(cause);
        return;
      }
      auditError = cause instanceof Error ? cause.message : String(cause);
    }
  }

  function sortBy(field: SortField): void {
    if (sortField === field) {
      sortDirection = sortDirection === "asc" ? "desc" : "asc";
    } else {
      sortField = field;
      sortDirection = field === "name" || field === "path" || field === "type" ? "asc" : "desc";
    }
    keepSort(sortField, sortDirection);
    reorderFolder();
  }

  // A cut folder list holds the first entries of one order. Another order needs
  // the folder read again, which the return check does in place.
  function reorderFolder(): void {
    if (truncated && !activeQuery && !activeTagID) returns += 1;
  }

  function refreshCurrentView(): void {
    productionsDiscoveryRevision += 1;
    void loadTagCatalog();
    refreshDocumentsView();
  }

  function refreshDocumentsView(): void {
    if (snapshotActive) runSnapshotAgain();
    else if (activeQuery) void runSearch(activeQuery);
    else if (activeTagID) void loadTaggedNodes(activeTagID);
    else if (directory) void loadDirectory(directory.id, false, selectedID);
    else void loadRoot();
  }

  // Without a receipt, a background import or status change touched values this
  // session cannot name, so every started view reloads.
  function handlePhotoMetadataChanged(
    receipt?: import("./generated/docbank.js").PhotoAuthoredReceipt,
    tags: Tag[] = [],
  ): void {
    if (receipt || tags.length) {
      const refreshed = new Map(tags.map((tag) => [tag.id, tag]));
      for (const tag of tagCatalog)
        if ((refreshed.get(tag.id)?.revision ?? 0) < tag.revision) refreshed.set(tag.id, tag);
      tagCatalog = sortTags([...refreshed.values()]);
    } else void loadTagCatalog();
    if (
      !receipt ||
      receipt.after.some((after) =>
        receipt.before.some(
          (before) =>
            before.file_id === after.file_id && before.values.rotation !== after.values.rotation,
        ),
      )
    )
      void photoAlbums?.load();
    for (const photos of siblingPhotoLists()) {
      const rotations = receipt ? photos.metadataChanged(receipt) : undefined;
      const preparedChanged = receipt
        ? photos.authored.targets.some((target) =>
            receipt.after.some((file) => file.file_id === target.file_id),
          )
        : photos.authored.targets.length > 0;
      const refresh =
        photos.snapshotID || !rotations || photos.loading || photos.reloadsAfter(rotations)
          ? photos.refreshAfterChange()
          : Promise.resolve();
      if (preparedChanged) void refresh.then(() => photos.authored.reload());
    }
    queuePhotoDocumentsRefresh(receipt?.after.map((file) => file.node_id));
  }

  function* siblingPhotoLists() {
    const source = activePhotos();
    const siblings = [photoState?.photos, albumPhotos, mapPhotos, hiddenWorkspace?.activePhotos()];
    for (const photos of new Set(siblings)) {
      if (
        !photos ||
        photos === source ||
        (source && photos.hidden !== source.hidden) ||
        !(photos.started || photos.loading)
      )
        continue;
      yield photos;
    }
  }

  function refreshForPeople(photos: Photos) {
    return photos.refreshAfterChange();
  }

  function handlePhotoFacesChanged(): void {
    for (const photos of siblingPhotoLists())
      if (photos.dependsOnPeople) void refreshForPeople(photos);
    queuePhotoDocumentsRefresh();
  }

  const pendingPhotoNodes = new Set<number>();
  let pendingPhotoDocuments = false;
  // Without node IDs, refresh every retained Documents observation.
  function queuePhotoDocumentsRefresh(nodeIDs?: number[]): void {
    if (nodeIDs) for (const nodeID of nodeIDs) pendingPhotoNodes.add(nodeID);
    else pendingPhotoDocuments = true;
    if (!photoMode) refreshPhotoDocuments();
  }
  $effect(() => {
    if (!photoMode) untrack(refreshPhotoDocuments);
  });
  function refreshPhotoDocuments(): void {
    if (!pendingPhotoNodes.size && !pendingPhotoDocuments) return;
    const affected = pendingPhotoDocuments ? undefined : new Set(pendingPhotoNodes);
    pendingPhotoNodes.clear();
    pendingPhotoDocuments = false;
    const source = selectedSource;
    if (!snapshotActive) refreshDocumentsView();
    if (source && (!affected || affected.has(source.nodeID))) {
      void loadSelectedTags(source.nodeID, source.key);
      void loadAuditStatus(source.nodeID, source.key);
    }
  }

  function openBatchTags(targets: readonly SelectionTarget[]): void {
    if (loading) return;
    batchTagsTargets = targets.map((target) => ({ ...target }));
  }

  // A replay describes a historical success, so reload current observations
  // instead of overwriting newer rows with the receipt's old revisions.
  function refreshTaggedViews(): void {
    const source = selectedSource;
    const nodeID = selectedID;
    refreshCurrentView();
    if (source) void loadSelectedTags(source.nodeID, source.key);
    else if (nodeID !== undefined) void loadSelectedTags(nodeID);
  }

  function leaveSnapshotMode(resumeLive = false): void {
    filtersReplacedMeaningSearch = false;
    const deferredProfileDefault =
      resumeLive &&
      naturalProfileDefaultPending?.request === profileGeneration &&
      naturalProfileDefaultPending.session === webSession;
    const acceptedQuery = activeQuery;
    if (!resumeLive) naturalProfileDefaultPending = null;
    const wasActive = snapshot.state.status !== "idle";
    snapshot.reset();
    if (!wasActive) return;
    if (!resumeLive) replaceRows([], false);
    querySettingsApplied = false;
    if (deferredProfileDefault) {
      naturalProfileDefaultPending = null;
      const defaultMode: NaturalSearchMode = naturalProfile ? "auto" : "names";
      if (acceptedQuery && naturalSearchMode !== defaultMode) {
        naturalSearchMode = defaultMode;
        naturalRerank = false;
        void runSearch(acceptedQuery);
      }
    }
  }

  async function runSnapshot(
    query: Query,
    options: SnapshotOptions,
  ): ReturnType<SnapshotWorkspace["run"]> {
    invalidateTagHotkeyMutation();
    generation += 1;
    searchPending = false;
    loading = false;
    naturalRerankPending = false;
    naturalProfileDefaultPending = null;
    error = "";
    return snapshot.run(query, options);
  }

  async function submitSnapshot(
    query: Query,
    options: SnapshotOptions,
    preserveDraft = false,
    recordEmpty = !!query.text.trim() || Object.values(query.filters).some(isFilterSet),
  ): Promise<void> {
    const revision = queryDraftRevision;
    if (!preserveDraft) keepQueryDraft(query);
    const outcome = await runSnapshot(query, options);
    if (outcome?.type === "failed") reportFailure(webSession, "search", outcome.cause);
    else if (outcome) {
      if (!preserveDraft && revision === queryDraftRevision) {
        queryBarOpen = false;
        queryDraftChanged = false;
        queryDraftSettings = null;
        queryDraftFromDefinition = false;
      }
      reportSearch(webSession, outcome.type, outcome.empty);
      if (recordEmpty && !preserveDraft && outcome.empty) recordMiss(outcome.receipt);
    }
  }

  function runSnapshotAgain(): void {
    if (!snapshot.state.query || !snapshot.state.options) return;
    void submitSnapshot(snapshot.state.query, snapshot.state.options, true);
  }

  function changeSnapshotQuery(query: Query): void {
    if (!snapshot.state.options) return;
    pickedSort = null;
    querySettingsApplied = true;
    keepQueryDraft(query);
    void runSnapshot(query, snapshot.state.options);
  }

  function sortSnapshot(field: Query["sort"]["field"]): void {
    const query = snapshot.state.query;
    if (!query || !snapshot.state.options) return;
    const direction =
      query.sort.field === field
        ? query.sort.direction === "asc"
          ? "desc"
          : "asc"
        : field === "name" || field === "path" || field === "media_type"
          ? "asc"
          : "desc";
    changeSnapshotQuery(parseQuery(JSON.stringify({ ...query, sort: { field, direction } })));
    keepSort(columnSortField(field), direction);
  }

  function openSelectedReport(): void {
    const documents = snapshotActive
      ? (snapshotPage?.rows.filter((row) => snapshot.selection.has(row.node_id)) ?? []).map(
          (row) => ({
            node_id: row.node_id,
            version_id: row.content_version_id,
            sha256: row.blob_hash,
          }),
        )
      : sortedRows
          .filter((row) => bulkSelection.selectedIDs.has(row.node.id))
          .map(({ node }) => ({
            node_id: node.id,
            version_id: node.kind === "file" ? (node.current_version_id ?? "") : "",
            sha256: node.blob_hash ?? "",
          }));
    const selectedCount = snapshotActive ? snapshot.selection.size : bulkSelection.selectedIDs.size;
    if (
      !documents.length ||
      documents.length !== selectedCount ||
      documents.some((id) => id.node_id <= 0 || !id.version_id || !id.sha256)
    ) {
      handleFailure(
        new Error("Select current documents with complete version identities, then try again."),
      );
      return;
    }
    activePanel = { kind: "termReports", documents };
  }

  function requestExport(input: ExportInput | null): void {
    if (exportHasJob)
      exportNotice =
        "Your previous export is still retained. When it finishes, choose Prepare another export, then export your current selection again.";
    else if (input) {
      exportInput = input;
      exportNotice = "";
    }
    activePanel = { kind: "export" };
  }

  function openExport(selectionOnly = false): void {
    if (exportHasJob) {
      requestExport(null);
      return;
    }
    try {
      if (snapshotActive && snapshot.state.firstPage && !selectionOnly) {
        requestExport({ label: "Whole frozen query", snapshot: snapshot.state.firstPage });
      } else if (snapshotActive && snapshotPage) {
        requestExport({
          label: "Selected documents on frozen page",
          members: copyExportMembers(
            snapshotPage.rows.filter((row) => snapshot.selection.has(row.node_id)),
          ),
        });
      } else {
        const rows = sortedRows.filter(
          (row) =>
            row.node.kind === "file" &&
            (!selectionOnly || bulkSelection.selectedIDs.has(row.node.id)),
        );
        requestExport({
          label: selectionOnly ? "Selected documents on this page" : "Documents on this page",
          members: copyExportMembers(
            rows.map(({ node }) => ({
              node_id: node.id,
              content_version_id: node.current_version_id ?? "",
              blob_hash: node.blob_hash ?? "",
              size: node.size,
            })),
          ),
        });
      }
    } catch (cause) {
      handleFailure(cause);
    }
  }

  function snapshotOverlay(row: SnapshotRow) {
    return visibleSnapshotOverlay(row, snapshot.overlays);
  }

  function applySnapshotReceipt(receipt: BatchTagReceipt): void {
    const tagLabel = tagCatalog.find((tag) => tag.id === receipt.tag_id)?.name ?? receipt.tag_id;
    snapshot.overlays = applySnapshotReceiptOverlay(snapshot.overlays, receipt, tagLabel);
    if (
      selectedSource?.kind === "snapshot" &&
      receipt.nodes.some((node) => node.node_id === selectedSource.nodeID)
    ) {
      inspectorGeneration += 1;
    }
  }

  function startSnapshotAction(choice: SnapshotActionChoice): void {
    if (snapshot.actionBusy || snapshot.state.status !== "ready") return;
    snapshot.actionError = "";
    if (choice.scope === "query") void snapshot.startAction(choice);
  }

  function openSnapshotActions(scope: "selection" | "query"): void {
    if (snapshot.state.status !== "ready") return;
    if (scope === "selection" && (snapshotTargets.length === 0 || snapshotTargets.length > 1000))
      return;
    snapshotActionsSnapshotID = snapshot.state.firstPage?.snapshot_id;
    snapshotActionsEpoch = snapshot.epoch;
    snapshot.openActions(scope);
  }

  function handleSnapshotSelectionTagged(receipt: BatchTagReceipt): void {
    // A receipt from before a rerun belongs to documents this view no longer shows.
    if (
      snapshotActionsEpoch !== snapshot.epoch ||
      snapshotActionsSnapshotID !== snapshot.state.firstPage?.snapshot_id
    )
      return;
    applySnapshotReceipt(receipt);
  }

  async function openCollectionMember(member: Node, current: () => boolean): Promise<void> {
    const path = member.path;
    if (!path || !path.startsWith("/") || path === "/") {
      throw new Error("This collection member no longer has a live document path.");
    }
    const session = webSession;
    const exact = await generated.resolvePath({ path: path }, { session });
    if (session !== webSession || !current()) return;
    if (exact.id !== member.id || exact.kind !== "file") {
      throw new Error(
        "This collection member moved or its old path now belongs to another document. Reload the collection before opening it.",
      );
    }
    const parent = await generated.resolvePath({ path: parentPath(path) }, { session });
    if (session !== webSession || !current()) return;
    if (parent.kind !== "dir") {
      throw new Error("The collection member's parent is no longer a live directory.");
    }
    if (!current()) return;
    activePanel = null;
    leavePage();
    await loadDirectory(parent.id, true, exact.id, { node: exact, path });
  }

  function handleTrashed(receipt?: Node, source?: Photos): void {
    const liveParent = receipt?.kind === "dir" && receipt.path ? parentPath(receipt.path) : "/";
    void photosChanged(source);
    selectNode(undefined);

    // Cached views may contain the removed node or pre-trash parent revisions.
    // Return to a freshly loaded live parent rather than leaving the current view
    // stranded without a valid Back destination.
    stack = [];
    directory = null;
    replaceRows([], false);
    searchQuery = "";
    activeQuery = "";
    activeSearchProfileName = "";
    tagFilterID = "";
    activeTagID = "";
    taggedInspected = 0;
    taggedTotal = 0;
    taggedTrashed = 0;
    truncated = false;
    if (liveParent === "/") void loadRoot();
    else void openPath(liveParent);
    void loadTagCatalog();
  }

  async function photosChanged(
    source?: Photos,
    affectedAlbumID?: string,
    live = false,
  ): Promise<void> {
    const visible = albumID ? albumPhotos : mapMode ? mapPhotos : photoState?.photos;
    const loaded = [photoState?.photos, albumPhotos, mapPhotos].filter(
      (photos): photos is Photos => !!(photos?.started || photos?.loading),
    );
    const stale = loaded.filter(
      (photos) =>
        photos !== source &&
        (!affectedAlbumID || photos.query.filters?.set_ids?.includes(affectedAlbumID)),
    );
    await settleReads([
      affectedAlbumID ? undefined : photoAlbums?.load(live, live && photoAlbums.initialized),
      ...stale.map((photos) =>
        libraryWorkspace && photos === visible
          ? libraryWorkspace.refresh(live)
          : photos.refresh(undefined, live),
      ),
      // A membership change moves Albums counts even where the photo list itself stays current.
      ...(affectedAlbumID
        ? loaded.filter((photos) => !stale.includes(photos)).map((photos) => photos.reloadCounts())
        : []),
    ]);
  }

  function reloadAfterChange(): void {
    void photosChanged();
    void hiddenWorkspace?.refresh();
    void loadTagCatalog();
    refreshDocumentsView();
  }

  function failToast(cause: unknown, session: string): void {
    if (session !== webSession) return;
    if (cause instanceof APIError && cause.status === 401) handleFailure(cause);
    else showToast(cause instanceof Error ? cause.message : String(cause), { tone: "danger" });
  }

  let trashing = $state(false);
  async function trashRow(target: Row): Promise<void> {
    if (trashing) return;
    trashing = true;
    const session = webSession;
    try {
      const { receipt, message } = await moveToTrash(session, target.node);
      if (session !== webSession) return;
      if (
        target.node.kind === "dir" &&
        (directory?.path === target.path || directory?.path?.startsWith(`${target.path}/`))
      ) {
        handleTrashed({ ...target.node, path: target.path });
      } else {
        const at = sortedRows.findIndex((row) => row.node.id === target.node.id);
        updateRows(
          rows.filter((row) => row.node.id !== target.node.id),
          (sortedRows[at + 1] ?? sortedRows[at - 1])?.node.id,
        );
        reloadAfterChange();
      }
      showToast(message, { action: { label: "Undo", run: () => undoMove(session, receipt) } });
    } catch (cause) {
      failToast(cause, session);
    } finally {
      trashing = false;
    }
  }

  // A frozen result can't drop a row, so a trash or undo from it runs the search again.
  async function trashSnapshotDocument(): Promise<void> {
    const target = currentInspectorNode;
    if (!target || trashing) return;
    trashing = true;
    const session = webSession;
    try {
      const { receipt, message } = await moveToTrash(session, target);
      if (session !== webSession) return;
      reloadAfterChange();
      showToast(message, { action: { label: "Undo", run: () => undoMove(session, receipt) } });
    } catch (cause) {
      failToast(cause, session);
    } finally {
      trashing = false;
    }
  }

  async function undoMove(session: string, receipt: Node): Promise<void> {
    try {
      const { notice } = await undoTrash(session, receipt);
      if (session !== webSession) return;
      reloadAfterChange();
      if (notice) showToast(notice);
    } catch (cause) {
      failToast(cause, session);
    }
  }

  function handleRestored(_receipt: Node, message: string): void {
    reloadAfterChange();
    showToast(message);
  }

  let processingRevision = $state(0);

  async function observeProcessing(session: string, run: Promise<ProcessingRun>): Promise<void> {
    try {
      const result = await run;
      if (session === webSession && result.status.state === "completed") processingRevision += 1;
    } catch {
      // The dialog handles processing errors while it is open.
    }
  }

  async function processInspectedSource(source: SelectedSource): Promise<void> {
    const session = webSession;
    try {
      const node = await generated.getNode(source.nodeID, { session });
      if (session !== webSession) return;
      activePanel = {
        kind: "processing",
        target: { node: { ...node, current_version_id: source.versionID }, path: source.path },
        intent: null,
        scope: [source.versionID],
      };
    } catch (cause) {
      if (session === webSession) handleFailure(cause);
    }
  }

  async function removeInspectedTag(tag: Tag): Promise<void> {
    const node = currentInspectorNode;
    if (!node || selectedTagsLoading || selectedTagsError || pendingTagHotkey || removingTag)
      return;
    const session = webSession;
    removingTag = true;
    try {
      const receipt = await changeNodeTag(session, node.id, node.revision, tag.id, false);
      if (session === webSession && currentInspectorNode?.revision === node.revision)
        handleTagChanged(receipt, false, node.revision);
    } catch (cause) {
      if (session === webSession) handleFailure(cause);
    } finally {
      removingTag = false;
    }
  }

  function handleTagChanged(
    receipt: TagAssignmentReceipt,
    assigned: boolean,
    expectedRevision: number,
  ): void {
    const selectedChanged = snapshotActive
      ? selectedSource?.nodeID === receipt.node.id
      : selectedID === receipt.node.id;
    const modalChanged = manageTagsTarget?.node.id === receipt.node.id;
    if (!selectedChanged && !modalChanged) return;
    if (selectedChanged && snapshotActive) {
      snapshot.overlays = applySnapshotReceiptOverlay(
        snapshot.overlays,
        {
          tag_id: receipt.tag.id,
          assign: assigned,
          completed_at: receipt.node.modified_at,
          nodes: [
            {
              node_id: receipt.node.id,
              expected_revision: expectedRevision,
              revision: receipt.node.revision,
              changed: receipt.changed,
            },
          ],
        },
        receipt.tag.name,
      );
    }
    if (modalChanged && manageTagsTarget) {
      manageTagsTarget = {
        ...manageTagsTarget,
        node: receipt.node,
        path: receipt.node.path ?? manageTagsTarget.path,
      };
    }
    if (selectedChanged) {
      tagGeneration += 1;
      selectedTagsLoading = false;
      selectedTagsError = "";
      selectedLiveNode = receipt.node;
    }
    replaceRows(
      rows.map((row) =>
        row.node.id === receipt.node.id
          ? {
              ...row,
              node: receipt.node,
              path: receipt.node.path ?? row.path,
            }
          : row,
      ),
      true,
    );
    if (selectedChanged) {
      if (assigned) {
        selectedTags = sortTags([
          ...selectedTags.filter((tag) => tag.id !== receipt.tag.id),
          receipt.tag,
        ]);
        if (receipt.changed) selectedTagsTotal += 1;
      } else {
        selectedTags = selectedTags.filter((tag) => tag.id !== receipt.tag.id);
        if (receipt.changed) {
          selectedTagsTotal = Math.max(0, selectedTagsTotal - 1);
        }
      }
    }
    tagCatalog = tagCatalog.map((tag) => (tag.id === receipt.tag.id ? receipt.tag : tag));
    if (!snapshotActive && activeTagID === receipt.tag.id) {
      if (assigned) {
        const target = manageTagsTarget;
        if (target && !rows.some((row) => row.node.id === receipt.node.id)) {
          replaceRows([...rows, target], true);
          if (!activeQuery) {
            taggedInspected = rows.length;
            if (receipt.changed) taggedTotal += 1;
            taggedTotal = Math.max(rows.length, taggedTotal);
            truncated = taggedTotal > rows.length;
          }
          if (selectedID === undefined) selectNode(receipt.node.id);
        }
      } else {
        replaceRows(
          rows.filter((row) => row.node.id !== receipt.node.id),
          true,
        );
        if (!activeQuery) {
          taggedInspected = rows.length;
          taggedTotal = Math.max(rows.length, taggedTotal - 1);
          truncated = taggedTotal > rows.length;
        }
        if (selectedID === receipt.node.id) {
          selectNode(rows[0]?.node.id);
        }
      }
      if (activeQuery) void runSearch(activeQuery);
      else void loadTaggedNodes(receipt.tag.id);
    }
    void loadTagCatalog();
    if (selectedID === receipt.node.id) {
      void loadAuditStatus(receipt.node.id);
    }
  }

  function handleTagDefinitionChanged(change: TagDefinitionChange): void {
    const changedTag = change.tag;
    if (change.kind === "renamed") {
      tagCatalog = sortTags(tagCatalog.map((tag) => (tag.id === changedTag.id ? changedTag : tag)));
      selectedTags = sortTags(
        selectedTags.map((tag) => (tag.id === changedTag.id ? changedTag : tag)),
      );
    } else if (change.kind === "deleted") {
      tagCatalog = tagCatalog.filter((tag) => tag.id !== changedTag.id);
      tagCatalogTotal = Math.max(0, tagCatalogTotal - 1);
      tagCatalogListed = Math.min(tagCatalogListed, tagCatalog.length);
      if (selectedTags.some((tag) => tag.id === changedTag.id)) {
        selectedTags = selectedTags.filter((tag) => tag.id !== changedTag.id);
        selectedTagsTotal = Math.max(0, selectedTagsTotal - 1);
      }
      stack = stack.map((snapshot) =>
        snapshot.tagFilterID === changedTag.id || snapshot.activeTagID === changedTag.id
          ? {
              ...snapshot,
              tagFilterID: snapshot.tagFilterID === changedTag.id ? "" : snapshot.tagFilterID,
              activeTagID: snapshot.activeTagID === changedTag.id ? "" : snapshot.activeTagID,
            }
          : snapshot,
      );
    }

    void loadTagCatalog();
    if (change.kind === "created") return;

    const preferredSelectedID = selectedID;
    if (change.kind === "deleted" && activeTagID === changedTag.id) {
      replaceRows([], false);
      tagFilterID = "";
      activeTagID = "";
      taggedInspected = 0;
      taggedTotal = 0;
      taggedTrashed = 0;
    }
    if (submittedQuery) void runSearch(submittedQuery, preferredSelectedID);
    else if (activeTagID) {
      void loadTaggedNodes(activeTagID, preferredSelectedID);
    } else if (directory) {
      void loadDirectory(directory.id, false, preferredSelectedID);
    }
  }

  async function lock(): Promise<void> {
    const session = webSession;
    const bucket = sessionReporting?.take();
    resetLocalSessionUI();
    try {
      if (session)
        await generated.revokeWebSession({ duration_bucket: bucket }, { session, keepalive: true });
    } catch {
      // The local UI is locked even if the daemon disappeared first. Its
      // in-memory session disappears with it.
    }
  }

  function currentQueryDraft(): Query {
    const existing = savedQueryDraft ?? snapshot.state.query;
    if (existing) return { ...existing, text: searchQuery, syntax: searchSyntax };
    return ordinaryQuery();
  }

  function ordinaryQuery(): Query {
    return {
      ...parseQuery("{}"),
      text: searchQuery,
      syntax: searchSyntax,
      filters: tagFilterID ? { tag_ids: [tagFilterID] } : {},
      sort: {
        field:
          sortField === "relevance"
            ? "path"
            : sortField === "modified"
              ? "modified_at"
              : sortField === "type"
                ? "media_type"
                : sortField,
        direction: sortDirection,
      },
    };
  }

  function replaceQueryURL(query: Query | null): void {
    writeQueryURL(query);
    nodeVersionHash = location.hash;
  }

  function nodeVersionURL(version?: generated.ContentVersion): string {
    const url = new URL(location.href);
    const params = new URLSearchParams(url.hash.slice(1));
    if (version) {
      params.set("node", String(version.node_id));
      params.set("version", version.id);
    } else {
      params.delete("node");
      params.delete("version");
    }
    url.hash = params.toString();
    return url.href;
  }

  function selectLinkedVersion(version: generated.ContentVersion): void {
    if (activePanel?.kind !== "versions" || !activePanel.fromLink) return;
    if (nodeVersionLoading) return;
    if (activePanel.linked?.version.id === version.id && !nodeVersionError) return;
    const node = activePanel.linked?.node;
    if (!node || node.id !== version.node_id) return;
    activePanel.linked = { node, version };
    nodeVersionError = "";
    const { photoReturn: _, ...state } = history.state ?? {};
    pushPhotoHistory(state, nodeVersionURL(version));
  }

  function keepQueryDraft(query: Query): void {
    replaceQueryURL(query);
    savedQueryDraft = query;
    searchQuery = query.text;
    searchSyntax = query.syntax;
    queryEditorInitial = query;
    queryURLError = "";
  }

  function closePanel(panel: Panel | null): () => void {
    return () => {
      if (activePanel === panel) {
        if (panel?.kind === "versions" && panel.fromLink) {
          photoNavigation.replace(history.state, nodeVersionURL());
          nodeVersionHash = location.hash;
        }
        activePanel = null;
        if (photoID)
          void tick().then(() => document.querySelector<HTMLElement>(".photo-loupe")?.focus());
      }
    };
  }

  let navOpen = $state(false);
  const breadcrumbs = $derived.by(() => {
    const parts = (directory?.path ?? "/").split("/").filter(Boolean);
    return [
      { name: "All files", path: "/" },
      ...parts.map((name, index) => ({ name, path: `/${parts.slice(0, index + 1).join("/")}` })),
    ];
  });
  const tabTitle = $derived.by(() => {
    let title: string;
    if (!webSession) title = "Sign in";
    else if (activePanel?.kind === "versions" && activePanel.fromLink) {
      const linked = activePanel.linked;
      const parent = linked?.node.path ? parentPath(linked.node.path) : "/";
      title = nodeVersionError
        ? "Version unavailable"
        : linked
          ? `${linked.node.name} (${linked.version.id})${parent === "/" ? "" : ` · ${parent}`}`
          : "Version";
    } else if (activePanel && systemPanelKinds.includes(activePanel.kind))
      title = vault?.sectionLabel() ?? "System";
    else if (reader) {
      const parent = parentPath(reader.source.path);
      title = parent === "/" ? reader.source.name : `${reader.source.name} · ${parent}`;
    } else if (photoMode) {
      const photoName = libraryWorkspace?.photoName();
      const photos = activePhotos();
      const person = photos?.personFilter;
      if (hiddenMode) title = "Hidden";
      else if (photoPath === "/photos/albums") title = "Albums";
      else if (photoPath === "/photos/people") title = "People";
      else if (missingPhotoAlbum) title = "Album not found";
      else if (mapMode && (!tiles.tile_url || !photoValidated))
        title = photoValidated && mapAlbumID && scopedAlbum ? `Map · ${scopedAlbum.name}` : "Map";
      else if (photos?.comparing) title = "Compare photos";
      else if (photos?.culling && photos.cull?.complete) title = "Pass complete";
      else if (photoID || photos?.culling) title = (photoValidated && photoName) || "Photo";
      else if (mapMode) title = mapAlbumID && scopedAlbum ? `Map · ${scopedAlbum.name}` : "Map";
      else if (person && photos?.query.filters.person_ids?.includes(person.id))
        title = photoValidated ? `${person.name} · Photos` : "Person photos";
      else if (albumID) title = (photoValidated && scopedAlbum?.name) || "Album";
      else title = "Photos";
    } else if (docsPage) title = docsPageTitles[docsPage];
    else if (activeQuery || queryBarOpen || snapshotActive) title = "Search";
    else if (tagBrowse) title = activeTag?.name ?? "Tag";
    else
      title =
        breadcrumbs.length > 2
          ? `${breadcrumbs.at(-1)!.name} · ${parentPath(directory!.path!)}`
          : breadcrumbs.at(-1)!.name;
    return `${title} · Docbank`;
  });
  $effect(() => {
    document.title = tabTitle;
  });

  // Deep paths keep the first folder and the last two; the middle folds into a menu.
  const crumbItems = $derived<
    ({ key: string; name: string; path: string } | { key: string; hidden: typeof breadcrumbs })[]
  >(
    breadcrumbs.length > 3
      ? [
          { key: breadcrumbs[0]!.path, ...breadcrumbs[0]! },
          { key: "hidden", hidden: breadcrumbs.slice(1, -2) },
          ...breadcrumbs.slice(-2).map((crumb) => ({ key: crumb.path, ...crumb })),
        ]
      : breadcrumbs.map((crumb) => ({ key: crumb.path, ...crumb })),
  );

  function openAllFiles(): void {
    navOpen = false;
    leavePage();
    void openPath("/");
  }

  async function openPath(path: string): Promise<void> {
    const request = ++generation;
    const session = webSession;
    try {
      const node = await generated.resolvePath({ path }, { session });
      if (request !== generation || session !== webSession) return;
      const load = loadDirectory(node.id, true);
      // loadDirectory claims the next generation before its first await.
      const loadRequest = generation;
      await load;
      if (loadRequest !== generation) return;
      if (directory?.id !== node.id) {
        // Retry the whole navigation, so success still clears the tag and search.
        if (
          loadFailure &&
          !(loadFailure.cause instanceof APIError && loadFailure.cause.status === 404)
        )
          loadFailure = { ...loadFailure, retry: () => void openPath(path) };
        return;
      }
      // Clear only after loadDirectory saved the previous view for Back.
      searchQuery = "";
      tagFilterID = "";
    } catch (cause) {
      if (request !== generation || session !== webSession) return;
      // This lookup claimed the generation, so a load it replaced cannot clear the spinner.
      loading = false;
      // Frozen results stay up, with the failure in their banner. An empty search is left.
      if (snapshotPage?.rows.length) return handleFailure(cause);
      leaveSnapshotMode();
      handleLoadFailure(cause, () => void openPath(path));
    }
  }

  function openPanel(panel: Panel): void {
    navOpen = false;
    activePanel = panel;
  }

  function openSavedQueries(): void {
    queryEditorInitial = currentQueryDraft();
    activePanel = { kind: "savedQueries" };
  }

  function openQueryEditor(value?: Query): void {
    leavePage();
    try {
      if (value) {
        pickedSort = null;
        queryEditorVersion++;
        queryDraftRevision++;
        queryDraftFromDefinition = true;
        queryDraftChanged = true;
      }
      savedQueryDraft = value ?? currentQueryDraft();
      if (value) keepQueryDraft(value);
      queryEditorInitial = savedQueryDraft;
      queryBarOpen = true;
    } catch (cause) {
      queryURLError = cause instanceof Error ? cause.message : String(cause);
    }
  }

  function closeQueryDraft(): void {
    pickedSort = null;
    queryDraftRevision++;
    queryDraftFromDefinition = false;
    queryBarOpen = false;
    queryDraftChanged = false;
    queryDraftSettings = null;
    savedQueryDraft = null;
    replaceQueryURL(null);
  }

  // Discard puts the search box back to the search that is applied.
  function discardQueryDraft(): void {
    if (snapshotActive && !snapshot.state.firstPage) leaveSnapshotMode(true);
    closeQueryDraft();
    searchQuery = snapshot.state.query?.text ?? submittedQuery;
    searchSyntax = snapshot.state.query?.syntax ?? "simple";
  }

  function closeQueryEditor(): void {
    queryBarOpen = false;
    // Leaving Advanced keeps a Sort by change, except Document date (no list column); Discard drops it.
    const picked = pickedSort !== null && columnSortField(pickedSort.field) !== undefined;
    keepRunSort();
    if (picked && !activeQuery && !snapshotActive) {
      applyKeptSort(tagBrowse);
      reorderFolder();
      // A draft that only holds the order is no pending search; the order lives in the list now.
      const options = queryDraftSettings?.options;
      if (
        !queryDraftSettings?.invalid &&
        (options?.page_size ?? 100) === 100 &&
        !options?.profile &&
        differsOnlyBySort(currentQueryDraft())
      )
        closeQueryDraft();
    }
    if (!queryDraftChanged) {
      savedQueryDraft = snapshot.state.query ?? null;
      replaceQueryURL(savedQueryDraft);
    }
  }
</script>

{#snippet savedQueries(create: boolean, onclose: () => void)}
  <SavedQueriesDrawer
    session={webSession}
    createSearch={create}
    initialQuery={queryEditorInitial}
    onload={(query) => {
      pickedSort = null;
      queryEditorVersion++;
      queryDraftRevision++;
      queryDraftFromDefinition = true;
      keepQueryDraft(query);
      queryDraftChanged = true;
    }}
    onopenquery={(query) => {
      pickedSort = null;
      leavePage();
      onclose();
      querySettingsApplied = true;
      void submitSnapshot(query, snapshot.state.options ?? {}, false, false);
    }}
    {onclose}
    onauthfailure={handleFailure}
  />
{/snippet}

{#snippet trash(onclose: () => void)}
  <TrashDrawer
    session={webSession}
    currentSession={() => (mounted ? webSession : "")}
    {onclose}
    onrestored={handleRestored}
    onauthfailure={handleFailure}
  />
{/snippet}

{#snippet addMenu(align: MenuAlign)}
  <DocumentAddMenu {align} disabledReason={addDisabledReason} onselect={openAddChoice} />
{/snippet}

<svelte:window
  onpopstate={syncPhotoLocation}
  onhashchange={syncPhotoLocation}
  onbeforeunload={guardUnload}
  onfocus={noteReturn}
/>
<svelte:document
  onvisibilitychange={() => {
    if (document.visibilityState === "visible") noteReturn();
  }}
/>
{#if !webSession}
  <main class="unlock-shell">
    <Card level="raised">
      <div class="unlock-copy">
        <div class="unlock-brand">
          <span class="brand-mark"><LibraryIcon size="15" aria-hidden="true" /></span>
          Docbank
        </div>
        <h1>Open your Docbank</h1>
        {#if keySignInEnabled}
          <p>Sign in with the API key from your Docbank operator.</p>
          <form
            onsubmit={(event) => void submitSignIn(event)}
            class="signin-form"
            autocomplete="off"
          >
            <FormField
              field={{ id: "api-key", label: "API key", value: apiKey, disabled: signInPending }}
              type="password"
              autocomplete="off"
              required
              oninput={(value) => (apiKey = value)}
            />
            <Button type="submit" tone="info" surface="solid" disabled={signInPending || !apiKey}>
              {signInPending ? "Signing in…" : "Sign in"}
            </Button>
          </form>
          <p>
            Your API key is exchanged for a scoped browser session and cleared after submission.
            Sign in again after a daemon restart.
          </p>
        {:else}
          <p>
            Run this to create a new browser session. The vault API key is never stored in the
            browser.
          </p>
          <CopyCommand command="docbank web" width="fill" />
        {/if}
        {#if error}<p class="error" role="alert">{error}</p>{/if}
        {#if queryURLError}
          <p class="error" role="alert">Query URL could not be loaded: {queryURLError}</p>
        {/if}
      </div>
    </Card>
  </main>
{:else}
  <div class="app-shell">
    <Toasts />
    <nav
      class="app-nav"
      class:open={navOpen}
      aria-label="Docbank navigation"
      {@attach overlayScrollbars({ axis: "y" })}
    >
      {#if !hostSignsIn}
        <div class="brand">
          <span class="brand-mark"><LibraryIcon size="15" aria-hidden="true" /></span>
          Docbank
        </div>
      {/if}
      <VaultSwitcher
        providers={hostedProviders}
        discoveries={hostedDiscoveries}
        providersError={hostedProvidersError}
        activeHosted={hostedRoute}
        activeVaultName={activeHostedTarget?.name ?? ""}
        bind:open={vaultSwitcherOpen}
        onselectlocal={selectLocalVault}
        onselecthosted={selectHostedVault}
        ondiscover={(providerName, force) => void discoverHostedProvider(providerName, force)}
        onretryproviders={() => void loadHostedProviders(webSession)}
      />
      {#if hostedRoute}
        <div class="nav-group">
          <button
            type="button"
            class="nav-item"
            aria-current="page"
            onclick={() => {
              navOpen = false;
              hostedRootTick += 1;
            }}
          >
            <HouseIcon size="16" aria-hidden="true" />All files
          </button>
        </div>
      {:else}
        <div class="nav-group" aria-label="Workspaces">
          <button
            type="button"
            class="nav-item"
            aria-current={!photoMode ? "page" : undefined}
            onclick={() => switchWorkspace(false)}
          >
            <FileIcon size="16" aria-hidden="true" />Documents
          </button>
          <button
            type="button"
            class="nav-item"
            aria-current={photoMode ? "page" : undefined}
            onclick={() => switchWorkspace(true)}
          >
            <ImageIcon size="16" aria-hidden="true" />Photos
          </button>
        </div>
        {#if photoMode}
          <div class="nav-group">
            <button
              type="button"
              class="nav-item"
              aria-current={photoPath === "/photos" ? "page" : undefined}
              onclick={() => navigatePhotos("/photos")}
            >
              <LibraryIcon size="16" aria-hidden="true" />Library
            </button>
            <button
              type="button"
              class="nav-item"
              aria-current={mapMode ? "page" : undefined}
              onclick={() =>
                navigatePhotos(
                  mapMode ? photoPath : albumID ? `/photos/map/${albumID}` : "/photos/map",
                )
              }
            >
              <MapPinIcon size="16" aria-hidden="true" />Map
            </button>
            <button
              type="button"
              class="nav-item"
              data-albums-nav
              aria-current={photoPath === "/photos/albums" ? "page" : undefined}
              onclick={() => navigatePhotos("/photos/albums")}
            >
              <FoldersIcon size="16" aria-hidden="true" />Albums
            </button>
            {#if photoAlbums?.loadError}
              <span class="sidebar-album-error">Albums unavailable</span><Button
                size="sm"
                disabled={photoAlbums.busy}
                onclick={() => void photoAlbums?.load()}
              >
                Retry albums
              </Button>
            {/if}
            {#each photoAlbums?.items ?? [] as album (album.id)}
              <button
                type="button"
                class="nav-item album-item"
                class:album-drop={dragOver === album.id}
                title={album.name}
                aria-current={albumID === album.id ? "page" : undefined}
                onclick={() => navigatePhotos(`/photos/albums/${album.id}`)}
                ondragover={(event) => {
                  if (event.dataTransfer?.types.includes(photoDragType) && photoAlbums?.drag) {
                    event.preventDefault();
                    event.dataTransfer.dropEffect = "copy";
                    dragOver = album.id;
                  }
                }}
                ondragleave={() => (dragOver = "")}
                ondrop={(event) => {
                  dragOver = "";
                  void photoAlbums?.drop(album, event);
                }}
              >
                {#if album.starred}<StarIcon size="14" aria-hidden="true" />{/if}<span
                  class="sidebar-album-name"
                >
                  {album.name}
                </span><span class="sidebar-album-count">
                  {photoAlbums?.loadError || album.included_count === undefined
                    ? "Count unavailable"
                    : album.included_count.toLocaleString()}
                </span>{#if photoAlbums?.targetID === album.id}
                  <TargetIcon size="14" aria-label="B target" />
                {/if}
              </button>
            {/each}
            <button
              type="button"
              class="nav-item"
              aria-current={photoPath === "/photos/people" ? "page" : undefined}
              onclick={() => navigatePhotos("/photos/people")}
            >
              <UserIcon size="16" aria-hidden="true" />People
            </button>
            <button
              type="button"
              class="nav-item"
              aria-current={hiddenMode ? "page" : undefined}
              onclick={() => navigatePhotos("/photos/hidden")}
            >
              <EyeOffIcon size="16" aria-hidden="true" />Hidden
            </button>
            <button
              type="button"
              class="nav-item"
              aria-label="Recoverable trash"
              onclick={() => openPanel({ kind: "trash" })}
            >
              <Trash2Icon size="16" aria-hidden="true" />Trash
            </button>
          </div>
        {:else}
          <div class="nav-group">
            <button
              type="button"
              class="nav-item"
              aria-current={
                !docsPage && !snapshotActive && !activeQuery && !tagBrowse ? "page" : undefined
              }
              onclick={openAllFiles}
            >
              <HouseIcon size="16" aria-hidden="true" />All files
            </button>
            <button
              type="button"
              class="nav-item"
              aria-label="Searches"
              aria-current={docsPage === "searches" ? "page" : undefined}
              onclick={() => openDocsPage("searches")}
            >
              <BookmarkIcon size="16" aria-hidden="true" />Searches
            </button>
            {#if hasProductions || docsPage === "productions"}
              <button
                type="button"
                class="nav-item"
                aria-current={docsPage === "productions" ? "page" : undefined}
                onclick={() => openDocsPage("productions")}
              >
                <StampIcon size="16" aria-hidden="true" />Productions
              </button>
            {/if}
            <button
              type="button"
              class="nav-item"
              aria-label="Imports"
              aria-current={docsPage === "imports" ? "page" : undefined}
              onclick={() => openDocsPage("imports")}
            >
              <HistoryIcon size="16" aria-hidden="true" />Imports
            </button>
            <button
              type="button"
              class="nav-item"
              aria-label="Recoverable trash"
              aria-current={docsPage === "trash" ? "page" : undefined}
              onclick={() => openDocsPage("trash")}
            >
              <Trash2Icon size="16" aria-hidden="true" />Trash
            </button>
          </div>
        {/if}
        <div class="nav-group vault-nav">
          <AppTooltip
            text="Disk use, backups, protected folders, and search by meaning"
            side="right"
          >
            <button type="button" class="nav-item" onclick={() => openPanel({ kind: "storage" })}>
              <ArchiveIcon size="16" aria-hidden="true" />System
            </button>
          </AppTooltip>
          <button type="button" class="nav-item" onclick={() => openSettings()}>
            <SettingsIcon size="16" aria-hidden="true" />Settings
          </button>
        </div>
      {/if}
    </nav>
    {#if navOpen}
      <button
        type="button"
        class="nav-scrim"
        aria-label="Close navigation"
        onclick={() => (navOpen = false)}
      ></button>
    {/if}

    <div class="app-main" style:--content-inset={photoMode ? "var(--space-5)" : undefined}>
      {#if hostedRoute}
        {#if !hostedProvidersLoaded}
          <div class="hosted-boot-loading" role="status">
            <Spinner size={18} />
            <span>Opening hosted vault…</span>
          </div>
        {:else if activeHostedTarget}
          {#key hostedWorkspaceKey}
            <HostedVaultWorkspace
              session={webSession}
              vault={activeHostedTarget}
              discoveryBlocking={hostedDiscoveryBlocking}
              {uploadChannel}
              {uploadConnectionState}
              {uploadChannelError}
              rootNavigationTick={hostedRootTick}
              {navOpen}
              onopennav={() => (navOpen = !navOpen)}
              onreconnectupload={reconnectUpload}
              onauthfailure={handleFailure}
              onbacktolocal={selectLocalVault}
              onrefreshvaults={() => void refreshHostedVaults()}
              onlock={showSessionAction ? () => void lock() : undefined}
              lockLabel={sessionActionLabel}
            />
          {/key}
        {/if}
      {:else}
        <TopBar class="app-top-bar">
          {#snippet left()}
            <span class="nav-toggle">
              <IconAction
                ariaLabel="Open navigation"
                ariaExpanded={navOpen}
                onclick={() => (navOpen = !navOpen)}
              >
                <MenuIcon size="18" aria-hidden="true" />
              </IconAction>
            </span>
          {/snippet}
          {#snippet search()}
            {#if !photoMode}
              <div class="search-controls">
                <form
                  class="search"
                  onfocusin={() => (searchFocused = true)}
                  onfocusout={() => (searchFocused = false)}
                  onsubmit={(event) => {
                    event.preventDefault();
                    void submitDocumentSearch();
                  }}
                >
                  <SearchInput
                    bind:value={searchQuery}
                    bind:inputEl={searchInputEl}
                    placeholder={naturalSearchPlaceholder(searchSyntax)}
                    ariaLabel="Search documents"
                    block
                    onclear={clearSearch}
                  />
                  {#if !searchFocused && !searchQuery}
                    <span
                      class="search-hint"
                      onclick={() => searchInputEl?.focus()}
                      role="presentation"
                    >
                      <AppTooltip text="Press / to search" align="end">
                        <KbdBadge keys={formatShortcutKeys("/")} />
                      </AppTooltip>
                    </span>
                  {/if}
                </form>
                <SelectDropdown
                  title="Search syntax"
                  value={searchSyntax}
                  options={searchSyntaxOptions}
                  onchange={changeSearchSyntax}
                />
                {#if
                  searchSyntax === "simple" &&
                  !snapshotActive &&
                  naturalSearchMode !== "names" &&
                  naturalProfile?.reranking_available
                }
                  <label class="rerank-control">
                    <Checkbox
                      checked={naturalRerank}
                      ariaLabel="Rerank results"
                      onchange={changeNaturalRerank}
                    />
                    <span>Rerank results</span>
                  </label>
                {/if}
                <AppTooltip text={queryDraftChanged ? "Unapplied changes" : ""}>
                  <Button
                    size="sm"
                    label="Filter"
                    ariaExpanded={queryBarOpen && !docsPage}
                    onclick={() =>
                      queryBarOpen && !docsPage ? closeQueryEditor() : openQueryEditor()
                    }
                  >
                    <SlidersHorizontalIcon size="14" aria-hidden="true" />
                    {#snippet trailing()}
                      {#if queryDraftChanged}<span aria-hidden="true">•</span>{/if}
                    {/snippet}
                  </Button>
                </AppTooltip>
              </div>
            {:else if photoSearchable && activePhotos()}
              <div
                class="search-controls"
                inert={!!photoID || !!activePhotos()?.culling || !!activePhotos()?.comparing}
              >
                {#key activePhotos()}
                  {#key activePhotos()?.queryResets}
                    <PhotoSearch photos={activePhotos()!} />
                  {/key}
                {/key}
              </div>
            {:else if
              photoMode &&
              photoPath !== "/photos/people" &&
              !hiddenMode &&
              photoValidated &&
              photoState
            }
              <!-- Library search stays in place on Albums and Map; submitting opens Library. -->
              <div
                class="search-controls"
                role="search"
                inert={!!photoID}
                onsubmit={() => queueMicrotask(() => navigatePhotos("/photos"))}
              >
                {#key photoState.photos}
                  {#key photoState.photos.queryResets}
                    <PhotoSearch photos={photoState.photos} />
                  {/key}
                {/key}
              </div>
            {/if}
          {/snippet}
          {#snippet right()}
            <div class="top-actions">
              {#if !photoMode && !docsPage}
                <ExportMenu
                  downloadDisabled={
                    !exportHasJob &&
                    (snapshotActive ? (snapshotPage?.total ?? 0) === 0 : visibleDocumentCount === 0)
                  }
                  ondownload={() => openExport()}
                  onbates={() => openPanel({ kind: "bates" })}
                />
                <span class="divider" aria-hidden="true"></span>
                <IconAction
                  ariaLabel="Keyboard shortcuts and tag hotkeys"
                  tip="Keyboard shortcuts and tag hotkeys (?)"
                  onclick={openShortcutHelp}
                >
                  <KeyboardIcon size="16" aria-hidden="true" />
                </IconAction>
              {:else}
                <IconAction
                  ariaLabel="Keyboard shortcuts"
                  tip="Keyboard shortcuts (?)"
                  onclick={openShortcutHelp}
                >
                  <KeyboardIcon size="16" aria-hidden="true" />
                </IconAction>
              {/if}
              <ThemeToggle />
              {#if showSessionAction}
                <IconAction ariaLabel={sessionActionLabel} onclick={() => void lock()}>
                  <LogOutIcon size="16" aria-hidden="true" />
                </IconAction>
              {/if}
            </div>
          {/snippet}
        </TopBar>

        {#if photoMode && uploadBannerVisible}
          <div class="banner error" data-kit-tone="danger">
            <UploadChannelNotice
              state={uploadConnectionState}
              message={uploadChannelError}
              onreconnect={reconnectUpload}
            />
          </div>
        {/if}
        {#if hiddenAccess?.lockError}
          <div class="photo-access-error">
            <p role="alert">Hidden did not lock. {hiddenAccess.lockError}</p>
            <Button
              onclick={() => void (hiddenWorkspace ? hiddenWorkspace.lock() : hiddenAccess?.lock())}
            >
              Retry lock
            </Button>
          </div>
        {/if}
        {#if savedQueryDraft && (queryBarOpen || queryDraftChanged)}
          {#key queryEditorVersion}
            <QueryBar
              open={queryBarOpen && !photoMode && !docsPage}
              session={webSession}
              query={savedQueryDraft}
              showExpression={queryDraftFromDefinition}
              profile={snapshot.state.options?.profile ?? ""}
              initialPageSize={snapshot.state.options?.page_size ?? 100}
              runError={snapshot.state.error?.message}
              profiles={naturalProfiles}
              onchange={keepQueryDraft}
              ondirty={(dirty, settings) => {
                queryDraftRevision++;
                queryDraftChanged = queryDraftFromDefinition || dirty;
                queryDraftSettings = settings;
              }}
              onsort={(sort) => (pickedSort = sort)}
              onrun={(query, options) => {
                keepRunSort();
                if (keepsNaturalSearch(query, options)) {
                  void runNaturalSearchSorted(query);
                  return;
                }
                querySettingsApplied = true;
                if (
                  !snapshotActive &&
                  activeQuery &&
                  naturalSearchMode !== "names" &&
                  naturalProfile
                )
                  filtersReplacedMeaningSearch = true;
                void submitSnapshot(query, options);
              }}
              onsave={() => {
                queryDraftChanged = true;
                queryBarOpen = false;
                openSavedQueries();
              }}
              onclose={closeQueryEditor}
              changed={queryDraftChanged || (snapshotActive && !snapshot.state.firstPage)}
              ondiscard={discardQueryDraft}
              onauthfailure={handleFailure}
            />
          {/key}
        {/if}

        {#if photoMode}
          {#if photoEventError}<p role="alert">{photoEventError}</p>{/if}
          {#if hiddenMode && hiddenAccess}
            <HiddenPhotos
              onperson={openPersonPhotos}
              access={hiddenAccess}
              undoState={photoUndo}
              onhelp={openShortcutHelp}
              tags={tagCatalog}
              tagsError={tagCatalogError}
              tagsLoading={tagCatalogLoading}
              tagsTotal={tagCatalogTotal}
              onloadtags={loadTagCatalog}
              onloadmoretags={() => loadTagCatalog(true)}
              onmetadatachanged={handlePhotoMetadataChanged}
              onfaceschanged={handlePhotoFacesChanged}
              shortcuts={shortcutManager}
              bind:this={hiddenWorkspace}
              onexport={requestExport}
              {photoID}
              onphotochange={changePhoto}
              onconceal={clearPhoto}
              onstate={(result, configuredVersion) => {
                void acceptPhotoAccess(result, configuredVersion).catch((cause) => {
                  void invalidateLibrary();
                  photoAccessError = cause instanceof Error ? cause.message : String(cause);
                });
              }}
              onaccessfailure={invalidateLibrary}
              ontrashed={() => {
                handleTrashed();
                void hiddenWorkspace?.refresh();
              }}
              onunhidden={() => {
                void invalidateLibrary();
                void hiddenWorkspace?.refresh();
              }}
              onactionerror={(error) => (hiddenPhotoActionError = error)}
              photoActionError={hiddenPhotoActionError}
            />
          {:else if photoValidated && photoState}
            <PhotoActionError
              message={hiddenPhotoActionError}
              ondismiss={() => (hiddenPhotoActionError = "")}
            />
            {#if photoPath === "/photos/people"}
              {#if peopleView}
                <PeopleView
                  people={peopleView}
                  cache={photoState.cache}
                  onperson={openPersonPhotos}
                />
              {/if}
            {:else if photoPath === "/photos/albums"}
              {#if photoAlbums}
                <PhotoAlbumsIndex
                  albums={photoAlbums}
                  cache={photoState.cache}
                  onnavigate={navigatePhotos}
                  smartDisabled={photoState.photos.hiding || photoState.photos.trashing}
                  onopensmart={(saved) => {
                    if (saved.kind !== "query" || !photoState) return;
                    if (photoState.photos.openSmartSet(saved)) navigatePhotos("/photos");
                  }}
                />
              {/if}
            {:else if albumID}
              {#if albumPhotos}
                {#key albumPhotos}
                  <PhotosWorkspace
                    onperson={openPersonPhotos}
                    {vaultID}
                    onhelp={openShortcutHelp}
                    tags={tagCatalog}
                    tagsError={tagCatalogError}
                    tagsLoading={tagCatalogLoading}
                    tagsTotal={tagCatalogTotal}
                    onloadtags={loadTagCatalog}
                    onloadmoretags={() => loadTagCatalog(true)}
                    onmetadatachanged={handlePhotoMetadataChanged}
                    onfaceschanged={handlePhotoFacesChanged}
                    shortcuts={shortcutManager}
                    bind:this={libraryWorkspace}
                    onexport={requestExport}
                    photos={albumPhotos}
                    cache={photoState.cache}
                    albums={photoAlbums}
                    {albumID}
                    onnavigate={navigatePhotos}
                    {photoID}
                    onphotochange={changePhoto}
                    ontrashed={(source) => handleTrashed(undefined, source)}
                    onactionerror={(error) => (hiddenPhotoActionError = error)}
                    onhidden={invalidateLibrary}
                    oninvalidate={invalidateLibrary}
                  />
                {/key}
              {/if}
            {:else if mapMode}
              {#if mapAlbumID && missingPhotoAlbum}
                <EmptyState title="Album not found">
                  <Button onclick={() => navigatePhotos("/photos/albums")}>Back to albums</Button>
                </EmptyState>
              {:else if !tiles.tile_url}
                <PhotosWorkspace
                  bind:this={libraryWorkspace}
                  onperson={openPersonPhotos}
                  {vaultID}
                  onhelp={openShortcutHelp}
                  tags={tagCatalog}
                  tagsError={tagCatalogError}
                  tagsLoading={tagCatalogLoading}
                  tagsTotal={tagCatalogTotal}
                  onloadtags={loadTagCatalog}
                  onloadmoretags={() => loadTagCatalog(true)}
                  onmetadatachanged={handlePhotoMetadataChanged}
                  onfaceschanged={handlePhotoFacesChanged}
                  shortcuts={shortcutManager}
                  {mapMode}
                  {tiles}
                  photos={photoState.photos}
                  cache={photoState.cache}
                />
              {:else if mapPhotos}
                {#key mapPhotos}
                  <PhotosWorkspace
                    onperson={openPersonPhotos}
                    {vaultID}
                    onhelp={openShortcutHelp}
                    tags={tagCatalog}
                    tagsError={tagCatalogError}
                    tagsLoading={tagCatalogLoading}
                    tagsTotal={tagCatalogTotal}
                    onloadtags={loadTagCatalog}
                    onloadmoretags={() => loadTagCatalog(true)}
                    onmetadatachanged={handlePhotoMetadataChanged}
                    onfaceschanged={handlePhotoFacesChanged}
                    shortcuts={shortcutManager}
                    {mapMode}
                    {tiles}
                    bind:this={libraryWorkspace}
                    onexport={requestExport}
                    photos={mapPhotos}
                    cache={photoState.cache}
                    albums={photoAlbums}
                    onnavigate={navigatePhotos}
                    {photoID}
                    onphotochange={changePhoto}
                    ontrashed={(source) => handleTrashed(undefined, source)}
                    onactionerror={(error) => (hiddenPhotoActionError = error)}
                    onhidden={invalidateLibrary}
                    oninvalidate={invalidateLibrary}
                  />
                {/key}
              {/if}
            {:else}
              {#key photoState.photos.contextID}
                <PhotosWorkspace
                  onperson={openPersonPhotos}
                  {vaultID}
                  onhelp={openShortcutHelp}
                  tags={tagCatalog}
                  tagsError={tagCatalogError}
                  tagsLoading={tagCatalogLoading}
                  tagsTotal={tagCatalogTotal}
                  onloadtags={loadTagCatalog}
                  onloadmoretags={() => loadTagCatalog(true)}
                  onmetadatachanged={handlePhotoMetadataChanged}
                  onfaceschanged={handlePhotoFacesChanged}
                  shortcuts={shortcutManager}
                  uploadChannelError={
                    uploadChannelError ||
                    (!uploadChannel ? "The verified upload channel is unavailable." : "")
                  }
                  onadd={
                    uploadChannel && !uploadChannelError
                      ? () => openPanel({ kind: "photoImport" })
                      : undefined
                  }
                  {mapMode}
                  {tiles}
                  bind:this={libraryWorkspace}
                  onexport={requestExport}
                  photos={photoState.photos}
                  cache={photoState.cache}
                  albums={photoAlbums}
                  onnavigate={navigatePhotos}
                  {photoID}
                  onphotochange={changePhoto}
                  ontrashed={(source) => handleTrashed(undefined, source)}
                  onactionerror={(error) => (hiddenPhotoActionError = error)}
                  onhidden={invalidateLibrary}
                  oninvalidate={invalidateLibrary}
                />
              {/key}
            {/if}
          {:else if photoAccessError}
            <div class="photo-access-error">
              <p role="alert">{photoAccessError}</p>
              <Button onclick={() => void checkPhotoAccess?.()}>Retry</Button>
            </div>
          {:else}
            <div class="photo-access-loading"><Spinner /></div>
          {/if}
        {:else if docsPage}
          <ToolPage title={docsPageTitles[docsPage]}>
            {#if docsPage === "searches"}
              {@render savedQueries(false, () => {})}
              <TermReportDrawer
                session={webSession}
                initialExpression={searchQuery}
                onclose={() => {}}
                onauthfailure={handleFailure}
              />
            {:else if docsPage === "productions"}
              <BatesExportDrawer
                mode="productions"
                session={webSession}
                onclose={() => {}}
                onauthfailure={handleFailure}
              />
            {:else if docsPage === "imports"}
              <CollectionsDrawer
                session={webSession}
                onclose={() => {}}
                onauthfailure={handleFailure}
                onallfiles={openAllFiles}
                onopenmember={openCollectionMember}
                onqualityquery={openQueryEditor}
                onnewquery={(id) =>
                  openQueryEditor(parseQuery(JSON.stringify({ filters: { collection_ids: [id] } })))
                }
              />
            {:else if docsPage === "trash"}
              {@render trash(() => {})}
            {:else if docsPage === "settings"}
              <SettingsPage
                bind:section={settingsSection}
                session={webSession}
                tags={{
                  items: tagCatalog,
                  listed: tagCatalogListed,
                  total: tagCatalogTotal,
                  loading: tagCatalogLoading,
                  error: tagCatalogError,
                  onload: loadTagCatalog,
                  onloadmore: () => loadTagCatalog(true),
                  oncreated: () => void loadTagCatalog(false, true),
                }}
                searchByMeaning={localText}
                {restart}
                onauthfailure={handleFailure}
                onreadsearchbymeaning={readLocalTextStatus}
                onturnonsearchbymeaning={turnOnLocalText}
                onturnoffsearchbymeaning={turnOffLocalText}
              />
            {/if}
          </ToolPage>
        {:else}
          {#if queryURLError}
            <p class="error" role="alert">Query URL could not be loaded: {queryURLError}</p>
          {/if}

          <main
            class="workspace"
            class:workspace-single={emptyVault}
            style:--inspector-width={
              inspectorWidth === undefined
                ? "clamp(420px, 32vw, 480px)"
                : `min(${inspectorWidth}px, 50vw)`
            }
          >
            <section
              class="browser"
              class:hide-modified={!columns.modified}
              class:hide-type={!columns.type}
              class:hide-match={!columns.match}
              aria-label="Vault browser"
              {@attach (element) => watchWidth(element, (width) => (browserWidth = width))}
            >
              {#if snapshotActive}
                <div class="browser-toolbar">
                  <div class="location">
                    <div>
                      <span class="location-kind kit-sr-only">Search results</span>
                      {#if snapshot.state.firstPage}
                        <strong>
                          {snapshot.state.firstPage.total.toLocaleString()} result{snapshot.state
                            .firstPage.total === 1
                            ? ""
                            : "s"}
                        </strong>
                      {/if}
                    </div>
                  </div>
                  <div class="toolbar-actions">
                    {#if filtersReplacedMeaningSearch}
                      <span role="status">Filters search names and text only.</span>
                    {/if}
                    {#if snapshot.state.options?.profile}
                      <span>Profile: {snapshot.state.options.profile}</span>
                    {/if}
                    <Button
                      size="sm"
                      disabled={
                        snapshot.state.status !== "ready" || !snapshot.state.firstPage?.total
                      }
                      label="Tag all…"
                      onclick={() => openSnapshotActions("query")}
                    >
                      <TagIcon size={14} aria-hidden="true" />
                    </Button>
                    <Button size="sm" onclick={clearSearch}>Clear search</Button>
                  </div>
                </div>
                {#if error || (snapshot.state.error && snapshot.state.status !== "error")}
                  <div class="banner error" data-kit-tone="danger" role="alert">
                    {error || snapshot.state.error?.message}
                  </div>
                {/if}
                {#if snapshot.retained && !snapshot.recoveryAction && !snapshot.actionsOpen}
                  <TagRunNotice
                    action={snapshot.retained}
                    tags={tagCatalog}
                    busy={snapshot.actionBusy}
                    error={snapshot.actionError}
                    onresume={() => void snapshot.resumeAction()}
                    ondiscard={() => void snapshot.abandonAction()}
                  />
                {/if}
                {#if snapshotPage && snapshotQuery}
                  <div class="snapshot-browser">
                    <FacetSidebar
                      facets={snapshotPage.facets}
                      query={snapshotQuery}
                      disabled={snapshot.state.status !== "ready"}
                      {collectionNames}
                      onchange={changeSnapshotQuery}
                    />
                    <section
                      class="snapshot-results"
                      aria-label="Frozen query results"
                      {@attach (element) =>
                        watchWidth(element, (width) => (snapshotResultsWidth = width))
                      }
                      data-snapshot-id={snapshotPage.snapshot_id}
                      data-member-hash={snapshotPage.member_hash}
                    >
                      {#if snapshotPage.rows.length === 0}
                        <EmptyState
                          align="top"
                          title="No matching documents"
                          description="Adjust the search or clear filters."
                        >
                          {#snippet icon()}<SearchIcon size="22" />{/snippet}
                        </EmptyState>
                      {:else}
                        <Table class="snapshot-table" aria-label="Snapshot documents" zebra={false}>
                          {#snippet header()}
                            <th class="selection-column" scope="col">
                              <Checkbox
                                checked={allVisibleSnapshotRowsSelected}
                                indeterminate={
                                  selectedSnapshotRows.length > 0 && !allVisibleSnapshotRowsSelected
                                }
                                ariaLabel="Select visible frozen documents"
                                onchange={(checked) => snapshot.selectVisible(checked)}
                              />
                            </th>
                            <TableHeaderCell
                              label="Document"
                              sortable
                              sortDirection={
                                snapshotQuery.sort.field === "name" ||
                                snapshotQuery.sort.field === "path"
                                  ? snapshotQuery.sort.direction
                                  : null
                              }
                              onsort={() => sortSnapshot("name")}
                            />
                            <TableHeaderCell
                              class="col-type"
                              label="Type"
                              sortable
                              sortDirection={
                                snapshotQuery.sort.field === "media_type"
                                  ? snapshotQuery.sort.direction
                                  : null
                              }
                              onsort={() => sortSnapshot("media_type")}
                            />
                            <TableHeaderCell
                              label="Size"
                              numeric
                              sortable
                              sortDirection={
                                snapshotQuery.sort.field === "size"
                                  ? snapshotQuery.sort.direction
                                  : null
                              }
                              onsort={() => sortSnapshot("size")}
                            />
                            <TableHeaderCell
                              class="col-modified"
                              label="Modified"
                              sortable
                              sortDirection={
                                snapshotQuery.sort.field === "modified_at"
                                  ? snapshotQuery.sort.direction
                                  : null
                              }
                              onsort={() => sortSnapshot("modified_at")}
                            />
                          {/snippet}
                          {#snippet children()}
                            {#each
                              snapshotPage.rows as row (`${row.node_id}:${row.content_version_id}`)
                            }
                              <tr
                                class:selected={row.node_id === snapshot.selectedID}
                                tabindex="0"
                                data-snapshot-node={row.node_id}
                                aria-selected={row.node_id === snapshot.selectedID}
                                onclick={(event) => {
                                  snapshot.selectedID = row.node_id;
                                  if (event.detail < 2) reportAction(webSession, "document_opened");
                                }}
                                ondblclick={() =>
                                  openReader(
                                    selectedSourceFromSnapshot(row, snapshotPage.observed_at),
                                    currentInspectorNode?.id === row.node_id
                                      ? currentInspectorNode.revision
                                      : undefined,
                                  )
                                }
                                onkeydown={(event) => {
                                  if (event.key === "Enter") {
                                    event.preventDefault();
                                    event.stopPropagation();
                                    snapshot.selectedID = row.node_id;
                                    reportAction(webSession, "document_opened");
                                    openReader(
                                      selectedSourceFromSnapshot(row, snapshotPage.observed_at),
                                      currentInspectorNode?.id === row.node_id
                                        ? currentInspectorNode.revision
                                        : undefined,
                                    );
                                  }
                                }}
                              >
                                <td
                                  class="selection-column"
                                  onclick={(event) => event.stopPropagation()}
                                  ondblclick={(event) => event.stopPropagation()}
                                >
                                  <Checkbox
                                    checked={snapshot.selection.has(row.node_id)}
                                    ariaLabel={`Select ${row.path}`}
                                    onchange={(checked) => snapshot.toggleSelection(row, checked)}
                                  />
                                </td>
                                <td
                                  class="name-cell"
                                  aria-label={
                                    row.matched_roles?.length
                                      ? `${row.path}, people evidence: ${roleListLabel(row.matched_roles)}`
                                      : row.path
                                  }
                                >
                                  <ResultName
                                    name={row.name}
                                    folder={parentPath(row.path)}
                                    mime={row.mime_type}
                                    roles={row.matched_roles}
                                  />
                                </td>
                                <td class="type-cell col-type">
                                  {fileTypeLabel("file", row.mime_type)}
                                </td>
                                <td class="numeric">{formatBytes(row.size)}</td>
                                <td class="date-cell col-modified">
                                  {formatDate(row.modified_at)}
                                </td>
                              </tr>
                            {/each}
                          {/snippet}
                        </Table>
                      {/if}
                      <ResultsPager
                        page={snapshotPage}
                        offset={snapshot.state.offset}
                        status={snapshot.state.status}
                        onpage={(direction) => snapshot.page(direction)}
                        onrunagain={runSnapshotAgain}
                      />
                    </section>
                  </div>
                {:else if snapshot.state.status === "loading"}
                  <div class="loading"><Spinner size={16} /> Creating frozen snapshot…</div>
                {:else if snapshot.state.error instanceof MissingTagError}
                  <div class="banner error" data-kit-tone="danger" role="alert">
                    {snapshot.state.error.message}
                  </div>
                {:else if
                  snapshot.state.error instanceof APIError &&
                  queryErrorCodes.has(snapshot.state.error.code)
                }
                  {@const text = snapshot.state.query?.text ?? ""}
                  {@const span = querySelection(text, snapshot.state.error.position)}
                  <div class="banner error rejected-search" data-kit-tone="danger" role="alert">
                    <span>This search can't run: {snapshot.state.error.message}</span>
                    {#if span}
                      <!-- An empty span, such as a missing ")", still shows where it is. -->
                      <code>
                        {text.slice(0, span.start)}<mark>
                          {text.slice(span.start, span.end) || "\u00a0"}
                        </mark>{text.slice(span.end)}
                      </code>
                    {/if}
                  </div>
                {:else}
                  <LoadError
                    title="Can't load documents"
                    onretry={runSnapshotAgain}
                    {...loadErrorProps(snapshot.state.error)}
                  />
                {/if}
              {:else}
                <div class="browser-toolbar">
                  <div class="location">
                    <IconAction
                      size="sm"
                      ariaLabel="Back to previous directory"
                      tip={stack.length === 0 ? "No previous folder" : "Back"}
                      disabled={stack.length === 0}
                      onclick={goBack}
                    >
                      <ArrowLeftIcon size="14" aria-hidden="true" />
                    </IconAction>
                    <div>
                      <span class="location-kind" class:kit-sr-only={!tagBrowse}>
                        {activeQuery
                          ? "Search results"
                          : tagBrowse
                            ? "Documents tagged"
                            : "Current folder"}
                      </span>
                      {#if activeQuery}
                        {#if !countUnknown}
                          <strong>
                            {rows.length}{truncated ? "+" : ""} result{rows.length === 1 ? "" : "s"}
                          </strong>
                        {/if}
                      {:else if tagBrowse}
                        <strong>{activeTag?.name ?? activeTagID}</strong>
                      {:else}
                        <nav class="breadcrumbs" aria-label="Folder path">
                          <ol>
                            {#each crumbItems as crumb, index (crumb.key)}
                              <li>
                                {#if index > 0}
                                  <ChevronRightIcon size="16" aria-hidden="true" />
                                {/if}
                                {#if "hidden" in crumb}
                                  <Menu>
                                    <MenuTrigger ariaLabel="Folders in between">…</MenuTrigger>
                                    <MenuContent ariaLabel="Folders in between">
                                      {#each crumb.hidden as hidden (hidden.path)}
                                        <MenuItem onselect={() => void openPath(hidden.path)}>
                                          {hidden.name}
                                        </MenuItem>
                                      {/each}
                                    </MenuContent>
                                  </Menu>
                                {:else if index === crumbItems.length - 1}
                                  <span aria-current="page">{crumb.name}</span>
                                {:else}
                                  <button type="button" onclick={() => void openPath(crumb.path)}>
                                    {crumb.name}
                                  </button>
                                {/if}
                              </li>
                            {/each}
                          </ol>
                        </nav>
                      {/if}
                    </div>
                  </div>
                  <div class="toolbar-actions">
                    {#if tagBrowse && !countUnknown}
                      <span>
                        {rows.length} shown
                        {#if taggedTrashed > 0}
                          · {taggedTrashed} trashed omitted
                        {/if}
                        {#if truncated}
                          · first {taggedInspected} of {taggedTotal} assignments
                        {/if}
                      </span>
                    {:else if !activeQuery && !countUnknown}
                      <span>
                        {rows.length}{truncated ? "+" : ""} item{rows.length === 1 ? "" : "s"}
                      </span>
                    {/if}
                    <TagPicker
                      value={tagFilterID}
                      tags={tagCatalog}
                      title={tagPickerTitle}
                      placeholder="All tags"
                      includeAll
                      disabled={!directory && loading}
                      onchange={changeTagFilter}
                      manageDisabled={loading || tagCatalogLoading}
                      onmanage={() => {
                        if (loading || tagCatalogLoading) return;
                        manageTagsTarget = null;
                        activePanel = { kind: "tagCatalog" };
                      }}
                    />
                    <IconAction
                      size="sm"
                      ariaLabel="Refresh current view"
                      tip="Refresh"
                      onclick={refreshCurrentView}
                    >
                      <RefreshCwIcon size="14" aria-hidden="true" />
                    </IconAction>
                    {#if !showingResults}
                      {@render addMenu("end")}
                    {/if}
                  </div>
                </div>

                {#if error}
                  <div class="banner error" data-kit-tone="danger" role="alert">{error}</div>
                {/if}
                {#if uploadBannerVisible}
                  <div class="banner error" data-kit-tone="danger">
                    <UploadChannelNotice
                      state={uploadConnectionState}
                      message={uploadChannelError}
                      onreconnect={reconnectUpload}
                    />
                  </div>
                {/if}
                {#if naturalSearchNote === searchByMeaningOff && !pdfCoverageShown}
                  <!-- Discovery can finish after the search, so the hint waits for it to confirm. -->
                  {#if naturalProfilesLoaded && !naturalProfile}
                    {@const status = localText.status}
                    <div
                      class="banner search-note search-meaning-hint"
                      role="status"
                      aria-live="polite"
                    >
                      {#if status?.restart_required}
                        {#if !restart.started || restart.timedOut}
                          {restart.underway ? "Restarting" : "Restart required"}
                        {/if}
                        <RestartDocbank {restart} size="sm" automatic lead="Restarting. " />
                      {:else if localText.pending}
                        Turning on search by meaning…
                      {:else if status?.active}
                        <!-- Another tab turned it on after this page loaded its search profiles. -->
                        Search by meaning is on. Reload this page to use it.
                      {:else if localText.readError}
                        <span>Couldn't check search by meaning:</span>
                        <span>{localText.readError}</span>
                        <Button size="sm" onclick={() => readLocalTextStatus()}>Try again</Button>
                      {:else if localText.reading || !status}
                        {searchByMeaningOff}
                      {:else}
                        <SearchByMeaningHint
                          labels={{
                            hint: `${searchByMeaningOff}. ${(status.download_bytes
                              ? `Downloads ${formatSize(status.download_bytes)} once`
                              : status.provider === "configured"
                                ? "No download needed"
                                : "Already on this computer"
                            ).replaceAll(" ", "\u00a0")}. ${setupRestarts}`,
                          }}
                          onturnon={turnOnLocalText}
                        />
                      {/if}
                      {#if localText.error}
                        <span class="error" role="alert">
                          <span>Couldn't turn on search by meaning:</span>
                          <span>{localText.error}</span>
                        </span>
                      {/if}
                      {#if localText.skipped?.length}<SkippedFiles files={localText.skipped} />{/if}
                    </div>
                  {/if}
                {:else if naturalSearchNote || pdfCoverageShown}
                  <div class="banner search-note" role="status" aria-live="polite">
                    {#if naturalSearchNote && naturalSearchNote !== searchByMeaningOff}
                      <span>{naturalSearchNote}</span>
                    {/if}
                    {#if pdfCoverageShown}<span>{meaningSkipsPDFsNote}</span>{/if}
                  </div>
                {/if}
                {#if naturalProfilesError}
                  <div class="banner search-note" role="status">
                    {naturalProfilesError}
                    <Button size="sm" onclick={() => void loadNaturalProfiles(webSession)}>
                      Try again
                    </Button>
                  </div>
                {/if}
                {#if naturalRerankPending}
                  <div class="banner search-note" role="status" aria-live="polite">
                    Reranking results… Base results are shown.
                  </div>
                {/if}
                {#if shortcutError}
                  <div
                    class="banner error"
                    data-kit-tone="danger"
                    role="alert"
                    aria-label="Keyboard shortcut error"
                  >
                    {shortcutError}
                  </div>
                {/if}
                {#if shortcutNotice}
                  <div
                    class="banner shortcut-notice"
                    role="status"
                    aria-live="polite"
                    aria-label="Keyboard shortcut status"
                  >
                    {shortcutNotice}
                  </div>
                {/if}
                {#if loading && !(reloading && rows.length > 0)}
                  <div class="browser-loading"><Spinner label="Loading vault" /></div>
                {:else if rows.length === 0 && loadFailure}
                  <LoadError
                    title={loadFailure.title}
                    onretry={loadFailure.retry}
                    {...loadErrorProps(loadFailure.cause)}
                  />
                {:else if rows.length === 0}
                  {#if emptyRoot}
                    <EmptyVaultState
                      uploadDisabledReason={addDisabledReason}
                      onselect={openAddChoice}
                      onwatchfolder={() => openSettings("watched-folders")}
                    />
                  {:else}
                    <EmptyState
                      align={activeQuery ? "top" : "center"}
                      title={
                        activeQuery
                          ? "No matching documents"
                          : tagBrowse
                            ? "No documents with this tag"
                            : "Empty folder"
                      }
                      description={
                        activeQuery
                          ? "Adjust the search or clear filters."
                          : tagBrowse && taggedTrashed > 0
                            ? `${taggedTrashed} trashed assignment${taggedTrashed === 1 ? " is" : "s are"} omitted.`
                            : undefined
                      }
                    >
                      {#snippet icon()}
                        {#if activeQuery}
                          <SearchIcon size="22" />
                        {:else if tagBrowse}
                          <TagIcon size="22" />
                        {:else}
                          <FolderIcon size="22" />
                        {/if}
                      {/snippet}
                    </EmptyState>
                  {/if}
                {:else}
                  <Table aria-label="Documents" zebra={false} unsorted>
                    {#snippet header()}
                      <th class="selection-column" scope="col">
                        {#if visibleDocumentCount > 0}
                          <Checkbox
                            checked={allVisibleDocumentsSelected}
                            indeterminate={selectedCount > 0 && !allVisibleDocumentsSelected}
                            ariaLabel="Select visible documents"
                            onchange={selectAllVisibleDocuments}
                          />
                        {/if}
                      </th>
                      <TableHeaderCell
                        label="Document"
                        sortable
                        sortDirection={
                          sortField === (activeQuery !== "" || tagBrowse ? "path" : "name")
                            ? sortDirection
                            : null
                        }
                        onsort={() => sortBy(activeQuery !== "" || tagBrowse ? "path" : "name")}
                      />
                      <TableHeaderCell
                        class="col-type"
                        label="Type"
                        sortable
                        sortDirection={sortField === "type" ? sortDirection : null}
                        onsort={() => sortBy("type")}
                      />
                      <TableHeaderCell
                        label="Size"
                        numeric
                        sortable
                        sortDirection={sortField === "size" ? sortDirection : null}
                        onsort={() => sortBy("size")}
                      />
                      <TableHeaderCell
                        class="col-modified"
                        label="Modified"
                        sortable
                        sortDirection={sortField === "modified" ? sortDirection : null}
                        onsort={() => sortBy("modified")}
                      />
                      {#if activeQuery}<TableHeaderCell class="col-match" label="Match" />{/if}
                      {#if similarAvailable}
                        <TableHeaderCell>
                          <span class="kit-sr-only">Actions</span>
                        </TableHeaderCell>
                      {/if}
                    {/snippet}
                    {#snippet children()}
                      {#each sortedRows.slice(0, mountedCount) as row (row.node.id)}
                        <tr
                          class:selected={row.node.id === selectedID}
                          data-live-node={row.node.id}
                          data-node-id={row.node.id}
                          tabindex="0"
                          aria-selected={row.node.id === selectedID}
                          ondblclick={() => activate(row, true)}
                          onclick={(event) => event.detail < 2 && openDocument(row.node.id)}
                          onkeydown={(event) => {
                            if (event.key === "Enter") {
                              event.preventDefault();
                              event.stopPropagation();
                              activate(row);
                            }
                          }}
                        >
                          <td
                            class="selection-column"
                            onclick={(event) => {
                              event.stopPropagation();
                              pendingSelectionRange = event.shiftKey;
                            }}
                            ondblclick={(event) => event.stopPropagation()}
                            onkeydown={(event) => {
                              if (event.key !== "Escape") event.stopPropagation();
                            }}
                          >
                            {#if row.node.kind === "file"}
                              <Checkbox
                                checked={bulkSelection.selectedIDs.has(row.node.id)}
                                ariaLabel={`Select ${activeQuery || tagBrowse ? row.path : row.node.name}`}
                                onchange={(checked) => toggleBulkSelection(row, checked)}
                              />
                            {/if}
                          </td>
                          <td
                            class:name-cell={showingResults}
                            aria-label={
                              showingResults && row.node.kind === "file" && !matchExcerpt(row)
                                ? validityReason(row.validity)
                                  ? `${row.path}, ${validityReason(row.validity)}`
                                  : row.path
                                : undefined
                            }
                          >
                            {#if showingResults && row.node.kind === "file"}
                              <ResultName
                                name={row.node.name}
                                folder={parentPath(row.path)}
                                mime={row.node.mime_type}
                                excerpt={matchExcerpt(row)}
                                validityReason={validityReason(row.validity)}
                                validityReasonTitle={validityReason(row.validity, true)}
                              />
                            {:else}
                              <span class="document-name">
                                <FileTypeIcon kind={row.node.kind} mime={row.node.mime_type} />
                                <span>{showingResults ? row.path : row.node.name}</span>
                              </span>
                            {/if}
                          </td>
                          <td class="type-cell col-type">
                            {fileTypeLabel(row.node.kind, row.node.mime_type)}
                          </td>
                          <td class="numeric">
                            {row.node.kind === "dir" ? "—" : formatBytes(row.node.size)}
                          </td>
                          <td class="date-cell col-modified">{formatDate(row.node.modified_at)}</td>
                          {#if activeQuery}
                            <td class="col-match">
                              <div class="search-evidence">
                                {#if row.match}
                                  <Chip
                                    size="xs"
                                    tone={row.match === "content" ? "info" : "neutral"}
                                  >
                                    {row.match}
                                  </Chip>
                                {/if}
                                {#each row.evidence ?? [] as kind (kind)}
                                  <Chip size="xs" tone="info">
                                    {kind}
                                  </Chip>
                                {/each}
                              </div>
                            </td>
                          {/if}
                          {#if similarAvailable}
                            <td
                              onkeydown={(event) => event.stopPropagation()}
                              ondblclick={(event) => event.stopPropagation()}
                            >
                              {#if row.node.kind === "file" && row.node.current_version_id}
                                <IconAction
                                  size="sm"
                                  ariaLabel={`Find documents similar to ${row.node.name}`}
                                  tip="Find similar documents"
                                  onclick={(event) => {
                                    event.stopPropagation();
                                    activePanel = {
                                      kind: "processing",
                                      target: row,
                                      intent: "similar",
                                      scope: [
                                        ...new Set(
                                          rows
                                            .filter((item) => item.node.kind === "file")
                                            .flatMap((item) =>
                                              item.node.current_version_id
                                                ? [item.node.current_version_id]
                                                : [],
                                            ),
                                        ),
                                      ],
                                    };
                                  }}
                                >
                                  <ScanSearchIcon size="18" aria-hidden="true" />
                                </IconAction>
                              {/if}
                            </td>
                          {/if}
                        </tr>
                      {/each}
                    {/snippet}
                  </Table>
                {/if}
              {/if}
            </section>

            {#if !emptyVault}
              <PanelResizer
                name="documents"
                label="Resize document inspector"
                bind:width={inspectorWidth}
                min={320}
                max={720}
              />
              <aside
                class="detail"
                aria-label="Document inspector"
                {@attach overlayScrollbars({ axis: "y" })}
              >
                {#if selectedSnapshot}
                  <DocumentInspector
                    onpublished={() => productionsDiscoveryRevision++}
                    onproductions={() => openDocsPage("productions")}
                    session={webSession}
                    source={selectedSource ?? undefined}
                    authorizationRevision={currentInspectorNode?.revision}
                    onauthfailure={handleFailure}
                    node={currentInspectorNode ?? undefined}
                    path={selectedSnapshot.path}
                    snapshot={selectedSnapshot}
                    collectionName={collectionNames[selectedSnapshot.display_collection_id ?? ""]}
                    snapshotID={snapshot.state.page?.snapshot_id}
                    onopen={
                      selectedSource && hasDocumentReader(selectedSource)
                        ? () => openReader(selectedSource, currentInspectorNode?.revision)
                        : undefined
                    }
                    previewAvailable={
                      !!selectedSource && currentInspectorNode?.id === selectedSource.nodeID
                    }
                    overlay={selectedSnapshotOverlay ?? undefined}
                    protected={membership?.protected}
                    tags={selectedTags}
                    tagsLoading={selectedTagsLoading}
                    tagsError={selectedTagsError}
                    profiles={naturalProfiles}
                    onprocess={() => selectedSource && void processInspectedSource(selectedSource)}
                    onversions={() => (activePanel = { kind: "versions" })}
                    onprovenance={() => (activePanel = { kind: "provenance" })}
                    onhistory={() => (activePanel = { kind: "history" })}
                    onremovetag={
                      currentInspectorNode && !currentInspectorNode.trashed_at
                        ? removeInspectedTag
                        : undefined
                    }
                    tagsDisabled={removingTag || selectedTagsLoading || selectedTagsError !== ""}
                    tagsDisabledReason={
                      selectedTagsError !== "" ? "Tags couldn't be loaded" : "Loading tags…"
                    }
                    ontags={
                      currentInspectorNode && !currentInspectorNode.trashed_at
                        ? () => {
                            if (currentInspectorNode)
                              manageTagsTarget = {
                                node: currentInspectorNode,
                                path: currentInspectorPath,
                              };
                          }
                        : undefined
                    }
                    {trashing}
                    ontrash={
                      currentInspectorNode && !currentInspectorNode.trashed_at
                        ? () => void trashSnapshotDocument()
                        : undefined
                    }
                  >
                    {#snippet preview(ondisplay)}
                      <VerifiedPreview
                        {ondisplay}
                        {processingRevision}
                        onprocess={(source) => void processInspectedSource(source)}
                        bind:activeTab={inspectorContentTab}
                        session={webSession}
                        source={selectedSource!}
                        authorizationRevision={currentInspectorNode!.revision}
                        profileName={snapshot.state.options?.profile ?? ""}
                        observed={selectedRenditionObservation}
                        textSkipsPDFs={textSkipsPDFs(snapshot.state.options?.profile)}
                        meaningSkipsPDFs={naturalSkipsPDFs}
                        searchContext={!!snapshot.state.firstPage?.query.text.trim()}
                        queryKey={snapshot.state.firstPage?.query_fingerprint ?? ""}
                        {queryTerms}
                        {queryHighlightError}
                        {queryHighlightsPending}
                        highlightSets={inspectorHighlightSets}
                        snapshotPosition={selectedSnapshotPosition}
                        snapshotTotal={snapshotPage?.total}
                        canPrevious={
                          snapshot.state.status === "ready" && (selectedSnapshotPosition ?? 0) > 0
                        }
                        canNext={
                          snapshot.state.status === "ready" &&
                          selectedSnapshotPosition !== undefined &&
                          selectedSnapshotPosition + 1 < (snapshotPage?.total ?? 0)
                        }
                        snapshotExpired={snapshot.state.status === "expired"}
                        onnavigate={(direction) => snapshot.navigateDocument(direction)}
                        onreturnfocus={() =>
                          document
                            .querySelector<HTMLElement>(
                              `tr[data-snapshot-node="${snapshot.selectedID}"]`,
                            )
                            ?.focus()
                        }
                        onauthfailure={handleFailure}
                      />
                    {/snippet}
                  </DocumentInspector>
                {:else if !snapshotActive && selected}
                  <DocumentInspector
                    onpublished={() => productionsDiscoveryRevision++}
                    onproductions={() => openDocsPage("productions")}
                    session={webSession}
                    source={selectedSource ?? undefined}
                    authorizationRevision={currentInspectorNode?.revision}
                    onauthfailure={handleFailure}
                    node={selected.node}
                    path={selected.path}
                    {redactionAvailable}
                    protected={membership?.protected}
                    tags={selectedTags}
                    tagsLoading={selectedTagsLoading}
                    tagsError={selectedTagsError}
                    onremovetag={removeInspectedTag}
                    tagsDisabled={
                      removingTag ||
                      loading ||
                      selectedTagsLoading ||
                      selectedTagsError !== "" ||
                      pendingTagHotkey !== "" ||
                      liveSelectionNeedsRefresh
                    }
                    tagsDisabledReason={
                      liveSelectionNeedsRefresh
                        ? "Refresh this view first"
                        : selectedTagsError !== ""
                          ? "Tags couldn't be loaded"
                          : pendingTagHotkey !== ""
                            ? "Applying a tag shortcut"
                            : "Loading tags…"
                    }
                    previewAvailable={
                      selected.node.kind === "file" &&
                      !!selectedSource &&
                      currentInspectorNode?.id === selectedSource.nodeID &&
                      !liveSelectionNeedsRefresh
                    }
                    actionsDisabled={liveSelectionNeedsRefresh}
                    profiles={naturalProfiles}
                    ontags={() => {
                      if (!loading && selected) manageTagsTarget = selected;
                    }}
                    onopen={
                      selected.node.kind === "dir"
                        ? () => {
                            if (selected) void activate(selected);
                          }
                        : selectedSource && hasDocumentReader(selectedSource)
                          ? () => openReader(selectedSource, currentInspectorNode?.revision)
                          : undefined
                    }
                    onversions={
                      selected.node.kind === "file"
                        ? () => (activePanel = { kind: "versions" })
                        : undefined
                    }
                    onprovenance={() => (activePanel = { kind: "provenance" })}
                    onhistory={() => (activePanel = { kind: "history" })}
                    onprocess={
                      selected.node.kind === "file"
                        ? () => {
                            if (selected)
                              activePanel = {
                                kind: "processing",
                                target: selected,
                                intent: null,
                                scope: [
                                  ...new Set(
                                    rows
                                      .filter((item) => item.node.kind === "file")
                                      .flatMap((item) =>
                                        item.node.current_version_id
                                          ? [item.node.current_version_id]
                                          : [],
                                      ),
                                  ),
                                ],
                              };
                          }
                        : undefined
                    }
                    {trashing}
                    ontrash={() => {
                      if (selected) void trashRow(selected);
                    }}
                  >
                    {#snippet preview(ondisplay)}
                      <VerifiedPreview
                        {ondisplay}
                        {processingRevision}
                        onprocess={(source) => void processInspectedSource(source)}
                        bind:activeTab={inspectorContentTab}
                        profileName={liveSearchContext ? activeSearchProfileName : ""}
                        automaticProfile
                        searchContext={liveSearchContext}
                        queryKey={liveSearchContext ? activeQuery : ""}
                        queryTerms={liveSearchContext ? queryTerms : []}
                        queryHighlightError={liveSearchContext ? queryHighlightError : ""}
                        queryHighlightsPending={liveSearchContext && queryHighlightsPending}
                        highlightSets={inspectorHighlightSets}
                        textSkipsPDFs={textSkipsPDFs(
                          liveSearchContext ? activeSearchProfileName : "",
                        )}
                        meaningSkipsPDFs={naturalSkipsPDFs}
                        session={webSession}
                        source={selectedSource!}
                        authorizationRevision={currentInspectorNode!.revision}
                        snapshotPosition={
                          selectedResultIndex >= 0 ? selectedResultIndex : undefined
                        }
                        snapshotTotal={selectedResultIndex >= 0 ? resultFiles.length : undefined}
                        canPrevious={selectedResultIndex > 0}
                        canNext={
                          selectedResultIndex >= 0 && selectedResultIndex + 1 < resultFiles.length
                        }
                        onnavigate={navigateResults}
                        onreturnfocus={() =>
                          document
                            .querySelector<HTMLElement>(`tr[data-live-node="${selectedID}"]`)
                            ?.focus()
                        }
                        onauthfailure={handleFailure}
                      />
                    {/snippet}
                  </DocumentInspector>
                {:else}
                  <div class="inspector-empty"><EmptyState title="Select a document" /></div>
                {/if}
              </aside>
            {/if}
          </main>
          {#if snapshotActive && snapshot.state.firstPage}
            <SelectionDock
              selectedCount={snapshotTargets.length}
              visibleDocumentCount={snapshotPage?.rows.length ?? 0}
              truncated={(snapshotPage?.total ?? 0) > (snapshotPage?.rows.length ?? 0)}
              context="snapshot"
              onclear={() => snapshot.selectVisible(false)}
              onselectvisible={() => snapshot.selectVisible()}
              tagsDisabled={snapshot.state.status !== "ready"}
              ontags={() => openSnapshotActions("selection")}
              onexport={() => openExport(true)}
              onreport={openSelectedReport}
            />
          {/if}
          {#if !snapshotActive && selectedCount > 0}
            <SelectionDock
              {selectedCount}
              {visibleDocumentCount}
              {truncated}
              onclear={clearBulkSelection}
              onselectvisible={() => selectAllVisibleDocuments()}
              ontags={() => openBatchTags(bulkTargets)}
              tagsDisabled={loading || pendingTagHotkey !== ""}
              oncsv={exportPageCSV}
              onexport={() => openExport(true)}
              onreport={openSelectedReport}
            />
          {/if}
        {/if}
      {/if}
      {#if !hostSignsIn}
        <PromoNotice
          session={webSession}
          onreport={(event) => telemetryReporting?.reportVisit({ event, properties: {} })}
        />
      {/if}
    </div>
    {#if !hostedRoute}
      {#if reader}
        <DocumentReader
          onpublished={() => productionsDiscoveryRevision++}
          onproductions={() => {
            closeReader();
            openDocsPage("productions");
          }}
          session={webSession}
          source={reader.source}
          authorizationRevision={reader.revision}
          navigation={readerNavigation}
          onstep={stepReader}
          node={selectedTagsLoading ? undefined : (currentInspectorNode ?? undefined)}
          actionsDisabled={liveSelectionNeedsRefresh}
          {redactionAvailable}
          onauthfailure={handleFailure}
          onclose={closeReader}
        />
      {/if}
      {#if shortcutHelpOpen}
        <ShortcutHelpModal
          context={photoMode ? "photos" : "documents"}
          photoShortcuts={[
            ...shortcutManager
              .list()
              .filter((shortcut) => shortcut.scope === `photos-${activePhotos()?.contextID}`),
            ...(hiddenMode ? [] : [{ combo: "b", description: "Add selected photos to album" }]),
          ]}
          vaultReady={vaultID !== ""}
          catalog={tagCatalog}
          catalogTotal={tagCatalogTotal}
          bindings={tagHotkeys}
          onbindingchange={changeTagHotkeyBinding}
          onclose={() => (shortcutHelpOpen = false)}
        />
      {/if}
      {#each activePanel ? [activePanel] : [] as panel (panel)}
        {#if panel.kind === "history" && currentInspectorNode && membership?.protected}
          {#key
            `${webSession}:${currentInspectorNode.id}:${currentInspectorNode.revision}:${currentInspectorPath}`
          }
            <AuditHistoryDrawer
              session={webSession}
              node={currentInspectorNode}
              path={currentInspectorPath}
              onclose={closePanel(panel)}
              onauthfailure={handleFailure}
            />
          {/key}
        {/if}
        {#if panel.kind === "versions"}
          {#if panel.fromLink}
            {#if !panel.linked && (nodeVersionLoading || nodeVersionError)}
              <Modal title="Linked content version" onclose={closePanel(panel)}>
                {#if nodeVersionError}
                  <p role="alert">{nodeVersionError}</p>
                {:else}
                  <p><Spinner size={16} /> Loading linked version…</p>
                {/if}
              </Modal>
            {:else if panel.linked}
              {@const node = panel.linked.node}
              <VersionHistoryDrawer
                session={webSession}
                {node}
                path={node.path ?? node.name}
                pinnedVersion={panel.linked.version}
                resolving={nodeVersionLoading}
                unavailable={nodeVersionError}
                onselect={selectLinkedVersion}
                onclose={closePanel(panel)}
                onauthfailure={handleFailure}
              />
            {/if}
          {:else if currentInspectorNode?.kind === "file"}
            <VersionHistoryDrawer
              session={webSession}
              node={currentInspectorNode}
              path={currentInspectorPath}
              onclose={closePanel(panel)}
              onauthfailure={handleFailure}
            />
          {/if}
        {/if}
        {#if panel.kind === "provenance" && currentInspectorNode?.kind === "file"}
          <ProvenanceDrawer
            session={webSession}
            node={currentInspectorNode}
            path={currentInspectorPath}
            onclose={closePanel(panel)}
            onauthfailure={handleFailure}
          />
        {/if}
        {#if
          panel.kind === "processing" &&
          panel.target.node.kind === "file" &&
          panel.intent === "similar"
        }
          <SimilarDrawer
            session={webSession}
            node={panel.target.node}
            path={panel.target.path}
            scopeVersionIDs={panel.scope}
            onclose={closePanel(panel)}
            onauthfailure={handleFailure}
            onsetup={() => openSettings("search-by-meaning")}
          />
        {:else if panel.kind === "processing" && panel.target.node.kind === "file"}
          <ProcessingDialog
            session={webSession}
            node={panel.target.node}
            path={panel.target.path}
            onclose={closePanel(panel)}
            onauthfailure={handleFailure}
            onstart={(run) => void observeProcessing(webSession, run)}
            onrendition={(attachmentID) => {
              if (activePanel !== panel) return;
              activePanel = {
                kind: "rendition",
                target: { attachmentID, path: panel.target.path },
              };
            }}
          />
        {/if}
        {#if panel.kind === "rendition"}
          <RenditionDrawer
            session={webSession}
            attachmentID={panel.target.attachmentID}
            path={panel.target.path}
            onclose={closePanel(panel)}
            onauthfailure={handleFailure}
          />
        {/if}
        {#if systemPanelKinds.includes(panel.kind)}
          <VaultDrawer
            bind:this={vault}
            session={webSession}
            initialTab={panel.kind}
            onclose={closePanel(panel)}
            onauthfailure={handleFailure}
          />
        {/if}
        {#if panel.kind === "savedQueries"}
          {@render savedQueries(true, closePanel(panel))}
        {/if}

        {#if panel.kind === "bates"}
          {#key webSession}
            <BatesExportDrawer
              mode="create"
              session={webSession}
              oncomplete={() => {
                hasProductions = true;
              }}
              onclose={closePanel(panel)}
              onauthfailure={handleFailure}
            />
          {/key}
        {/if}
        {#if panel.kind === "termReports"}
          <TermReportDrawer
            session={webSession}
            initialExpression={searchQuery}
            initialDocuments={panel.documents}
            onclose={closePanel(panel)}
            onauthfailure={handleFailure}
          />
        {/if}

        {#if panel.kind === "trash"}
          {@render trash(closePanel(panel))}
        {/if}
        {#if panel.kind === "tagCatalog"}
          <TagCatalogModal
            session={webSession}
            catalog={tagCatalog}
            catalogTotal={tagCatalogTotal}
            disabled={loading || tagCatalogLoading}
            onclose={closePanel(panel)}
            onchanged={handleTagDefinitionChanged}
            onauthfailure={handleFailure}
          />
        {/if}
        {#if panel.kind === "photoImport" && uploadChannel}
          <PhotoImportDrawer
            {vaultID}
            session={webSession}
            channel={uploadChannel}
            disabledReason={uploadChannelError}
            connectionState={uploadConnectionState}
            onreconnect={reconnectUpload}
            onclose={closePanel(panel)}
            oncomplete={async () => {
              await Promise.all([
                photosChanged(),
                directory &&
                !activeQuery &&
                !searchPending &&
                !activeTagID &&
                !tagFilterID &&
                !snapshotActive
                  ? loadDirectory(directory.id, false, selectedID)
                  : undefined,
              ]);
            }}
            onauthfailure={handleFailure}
          />
        {/if}
        {#if panel.kind === "upload"}
          <UploadDrawer
            session={webSession}
            channel={uploadChannel}
            directory={panel.target}
            initialPicker={panel.picker}
            disabledReason={uploadChannelError}
            connectionState={uploadConnectionState}
            onreconnect={reconnectUpload}
            onclose={closePanel(panel)}
            oncomplete={async () => {
              if (activePanel === panel) await loadDirectory(panel.target.id, false);
            }}
            onauthfailure={handleFailure}
          />
        {/if}
        {#if panel.kind === "mailbox" && uploadChannel}
          <MailboxImportDrawer
            session={webSession}
            channel={uploadChannel}
            directory={panel.target}
            disabledReason={uploadChannelError}
            connectionState={uploadConnectionState}
            onreconnect={reconnectUpload}
            onclose={closePanel(panel)}
            oncomplete={async () => {
              if (activePanel === panel) await loadDirectory(panel.target.id, false);
            }}
            onauthfailure={handleFailure}
            onexport={(collectionID, total) =>
              requestExport({ label: "Completed mailbox import", collectionID, total })
            }
          />
        {/if}
        {#if panel.kind === "loadFile" && uploadChannel}
          <LoadFileImportDrawer
            session={webSession}
            channel={uploadChannel}
            destination={panel.target.path ?? "/"}
            disabledReason={uploadChannelError}
            connectionState={uploadConnectionState}
            onreconnect={reconnectUpload}
            onclose={closePanel(panel)}
            oncomplete={async () => {
              hasProductions = true;
              if (activePanel === panel) await loadDirectory(panel.target.id, false);
            }}
            onauthfailure={handleFailure}
          />
        {/if}
      {/each}
      {#if manageTagsTarget}
        <ManageTagsModal
          session={webSession}
          node={manageTagsTarget.node}
          catalog={tagCatalog}
          catalogTotal={tagCatalogTotal}
          assignedTags={selectedTags}
          assignedTotal={selectedTagsTotal}
          disabled={loading}
          onclose={() => (manageTagsTarget = null)}
          onchanged={(receipt, assigned) => {
            const target = manageTagsTarget;
            if (target) handleTagChanged(receipt, assigned, target.node.revision);
          }}
          onauthfailure={handleFailure}
        />
      {/if}
      {#if batchTagsTargets}
        <SnapshotActions
          session={webSession}
          scope="selection"
          count={batchTagsTargets.length}
          targets={batchTagsTargets}
          catalog={tagCatalog}
          disabled={loading}
          onchanged={refreshTaggedViews}
          oncreated={() => void loadTagCatalog(false, true)}
          onclose={(recovered) => {
            batchTagsTargets = null;
            if (recovered) refreshTaggedViews();
          }}
          onauthfailure={handleFailure}
        />
      {/if}
      {#if snapshot.actionsOpen}
        <SnapshotActions
          session={webSession}
          scope={snapshot.actionsScope}
          count={
            snapshot.actionsScope === "selection"
              ? snapshotTargets.length
              : (snapshot.state.firstPage?.total ?? 0)
          }
          targets={snapshotTargets}
          catalog={tagCatalog}
          disabled={snapshotActive && snapshot.state.status !== "ready"}
          preparing={snapshot.actionBusy}
          errorMessage={snapshot.actionError}
          onstart={(choice) => void startSnapshotAction(choice)}
          onchanged={handleSnapshotSelectionTagged}
          oncreated={() => void loadTagCatalog(false, true)}
          onimport={(bytes) => void snapshot.importAction(bytes)}
          onclose={(recovered) => {
            snapshot.cancelAction();
            if (recovered) refreshTaggedViews();
          }}
          onauthfailure={handleFailure}
        />
      {/if}
      {#if snapshot.recoveryJournal && snapshot.recoveryAction}
        <ActionRecoveryModal
          session={webSession}
          sessionVaultID={snapshot.recoveryVaultID}
          journal={snapshot.recoveryJournal}
          initialAction={snapshot.recoveryAction}
          tag={snapshot.recoveryTag}
          disabled={snapshotActive && snapshot.state.status !== "ready"}
          onprogress={(action, receipt) => snapshot.handleRecoveryProgress(action, receipt)}
          onclose={() => snapshot.dismissRecovery()}
          onauthfailure={handleFailure}
        />
      {/if}
    {/if}
    {#key webSession}
      <ExportDrawer
        session={webSession}
        open={!hostedRoute && activePanel?.kind === "export"}
        input={exportInput}
        notice={exportHasJob ? exportNotice : ""}
        onclose={() => {
          exportNotice = "";
          closePanel(activePanel?.kind === "export" ? activePanel : null)();
        }}
        onauthfailure={handleFailure}
        onactivechange={(active) => (exportHasJob = active)}
        onprepareanother={() => {
          activePanel = null;
          exportInput = null;
        }}
      />
    {/key}
  </div>
{/if}

{#if hiddenAccess?.setupPrompt}<HiddenSetupModal access={hiddenAccess} />{/if}
<PhotoCullConfirmation bind:this={setupConfirmation} />

<style>
  .vault-nav {
    margin-top: auto;
  }
  .app-nav :global(.kit-tooltip-trigger) {
    width: 100%;
  }
  .photo-access-loading {
    display: flex;
    flex: 1;
    align-items: center;
    justify-content: center;
  }
  .photo-access-error {
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    gap: var(--space-3);
    padding: var(--space-5);
  }
  .photo-access-error p {
    margin: 0;
  }

  .sidebar-album-name {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    flex: 1;
  }
  .sidebar-album-count,
  .sidebar-album-error {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
  }
  .album-item {
    min-height: var(--nav-subitem-height);
    padding-block: var(--space-1);
    padding-left: calc(var(--space-4) + 16px + var(--space-5));
    font-size: var(--font-size-sm);
  }
  @media (hover: none), (pointer: coarse) {
    .album-item {
      min-height: 44px;
    }
  }
  .album-drop {
    outline: 2px solid var(--accent-blue);
    outline-offset: -2px;
  }
  .signin-form {
    display: flex;
    flex-direction: column;
    gap: var(--space-4);
  }
  :global(body .app-shell .browser th.selection-column),
  :global(body .app-shell .browser td.selection-column) {
    width: 44px;
    min-width: 44px;
    padding-right: 0;
    text-align: left;
    cursor: default;
  }

  /* Same header recipe as the sortable cells: a border here would sit a pixel
   * off their inset line. */
  :global(body .app-shell .browser th.selection-column) {
    padding-block: 10px;
    background: var(--bg-surface);
    box-shadow: inset 0 -1px 0 var(--border-default);
  }

  :global(body .app-shell .browser .selection-column .kit-checkbox) {
    display: flex;
    width: 16px;
  }

  .shortcut-notice,
  .search-note {
    background: var(--bg-inset);
  }

  .search-note {
    flex-wrap: wrap;
  }

  /* Buttons overhang the row's padding, so swapping Turn on for the taller Restart button leaves the results below in place. */
  .search-meaning-hint :global(button) {
    margin-block: -6px;
  }

  /* A narrow screen breaks the hint between sentences, not between its "·" and Turn on. */
  .search-meaning-hint :global(.kit-search-by-meaning-hint) {
    text-wrap: balance;
  }

  .search-controls {
    display: flex;
    align-items: center;
    gap: var(--space-4);
    min-width: 0;
    width: 820px;
    max-width: 100%;
  }

  .search-controls :global(.search) {
    position: relative;
    min-width: 0;
    flex: 1;
  }

  /* The badge sits over the box's right end, centered on the field. */
  .search-hint {
    position: absolute;
    top: 0;
    right: var(--space-4);
    bottom: 0;
    display: flex;
    align-items: center;
    cursor: text;
  }

  .search-hint :global(.kit-kbd-badge) {
    justify-content: center;
    box-sizing: border-box;
    height: 18px;
    padding: 0 var(--space-3);
  }

  .search-controls :global(.kit-select-dropdown) {
    flex: 0 0 auto;
  }

  @media (max-width: 900px) {
    .search-controls {
      flex-wrap: wrap;
      width: 100%;
    }

    .search-controls :global(.search) {
      flex-basis: 100%;
    }
  }

  .rerank-control {
    display: inline-flex;
    align-items: center;
    gap: var(--space-2);
    white-space: nowrap;
    font-size: var(--font-size-sm);
  }

  .search-evidence {
    display: flex;
    flex-wrap: wrap;
    gap: var(--space-2);
  }

  .hosted-boot-loading {
    display: flex;
    align-items: center;
    justify-content: center;
    gap: var(--space-3);
    flex: 1;
    min-height: 240px;
    color: var(--text-muted);
    font-size: var(--font-size-sm);
  }
</style>
