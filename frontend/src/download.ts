import { webURL } from "./web-path.js";
import * as generated from "./generated/docbank.js";
import { type ContentVersion, type Node } from "./generated/docbank.js";
import { APIError, sessionResponse } from "./api-transport.js";
import { sha256 } from "@noble/hashes/sha2.js";
import { bytesToHex } from "@noble/hashes/utils.js";
import type { HostedVaultTarget } from "./hostedVault.js";
import type { SelectedSource } from "./selectedSource.js";
import { validatePDFReceipt, type EmailPDFReceipt } from "./email-pdf.js";

export interface DownloadProgress {
  received: number;
  total: number;
}

/** One entry of a stored ZIP version, as named by the archive listing. */
export interface ZIPEntryAuthority {
  path: string;
  size: number;
}

export interface PreparedDownload {
  url: string;
  name: string;
  versionID: string;
  blobHash: string;
  size: number;
}

interface DownloadEvent {
  phase?: string;
  received?: number;
  total?: number;
  url?: string;
  name?: string;
  version_id?: string;
  blob_hash?: string;
  code?: string;
  detail?: string;
}

interface DownloadAuthority {
  hosted?: HostedVaultTarget;
  PDFProfile?: string;
  PDFAttachment?: string;
  entry?: ZIPEntryAuthority;
  nodeID: number;
  revision: number;
  name?: string;
  versionID: string;
  blobHash: string;
  size: number;
}

export type DownloadPurpose = "native" | "preview";
// An archive entry's preview also reports the SHA-256 its bytes were checked against.
export type VerifiedPreview = (
  | { kind: "text"; text: string; mediaType: string }
  | { kind: "image" | "pdf"; url: string; mediaType: string }
) & { sha256?: string };

const previewTextMaxBytes = 16 * 1024 * 1024;
const previewImageMaxBytes = 32 * 1024 * 1024;
const previewPDFMaxBytes = 64 * 1024 * 1024;
// The daemon reads at most 4 KiB of preparation request, and the entry path is most of it.
const zipEntryPathMaxBytes = 3 * 1024;
const entryHint = "Fetch it through the HTTP API to read and cite it.";

export async function prepareEmailPDFDownload(
  session: string,
  node: Node,
  version: ContentVersion,
  receipt: EmailPDFReceipt,
  signal: AbortSignal,
  onprogress: (progress: DownloadProgress) => void,
): Promise<PreparedDownload> {
  validatePDFReceipt(receipt, version.id);
  if (
    receipt.source.node_id !== node.id ||
    version.node_id !== node.id ||
    receipt.source.sha256 !== version.blob_hash ||
    receipt.source.size !== version.size
  )
    throw new Error("The PDF source disagrees with the selected email.");
  return prepareDownload(
    session,
    {
      nodeID: node.id,
      revision: node.revision,
      name: "message.pdf",
      versionID: version.id,
      blobHash: receipt.output.pdf_sha256,
      size: receipt.output.pdf_size,
      PDFProfile: receipt.profile_fingerprint,
      PDFAttachment: receipt.attachment_id,
    },
    signal,
    onprogress,
    "native",
  );
}

export async function prepareCurrentDownload(
  session: string,
  node: Node,
  signal: AbortSignal,
  onprogress: (progress: DownloadProgress) => void,
  hosted?: HostedVaultTarget,
): Promise<PreparedDownload> {
  if (
    node.kind !== "file" ||
    !node.current_version_id ||
    !node.blob_hash ||
    node.revision < 1 ||
    node.size < 0
  ) {
    throw new Error("The selected document does not have complete download authority.");
  }
  return prepareDownload(
    session,
    {
      hosted,
      nodeID: node.id,
      revision: node.revision,
      name: node.name,
      versionID: node.current_version_id,
      blobHash: node.blob_hash,
      size: node.size,
    },
    signal,
    onprogress,
    "native",
  );
}

export async function prepareVersionDownload(
  session: string,
  node: Node,
  version: ContentVersion,
  signal: AbortSignal,
  onprogress: (progress: DownloadProgress) => void,
  hosted?: HostedVaultTarget,
): Promise<PreparedDownload> {
  if (
    node.kind !== "file" ||
    node.revision < 1 ||
    version.node_id !== node.id ||
    !version.id ||
    !version.blob_hash ||
    version.size < 0
  ) {
    throw new Error("The selected version does not have complete download authority.");
  }
  return prepareDownload(
    session,
    {
      hosted,
      nodeID: node.id,
      revision: node.revision,
      name: node.name,
      versionID: version.id,
      blobHash: version.blob_hash,
      size: version.size,
    },
    signal,
    onprogress,
    "native",
  );
}

