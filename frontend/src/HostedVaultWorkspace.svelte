<script lang="ts">
  import { onDestroy, onMount, tick, untrack } from "svelte";
  import ArrowLeftIcon from "@lucide/svelte/icons/arrow-left";
  import ChevronRightIcon from "@lucide/svelte/icons/chevron-right";
  import CloudIcon from "@lucide/svelte/icons/cloud";
  import FileUpIcon from "@lucide/svelte/icons/file-up";
  import LogOutIcon from "@lucide/svelte/icons/log-out";
  import MenuIcon from "@lucide/svelte/icons/menu";
  import RefreshCwIcon from "@lucide/svelte/icons/refresh-cw";
  import ShieldCheckIcon from "@lucide/svelte/icons/shield-check";
  import {
    Button,
    Chip,
    EmptyState,
    LoadError,
    SearchInput,
    Spinner,
    Table,
    TableHeaderCell,
    ThemeToggle,
    TopBar,
    overlayScrollbars,
  } from "@kenn-io/kit-ui";
  import { APIError, loadErrorProps } from "./api-transport.js";
  import * as generated from "./generated/docbank.js";
  import type {
    ContentVerification,
    Node,
    SearchHit,
    SearchTextCoverage,
  } from "./generated/docbank.js";
  import DocumentAddMenu, { type AddChoice } from "./DocumentAddMenu.svelte";
  import DocumentInspector from "./DocumentInspector.svelte";
  import DocumentReader from "./DocumentReader.svelte";
  import FileTypeIcon from "./FileTypeIcon.svelte";
  import { fileTypeLabel } from "./fileType.js";
  import HostedVaultState from "./HostedVaultState.svelte";
  import IconAction from "./IconAction.svelte";
  import UploadDrawer from "./UploadDrawer.svelte";
  import VerifiedPreview from "./VerifiedPreview.svelte";
  import VersionHistoryDrawer from "./VersionHistoryDrawer.svelte";
  import { hasDocumentReader } from "./documentReader.js";
  import { formatBytes, formatDate } from "./format.js";
  import {
    cancelPendingHostedUpload,
    hostedSessionOptions,
    isHostedBlockingError,
    providerHostLabel,
    type HostedBlockingProblem,
    type HostedVaultTarget,
  } from "./hostedVault.js";
  import type { PickerKind } from "./localFiles.js";
  import { orderRows, reconcileSearchView, type SortDirection, type SortField } from "./rows.js";
  import { errorText } from "./settingsOptions.js";
  import { selectedSourceFromNode, type LiveSelectedSource } from "./selectedSource.js";
  import { isAppShortcutSuppressed, moveInspection } from "./shortcuts.js";
  import type { UploadTransport } from "./upload.js";
  import type { UploadConnectionState } from "./uploadReconnect.js";

  interface Row {
    node: Node;
    path: string;
    match?: string;
  }

  let {
    session,
    vault,
    discoveryBlocking = null,
    uploadChannel,
    uploadConnectionState,
    uploadChannelError = "",
    rootNavigationTick = 0,
    navOpen = false,
    onopennav,
    onreconnectupload,
    onauthfailure,
    onbacktolocal,
    onrefreshvaults,
    onlock,
    lockLabel = "Lock web session",
  }: {
    session: string;
    vault: HostedVaultTarget;
    discoveryBlocking?: HostedBlockingProblem | null;
    uploadChannel: UploadTransport | null;
    uploadConnectionState: UploadConnectionState;
    uploadChannelError?: string;
    rootNavigationTick?: number;
    navOpen?: boolean;
    onopennav: () => void;
    onreconnectupload: () => void;
    onauthfailure: (cause: unknown) => void;
    onbacktolocal: () => void;
    onrefreshvaults: () => void;
    onlock?: () => void;
    lockLabel?: string;
  } = $props();

  let directory = $state<Node | null>(null);
  let rows = $state<Row[]>([]);
  let selectedID = $state<number | undefined>(undefined);
  let selectedDetail = $state<Node | null>(null);
  let loading = $state(true);
  let error = $state("");
  // A failed load that left no files on screen, and how to run it again. Other failures use `error`.
  let loadFailure = $state.raw<{ cause: unknown; retry: () => void } | null>(null);
  let blockingProblem = $state<HostedBlockingProblem | null>(null);
  let truncated = $state(false);
  let sortField = $state<SortField>("name");
  let sortDirection = $state<SortDirection>("asc");

  let searchQuery = $state("");
  let activeQuery = $state("");
  let searchPending = $state(false);
  let textCoverage = $state<SearchTextCoverage | null>(null);
  let searchInputEl = $state<HTMLInputElement>();

  let verifying = $state(false);
  let verification = $state<ContentVerification | null>(null);
  let verifyError = $state("");

  let reader = $state<{ source: LiveSelectedSource; revision: number }>();
  let versionsOpen = $state(false);
  let uploadPanel = $state<{ target: Node; picker?: PickerKind } | null>(null);

  let requestGeneration = 0;
  let activeController: AbortController | undefined;
  let verifyController: AbortController | undefined;
  let handledRootTick = untrack(() => rootNavigationTick);
  let rootLoaded = false;

  const sortedRows = $derived(orderRows(rows, sortField, sortDirection));

  function toggleSort(field: "name" | "path" | "type" | "modified" | "size"): void {
    if (sortField === field) {
      sortDirection = sortDirection === "asc" ? "desc" : "asc";
    } else {
      sortField = field;
      sortDirection = field === "modified" || field === "size" ? "desc" : "asc";
    }
  }

  const effectiveBlocking = $derived(discoveryBlocking ?? blockingProblem);
  const selectedRow = $derived(rows.find((row) => row.node.id === selectedID) ?? null);
  const inspectedNode = $derived(
    selectedDetail && selectedDetail.id === selectedRow?.node.id
      ? selectedDetail
      : (selectedRow?.node ?? null),
  );
  function liveSourceFor(node: Node | null, path: string): LiveSelectedSource | null {
    if (
      !node ||
      node.kind !== "file" ||
      !node.current_version_id ||
      !node.blob_hash ||
      node.revision < 1
    ) {
      return null;
    }
    return selectedSourceFromNode(node, path);
  }

  const selectedSource = $derived(
    selectedRow ? liveSourceFor(inspectedNode, selectedRow.path) : null,
  );
  const isEmptyRoot = $derived(!activeQuery && directory?.path === "/" && rows.length === 0);

  const breadcrumbs = $derived.by(() => {
    const crumbs: { label: string; path: string }[] = [{ label: vault.name, path: "/" }];
    const current = directory?.path ?? "/";
    if (current && current !== "/") {
      const parts = current.split("/").filter(Boolean);
      let acc = "";
      for (const part of parts) {
        acc += `/${part}`;
        crumbs.push({ label: part, path: acc });
      }
    }
    return crumbs;
  });

  function clearFailure(): void {
    error = "";
    loadFailure = null;
  }

  function showFailure(cause: unknown, retry?: () => void): void {
    if (retry && rows.length === 0) loadFailure = { cause, retry };
    else error = errorText(cause);
  }

  function handleHostedError(cause: unknown, retry?: () => void): void {
    if (cause instanceof DOMException && cause.name === "AbortError") return;
    if (cause instanceof APIError && cause.status === 401) {
      onauthfailure(cause);
      return;
    }
    if (isHostedBlockingError(cause)) {
      reader = undefined;
      versionsOpen = false;
      blockingProblem = {
        code: cause.code,
        detail: cause.message,
        approvalURL: cause.approvalURL,
        pendingUpload: cause.pendingUpload,
      };
      return;
    }
    showFailure(cause, retry);
  }

  function startRequest(): { id: number; controller: AbortController } {
    activeController?.abort();
    searchPending = false;
    const controller = new AbortController();
    activeController = controller;
    return { id: ++requestGeneration, controller };
  }

  async function loadRoot(): Promise<void> {
    if (discoveryBlocking) {
      loading = false;
      return;
    }
    const { id, controller } = startRequest();
    loading = true;
    clearFailure();
    activeQuery = "";
    searchQuery = "";
    textCoverage = null;
    try {
      const root = await generated.resolvePath(
        { path: "/" },
        hostedSessionOptions(session, vault, controller.signal),
      );
      if (id !== requestGeneration || controller.signal.aborted) return;
      await loadDirectory(root.id);
    } catch (cause) {
      if (id !== requestGeneration || controller.signal.aborted) return;
      handleHostedError(cause, () => void loadRoot());
      loading = false;
    }
  }

  async function loadPath(targetPath: string): Promise<void> {
    const { id, controller } = startRequest();
    loading = true;
    clearFailure();
    activeQuery = "";
    textCoverage = null;
    try {
      const node = await generated.resolvePath(
        { path: targetPath },
        hostedSessionOptions(session, vault, controller.signal),
      );
      if (id !== requestGeneration || controller.signal.aborted) return;
      await loadDirectory(node.id);
    } catch (cause) {
      if (id !== requestGeneration || controller.signal.aborted) return;
      handleHostedError(cause, () => void loadPath(targetPath));
      loading = false;
    }
  }

  async function loadDirectory(nodeID: number, preferredSelectedID?: number): Promise<void> {
    const { id, controller } = startRequest();
    loading = true;
    clearFailure();
    textCoverage = null;
    try {
      const page = await generated.listChildren(
        nodeID,
        { limit: 1000, offset: 0 },
        hostedSessionOptions(session, vault, controller.signal),
      );
      if (id !== requestGeneration || controller.signal.aborted) return;
      blockingProblem = null;
      directory = page.directory;
      const dirPath = page.directory.path || "/";
      const nextRows = page.items.map((item) => ({
        node: item,
        path: dirPath === "/" ? `/${item.name}` : `${dirPath}/${item.name}`,
      }));
      if (sortField === "relevance" || sortField === "path") {
        sortField = "name";
        sortDirection = "asc";
      }
      rows = nextRows;
      truncated = page.total > nextRows.length;
      activeQuery = "";
      const ordered = orderRows(nextRows, sortField, sortDirection);
      selectedID =
        preferredSelectedID !== undefined && nextRows.some((r) => r.node.id === preferredSelectedID)
          ? preferredSelectedID
          : ordered[0]?.node.id;
    } catch (cause) {
      if (id !== requestGeneration || controller.signal.aborted) return;
      handleHostedError(cause, () => void loadDirectory(nodeID, preferredSelectedID));
    } finally {
      if (id === requestGeneration) loading = false;
    }
  }

  async function submitSearch(queryOverride?: string): Promise<void> {
    const q = (queryOverride ?? searchQuery).trim();
    if (!q) {
      clearSearch();
      return;
    }
    searchQuery = q;
    const previousQuery = activeQuery;
    const { id, controller } = startRequest();
    searchPending = true;
    loading = true;
    clearFailure();
    textCoverage = null;
    try {
      const report = await generated.search(
        { q, limit: 1000 },
        hostedSessionOptions(session, vault, controller.signal),
      );
      if (id !== requestGeneration || controller.signal.aborted) return;
      blockingProblem = null;
      activeQuery = q;
      const nextRows = report.hits.map((hit: SearchHit) => ({
        node: hit.node,
        path: hit.path,
        match: hit.match,
      }));
      const view = reconcileSearchView(
        nextRows,
        q,
        previousQuery,
        sortField,
        sortDirection,
        selectedID,
      );
      sortField = view.sortField;
      sortDirection = view.sortDirection;
      rows = nextRows;
      truncated = report.truncated;
      selectedID = view.selectedID;
      if (nextRows.length === 0) {
        void generated
          .searchTextCoverage(undefined, hostedSessionOptions(session, vault, controller.signal))
          .then((cov) => {
            if (id === requestGeneration && !controller.signal.aborted) textCoverage = cov;
          })
          .catch(() => undefined);
      }
    } catch (cause) {
      if (id !== requestGeneration || controller.signal.aborted) return;
      handleHostedError(cause, () => void submitSearch(q));
    } finally {
      if (id === requestGeneration) {
        searchPending = false;
        loading = false;
      }
    }
  }

  function clearSearch(): void {
    searchQuery = "";
    if (!activeQuery && !searchPending && !loadFailure) return;
    activeQuery = "";
    textCoverage = null;
    if (directory) void loadDirectory(directory.id, selectedID);
    else void loadRoot();
  }

  function goBack(): void {
    if (activeQuery || searchPending) {
      clearSearch();
      return;
    }
    if (directory?.parent_id) {
      void loadDirectory(directory.parent_id, directory.id);
    }
  }

  function activateRow(row: Row): void {
    if (row.node.kind === "dir") {
      void loadDirectory(row.node.id);
      return;
    }
    const source = liveSourceFor(row.node, row.path);
    if (source && hasDocumentReader(source)) {
      reader = { source, revision: row.node.revision };
    }
  }

  async function revealRow(nodeID: number): Promise<void> {
    await tick();
    const row = document.querySelector<HTMLElement>(`tr[data-node-id="${nodeID}"]`);
    if (!row) return;
    row.focus({ preventScroll: true });
    row.scrollIntoView({ block: "nearest" });
  }

  async function verifySelected(): Promise<void> {
    const node = inspectedNode;
    if (!node || node.kind !== "file" || verifying) return;
    verifyController?.abort();
    const controller = new AbortController();
    verifyController = controller;
    verifying = true;
    verification = null;
    verifyError = "";
    try {
      const result = await generated.verifyNodeContent(
        node.id,
        { "If-Match": `"${node.revision}"` },
        hostedSessionOptions(session, vault, controller.signal),
      );
      if (controller.signal.aborted || inspectedNode?.id !== node.id) return;
      verification = result;
    } catch (cause) {
      if (controller.signal.aborted) return;
      if (cause instanceof APIError && cause.status === 401) {
        onauthfailure(cause);
      } else if (isHostedBlockingError(cause)) {
        handleHostedError(cause);
      } else {
        verifyError = cause instanceof Error ? cause.message : String(cause);
      }
    } finally {
      if (verifyController === controller) verifying = false;
    }
  }

  function openAddChoice(choice: AddChoice): void {
    if (!directory) return;
    if (choice === "files" || choice === "folder") {
      uploadPanel = { target: directory, picker: choice };
    }
  }

  async function cancelPendingUploadAndRetry(): Promise<void> {
    try {
      await cancelPendingHostedUpload(session, vault.provider, vault.vaultID);
    } catch (cause) {
      if (cause instanceof APIError && cause.status === 401) {
        onauthfailure(cause);
        return;
      }
    }
    void loadRoot();
  }

  // Load detailed metadata for the currently selected node (redacted by daemon).
  // Track only node ID and blocked state so re-discovery object churn does not
  // refetch or discard verification results.
  $effect(() => {
    const nodeID = selectedRow?.node.id;
    const blocked = Boolean(effectiveBlocking);
    verifyController?.abort();
    verifying = false;
    verification = null;
    verifyError = "";
    selectedDetail = null;
    if (nodeID === undefined || blocked) return;
    const controller = new AbortController();
    const opts = untrack(() => hostedSessionOptions(session, vault, controller.signal));
    void generated
      .getNode(nodeID, opts)
      .then((detailed) => {
        if (!controller.signal.aborted && selectedID === nodeID) {
          selectedDetail = detailed;
        }
      })
      .catch((cause) => {
        if (controller.signal.aborted) return;
        if (cause instanceof APIError && cause.status === 401) {
          untrack(() => onauthfailure(cause));
        }
      });
    return () => controller.abort();
  });

  // React to sidebar "All files" click.
  $effect(() => {
    if (rootNavigationTick > 0 && rootNavigationTick !== handledRootTick) {
      handledRootTick = rootNavigationTick;
      untrack(() => void loadRoot());
    }
  });

  // Load root once when mounted or when discoveryBlocking clears. Keeping a
  // rootLoaded flag prevents re-discovery prop churn from resetting an open
  // subfolder back to the vault root.
  $effect(() => {
    if (discoveryBlocking) {
      rootLoaded = false;
      loading = false;
      return;
    }
    if (rootLoaded) return;
    rootLoaded = true;
    untrack(() => void loadRoot());
  });

  onMount(() => {
    const handleKeydown = (event: KeyboardEvent): void => {
      if (event.metaKey || event.ctrlKey || event.altKey) return;
      if (
        isAppShortcutSuppressed(
          event,
          Boolean(effectiveBlocking || reader || versionsOpen || uploadPanel),
        )
      ) {
        return;
      }
      if (event.key === "/") {
        event.preventDefault();
        searchInputEl?.focus();
      } else if (event.key === "j" || event.key === "k") {
        const move = moveInspection(
          sortedRows.map((row) => ({ id: row.node.id })),
          selectedID,
          event.key === "j" ? 1 : -1,
        );
        if (move.id !== undefined) {
          event.preventDefault();
          selectedID = move.id;
          void revealRow(move.id);
        }
      } else if (event.key === "Enter" && selectedRow) {
        event.preventDefault();
        activateRow(selectedRow);
      }
    };
    window.addEventListener("keydown", handleKeydown);
    return () => window.removeEventListener("keydown", handleKeydown);
  });

  onDestroy(() => {
    activeController?.abort();
    verifyController?.abort();
  });
