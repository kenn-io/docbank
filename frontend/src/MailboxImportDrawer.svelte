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
    unfinished = $state<UnfinishedUpload[]>([]);
  let controller: AbortController | null = null;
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
  onDestroy(() => {
    controller?.abort();
    lifecycle.abort();
  });
  function fail(cause: unknown): void {
    if (cause instanceof DOMException && cause.name === "AbortError") return;
    error = cause instanceof Error ? cause.message : String(cause);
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
    } catch (cause) {
      fail(cause);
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
  // An earlier import whose messages starting this one would copy again, if any.
  async function earlierImport(sha256: string) {
    for (let after: string | undefined; ;) {
      const items = await listMailboxJobs(
        { after, limit: 20 },
        { session, signal: lifecycle.signal },
      );
      const match = items.find(
        (item) =>
          // A queued or running import has yet to add its messages.
          (["queued", "running"].includes(item.state) || item.imported > 0) &&
          item.container_sha256 === sha256 &&
          item.settings.dialect === dialect &&
          item.settings.destination_id === directory.id,
      );
      if (match || items.length < 20) return match;
      after = items[items.length - 1]!.id;
    }
  }
  function repeatWarning(earlier: { state: string; scanned_tail: boolean; started_at: string }) {
    const date = formatDate(earlier.started_at);
    const another = "another copy of its messages and attachments.";
    if (["queued", "running"].includes(earlier.state))
      return `An import of this mailbox into this folder from ${date} is still ${earlier.state}. To follow it, select Cancel, then reopen Import mailbox. Importing the mailbox again adds ${another}`;
    const finish = earlier.scanned_tail
      ? ""
      : ` That import didn't finish. To finish it, select Cancel, reopen Import mailbox, then select ${earlier.state === "partial" ? "Continue import" : "Resume import"}.`;
    return `An import on ${date} already added messages from this mailbox to this folder.${finish} Importing the mailbox again adds ${another}`;
  }
  async function start(): Promise<void> {
    if (!container || !preview || busy) return;
    busy = true;
    error = "";
    try {
      // A job ID means this import was already sent, so sending it again is a retry.
      const earlier = jobID ? undefined : await earlierImport(container.sha256);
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
      {#if error}<p role="alert" class="tool-error">{shownError}</p>{/if}
      {#if busy}
        <progress aria-label="Mailbox source upload" value={processed} max={total || 1}></progress>
      {/if}
      {#if !job && !(preview && container)}
        <div class="tool-actions">
          {#if busy}<span class="tool-muted" aria-live="polite"
              ><Spinner size={14} />
              {stage} · {formatBytes(processed)} of {formatBytes(total)}</span
            ><Button onclick={() => void cancel()}>Cancel upload</Button>{/if}
          <Button
            tone="info"
            surface="solid"
            disabled={busy || !file || Boolean(disabledReason)}
            onclick={() => void upload()}
            >{container ? "Refresh preview" : "Upload and preview"}</Button
          >
        </div>
      {/if}
    </section>
    {#if preview && container && !job}
      <section class="tool-section" aria-label="Import preview">
        <div class="tool-heading">
          <h3>Source verified</h3>
          <span class="tool-muted"
            >{preview.entry_count}
            {preview.entry_count === 1 ? "mailbox file" : "mailbox files"} · {preview.dialect}</span
          >
        </div>
        {#if preview.samples.some((sample) => sample.rejection)}<p class="tool-error">
            Some messages exceed the import limits and will be reported as rejected.
          </p>{/if}
        <div class="tool-actions">
          <Button disabled={busy || Boolean(disabledReason)} onclick={() => void upload()}
            >Refresh preview</Button
          >
          <Button tone="info" surface="solid" disabled={busy} onclick={() => void start()}
            >Import messages</Button
          >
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
            >{job.state}</Chip
          >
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
        <p class="tool-muted">Import {job.id}</p>
        <div class="tool-actions">
          {#if ["queued", "running"].includes(job.state)}<Button onclick={() => void cancel()}
              >Cancel import</Button
            >{/if}
          {#if job.state === "complete" && job.imported > 0 && onexport}<Button
              onclick={() => onexport?.(job!.collection_id, job!.imported)}
              >Export these messages</Button
            >{/if}
          {#if job.state === "partial" && !job.scanned_tail}<Button
              tone="info"
              surface="solid"
              onclick={() => void resume(true)}>Continue import</Button
            >{/if}
          {#if ["failed", "canceled"].includes(job.state) && !job.scanned_tail}<Button
              tone="info"
              surface="solid"
              onclick={() => void resume(false)}>Resume import</Button
            >{/if}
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
                  onclick={() => void discard(item)}>Discard</Button
                >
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
                  }}>Show</Button
                >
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
</style>