export async function prepareExactDownload(
  session: string,
  source: SelectedSource,
  authorizationRevision: number,
  purpose: DownloadPurpose,
  signal: AbortSignal,
  onprogress: (progress: DownloadProgress) => void,
  hosted?: HostedVaultTarget,
  entry?: ZIPEntryAuthority,
): Promise<PreparedDownload> {
  if (
    source.nodeID < 1 ||
    authorizationRevision < 1 ||
    !source.versionID ||
    !/^[0-9a-f]{64}$/.test(source.blobHash) ||
    source.size < 0 ||
    !Number.isSafeInteger(source.size)
  ) {
    throw new Error("The selected source does not have complete download authority.");
  }
  if (entry) {
    if (
      purpose !== "preview" ||
      hosted ||
      !entry.path ||
      !Number.isSafeInteger(entry.size) ||
      entry.size < 0
    )
      throw new Error("The selected archive entry does not have complete preview authority.");
    if (new TextEncoder().encode(JSON.stringify(entry.path)).length > zipEntryPathMaxBytes)
      throw new Error(`This entry's path is too long to open in the browser. ${entryHint}`);
  }
  return prepareDownload(
    session,
    {
      hosted,
      entry,
      nodeID: source.nodeID,
      revision: authorizationRevision,
      versionID: source.versionID,
      blobHash: source.blobHash,
      size: source.size,
    },
    signal,
    onprogress,
    purpose,
  );
}

async function prepareDownload(
  session: string,
  authority: DownloadAuthority,
  signal: AbortSignal,
  onprogress: (progress: DownloadProgress) => void,
  purpose: DownloadPurpose,
): Promise<PreparedDownload> {
  const response = await generated.prepareWebDownload(
    {
      ...(authority.hosted
        ? {
            provider: authority.hosted.provider,
            vault_id: authority.hosted.vaultID,
            ...(authority.hosted.configRevision
              ? { config_revision: authority.hosted.configRevision }
              : {}),
          }
        : {}),
      node_id: authority.nodeID,
      revision: authority.revision,
      version_id: authority.versionID,
      blob_hash: authority.blobHash,
      size: authority.size,
      email_pdf_profile: authority.PDFProfile,
      email_pdf_attachment: authority.PDFAttachment,
      ...(authority.entry ? { zip_entry: authority.entry.path } : {}),
      ...(purpose === "preview" ? { purpose: "preview" } : {}),
    },
    { session, signal, headers: { Accept: "application/x-ndjson" } },
  );
  if (!response.body) throw new Error("The download response did not contain a progress stream.");

  const reader = response.body.getReader();
  const decoder = new TextDecoder();
  let buffered = "";
  let received = 0;
  let ready: PreparedDownload | undefined;

  try {
    while (true) {
      const result = await reader.read();
      buffered += decoder.decode(result.value, { stream: !result.done });
      if (buffered.length > 64 * 1024) {
        throw new Error("The download progress response was unexpectedly large.");
      }
      const lines = buffered.split("\n");
      buffered = lines.pop() ?? "";
      for (const line of lines) {
        if (!line.trim()) continue;
        if (ready) throw new Error("The download response continued after publication.");
        const event = JSON.parse(line) as DownloadEvent;
        if (event.phase === "error") {
          const message = event.detail || "Docbank could not verify this document.";
          if (event.code) throw new APIError(message, 502, event.code);
          throw new Error(message);
        }
        if (event.phase === "progress") {
          const progress = validateProgress(
            event,
            authority.entry?.size ?? authority.size,
            received,
          );
          received = progress.received;
          onprogress(progress);
          continue;
        }
        if (event.phase === "ready") {
          ready = validateReady(event, authority);
          onprogress({ received: ready.size, total: ready.size });
          continue;
        }
        throw new Error("The download response contained an unknown progress event.");
      }
      if (result.done) break;
    }
    if (buffered.trim()) {
      const event = JSON.parse(buffered) as DownloadEvent;
      if (event.phase !== "ready" || ready) {
        throw new Error("The download response ended with an invalid progress event.");
      }
      ready = validateReady(event, authority);
      onprogress({ received: ready.size, total: ready.size });
    }
  } catch (cause) {
    await reader.cancel().catch(() => undefined);
    if (ready) await cancelPreparedDownload(session, ready).catch(() => undefined);
    throw cause;
  }
  if (!ready) throw new Error("The download ended before Docbank published verified bytes.");
  if (signal.aborted) {
    await cancelPreparedDownload(session, ready).catch(() => undefined);
    signal.throwIfAborted();
  }
  return ready;
}

export async function cancelPreparedDownload(
  session: string,
  download: PreparedDownload,
): Promise<void> {
  const prefix = "/api/daemon/web-download/file?ticket=";
  if (!download.url.startsWith(prefix)) return;
  const ticket = download.url.slice(prefix.length);
  if (!ticket || ticket.includes("&")) return;
  await generated.cancelWebDownload({ ticket }, { session });
}