</script>

<div class="hosted-main">
  <TopBar class="app-top-bar">
    {#snippet left()}
      <span class="nav-toggle">
        <IconAction ariaLabel="Open navigation" ariaExpanded={navOpen} onclick={onopennav}>
          <MenuIcon size="18" aria-hidden="true" />
        </IconAction>
      </span>
    {/snippet}
    {#snippet search()}
      <div class="hosted-search-controls">
        <form
          class="hosted-search-form"
          onsubmit={(event) => {
            event.preventDefault();
            void submitSearch();
          }}
        >
          <SearchInput
            bind:value={searchQuery}
            bind:inputEl={searchInputEl}
            placeholder={`Search ${vault.name}`}
            ariaLabel={`Search documents in ${vault.name}`}
            disabled={Boolean(effectiveBlocking)}
            block
            onclear={clearSearch}
          />
        </form>
      </div>
    {/snippet}
    {#snippet right()}
      <div class="hosted-top-actions">
        {#if !effectiveBlocking && directory}
          <DocumentAddMenu
            align="end"
            hosted
            disabledReason={uploadChannelError}
            onselect={openAddChoice}
          />
        {/if}
        <ThemeToggle />
        {#if onlock}
          <IconAction ariaLabel={lockLabel} onclick={onlock}>
            <LogOutIcon size="16" aria-hidden="true" />
          </IconAction>
        {/if}
      </div>
    {/snippet}
  </TopBar>

  {#if effectiveBlocking}
    <HostedVaultState
      provider={vault.provider}
      vaultName={vault.name}
      browserOrigin={vault.browserOrigin}
      problem={effectiveBlocking}
      retrying={loading}
      onretry={discoveryBlocking ? () => void onrefreshvaults() : () => void loadRoot()}
      {onrefreshvaults}
      {onbacktolocal}
      oncancelupload={effectiveBlocking.code === "approval_required" &&
      effectiveBlocking.pendingUpload
        ? () => void cancelPendingUploadAndRetry()
        : undefined}
    />
  {:else}
    <div class="hosted-toolbar">
      <div class="hosted-toolbar-left">
        {#if activeQuery || searchPending || Boolean(directory?.parent_id)}
          <IconAction ariaLabel="Go back" tip="Back" onclick={goBack}>
            <ArrowLeftIcon size="16" aria-hidden="true" />
          </IconAction>
        {/if}
        {#if activeQuery}
          <span class="hosted-query-label">Search: <strong>{activeQuery}</strong></span>
        {:else}
          <nav class="breadcrumbs" aria-label="Folder path">
            <ol>
              {#each breadcrumbs as crumb, index (crumb.path)}
                <li>
                  {#if index > 0}<ChevronRightIcon size="14" aria-hidden="true" />{/if}
                  {#if index < breadcrumbs.length - 1}
                    <button type="button" onclick={() => void loadPath(crumb.path)}>
                      {crumb.label}
                    </button>
                  {:else}
                    <span aria-current="page">{crumb.label}</span>
                  {/if}
                </li>
              {/each}
            </ol>
          </nav>
        {/if}
        <Chip size="xs" tone="neutral" uppercase={false}>
          <CloudIcon size="11" aria-hidden="true" />
          {providerHostLabel(vault.origin)}
        </Chip>
      </div>
      <div class="hosted-toolbar-right">
        {#if rows.length > 0 || !loadFailure}
          <span class="hosted-count">
            {rows.length}
            {rows.length === 1 ? "item" : "items"}{#if truncated}+{/if}
          </span>
        {/if}
        <IconAction
          ariaLabel="Refresh folder"
          tip="Refresh"
          disabled={loading}
          onclick={() => {
            if (activeQuery) void submitSearch(activeQuery);
            else if (directory) void loadDirectory(directory.id, selectedID);
            else void loadRoot();
          }}
        >
          <RefreshCwIcon size="15" aria-hidden="true" />
        </IconAction>
      </div>
    </div>

    <main class="hosted-workspace">
      <section
        class="hosted-browser"
        aria-label={`${vault.name} documents`}
        {@attach overlayScrollbars({ axis: "y" })}
      >
        {#if error}
          <p class="hosted-inline-error" role="alert">{error}</p>
        {/if}
        {#if loading && rows.length === 0}
          <div class="hosted-loading" role="status">
            <Spinner size={18} />
            <span>{searchPending ? "Searching…" : "Loading vault…"}</span>
          </div>
        {:else if rows.length === 0 && loadFailure}
          <LoadError
            title="Can't load documents"
            onretry={loadFailure.retry}
            {...loadErrorProps(loadFailure.cause)}
          />
        {:else if rows.length === 0}
          <div class="hosted-empty">
            {#if activeQuery}
              <EmptyState
                title={`No documents matching "${activeQuery}"`}
                description={textCoverage && textCoverage.pending > 0
                  ? `${textCoverage.pending} file${textCoverage.pending === 1 ? "" : "s"} still awaiting text extraction.`
                  : "Try a different word or clear search to browse folders."}
              >
                <Button size="sm" surface="soft" onclick={clearSearch}>Clear search</Button>
              </EmptyState>
            {:else if isEmptyRoot}
              <EmptyState
                title="This vault is empty"
                description="Upload files or folders to store them in this hosted vault."
              >
                <Button
                  size="sm"
                  tone="info"
                  disabled={Boolean(uploadChannelError) || !directory}
                  label="Upload files"
                  onclick={() => openAddChoice("files")}
                >
                  <FileUpIcon size="14" aria-hidden="true" />
                </Button>
              </EmptyState>
            {:else}
              <EmptyState title="Empty folder" />
            {/if}
          </div>
        {:else}
          <Table class="hosted-table" ariaLabel={`${vault.name} documents`} zebra={false} unsorted>
            {#snippet header()}
              <TableHeaderCell
                label="Name"
                sortable
                sortDirection={sortField === (activeQuery ? "path" : "name") ? sortDirection : null}
                onsort={() => toggleSort(activeQuery ? "path" : "name")}
              />
              {#if activeQuery}
                <TableHeaderCell label="Match" />
              {/if}
              <TableHeaderCell
                label="Type"
                sortable
                sortDirection={sortField === "type" ? sortDirection : null}
                onsort={() => toggleSort("type")}
              />
              <TableHeaderCell
                label="Modified"
                sortable
                sortDirection={sortField === "modified" ? sortDirection : null}
                onsort={() => toggleSort("modified")}
              />
              <TableHeaderCell
                label="Size"
                numeric
                sortable
                sortDirection={sortField === "size" ? sortDirection : null}
                onsort={() => toggleSort("size")}
              />
            {/snippet}
            {#snippet children()}
              {#each sortedRows as row (row.node.id)}
                {@const isSelected = row.node.id === selectedID}
                <tr
                  class:selected={isSelected}
                  data-node-id={row.node.id}
                  tabindex="0"
                  aria-selected={isSelected}
                  onclick={() => (selectedID = row.node.id)}
                  ondblclick={() => activateRow(row)}
                  onkeydown={(event) => {
                    if (event.key === "Enter") {
                      event.preventDefault();
                      event.stopPropagation();
                      activateRow(row);
                    }
                  }}
                >
                  <td>
                    <div class="name-cell">
                      <FileTypeIcon kind={row.node.kind} mime={row.node.mime_type} size={16} />
                      <div class="name-text">
                        <span>{row.node.name}</span>
                        {#if activeQuery}
                          <span class="row-path">{row.path}</span>
                        {/if}
                      </div>
                    </div>
                  </td>
                  {#if activeQuery}
                    <td>
                      {#if row.match}
                        <Chip size="xs" tone="neutral" uppercase={false}>{row.match}</Chip>
                      {/if}
                    </td>
                  {/if}
                  <td class="muted">{fileTypeLabel(row.node.kind, row.node.mime_type)}</td>
                  <td class="muted">{formatDate(row.node.modified_at)}</td>
                  <td class="num muted">
                    {row.node.kind === "dir" ? "—" : formatBytes(row.node.size)}
                  </td>
                </tr>
              {/each}
            {/snippet}
          </Table>
        {/if}
      </section>

      <aside
        class="hosted-detail"
        aria-label="Document inspector"
        {@attach overlayScrollbars({ axis: "y" })}
      >
        {#if selectedRow && inspectedNode}
          <DocumentInspector
            hosted={vault}
            {session}
            node={inspectedNode}
            path={selectedRow.path}
            source={selectedSource ?? undefined}
            authorizationRevision={inspectedNode.revision}
            previewAvailable={inspectedNode.kind === "file" && Boolean(selectedSource)}
            onopen={inspectedNode.kind === "dir"
              ? () => activateRow(selectedRow)
              : selectedSource && hasDocumentReader(selectedSource)
                ? () => (reader = { source: selectedSource, revision: inspectedNode.revision })
                : undefined}
            onversions={inspectedNode.kind === "file" ? () => (versionsOpen = true) : undefined}
            {onauthfailure}
            onhostederror={handleHostedError}
          >
            {#snippet extraActions()}
              {#if inspectedNode.kind === "file"}
                <Button
                  size="sm"
                  surface="soft"
                  disabled={verifying}
                  label={verifying ? "Verifying…" : "Verify"}
                  onclick={() => void verifySelected()}
                >
                  <ShieldCheckIcon size="14" aria-hidden="true" />
                </Button>
              {/if}
              {#if verification}
                <Chip
                  size="xs"
                  tone={verification.verified ? "success" : "danger"}
                  uppercase={false}
                >
                  {verification.verified
                    ? "Integrity verified"
                    : `Integrity failed (${verification.problem || "mismatch"})`}
                </Chip>
              {:else if verifyError}
                <Chip size="xs" tone="danger" uppercase={false}>{verifyError}</Chip>
              {/if}
            {/snippet}
            {#snippet preview(ondisplay)}
              {#if selectedSource}
                <VerifiedPreview
                  hosted={vault}
                  {session}
                  source={selectedSource}
                  authorizationRevision={inspectedNode.revision}
                  {ondisplay}
                  {onauthfailure}
                  onhostederror={handleHostedError}
                />
              {/if}
            {/snippet}
          </DocumentInspector>
        {:else}
          <div class="hosted-inspector-empty">
            <EmptyState title="Select a document" />
          </div>
        {/if}
      </aside>
    </main>
  {/if}
</div>

{#if reader?.source}
  <DocumentReader
    hosted={vault}
    {session}
    source={reader.source}
    authorizationRevision={reader.revision}
    node={inspectedNode ?? undefined}
    {onauthfailure}
    onhostederror={handleHostedError}
    onclose={() => (reader = undefined)}
  />
{/if}

{#if versionsOpen && inspectedNode?.kind === "file" && selectedRow}
  <VersionHistoryDrawer
    hosted={vault}
    {session}
    node={inspectedNode}
    path={selectedRow.path}
    onclose={() => (versionsOpen = false)}
    {onauthfailure}
    onhostederror={handleHostedError}
  />
{/if}

{#if uploadPanel}
  <UploadDrawer
    hosted={vault}
    {session}
    channel={uploadChannel}
    directory={uploadPanel.target}
    initialPicker={uploadPanel.picker}
    disabledReason={uploadChannelError}
    connectionState={uploadConnectionState}
    onreconnect={onreconnectupload}
    {onrefreshvaults}
    onclose={() => (uploadPanel = null)}
    oncomplete={async () => {
      if (directory) await loadDirectory(directory.id, selectedID);
    }}
    {onauthfailure}
  />
{/if}

<style>
  .hosted-main {
    display: flex;
    flex-direction: column;
    flex: 1;
    min-width: 0;
    min-height: 0;
  }

  .hosted-search-controls {
    display: flex;
    align-items: center;
    min-width: 0;
    width: 520px;
    max-width: 100%;
  }

  .hosted-search-form {
    width: 100%;
  }

  .hosted-top-actions {
    display: flex;
    align-items: center;
    gap: var(--space-2);
  }

  .hosted-toolbar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-3);
    padding: var(--space-2) var(--space-5);
    border-bottom: 1px solid var(--border-muted);
    background: var(--bg-surface);
  }

  .hosted-toolbar-left,
  .hosted-toolbar-right {
    display: flex;
    align-items: center;
    gap: var(--space-3);
    min-width: 0;
  }

  .hosted-query-label {
    font-size: var(--font-size-sm);
    color: var(--text-secondary);
  }

  .hosted-count {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    white-space: nowrap;
  }

  .hosted-workspace {
    display: grid;
    grid-template-columns: minmax(0, 1fr) minmax(320px, 420px);
    flex: 1;
    min-height: 0;
  }

  @media (max-width: 900px) {
    .hosted-workspace {
      grid-template-columns: minmax(0, 1fr);
    }
  }

  .hosted-browser {
    min-width: 0;
    min-height: 0;
    overflow: auto;
    border-right: 1px solid var(--border-muted);
  }

  .hosted-detail {
    min-width: 0;
    min-height: 0;
    overflow: auto;
    padding: var(--space-5);
    background: var(--bg-surface);
  }

  .hosted-inline-error {
    margin: var(--space-3) var(--space-5);
    padding: var(--space-3);
    border-radius: var(--radius-md);
    background: var(--bg-inset);
    color: var(--accent-red);
    font-size: var(--font-size-sm);
  }

  .hosted-loading,
  .hosted-empty,
  .hosted-inspector-empty {
    display: grid;
    place-items: center;
    min-height: 220px;
    padding: var(--space-6);
    color: var(--text-muted);
    font-size: var(--font-size-sm);
  }

  .hosted-loading {
    display: flex;
    align-items: center;
    justify-content: center;
    gap: var(--space-3);
  }

  .hosted-browser :global(.hosted-table) {
    border: 0;
    box-shadow: none;
  }

  .hosted-browser :global(.hosted-table tbody tr) {
    cursor: pointer;
  }

  .hosted-browser :global(.hosted-table tbody tr.selected) {
    background: var(--selection-bg);
  }

  .hosted-browser :global(.hosted-table .num) {
    text-align: right;
    white-space: nowrap;
  }

  .hosted-browser :global(.hosted-table .muted) {
    color: var(--text-muted);
    white-space: nowrap;
  }

  .name-cell {
    display: flex;
    align-items: center;
    gap: var(--space-3);
    min-width: 0;
  }

  .name-text {
    display: grid;
    min-width: 0;
  }

  .row-path {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
</style>
