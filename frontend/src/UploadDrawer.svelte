<script lang="ts">
  import UploadChannelNotice from "./UploadChannelNotice.svelte";
  import type { UploadConnectionState } from "./uploadReconnect.js";
  import { reportAction, reportFailure } from "./action-events.js";
  import { onDestroy } from "svelte";
  import FileUpIcon from "@lucide/svelte/icons/file-up";
  import XIcon from "@lucide/svelte/icons/x";
  import { Button, Chip, IconButton, Spinner } from "@kenn-io/kit-ui";
  import DrawerShell from "./DrawerShell.svelte";
  import "./toolForm.css";
  import { APIError } from "./api-transport.js";
  import { type Node } from "./generated/docbank.js";
  import {
    cancelPendingHostedUpload,
    hostedNestedParentPath,
    isHostedPermanentRefusal,
    isHostedUncertainUploadOutcome,
    isHostedVaultWideUploadRefusal,
    validateApprovalURL,
    type HostedVaultTarget,
  } from "./hostedVault.js";
  import {
    hashFile,
    type HostedUploadTarget,
    type TransferProgress,
    UploadChannelError,
    type UploadTransport,
  } from "./upload.js";
  import LocalFilePicker from "./LocalFilePicker.svelte";
  import { localFilePath, type PickerKind } from "./localFiles.js";
  import { uploadParent } from "./uploadFolders.js";
  import { formatBytes } from "./format.js";
  import PhotoCullConfirmation from "./PhotoCullConfirmation.svelte";
  import { holdTransfer, transferCloser } from "./runningTransfer.js";

  type UploadState =
    | "ready"
    | "hashing"
    | "uploading"
    | "added"
    | "skipped"
    | "failed"
    | "unconfirmed"
    | "cancelled";

  interface UploadItem {
    id: number;
    file: File;
    hash?: string;
    state: UploadState;
    progress: TransferProgress;
    error?: string;
  }

  interface HostedUploadPause {
    code: string;
    detail: string;
    approvalURL: string | null;
  }

  interface Props {
    session: string;
    hosted?: HostedVaultTarget;
    channel: UploadTransport | null;
    directory: Node;
    disabledReason?: string;
    connectionState?: UploadConnectionState;
    onreconnect?: () => void;
    onrefreshvaults?: () => void;
    initialPicker?: PickerKind;
    onclose: () => void;
    oncomplete: () => void | Promise<void>;
    onauthfailure: (cause: unknown) => void;
  }

  let {
    session,
    hosted,
    channel,
    directory,
    disabledReason = "",
    connectionState = "fatal",
    onreconnect = () => {},
    onrefreshvaults,
    initialPicker,
    onclose,
    oncomplete,
    onauthfailure,
  }: Props = $props();
  const directories = new Map<string, Promise<number>>();
  let items = $state<UploadItem[]>([]);
  let running = $state(false);
  let remaining = $state(0);
  let confirmation = $state<PhotoCullConfirmation>();
  let run: Promise<void> | undefined;
  let destroyed = false;
  let hostedPause = $state<HostedUploadPause | null>(null);
  let cancelingApproval = $state(false);
  let cancelError = $state("");
  let refreshWarning = $state("");
  let controller: AbortController | null = null;
  let nextID = 1;

  const pendingItems = $derived(
    items.filter((item) => ["ready", "failed", "unconfirmed", "cancelled"].includes(item.state)),
  );
  const pending = $derived(pendingItems.length);
  const completed = $derived(
    items.filter((item) => item.state === "added" || item.state === "skipped").length,
  );
  const failures = $derived(items.filter((item) => item.state === "failed").length);

  onDestroy(() => {
    destroyed = true;
    controller?.abort();
  });
  const close = transferCloser({
    words: ["file", "upload", "uploading", "uploaded"],
    remaining: () => remaining,
    confirm: (...question) => confirmation?.confirm(...question),
    stop: async () => {
      controller?.abort();
      await run;
    },
    outcome: () => {
      const unconfirmed = items.filter((item) => item.state === "unconfirmed").length;
      return { missed: items.length - completed - unconfirmed, unconfirmed };
    },
    destroyed: () => destroyed,
    onclose: () => onclose(),
  });
  $effect(() => (remaining ? holdTransfer(() => void close()) : undefined));

  function addFiles(selected: File[]): void {
    items = [
      ...items,
      ...selected.map((file) => ({
        id: nextID++,
        file,
        state: "ready" as const,
        progress: { processed: 0, total: file.size },
      })),
    ];
  }

  function updateItem(id: number, patch: Partial<UploadItem>): void {
    items = items.map((item) => (item.id === id ? { ...item, ...patch } : item));
  }

  function removeItem(id: number): void {
    if (!running) items = items.filter((item) => item.id !== id);
  }

  function progressFor(id: number, progress: TransferProgress): void {
    updateItem(id, { progress });
  }

  function launch(): void {
    if (!running) run = start();
  }

  async function uploadSmallFiles(
    main: UploadTransport,
    count: number,
    signal: AbortSignal,
    work: (channel: UploadTransport) => Promise<void>,
  ): Promise<void> {
    const workers = [work(main)];
    for (let i = 1; i < Math.min(4, count) && main.openAnother; i++) {
      workers.push(
        main.openAnother(signal).then(
          async (extra) => {
            try {
              await work(extra);
            } finally {
              extra.close();
            }
          },
          // The main connection can finish the queue on its own.
          () => {},
        ),
      );
    }
    await Promise.all(workers);
  }

  async function start(): Promise<void> {
    if (pending === 0 || disabledReason || !channel) return;
    const active = new AbortController();
    controller = active;
    running = true;
    remaining = pending;
    hostedPause = null;
    cancelError = "";
    refreshWarning = "";
    let refreshNeeded = false;
    let added = false;
    let failedCause: unknown;
    let authFailed = false;

    const main = channel;
    const small: UploadItem[] = [];
    const serial: UploadItem[] = [];
    for (const item of pendingItems) {
      if (!hosted && item.file.size <= 256 * 1024) small.push(item);
      else serial.push(item);
    }
    const queue = small.concat(serial);
    const opening = new AbortController();
    const signal = AbortSignal.any([active.signal, opening.signal]);
    let next = 0;

    function stop(): void {
      remaining -= queue.length - next;
      next = queue.length;
      opening.abort();
    }

    async function work(channel: UploadTransport, end = small.length): Promise<void> {
      while (!active.signal.aborted && next < end) {
        const queued = queue[next++]!;
        if (next === small.length) opening.abort();
        await uploadOne(channel, queued);
        remaining--;
      }
    }

    async function uploadOne(channel: UploadTransport, queued: UploadItem): Promise<void> {
      const wasUnconfirmed = queued.state === "unconfirmed";
      let transmissionStarted = false;
      try {
        let hash = queued.hash;
        if (!hash) {
          updateItem(queued.id, {
            state: "hashing",
            error: undefined,
            progress: { processed: 0, total: queued.file.size },
          });
          hash = await hashFile(queued.file, active.signal, (progress) =>
            progressFor(queued.id, progress),
          );
          updateItem(queued.id, { hash });
        } else {
          updateItem(queued.id, {
            error: undefined,
            progress: { processed: 0, total: queued.file.size },
          });
        }
        let parentID = directory.id;
        let hostedTarget: HostedUploadTarget | undefined;
        if (hosted) {
          const parentPath = hostedNestedParentPath(
            directory.path ?? "/",
            localFilePath(queued.file),
          );
          parentID = parentPath ? 0 : directory.id;
          hostedTarget = {
            provider: hosted.provider,
            vaultID: hosted.vaultID,
            ...(hosted.configRevision ? { configRevision: hosted.configRevision } : {}),
            ...(parentPath ? { parentPath } : {}),
          };
        } else {
          parentID = await uploadParent(
            queued.file,
            directory,
            directories,
            session,
            active.signal,
            () => {
              refreshNeeded = true;
            },
          );
        }
        active.signal.throwIfAborted();
        updateItem(queued.id, {
          state: "uploading",
          progress: { processed: 0, total: queued.file.size },
        });
        const onUploadProgress = (progress: TransferProgress) => {
          transmissionStarted = true;
          refreshNeeded = true;
          progressFor(queued.id, progress);
        };
        const extra = hostedTarget ? ([hostedTarget] as const) : ([] as const);
        const receipt = await channel.uploadFile(
          parentID,
          queued.file,
          hash,
          active.signal,
          onUploadProgress,
          wasUnconfirmed,
          ...extra,
        );
        refreshNeeded = true;
        added ||= receipt.status === "added";
        updateItem(queued.id, {
          state: receipt.status,
          progress: { processed: queued.file.size, total: queued.file.size },
        });
      } catch (cause) {
        if (cause instanceof DOMException && cause.name === "AbortError") {
          if (transmissionStarted || wasUnconfirmed) {
            updateItem(queued.id, {
              state: "unconfirmed",
              error:
                "Upload could not be confirmed. Retry this file to check whether it was added.",
            });
          } else {
            updateItem(queued.id, {
              state: "cancelled",
              error: "Cancelled before upload began.",
            });
          }
          return stop();
        }
        if (cause instanceof APIError && cause.status === 401) {
          updateItem(queued.id, {
            state: wasUnconfirmed ? "unconfirmed" : "failed",
            error: cause.message,
          });
          authFailed = true;
          onauthfailure(cause);
          return stop();
        }
        if (hosted && cause instanceof APIError && cause.code === "upload_undecided") {
          updateItem(queued.id, {
            state: "unconfirmed",
            error:
              cause.message ||
              "Upload outcome could not be confirmed. Retry this file to verify whether it was added.",
          });
          failedCause ??= cause;
          return stop();
        }
        if (hosted && isHostedVaultWideUploadRefusal(cause) && cause instanceof APIError) {
          updateItem(queued.id, {
            state: transmissionStarted || wasUnconfirmed ? "unconfirmed" : "ready",
            error: undefined,
            progress: { processed: 0, total: queued.file.size },
          });
          hostedPause = {
            code: cause.code,
            detail: cause.message,
            approvalURL:
              cause.code === "approval_required"
                ? validateApprovalURL(cause.approvalURL, hosted.browserOrigin)
                : null,
          };
          failedCause ??= cause;
          return stop();
        }
        if (
          hosted &&
          transmissionStarted &&
          cause instanceof APIError &&
          isHostedUncertainUploadOutcome(cause)
        ) {
          updateItem(queued.id, {
            state: "unconfirmed",
            error:
              cause.message ||
              "Upload outcome could not be confirmed. Retry this file to verify whether it was added.",
          });
          failedCause ??= cause;
          return stop();
        }
        if (wasUnconfirmed || (transmissionStarted && !(cause instanceof APIError))) {
          updateItem(queued.id, {
            state: "unconfirmed",
            error:
              cause instanceof APIError
                ? cause.message
                : "Upload could not be confirmed. Retry this file to check whether it was added.",
          });
          failedCause ??= cause;
          return stop();
        }
        updateItem(queued.id, {
          state: "failed",
          error: cause instanceof Error ? cause.message : String(cause),
        });
        failedCause ??= cause;
        if (cause instanceof UploadChannelError) return stop();
      }
    }

    if (small.length) await uploadSmallFiles(main, small.length, signal, work);
    if (serial.length) await work(main, queue.length);

    if (added) reportAction(session, "document_added");
    if (failedCause) reportFailure(session, "add", failedCause);
    if (controller === active) {
      remaining = 0;
      // A question about stopping has nothing left to stop.
      confirmation?.dismiss();
      if (refreshNeeded && !authFailed) {
        try {
          await oncomplete();
        } catch (cause) {
          refreshWarning =
            cause instanceof Error
              ? `Files uploaded, but the folder view could not refresh: ${cause.message}`
              : "Files uploaded, but the folder view could not refresh.";
        }
      }
      // The queue stays fixed until the folder has refreshed, so a stop reports what it left.
      controller = null;
      running = false;
    }
  }

  async function cancelApprovalRequest(): Promise<void> {
    if (!hosted || cancelingApproval) return;
    cancelingApproval = true;
    cancelError = "";
    try {
      await cancelPendingHostedUpload(session, hosted.provider, hosted.vaultID);
      hostedPause = null;
    } catch (cause) {
      if (cause instanceof APIError && cause.status === 401) {
        onauthfailure(cause);
      } else {
        cancelError =
          cause instanceof Error ? cause.message : "Could not cancel the pending upload request.";
      }
    } finally {
      cancelingApproval = false;
    }
  }

  function cancel(): void {
    controller?.abort();
  }

  function percentage(item: UploadItem): number {
    if (item.progress.total === 0) return item.state === "ready" ? 0 : 100;
    return Math.min(100, Math.round((item.progress.processed * 100) / item.progress.total));
  }

  function stateLabel(item: UploadItem): string {
    switch (item.state) {
      case "ready":
        return "Ready";
      case "hashing":
        return "Hashing";
      case "uploading":
        return "Uploading";
      case "added":
        return "Added";
      case "skipped":
        return "Already present";
      case "failed":
        return "Failed";
      case "cancelled":
        return "Cancelled";
      case "unconfirmed":
        return "Unconfirmed";
    }
  }
