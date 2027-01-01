<script lang="ts">
  import UploadChannelNotice from "./UploadChannelNotice.svelte";
  import type { UploadConnectionState } from "./uploadReconnect.js";
  import { onMount, onDestroy } from "svelte";
  import MailIcon from "@lucide/svelte/icons/mail";
  import { Button, Chip, SelectDropdown, Spinner } from "@kenn-io/kit-ui";
  import DrawerShell from "./DrawerShell.svelte";
  import FileChooser from "./FileChooser.svelte";
  import PhotoCullConfirmation from "./PhotoCullConfirmation.svelte";
  import "./toolForm.css";
  import { APIError } from "./api-transport.js";
  import { randomUUID } from "./crypto.js";
  import {
    abortMailboxContainer,
    listMailboxJobs,
    listUnfinishedMailboxContainers,
    type MailboxContainer as UnfinishedUpload,
    type Node,
  } from "./generated/docbank.js";
  import { formatBytes, formatDate } from "./format.js";
  import {
    mailboxJSON,
    uploadMailboxArchive,
    type MailboxChannel,
    type MailboxContainer,
    type MailboxJob,
    type MailboxOccurrence,
    type MailboxPreview,
  } from "./mailbox.js";

  interface Props {
    session: string;
    disabledReason?: string;
    connectionState?: UploadConnectionState;
    onreconnect?: () => void;
    channel: MailboxChannel;
    directory: Node;
    onclose: () => void;
    oncomplete: () => void | Promise<void>;
    onauthfailure: (cause: unknown) => void;
    onexport?: (collectionID: string, total: number) => void;
  }
  let {
    session,
    channel,
    directory,
    onclose,
    oncomplete,
    onauthfailure,
    onexport,
    disabledReason = "",
    connectionState = "fatal",
    onreconnect = () => {},
  }: Props = $props();
  let file = $state<File | null>(null),
    dialect = $state("mboxrd"),
    busy = $state(false),
    error = $state(""),
    refreshError = $state(""),
    stage = $state("");
  let processed = $state(0),
    total = $state(0),
    containerID = $state("");
  let jobID = "";
  let confirmation = $state<PhotoCullConfirmation>();
  let container = $state<MailboxContainer | null>(null),
    preview = $state<MailboxPreview | null>(null),
    job = $state<MailboxJob | null>(null),
    prior = $state<MailboxJob[]>([]),
    unfinished = $state<UnfinishedUpload[]>([]),
    rejected = $state<MailboxOccurrence[]>([]),
    rejectedLoading = $state(false),
    rejectedHasMore = $state(false),
    rejectedError = $state("");
  let controller: AbortController | null = null;
  let rejectedController: AbortController | null = null;
  let rejectedJobID = "";
  let lastRejectedCount = 0;
  const rejectedPageSize = 20;
  const lifecycle = new AbortController();
  let refreshing = false;
  onMount(() => {
    void refreshJobs();
    void refreshUnfinished();
  });
  const active = $derived(
    [job, ...prior].some((item) => item && ["running", "queued"].includes(item.state)),
  );
  // The server names upload IDs for the command line; here the list identifies them.
  const shownError = $derived(
    unfinished.length && /unfinished uploads:/.test(error)
      ? "Finish or discard an unfinished upload below, then try again."
      : error,
  );
  $effect(() => {
    if (!active) return;
    const timer = setInterval(() => void refreshJobs(), 1000);
    return () => clearInterval(timer);
  });
  $effect(() => {
    const currentID = job?.id ?? "";
    const rejectedCount = job?.rejected ?? 0;
    if (currentID !== rejectedJobID) {
      rejectedJobID = currentID;
      lastRejectedCount = rejectedCount;
      rejectedController?.abort();
      rejectedController = null;
      rejected = [];
      rejectedHasMore = false;
      rejectedError = "";
      rejectedLoading = false;
      if (currentID && rejectedCount > 0) void loadRejected(currentID, false);
      return;
    }
    if (rejectedCount === lastRejectedCount) return;
    lastRejectedCount = rejectedCount;
    if (!currentID || rejectedCount <= 0) {
      rejectedController?.abort();
      rejectedController = null;
      rejected = [];
      rejectedHasMore = false;
      rejectedError = "";
      rejectedLoading = false;
      return;
    }
    if (rejected.length === 0) {
      void loadRejected(currentID, false);
    } else if (rejected.length < rejectedPageSize) {
      void loadRejected(currentID, true);
    } else {
      rejectedHasMore = rejected.length < rejectedCount;
    }
  });
  onDestroy(() => {
    controller?.abort();
    rejectedController?.abort();
    lifecycle.abort();
  });
  async function loadRejected(targetJobID: string, append: boolean): Promise<void> {
    rejectedController?.abort();
    const request = new AbortController();
    rejectedController = request;
    rejectedLoading = true;
    rejectedError = "";
    try {
      const after = append && rejected.length ? rejected[rejected.length - 1]!.ordinal : 0;
      const query = new URLSearchParams({
        outcome: "rejected",
        limit: String(rejectedPageSize),
      });
      if (after > 0) query.set("after", String(after));
      const page = await mailboxJSON<MailboxOccurrence[]>(
        session,
        `/jobs/${encodeURIComponent(targetJobID)}/occurrences?${query.toString()}`,
        undefined,
        request.signal,
      );
      if (lifecycle.signal.aborted || request.signal.aborted || job?.id !== targetJobID) return;
      const next = append
        ? [...rejected, ...page.filter((item) => !rejected.some((r) => r.ordinal === item.ordinal))]
        : page;
      rejected = next;
      rejectedHasMore = page.length > 0 && next.length < (job?.rejected ?? 0);
    } catch (cause) {
      if (cause instanceof DOMException && cause.name === "AbortError") return;
      if (lifecycle.signal.aborted || request.signal.aborted || job?.id !== targetJobID) return;
      rejectedError = cause instanceof Error ? cause.message : String(cause);
      if (cause instanceof APIError && cause.status === 401) onauthfailure(cause);
    } finally {
      if (rejectedController === request) {
        rejectedController = null;
        rejectedLoading = false;
      }
    }
  }
  // A failed status read is cleared by the next good one; errors from actions stay.
  function fail(cause: unknown, fromRefresh = false): void {
    if (cause instanceof DOMException && cause.name === "AbortError") return;
    const message = cause instanceof Error ? cause.message : String(cause);
    if (fromRefresh) refreshError = message;
    else error = message;
    if (cause instanceof APIError && cause.status === 401) onauthfailure(cause);
  }
  async function refreshJobs(): Promise<void> {
    if (refreshing || lifecycle.signal.aborted) return;
    refreshing = true;
    try {
      const items = await mailboxJSON<MailboxJob[]>(
        session,
        "/jobs?limit=20",
        undefined,
        lifecycle.signal,
      );
      if (lifecycle.signal.aborted) return;
      prior = items.toSorted((a, b) => b.started_at.localeCompare(a.started_at));
      if (job) {
        const previous = job.state;
        job =
          items.find((item) => item.id === job?.id) ??
          (await mailboxJSON<MailboxJob>(
            session,
            `/jobs/${encodeURIComponent(job.id)}`,
            undefined,
            lifecycle.signal,
          ));
        if (["running", "queued"].includes(previous) && !["running", "queued"].includes(job.state))
          await oncomplete();
      } else if (!file && prior.length) job = prior[0];
      refreshError = "";
    } catch (cause) {
      fail(cause, true);
    } finally {
      refreshing = false;
    }
  }
  async function refreshUnfinished(): Promise<void> {
    try {
      const items = await listUnfinishedMailboxContainers({ session, signal: lifecycle.signal });
      if (!lifecycle.signal.aborted) unfinished = items;
    } catch {
      // Keep the last list, and any error from the user's own action.
    }
  }
  function uploadedBytes(item: UnfinishedUpload): number {
    return item.chunks.reduce((sum, chunk) => sum + chunk.size, 0);
  }
  async function deleteUpload(id: string): Promise<void> {
    await abortMailboxContainer(id, { session }).catch((cause: unknown) => {
      // Already gone, or a canceled create request never reached the server.
      if (!(cause instanceof APIError && cause.status === 404)) throw cause;
    });
  }
  async function discard(row: UnfinishedUpload): Promise<void> {
    error = "";
    try {
      // The row may be stale: its ID can be discarded elsewhere and reused for another file.
      const items = await listUnfinishedMailboxContainers({ session });
      if (
        items.some(
          (item) =>
            item.id === row.id && item.sha256 === row.sha256 && item.created_at === row.created_at,
        )
      )
        await deleteUpload(row.id);
    } catch (cause) {
      fail(cause);
    }
    await refreshUnfinished();
  }
  function choose(event: Event): void {
    file = (event.currentTarget as HTMLInputElement).files?.[0] ?? null;
    container = null;
    preview = null;
    containerID = "";
    jobID = "";
    job = null;
    error = "";
    refreshError = "";
  }
  async function upload(): Promise<void> {
    if (!file || busy || disabledReason) return;
    busy = true;
    error = "";
    controller = new AbortController();
    try {
      container = await uploadMailboxArchive(
        session,
        channel,
        file,
        containerID,
        controller.signal,
        (label, p) => {
          stage = label;
          processed = p.processed;
          total = p.total;
        },
        (id) => {
          containerID = id;
        },
      );
      stage = "Previewing messages";
      preview = await mailboxJSON<MailboxPreview>(
        session,
        `/containers/${encodeURIComponent(container.id)}/preview`,
        { dialect },
        controller.signal,
      );
      stage = "Source verified";
      void refreshUnfinished();
    } catch (cause) {
      fail(cause);
      // A canceled upload is reloaded by cancel(), after its DELETE.
      if (!(cause instanceof DOMException && cause.name === "AbortError")) void refreshUnfinished();
    } finally {
      busy = false;
      controller = null;
    }
  }
  // An earlier import whose messages, added or still to come, starting this one would copy again.
  async function earlierImport(sha256: string) {
    for (let after: string | undefined; ;) {
      const items = await listMailboxJobs(
        { after, limit: 20 },
        { session, signal: lifecycle.signal },
      );
      const match = items.find(
        (item) =>
          item.id !== jobID &&
          (["queued", "running"].includes(item.state) || item.imported > 0) &&
          item.container_sha256 === sha256 &&
          item.settings.dialect === dialect &&
          item.settings.destination_id === directory.id,
      );
      if (match || items.length < 20) return match;
      after = items[items.length - 1]!.id;
    }
  }
  function repeatWarning(earlier: { state: string; started_at: string }) {
    const date = formatDate(earlier.started_at);
    const found = ["queued", "running"].includes(earlier.state)
      ? `An import of this mailbox into this folder from ${date} is still ${earlier.state}.`
      : `An import on ${date} already added messages from this mailbox to this folder.`;
    return `${found} Importing the mailbox again adds another copy of its messages and attachments.`;
  }
  async function start(): Promise<void> {
    if (!container || !preview || busy) return;
    busy = true;
    error = "";
    try {
      const earlier = await earlierImport(container.sha256);
      if (earlier) {
        // Nothing is running while the question is open.
        busy = false;
        const again = await confirmation?.confirm(
          "Import this mailbox again?",
          "Import again",
          repeatWarning(earlier),
        );
        if (!again) return;
        busy = true;
      }
      if (!jobID) jobID = randomUUID();
      job = await mailboxJSON<MailboxJob>(
        session,
        "/jobs",
        {
          id: jobID,
          container_id: container.id,
          container_sha256: container.sha256,
          settings: { dialect, destination_id: directory.id, label_tags: {} },
        },
        lifecycle.signal,
      );
      preview = null;
      await refreshJobs();
    } catch (cause) {
      fail(cause);
    } finally {
      busy = false;
    }
  }
  async function resume(continuation: boolean): Promise<void> {
    if (!job) return;
    try {
      job = await mailboxJSON<MailboxJob>(
        session,
        `/jobs/${encodeURIComponent(job.id)}/resume`,
        {
          request: {
            id: job.id,
            container_id: job.container_id,
            container_sha256: job.container_sha256,
            settings: job.settings,
          },
          continuation,
        },
        lifecycle.signal,
      );
    } catch (cause) {
      fail(cause);
    }
  }
  async function cancel(): Promise<void> {
    controller?.abort();
    try {
      if (job) {
        await mailboxJSON(
          session,
          `/jobs/${encodeURIComponent(job.id)}/cancel`,
          {},
          lifecycle.signal,
        );
        await refreshJobs();
      } else {
        if (containerID && !container) {
          await deleteUpload(containerID);
          containerID = "";
          stage = "Upload canceled";
        }
        await refreshUnfinished();
      }
    } catch (cause) {
      fail(cause);
      await refreshUnfinished();
    }
  }