export async function readVerifiedPreview(
  session: string,
  source: SelectedSource,
  authorizationRevision: number,
  signal: AbortSignal,
  onprogress: (progress: DownloadProgress) => void,
  hosted?: HostedVaultTarget,
  entry?: ZIPEntryAuthority,
): Promise<VerifiedPreview> {
  // An entry's type is known only from the staged file, so it is judged on arrival.
  let eligibility = entry ? undefined : previewEligibility(source.mimeType, source.size);
  const size = entry?.size ?? source.size;
  let prepared: PreparedDownload | undefined;
  try {
    prepared = await prepareExactDownload(
      session,
      source,
      authorizationRevision,
      "preview",
      signal,
      onprogress,
      hosted,
      entry,
    );
    const response = await sessionResponse<Response>(prepared.url, {
      session,
      headers: { Accept: entry ? "*/*" : source.mimeType || "application/octet-stream" },
      signal,
    });
    if (!eligibility) {
      try {
        eligibility = previewEligibility(response.headers.get("Content-Type") ?? "", size);
      } catch {
        throw new Error(`This entry can't be previewed in the browser. ${entryHint}`);
      }
    }
    // The ticket's hash is the entry's own, announced by the daemon once it had checked the archive.
    const expected = { versionID: source.versionID, blobHash: prepared.blobHash, size };
    validatePreviewHeaders(response.headers, entry ? expected : source, eligibility.mediaType);
    const bytes = await readExactBody(response, size, signal);
    const computedHash = bytesToHex(sha256(bytes));
    if (
      computedHash !== (entry ? prepared.blobHash : source.blobHash) ||
      !digestHeaderMatches(response.headers, computedHash)
    ) {
      throw new Error("The received preview disagreed with the selected document.");
    }
    const verified = entry ? { sha256: computedHash } : {};
    if (eligibility.kind === "text") {
      let text: string;
      try {
        text = new TextDecoder("utf-8", { fatal: true }).decode(bytes);
      } catch {
        throw new Error("The selected text preview is not valid UTF-8.");
      }
      return { kind: "text", text, mediaType: eligibility.mediaType, ...verified };
    }
    const url = URL.createObjectURL(
      new Blob([Uint8Array.from(bytes).buffer], {
        type: eligibility.mediaType,
      }),
    );
    return { kind: eligibility.kind, url, mediaType: eligibility.mediaType, ...verified };
  } catch (cause) {
    if (prepared) await cancelPreparedDownload(session, prepared).catch(() => undefined);
    throw entry ? entryPreviewFailure(cause) : cause;
  }
}

// The daemon words its refusals for a document version; an entry has no download to fall back on.
function entryPreviewFailure(cause: unknown): unknown {
  if (cause instanceof APIError && cause.code === "preview_unsupported") {
    return new Error(
      `This entry has no browser preview, only text, PNG, JPEG, WebP and PDF. ${entryHint}`,
    );
  }
  if (cause instanceof APIError && cause.code === "preview_too_large") {
    const detail = cause.message.charAt(0).toUpperCase() + cause.message.slice(1);
    return new Error(`${detail}. ${entryHint}`);
  }
  return cause;
}

export function previewEligibility(
  rawMediaType: string,
  size: number,
): {
  kind: "text" | "image" | "pdf";
  mediaType: string;
} {
  const segments = rawMediaType.split(";");
  const mediaType = (segments.shift() ?? "").trim().toLowerCase();
  if (!/^[a-z0-9!#$&^_.+-]+\/[a-z0-9!#$&^_.+-]+$/.test(mediaType)) {
    throw new Error("The selected version does not have an eligible preview media type.");
  }
  let charset = "";
  for (const segment of segments) {
    const match = /^\s*charset\s*=\s*(?:"([^"]+)"|([^\s;]+))\s*$/i.exec(segment);
    if (!match || charset) {
      throw new Error("The selected version does not have eligible preview media parameters.");
    }
    charset = (match[1] ?? match[2] ?? "").toLowerCase();
  }
  const text =
    (mediaType.startsWith("text/") && mediaType !== "text/html") ||
    mediaType === "application/json" ||
    mediaType === "application/jsonl" ||
    mediaType === "application/x-ndjson" ||
    mediaType === "application/xml" ||
    mediaType === "application/yaml" ||
    mediaType === "application/x-tex";
  if (text) {
    if (charset && charset !== "utf-8" && charset !== "us-ascii") {
      throw new Error("The selected text version uses an unsupported character set.");
    }
    if (size > previewTextMaxBytes) {
      throw new Error("Text previews are limited to 16 MiB; use verified download instead.");
    }
    return { kind: "text", mediaType };
  }
  if (mediaType === "application/pdf" && !charset) {
    if (size === 0) throw new Error("This document is empty. Download the verified original.");
    if (size > previewPDFMaxBytes)
      throw new Error("PDF previews are limited to 64 MiB; use verified download instead.");
    return { kind: "pdf", mediaType };
  }
  const image = charset === "" && ["image/png", "image/jpeg", "image/webp"].includes(mediaType);
  if (image) {
    if (size > previewImageMaxBytes) {
      throw new Error("Image previews are limited to 32 MiB; use verified download instead.");
    }
    return { kind: "image", mediaType };
  }
  throw new Error("This file has no preview. Download the verified original.");
}