</script>

{#snippet uploadFooter()}
  {#if disabledReason}
    <UploadChannelNotice state={connectionState} message={disabledReason} size="md" {onreconnect} />
  {/if}
  {#if running}
    <Button
      tone="danger"
      surface="soft"
      label="Cancel upload"
      disabled={!remaining}
      onclick={cancel}
    >
      <XIcon size="14" aria-hidden="true" />
    </Button>
  {:else if items.length}
    <Button
      tone="info"
      surface="solid"
      disabled={pending === 0 || Boolean(disabledReason) || !channel}
      label={pending > 0 ? `Upload ${pending} file${pending === 1 ? "" : "s"}` : "Upload"}
      onclick={launch}
    >
      <FileUpIcon size="14" aria-hidden="true" />
    </Button>
  {/if}
{/snippet}

<DrawerShell
  title={`Upload to ${directory.path ?? directory.name}`}
  ariaLabel="Upload documents"
  closeLabel="Close upload documents"
  onclose={() => void close()}
  footer={items.length || disabledReason ? uploadFooter : undefined}
>
  <div class="tool-body">
    {#if hosted}
      <p class="hosted-upload-note">
        Uploading to <strong>{hosted.name}</strong> may ask you to approve upload access at
        <strong>{hosted.provider}</strong>, which refreshes this computer's approval for this vault.
      </p>
    {/if}
    {#if hostedPause}
      <div class="hosted-upload-pause" role="alert">
        <p class="hosted-pause-detail">{hostedPause.detail}</p>
        <div class="hosted-pause-actions">
          {#if hostedPause.code === "approval_required" && hostedPause.approvalURL}
            <a
              class="hosted-approval-link"
              href={hostedPause.approvalURL}
              target="_blank"
              rel="noopener noreferrer"
            >
              Open approval page
            </a>
          {/if}
          {#if hostedPause.code === "provider_reconfigured" && onrefreshvaults}
            <Button size="sm" surface="soft" onclick={onrefreshvaults}>Refresh vault list</Button>
          {:else if !isHostedPermanentRefusal(hostedPause.code)}
            <Button
              size="sm"
              tone="info"
              disabled={running || Boolean(disabledReason) || !channel}
              onclick={launch}
            >
              {hostedPause.code === "approval_required" ? "Check approval" : "Try again"}
            </Button>
          {/if}
          {#if hostedPause.code === "approval_required"}
            <Button
              size="sm"
              surface="soft"
              disabled={cancelingApproval}
              onclick={() => void cancelApprovalRequest()}
            >
              Cancel upload request
            </Button>
          {/if}
        </div>
      </div>
    {/if}
    {#if cancelError}
      <p class="hosted-upload-note" role="alert">{cancelError}</p>
    {/if}
    {#if refreshWarning}
      <p class="hosted-upload-note" role="status">{refreshWarning}</p>
    {/if}
    <div class="picker" class:picker-empty={items.length === 0}>
      {#if items.length > 0}
        <span>
          {items.length} file{items.length === 1 ? "" : "s"}
          <span class="tool-muted">
            · {completed} complete{#if failures > 0}
              · {failures} failed{/if}
          </span>
        </span>
      {/if}
      <div class="tool-row-actions">
        <LocalFilePicker
          disabled={running || Boolean(disabledReason)}
          initialKind={initialPicker}
          onchoose={addFiles}
        />
      </div>
    </div>

    {#if items.length > 0}
      <section class="tool-section" aria-label="Upload queue">
        <ul class="queue tool-list" aria-live="polite">
          {#each items as item (item.id)}
            <li>
              <div class="file-row">
                <div class="tool-row-main">
                  <strong title={localFilePath(item.file)}>{localFilePath(item.file)}</strong>
                  {#if item.state === "hashing" || item.state === "uploading"}
                    <span>
                      {formatBytes(item.progress.processed)} of {formatBytes(item.progress.total)}
                    </span>
                  {:else}
                    <span>{formatBytes(item.file.size)}</span>
                  {/if}
                </div>
                <div class="tool-row-actions">
                  <Chip
                    size="xs"
                    tone={item.state === "failed"
                      ? "danger"
                      : item.state === "added" || item.state === "skipped"
                        ? "success"
                        : item.state === "cancelled" || item.state === "unconfirmed"
                          ? "warning"
                          : "neutral"}
                    uppercase={false}
                  >
                    {#if item.state === "hashing" || item.state === "uploading"}
                      <Spinner size={11} />
                    {/if}
                    {stateLabel(item)}
                  </Chip>
                  {#if !running && item.state !== "added" && item.state !== "skipped"}
                    <IconButton
                      size="sm"
                      ariaLabel={`Remove ${localFilePath(item.file)} from upload`}
                      title="Remove"
                      onclick={() => removeItem(item.id)}
                    >
                      <XIcon size="14" aria-hidden="true" />
                    </IconButton>
                  {/if}
                </div>
              </div>

              {#if item.state === "hashing" || item.state === "uploading"}
                <div
                  class="progress"
                  role="progressbar"
                  aria-label={`${stateLabel(item)} ${item.file.name}`}
                  aria-valuemin="0"
                  aria-valuemax={item.progress.total}
                  aria-valuenow={item.progress.processed}
                >
                  <span style={`width: ${percentage(item)}%`}></span>
                </div>
              {:else if item.error}
                <p class="tool-error" role="alert">{item.error}</p>
              {/if}
            </li>
          {/each}
        </ul>
      </section>
    {/if}
  </div>
</DrawerShell>

<PhotoCullConfirmation bind:this={confirmation} />

<style>
  .picker {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-4);
  }

  .picker-empty {
    justify-content: center;
    min-height: 160px;
    padding: var(--space-7);
    border: 1px dashed var(--border-default);
    border-radius: var(--radius-lg);
  }

  .queue > li {
    display: grid;
    grid-template-columns: minmax(0, 1fr);
    gap: var(--space-3);
  }

  .file-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-5);
    min-width: 0;
  }

  .progress {
    width: 100%;
    height: 4px;
    overflow: hidden;
    border-radius: 999px;
    background: var(--bg-inset);
  }

  .progress > span {
    display: block;
    height: 100%;
    border-radius: inherit;
    background: var(--accent-blue);
    transition: width 100ms linear;
  }

  .hosted-upload-note {
    margin: 0;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    line-height: 1.45;
  }

  .hosted-upload-pause {
    display: grid;
    gap: var(--space-3);
    padding: var(--space-4);
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-inset);
  }

  .hosted-pause-detail {
    margin: 0;
    color: var(--text-primary);
    font-size: var(--font-size-sm);
    line-height: 1.45;
  }

  .hosted-pause-actions {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-2);
  }

  .hosted-approval-link {
    display: inline-flex;
    align-items: center;
    min-height: 28px;
    padding: 0 var(--space-3);
    border-radius: var(--radius-md);
    background: var(--accent-blue);
    color: var(--bg-surface);
    font-size: var(--font-size-xs);
    font-weight: var(--font-weight-medium);
    text-decoration: none;
  }

  .hosted-approval-link:hover {
    background: color-mix(in srgb, var(--accent-blue) 85%, black);
  }
</style>