</script>

{#snippet channelFooter()}
  <UploadChannelNotice state={connectionState} message={disabledReason} size="md" {onreconnect} />
{/snippet}

<DrawerShell
  title={`Import mailbox to ${directory.path ?? "current folder"}`}
  ariaLabel="Import mailbox archive"
  closeLabel="Close mailbox import"
  {onclose}
  footer={disabledReason ? channelFooter : undefined}
>
  <div class="tool-body">
    <section class="tool-section" aria-label="Mailbox source">
      <div class="tool-grid">
        <div class="tool-field tool-span-4">
          <span class="tool-label">Archive</span>
          <FileChooser
            accept=".mbox,.zip"
            label="Choose MBOX or Takeout ZIP"
            {file}
            disabled={busy || Boolean(disabledReason)}
            icon={MailIcon}
            onchange={choose}
          />
        </div>
        <div class="tool-field tool-span-2">
          <span class="tool-label">Format</span>
          <SelectDropdown
            title="Mailbox interpretation"
            value={dialect}
            options={[
              { value: "mboxrd", label: "mboxrd" },
              { value: "mboxo", label: "mboxo" },
            ]}
            disabled={busy || Boolean(container)}
            onchange={(value) => {
              dialect = value;
              preview = null;
            }}
          />
        </div>
      </div>
      {#if error || refreshError}
        <p role="alert" class="tool-error">
          {shownError || refreshError}
        </p>
      {/if}
      {#if busy}
        <progress aria-label="Mailbox source upload" value={processed} max={total || 1}></progress>
      {/if}
      {#if !job && !(preview && container)}
        <div class="tool-actions">
          {#if busy}
            <span class="tool-muted" aria-live="polite">
              <Spinner size={14} />
              {stage} · {formatBytes(processed)} of {formatBytes(total)}
            </span><Button onclick={() => void cancel()}>Cancel upload</Button>
          {/if}
          <Button
            tone="info"
            surface="solid"
            disabled={busy || !file || Boolean(disabledReason)}
            onclick={() => void upload()}
          >
            {container ? "Refresh preview" : "Upload and preview"}
          </Button>
        </div>
      {/if}
    </section>
    {#if preview && container && !job}
      <section class="tool-section" aria-label="Import preview">
        <div class="tool-heading">
          <h3>Source verified</h3>
          <span class="tool-muted">
            {preview.entry_count}
            {preview.entry_count === 1 ? "mailbox file" : "mailbox files"} · {preview.dialect}
          </span>
        </div>
        {#if preview.samples.some((sample) => sample.rejection)}
          <p class="tool-error">
            Some messages exceed the import limits and will be reported as rejected.
          </p>
        {/if}
        <div class="tool-actions">
          <Button disabled={busy || Boolean(disabledReason)} onclick={() => void upload()}>
            Refresh preview
          </Button>
          <Button tone="info" surface="solid" disabled={busy} onclick={() => void start()}>
            Import messages
          </Button>
        </div>
      </section>
    {/if}
    {#if job}
      <section class="tool-section" aria-label="Import report">
        <div class="tool-heading">
          <h3>{job.state === "complete" ? "Import complete" : "Mailbox import"}</h3>
          <Chip
            size="xs"
            tone={job.state === "complete" ? "success" : job.state === "failed" ? "danger" : "info"}
          >
            {job.state}
          </Chip>
        </div>
        <dl class="tool-stats" aria-live="polite">
          <div>
            <dt>Imported</dt>
            <dd>{job.imported}</dd>
          </div>
          <div>
            <dt>Rejected</dt>
            <dd>{job.rejected}</dd>
          </div>
          <div>
            <dt>Pending</dt>
            <dd>{job.pending ?? 0}</dd>
          </div>
          <div>
            <dt>Canceled</dt>
            <dd>{job.canceled ?? 0}</dd>
          </div>
        </dl>
        {#if !job.scanned_tail}<p class="tool-muted">Unscanned messages remain.</p>{/if}
        {#if job.reason}<p>{job.reason}</p>{/if}
        {#if job.rejected > 0}
          <div class="rejected-messages" role="region" aria-labelledby="mailbox-rejected-heading">
            <div class="tool-heading">
              <h4 id="mailbox-rejected-heading">Rejected messages</h4>
              {#if rejectedLoading && rejected.length === 0}
                <span class="tool-muted"><Spinner size={12} /></span>
              {/if}
            </div>
            {#if rejectedError}
              <p role="alert" class="tool-error">{rejectedError}</p>
              {#if !rejectedHasMore}
                <div class="tool-actions tool-actions--start">
                  <Button
                    size="sm"
                    disabled={rejectedLoading}
                    onclick={() => job && void loadRejected(job.id, rejected.length > 0)}
                  >
                    Retry
                  </Button>
                </div>
              {/if}
            {/if}
            {#if rejected.length > 0}
              <ul class="tool-list">
                {#each rejected as item (item.ordinal)}
                  {@const meta = [item.from, item.date].filter(Boolean).join(" · ")}
                  <li>
                    <span class="tool-row-main">
                      <strong>{item.subject || "(No subject)"}</strong>
                      <span>{meta || `Message #${item.location.sequence}`}</span>
                      <small class="tool-row-wrap">{item.reason}</small>
                    </span>
                  </li>
                {/each}
              </ul>
            {/if}
            {#if rejectedHasMore}
              <div class="tool-actions tool-actions--start">
                <Button
                  size="sm"
                  disabled={rejectedLoading}
                  onclick={() => job && void loadRejected(job.id, true)}
                >
                  Show more
                </Button>
              </div>
            {/if}
          </div>
        {/if}
        <p class="tool-muted">Import {job.id}</p>
        <div class="tool-actions">
          {#if ["queued", "running"].includes(job.state)}
            <Button onclick={() => void cancel()}>Cancel import</Button>
          {/if}
          {#if job.state === "complete" && job.imported > 0 && onexport}
            <Button onclick={() => onexport?.(job!.collection_id, job!.imported)}>
              Export these messages
            </Button>
          {/if}
          {#if job.state === "partial" && !job.scanned_tail}
            <Button tone="info" surface="solid" onclick={() => void resume(true)}>
              Continue import
            </Button>
          {/if}
          {#if ["failed", "canceled"].includes(job.state) && !job.scanned_tail}
            <Button tone="info" surface="solid" onclick={() => void resume(false)}>
              Resume import
            </Button>
          {/if}
        </div>
      </section>
    {/if}
    {#if unfinished.length && !busy}
      <section class="tool-section" aria-labelledby="mailbox-unfinished-heading">
        <h3 id="mailbox-unfinished-heading">Unfinished uploads</h3>
        <p class="tool-muted">Choose the same file again to finish its upload.</p>
        <ul class="tool-list">
          {#each unfinished as item (item.id)}
            {@const size = `${formatBytes(uploadedBytes(item))} of ${formatBytes(item.size)}`}
            {@const source = item.sha256.slice(0, 8)}
            <li>
              <span class="tool-row-main">
                <strong>{item.format.toUpperCase()} · {source}</strong>
                <span>{size}</span>
                <small>Started {formatDate(item.created_at)}</small>
              </span>
              <div class="tool-row-actions">
                <Button
                  size="sm"
                  ariaLabel={`Discard upload ${source}, ${size}, started ${formatDate(item.created_at)}`}
                  disabled={Boolean(disabledReason)}
                  onclick={() => void discard(item)}
                >
                  Discard
                </Button>
              </div>
            </li>
          {/each}
        </ul>
      </section>
    {/if}
    {#if prior.length > 1}
      <section class="tool-section" aria-labelledby="mailbox-prior-heading">
        <h3 id="mailbox-prior-heading">Earlier imports</h3>
        <ul class="tool-list">
          {#each prior as item (item.id)}
            <li>
              <span class="tool-row-main"><span>{item.id}</span></span>
              <div class="tool-row-actions">
                <Chip size="xs" tone="neutral">{item.state}</Chip>
                <Button
                  size="sm"
                  disabled={job?.id === item.id}
                  onclick={() => {
                    job = item;
                  }}
                >
                  Show
                </Button>
              </div>
            </li>
          {/each}
        </ul>
      </section>
    {/if}
  </div>
</DrawerShell>

<PhotoCullConfirmation bind:this={confirmation} />

<style>
  progress {
    width: 100%;
    height: 4px;
  }

  .rejected-messages {
    display: grid;
    align-content: start;
    gap: var(--space-3);
    min-width: 0;
  }

  .rejected-messages h4 {
    margin: 0;
    color: var(--text-primary);
    font-size: var(--font-size-sm);
    font-weight: var(--font-weight-semibold, 600);
  }
</style>