function validatePreviewHeaders(
  headers: Headers,
  source: Pick<SelectedSource, "versionID" | "blobHash" | "size">,
  mediaType: string,
): void {
  const receivedType = headers.get("Content-Type")?.split(";", 1)[0]?.trim().toLowerCase();
  if (
    headers.get("X-Docbank-Content-Version") !== source.versionID ||
    headers.get("X-Docbank-Blob-Hash") !== source.blobHash ||
    headers.get("X-Docbank-Blob-Size") !== String(source.size) ||
    headers.get("Content-Length") !== String(source.size) ||
    receivedType !== mediaType
  ) {
    throw new Error("The received preview disagreed with the selected document.");
  }
}

// Callers validate their authority and size limit before allocating this buffer.
export async function readExactBody(
  response: Response,
  expectedSize: number,
  signal: AbortSignal,
  message = "The received preview disagreed with the selected document.",
): Promise<Uint8Array<ArrayBuffer>> {
  if (!response.body) throw new Error(message);
  const bytes = new Uint8Array(expectedSize);
  const reader = response.body.getReader();
  let received = 0;
  const abort = () => {
    void reader.cancel().catch(() => undefined);
  };
  signal.addEventListener("abort", abort, { once: true });
  try {
    while (true) {
      signal.throwIfAborted();
      const result = await reader.read();
      signal.throwIfAborted();
      if (result.done) break;
      if (received + result.value.length > expectedSize) throw new Error(message);
      bytes.set(result.value, received);
      received += result.value.length;
    }
    if (received !== expectedSize) throw new Error(message);
    return bytes;
  } catch (cause) {
    await reader.cancel().catch(() => undefined);
    throw cause;
  } finally {
    signal.removeEventListener("abort", abort);
    reader.releaseLock();
  }
}

export function digestHeaderMatches(headers: Headers, expectedHash: string): boolean {
  const match = /^sha-256=:([A-Za-z0-9+/]+={0,2}):$/.exec(headers.get("Content-Digest") ?? "");
  if (!match) return false;
  try {
    const decoded = atob(match[1] ?? "");
    return (
      [...decoded].map((unit) => unit.charCodeAt(0).toString(16).padStart(2, "0")).join("") ===
      expectedHash
    );
  } catch {
    return false;
  }
}

function validateProgress(
  event: DownloadEvent,
  expectedTotal: number,
  previous: number,
): DownloadProgress {
  const received = event.received ?? 0;
  const total = event.total;
  if (
    !Number.isSafeInteger(received) ||
    !Number.isSafeInteger(total) ||
    total !== expectedTotal ||
    received < previous ||
    received < 0 ||
    received > total
  ) {
    throw new Error("The download progress disagreed with document authority.");
  }
  return { received, total };
}

function validateReady(event: DownloadEvent, authority: DownloadAuthority): PreparedDownload {
  const name = event.name;
  const versionID = event.version_id;
  const blobHash = event.blob_hash;
  const url = event.url;
  // An entry is named by the archive's authority but verified by its own size and hash.
  const size = authority.entry?.size ?? authority.size;
  if (
    (event.received ?? 0) !== size ||
    event.total !== size ||
    typeof name !== "string" ||
    typeof versionID !== "string" ||
    typeof blobHash !== "string" ||
    typeof url !== "string" ||
    (authority.entry
      ? !name || !/^[0-9a-f]{64}$/.test(blobHash)
      : (authority.name !== undefined && name !== authority.name) ||
        blobHash !== authority.blobHash) ||
    versionID !== authority.versionID ||
    !url?.startsWith("/api/daemon/web-download/file?ticket=")
  ) {
    throw new Error("The verified download disagreed with the selected document.");
  }
  return {
    url,
    name,
    versionID,
    blobHash,
    size: event.total,
  };
}

export function offerPreparedDownload(download: Pick<PreparedDownload, "url" | "name">): void {
  const link = document.createElement("a");
  link.href = webURL(download.url);
  link.download = download.name;
  link.rel = "noreferrer";
  link.hidden = true;
  document.body.append(link);
  link.click();
  link.remove();
}
