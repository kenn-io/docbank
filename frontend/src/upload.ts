import { webURL } from "./web-path.js";
import { hmac } from "@noble/hashes/hmac.js";
import { sha256 } from "@noble/hashes/sha2.js";
import { bytesToHex, utf8ToBytes } from "@noble/hashes/utils.js";
import { localFilePath } from "./localFiles.js";
import { APIError } from "./api-transport.js";
import { randomUUID } from "./crypto.js";
import { type BrowserSession } from "./browser-session.js";
import { photoImportContentHashExtensions } from "./generated/photoSourceExtensions.js";
import type { UploadReceipt } from "./generated/docbank.js";
import { detectUploadMediaType } from "./uploadMediaType.js";

const hashChunkBytes = 1024 * 1024;
const hostedUploadChunkBytes = 256 * 1024;
const hostedUploadWindowBytes = 2 * hostedUploadChunkBytes;
const uploadSocketPath = "/api/daemon/web-upload";
const uploadProofDomain = "docbank-web-upload-v1\u0000";
const uploadHandshakeTimeoutMs = 10_000;
const uploadResponseTimeoutMs = 60_000;

export interface TransferProgress {
  submitted?: boolean;
  processed: number;
  total: number;
}

function uploadNameParts(name: string): { base: string; extension: string } {
  const dot = name.lastIndexOf(".");
  if (dot <= 0) return { base: name, extension: "" };
  return { base: name.slice(0, dot), extension: name.slice(dot) };
}

function permittedUploadName(requested: string, received: string): boolean {
  if (received === requested) return true;
  const { base, extension } = uploadNameParts(requested);
  const prefix = `${base} (`;
  const suffix = `)${extension}`;
  if (!received.startsWith(prefix) || !received.endsWith(suffix)) return false;
  const ordinal = received.slice(prefix.length, received.length - suffix.length);
  if (!/^[+-]?[0-9]+$/.test(ordinal)) return false;
  try {
    const value = BigInt(ordinal);
    return value >= BigInt(2) && value <= BigInt("9223372036854775807");
  } catch {
    return false;
  }
}

function abortError(): DOMException {
  return new DOMException("The operation was aborted.", "AbortError");
}

function throwIfAborted(signal: AbortSignal): void {
  if (signal.aborted) throw abortError();
}

export async function hashFile(
  file: File,
  signal: AbortSignal,
  onprogress: (progress: TransferProgress) => void,
): Promise<string> {
  const hasher = sha256.create();
  onprogress({ processed: 0, total: file.size });
  for (let offset = 0; offset < file.size; offset += hashChunkBytes) {
    throwIfAborted(signal);
    const end = Math.min(file.size, offset + hashChunkBytes);
    hasher.update(new Uint8Array(await file.slice(offset, end).arrayBuffer()));
    throwIfAborted(signal);
    onprogress({ processed: end, total: file.size });
  }
  throwIfAborted(signal);
  return bytesToHex(hasher.digest());
}

export function validateUploadReceipt(
  receipt: UploadReceipt,
  parentID: number,
  name: string,
  expectedHash: string,
  expectedSize: number,
  allowAnyParentID = false,
): void {
  const validParent = allowAnyParentID
    ? typeof receipt.node.parent_id === "number" && receipt.node.parent_id > 0
    : receipt.node.parent_id === parentID;
  if (
    (receipt.status !== "added" && receipt.status !== "skipped") ||
    receipt.computed_hash !== expectedHash ||
    receipt.computed_size !== expectedSize ||
    !validParent ||
    // New uploads may be collision-suffixed. An idempotent provenance match
    // can identify the same bytes after the existing node was renamed.
    (receipt.status === "added" && !permittedUploadName(name, receipt.node.name)) ||
    receipt.node.blob_hash !== expectedHash ||
    receipt.node.size !== expectedSize
  ) {
    throw new Error(
      `The upload receipt for ${JSON.stringify(name)} did not match the declared file authority.`,
    );
  }
}

export interface PhotoImportPlan {
  import_id: string;
  source_id?: string;
  groups: number[][];
  present?: number[];
  unsupported: number[];
  skip_reasons?: Record<number, string>;
  // Hashes the server asked for before planning; every other file hashes with its group.
  hashes?: ReadonlyMap<File, string>;
}

export interface PhotoGroupReceipt {
  status: "added" | "skipped" | "ambiguous";
  asset_id: string;
  reason?: string;
}

const declarationUUID = "00000000-0000-4000-8000-000000000000";

export function photoImportDeclaration(
  files: File[],
  destination: string,
  sourceID = declarationUUID,
  requestID = declarationUUID,
  hashes?: ReadonlyMap<File, string>,
  recovering = false,
  checkpointed = false,
) {
  const tooLarge = () =>
    new Error(
      "Choose fewer files or use `docbank photos import`. Photo selections allow 32,768 files and an 8 MiB declaration.",
    );
  if (files.length > 32768) throw tooLarge();
  const message = {
    type: "plan_photo_import",
    source_id: sourceID,
    request_id: requestID,
    destination,
    recovering,
    checkpointed,
    files: files.map((file) => ({
      relative_path: localFilePath(file),
      size: file.size,
      modified_time: file.lastModified,
      expected_hash: hashes
        ? (hashes.get(file) ?? "")
        : photoImportNeedsContentHash(file)
          ? "0".repeat(64)
          : "",
    })),
  };
  if (utf8ToBytes(JSON.stringify(message)).byteLength > 8 * 1024 * 1024) throw tooLarge();
  return message;
}

export interface PhotoImportTransport {
  planPhotoImport(
    files: File[],
    destination: string,
    sourceID: string,
    signal: AbortSignal,
    onprogress: (progress: TransferProgress) => void,
    knownHashes?: Map<File, string>,
    recovering?: boolean,
    checkpointed?: boolean,
  ): Promise<PhotoImportPlan>;
  // An empty entry in hashes is a file not hashed yet. The upload hashes it
  // first and fills in its entry, so a retry reuses the hash.
  uploadPhotoGroup(
    importID: string,
    groupIndex: number,
    group: File[],
    signal: AbortSignal,
    onprogress: (phase: "hashing" | "uploading", progress: TransferProgress) => void,
    hashes: string[],
  ): Promise<PhotoGroupReceipt>;
}

export function photoImportNeedsContentHash(file: File): boolean {
  const name = localFilePath(file).split("/").at(-1) ?? file.name;
  return photoImportContentHashExtensions.has(name.slice(name.lastIndexOf(".")).toLowerCase());
}

interface UploadMessage {
  import_id?: string;
  source_id?: string;
  files?: { relative_path: string; size: number; modified_time?: number }[];
  groups?: number[][];
  present?: number[];
  unsupported?: number[];
  skip_reasons?: Record<number, string>;
  destination?: string;
  group?: number;
  hashes?: string[];
  indexes?: number[];
  photo_group_receipt?: PhotoGroupReceipt;
  container_id?: string;
  chunk_index?: number;
  chunk_receipt?: { index: number; sha256: string; size: number };
  type: string;
  nonce?: string;
  proof?: string;
  request_id?: string;
  provider?: string;
  vault_id?: string;
  config_revision?: string;
  parent_id?: number;
  parent_path?: string;
  name?: string;
  mime_type?: string;
  expected_hash?: string;
  expected_size?: number;
  modified_time?: number;
  check_existing?: boolean;
  verified_size?: number;
  receipt?: UploadReceipt;
  status?: number;
  code?: string;
  detail?: string;
  approval_url?: string;
}

export interface HostedUploadTarget {
  provider: string;
  vaultID: string;
  configRevision?: string;
  parentPath?: string;
}

export interface UploadTransport {
  openAnother?(signal: AbortSignal): Promise<UploadTransport & { close(): void }>;
  uploadFile(
    parentID: number,
    file: File,
    expectedHash: string,
    signal: AbortSignal,
    onprogress: (progress: TransferProgress) => void,
    checkExisting?: boolean,
    hosted?: HostedUploadTarget,
  ): Promise<UploadReceipt>;
}

export class UploadChannelError extends Error {
  override readonly name = "UploadChannelError";
}

export class UploadProofError extends Error {}

type SocketFactory = (url: string) => WebSocket;

function base64URLBytes(value: string): Uint8Array {
  const padded = value
    .replaceAll("-", "+")
    .replaceAll("_", "/")
    .padEnd(Math.ceil(value.length / 4) * 4, "=");
  return Uint8Array.from(atob(padded), (character) => character.charCodeAt(0));
}

function base64URL(bytes: Uint8Array): string {
  let raw = "";
  for (const byte of bytes) raw += String.fromCharCode(byte);
  return btoa(raw).replaceAll("+", "-").replaceAll("/", "_").replace(/=+$/, "");
}

function expectedProof(secret: string, token: string, nonce: string): string {
  const input = utf8ToBytes(`${uploadProofDomain}${token}\u0000${nonce}`);
  return base64URL(hmac(sha256, base64URLBytes(secret), input));
}

export class VerifiedUploadChannel implements UploadTransport, PhotoImportTransport {
  private socket: WebSocket | null = null;
  private waiter: {
    resolve: (message: UploadMessage) => void;
    reject: (cause: Error) => void;
    onUploadProgress?: (message: UploadMessage) => void;
  } | null = null;
  private unusable = false;
  private busy = false;
  private transmitting: string | null = null;
  private earlyProblem: UploadMessage | null = null;
  private cancelAcknowledged = false;
  private hostedUpload: {
    requestID: string;
    total: number;
    sent: number;
    forwarded: number;
    submitted: boolean;
    canceled: boolean;
    onprogress: (progress: TransferProgress) => void;
  } | null = null;

  constructor(
    private readonly session: BrowserSession,
    private readonly socketFactory: SocketFactory = (url) => new WebSocket(url),
    private readonly onfailure: () => void = () => {},
  ) {}

  async openAnother(signal: AbortSignal): Promise<VerifiedUploadChannel> {
    const channel = new VerifiedUploadChannel(this.session, this.socketFactory);
    await channel.connect(signal);
    return channel;
  }

  async connect(signal?: AbortSignal): Promise<void> {
    if (this.socket || this.unusable) {
      throw new Error("The verified upload channel is unavailable. Run `docbank web` again.");
    }
    const scheme = location.protocol === "https:" ? "wss:" : "ws:";
    const socket = this.socketFactory(`${scheme}//${location.host}${webURL(uploadSocketPath)}`);
    this.socket = socket;
    socket.binaryType = "arraybuffer";
    socket.addEventListener("message", (event) => this.receive(event));
    socket.addEventListener("close", () => this.fail());
    socket.addEventListener("error", () => this.fail());
    await this.waitForOpen(socket, signal);
    const nonceBytes = crypto.getRandomValues(new Uint8Array(32));
    const nonce = base64URL(nonceBytes);
    socket.send(
      JSON.stringify({
        type: "authenticate",
        token: this.session.token,
        nonce,
      }),
    );
    const authenticated = await this.nextMessage(signal, uploadHandshakeTimeoutMs);
    const proof = expectedProof(this.session.uploadSecret, this.session.token, nonce);
    if (authenticated.type !== "authenticated" || authenticated.proof !== proof) {
      this.retire(false);
      throw new UploadProofError(
        "The upload endpoint could not prove it is the current Docbank daemon. No file bytes were sent.",
      );
    }
  }

  close(): void {
    this.retire(false, 1000, "browser closed");
  }

  async uploadFile(
    parentID: number,
    file: File,
    expectedHash: string,
    signal: AbortSignal,
    onprogress: (progress: TransferProgress) => void,
    checkExisting = false,
    hosted?: HostedUploadTarget,
  ): Promise<UploadReceipt> {
    if (!this.socket || this.socket.readyState !== WebSocket.OPEN || this.unusable) {
      throw this.channelError();
    }
    if (this.busy) throw new UploadChannelError("Another browser upload is already active.");
    throwIfAborted(signal);
    this.busy = true;
    const requestID = randomUUID();
    const name = file.name.normalize("NFC");
    const hostedPathTarget = Boolean(hosted?.parentPath);
    const effectiveCheckExisting = hosted ? false : checkExisting;
    let readyForBytes = false;
    try {
      const mimeType = await detectUploadMediaType(file, signal);
      throwIfAborted(signal);
      this.send({
        type: "begin",
        request_id: requestID,
        ...(hosted
          ? {
              provider: hosted.provider,
              vault_id: hosted.vaultID,
              ...(hosted.configRevision ? { config_revision: hosted.configRevision } : {}),
            }
          : {}),
        ...(hostedPathTarget ? { parent_path: hosted!.parentPath } : { parent_id: parentID }),
        name,
        mime_type: mimeType,
        expected_hash: expectedHash,
        expected_size: file.size,
        modified_time: file.lastModified,
        check_existing: effectiveCheckExisting,
      });
      let ready = await this.nextUploadResponse(signal, requestID);
      let verifiedSize = 0;
      while (effectiveCheckExisting && ready.type === "verification_progress") {
        if (
          !Number.isSafeInteger(ready.verified_size) ||
          ready.verified_size! <= verifiedSize ||
          ready.verified_size! > file.size
        ) {
          throw this.protocolError();
        }
        verifiedSize = ready.verified_size!;
        ready = await this.nextUploadResponse(signal, requestID);
      }
      this.throwProblem(ready);
      if (
        effectiveCheckExisting &&
        ready.type === "receipt" &&
        ready.receipt?.status === "skipped"
      ) {
        try {
          validateUploadReceipt(ready.receipt, parentID, name, expectedHash, file.size);
        } catch (cause) {
          this.fail();
          throw new UploadChannelError(cause instanceof Error ? cause.message : String(cause));
        }
        return ready.receipt;
      }
      if (ready.type !== "ready") throw this.protocolError();
      readyForBytes = true;
      const terminal = hosted
        ? await this.transmitHosted(requestID, file, signal, onprogress)
        : await this.transmit(requestID, file, signal, onprogress);
      this.requireMessage(terminal, requestID);
      this.throwProblem(terminal);
      if (terminal.type !== "receipt" || !terminal.receipt) {
        throw this.protocolError();
      }
      try {
        validateUploadReceipt(
          terminal.receipt,
          parentID,
          name,
          expectedHash,
          file.size,
          hostedPathTarget,
        );
      } catch (cause) {
        this.fail();
        throw new UploadChannelError(cause instanceof Error ? cause.message : String(cause));
      }
      return terminal.receipt;
    } catch (cause) {
      if (
        readyForBytes &&
        !(cause instanceof APIError) &&
        !this.cancelAcknowledged &&
        !this.unusable
      ) {
        this.fail();
      }
      throw cause;
    } finally {
      this.cancelAcknowledged = false;
      this.busy = false;
    }
  }

  async planPhotoImport(
    files: File[],
    destination: string,
    sourceID: string,
    signal: AbortSignal,
    onprogress: (progress: TransferProgress) => void,
    knownHashes?: Map<File, string>,
    recovering = false,
    checkpointed = false,
  ): Promise<PhotoImportPlan> {
    if (this.busy) throw new UploadChannelError("Another browser upload is already active.");
    throwIfAborted(signal);
    this.busy = true;
    const requestID = randomUUID();
    const hashes = new Map(knownHashes);
    try {
      this.send(
        photoImportDeclaration(
          files,
          destination,
          sourceID,
          requestID,
          hashes,
          recovering,
          checkpointed,
        ),
      );
      let plan = await this.nextMessage();
      this.requireMessage(plan, requestID);
      this.throwProblem(plan);
      // The daemon rechecks live sizes on every declaration, so a concurrent import can ask again.
      while (plan.type === "photo_import_hashes_needed") {
        // Only files the size of an earlier photo can continue its folder, so only they hash before the plan.
        const indexes = plan.indexes;
        if (
          !Array.isArray(indexes) ||
          new Set(indexes).size !== indexes.length ||
          indexes.some((index) => !Number.isInteger(index) || index < 0 || index >= files.length)
        )
          throw this.protocolError();
        const pending = indexes.filter((index) => !hashes.has(files[index]));
        if (!pending.length) throw this.protocolError();
        const total = pending.reduce((sum, index) => sum + files[index].size, 0);
        let processed = 0;
        for (const index of pending) {
          hashes.set(
            files[index],
            await hashFile(files[index], signal, (progress) =>
              onprogress({ processed: processed + progress.processed, total }),
            ),
          );
          processed += files[index].size;
        }
        this.send(
          photoImportDeclaration(
            files,
            destination,
            sourceID,
            requestID,
            hashes,
            recovering,
            checkpointed,
          ),
        );
        plan = await this.nextMessage();
        this.requireMessage(plan, requestID);
        this.throwProblem(plan);
      }
      if (
        plan.type !== "photo_import_plan" ||
        typeof plan.import_id !== "string" ||
        !plan.import_id ||
        (plan.source_id !== undefined && (typeof plan.source_id !== "string" || !plan.source_id)) ||
        !Array.isArray(plan.groups) ||
        !Array.isArray(plan.unsupported)
      )
        throw this.protocolError();
      if (plan.groups.some((group) => !Array.isArray(group) || !group.length))
        throw this.protocolError();
      const indexes = [...plan.groups.flat(), ...plan.unsupported];
      if (
        new Set(indexes).size !== files.length ||
        indexes.some((index) => !Number.isInteger(index) || index < 0 || index >= files.length)
      )
        throw this.protocolError();
      const present = plan.present ?? [];
      if (
        !Array.isArray(present) ||
        new Set(present).size !== present.length ||
        present.some(
          (index) => !Number.isInteger(index) || index < 0 || index >= plan.groups!.length,
        )
      )
        throw this.protocolError();
      return {
        import_id: plan.import_id,
        source_id: plan.source_id,
        groups: plan.groups,
        present,
        unsupported: plan.unsupported,
        skip_reasons: plan.skip_reasons,
        hashes,
      };
    } finally {
      this.busy = false;
    }
  }

  async uploadPhotoGroup(
    importID: string,
    groupIndex: number,
    group: File[],
    signal: AbortSignal,
    onprogress: (phase: "hashing" | "uploading", progress: TransferProgress) => void,
    hashes: string[],
  ): Promise<PhotoGroupReceipt> {
    if (!this.socket || this.socket.readyState !== WebSocket.OPEN || this.unusable) {
      throw this.channelError();
    }
    if (this.busy) throw new UploadChannelError("Another browser upload is already active.");
    throwIfAborted(signal);
    this.busy = true;
    const requestID = randomUUID();
    let readyForBytes = false;
    try {
      const total = group.reduce((sum, file) => sum + file.size, 0);
      const unhashed = group.reduce((sum, file, i) => sum + (hashes[i] ? 0 : file.size), 0);
      let processed = 0;
      for (const [i, file] of group.entries()) {
        if (hashes[i]) continue;
        const done = processed;
        hashes[i] = await hashFile(file, signal, (progress) =>
          onprogress("hashing", { processed: done + progress.processed, total: unhashed }),
        );
        processed += file.size;
      }
      this.send({
        type: "begin_photo_group",
        request_id: requestID,
        import_id: importID,
        group: groupIndex,
        hashes,
      });
      processed = 0;
      let terminal = await this.nextMessage(signal);
      for (const file of group) {
        const ready = terminal;
        this.requireMessage(ready, requestID);
        this.throwProblem(ready);
        if (ready.type !== "ready") throw this.protocolError();
        readyForBytes = true;
        terminal = await this.transmit(requestID, file, signal, (progress) =>
          onprogress("uploading", {
            ...progress,
            processed: processed + progress.processed,
            total,
          }),
        );
        processed += file.size;
      }
      this.requireMessage(terminal, requestID);
      this.throwProblem(terminal);
      const receipt = terminal.photo_group_receipt;
      if (
        terminal.type !== "photo_group_receipt" ||
        !receipt ||
        !["added", "skipped", "ambiguous"].includes(receipt.status) ||
        typeof receipt.asset_id !== "string"
      )
        throw this.protocolError();
      return receipt;
    } catch (cause) {
      if (!readyForBytes || cause instanceof APIError || cause instanceof UploadChannelError)
        throw cause;
      this.fail();
      if (cause instanceof DOMException && cause.name === "AbortError") throw cause;
      throw new UploadChannelError(cause instanceof Error ? cause.message : String(cause), {
        cause,
      });
    } finally {
      this.busy = false;
    }
  }

  private send(message: UploadMessage): void {
    if (!this.socket || this.socket.readyState !== WebSocket.OPEN || this.unusable) {
      throw this.channelError();
    }
    this.socket.send(JSON.stringify(message));
  }

  async uploadPackageContainer(
    containerID: string,
    data: Blob,
    expectedHash: string,
    signal: AbortSignal,
    onprogress: (progress: TransferProgress) => void,
  ): Promise<void> {
    if (!this.socket || this.socket.readyState !== WebSocket.OPEN || this.unusable) {
      throw this.channelError();
    }
    if (this.busy) throw new UploadChannelError("Another browser upload is already active.");
    throwIfAborted(signal);
    this.busy = true;
    const requestID = randomUUID();
    let readyForBytes = false;
    try {
      this.send({
        type: "begin",
        request_id: requestID,
        container_id: containerID,
        expected_hash: expectedHash,
        expected_size: data.size,
      });
      const ready = await this.nextMessage(signal);
      this.requireMessage(ready, requestID);
      this.throwProblem(ready);
      if (ready.type !== "ready") throw this.protocolError();
      readyForBytes = true;
      const terminal = await this.transmit(requestID, data, signal, onprogress);
      this.requireMessage(terminal, requestID);
      this.throwProblem(terminal);
      if (terminal.type !== "package_container_receipt" || terminal.container_id !== containerID) {
        throw this.protocolError();
      }
    } catch (cause) {
      if (readyForBytes && !(cause instanceof APIError) && !this.unusable) this.fail();
      throw cause;
    } finally {
      this.busy = false;
    }
  }

  async uploadMailboxChunk(
    containerID: string,
    index: number,
    data: Blob,
    expectedHash: string,
    signal: AbortSignal,
    onprogress: (progress: TransferProgress) => void,
  ): Promise<void> {
    if (this.busy) throw new UploadChannelError("Another browser upload is already active.");
    throwIfAborted(signal);
    this.busy = true;
    const requestID = randomUUID();
    let readyForBytes = false;
    try {
      this.send({
        type: "begin_mailbox_chunk",
        request_id: requestID,
        container_id: containerID,
        chunk_index: index,
        expected_hash: expectedHash,
        expected_size: data.size,
      });
      const ready = await this.nextMessage(signal);
      this.requireMessage(ready, requestID);
      this.throwProblem(ready);
      if (ready.type !== "ready") throw this.protocolError();
      readyForBytes = true;
      const terminal = await this.transmit(requestID, data, signal, onprogress);
      this.requireMessage(terminal, requestID);
      this.throwProblem(terminal);
      if (
        terminal.type !== "mailbox_chunk_receipt" ||
        terminal.chunk_receipt?.index !== index ||
        terminal.chunk_receipt?.sha256 !== expectedHash ||
        terminal.chunk_receipt?.size !== data.size
      )
        throw this.protocolError();
    } catch (cause) {
      if (readyForBytes && !(cause instanceof APIError)) this.fail();
      throw cause;
    } finally {
      this.busy = false;
    }
  }

  private async nextUploadResponse(signal: AbortSignal, requestID: string): Promise<UploadMessage> {
    for (;;) {
      const message = await this.nextMessage(signal);
      this.requireMessage(message, requestID);
      if (message.type !== "waiting") return message;
    }
  }

  private async transmit(
    requestID: string,
    data: Blob,
    signal: AbortSignal,
    onprogress: (progress: TransferProgress) => void,
  ): Promise<UploadMessage> {
    onprogress({ processed: 0, total: data.size });
    this.transmitting = requestID;
    try {
      for (let offset = 0; offset < data.size; offset += hashChunkBytes) {
        if (signal.aborted) await this.cancelUpload(requestID);
        await this.waitForWritable(signal);
        const end = Math.min(data.size, offset + hashChunkBytes);
        const bytes = await data.slice(offset, end).arrayBuffer();
        if (signal.aborted) await this.cancelUpload(requestID);
        this.sendBinary(bytes);
        onprogress({ processed: end, total: data.size });
      }
      if (signal.aborted) await this.cancelUpload(requestID);
      this.send({ type: "end", request_id: requestID });
      onprogress({ processed: data.size, total: data.size, submitted: true });
      return await this.nextMessage(signal);
    } catch (cause) {
      if (this.earlyProblem) this.throwProblem(this.earlyProblem);
      throw cause;
    } finally {
      this.transmitting = null;
      this.earlyProblem = null;
    }
  }

  private async transmitHosted(
    requestID: string,
    data: Blob,
    signal: AbortSignal,
    onprogress: (progress: TransferProgress) => void,
  ): Promise<UploadMessage> {
    onprogress({ processed: 0, total: data.size });
    this.transmitting = requestID;
    const state = {
      requestID,
      total: data.size,
      sent: 0,
      forwarded: 0,
      submitted: false,
      canceled: false,
      onprogress,
    };
    this.hostedUpload = state;
    try {
      for (let offset = 0; offset < data.size; offset += hostedUploadChunkBytes) {
        while (state.sent - state.forwarded >= hostedUploadWindowBytes) {
          if (signal.aborted) await this.cancelUpload(requestID);
          let message: UploadMessage;
          try {
            message = await this.nextMessage(signal, uploadResponseTimeoutMs, {
              failOnAbort: false,
              uploadProgress: "credit",
            });
          } catch (cause) {
            if (cause instanceof DOMException && cause.name === "AbortError") {
              await this.cancelUpload(requestID);
            }
            throw cause;
          }
          this.requireMessage(message, requestID);
          if (message.type === "upload_progress") continue;
          this.fail();
          this.throwProblem(message);
          throw this.protocolError();
        }
        if (signal.aborted) await this.cancelUpload(requestID);
        await this.waitForWritable(signal);
        const end = Math.min(data.size, offset + hostedUploadChunkBytes);
        const bytes = await data.slice(offset, end).arrayBuffer();
        if (signal.aborted) await this.cancelUpload(requestID);
        state.sent = end;
        this.sendBinary(bytes);
      }
      if (signal.aborted) await this.cancelUpload(requestID);
      this.send({ type: "end", request_id: requestID });
      state.submitted = true;
      onprogress({ processed: state.forwarded, total: data.size, submitted: true });
      return await this.nextMessage(signal, uploadResponseTimeoutMs, {
        uploadProgress: "reset-timeout",
      });
    } catch (cause) {
      if (this.earlyProblem) this.throwProblem(this.earlyProblem);
      throw cause;
    } finally {
      this.hostedUpload = null;
      this.transmitting = null;
      this.earlyProblem = null;
    }
  }

  private sendBinary(bytes: ArrayBuffer): void {
    if (!this.socket || this.socket.readyState !== WebSocket.OPEN || this.unusable) {
      throw this.channelError();
    }
    this.socket.send(bytes);
  }

  private nextMessage(
    signal?: AbortSignal,
    timeoutMs = uploadResponseTimeoutMs,
    options?: {
      failOnAbort?: boolean;
      uploadProgress?: "ignore" | "reset-timeout" | "credit";
    },
  ): Promise<UploadMessage> {
    const failOnAbort = options?.failOnAbort ?? true;
    const uploadProgress = options?.uploadProgress;
    if (this.waiter || this.unusable) return Promise.reject(this.channelError());
    if (signal?.aborted) {
      if (failOnAbort) this.fail();
      return Promise.reject(abortError());
    }
    return new Promise((resolve, reject) => {
      let timer = 0;
      const cleanup = (): void => {
        if (timer) window.clearTimeout(timer);
        signal?.removeEventListener("abort", aborted);
      };
      const armTimer = (): void => {
        if (timer) window.clearTimeout(timer);
        timer = window.setTimeout(() => {
          failWait(this.channelError());
          this.fail();
        }, timeoutMs);
      };
      const settle = (
        finish: (value: UploadMessage | PromiseLike<UploadMessage>) => void,
        message: UploadMessage,
      ): void => {
        if (this.waiter !== waiter) return;
        this.waiter = null;
        cleanup();
        finish(message);
      };
      const failWait = (cause: Error): void => {
        if (this.waiter !== waiter) return;
        this.waiter = null;
        cleanup();
        reject(cause);
      };
      const aborted = (): void => {
        failWait(abortError());
        if (failOnAbort) this.fail();
      };
      const waiter = {
        resolve: (message: UploadMessage) => settle(resolve, message),
        reject: failWait,
        onUploadProgress: uploadProgress
          ? (message: UploadMessage) => {
              if (this.waiter !== waiter) return;
              if (uploadProgress === "ignore") return;
              armTimer();
              if (
                uploadProgress === "credit" &&
                this.hostedUpload &&
                this.hostedUpload.sent - this.hostedUpload.forwarded < hostedUploadWindowBytes
              ) {
                settle(resolve, message);
              }
            }
          : undefined,
      };
      this.waiter = waiter;
      signal?.addEventListener("abort", aborted, { once: true });
      armTimer();
    });
  }

  private async cancelUpload(requestID: string): Promise<never> {
    if (this.hostedUpload && this.hostedUpload.requestID === requestID) {
      this.hostedUpload.canceled = true;
    }
    this.send({ type: "cancel", request_id: requestID });
    try {
      const canceled = await this.nextMessage(undefined, uploadHandshakeTimeoutMs, {
        uploadProgress: "ignore",
      });
      this.requireMessage(canceled, requestID, "error");
      this.cancelAcknowledged = true;
    } catch {
      this.fail();
    }
    throw abortError();
  }

  private async waitForWritable(signal: AbortSignal): Promise<void> {
    const deadline = Date.now() + uploadResponseTimeoutMs;
    while (
      this.socket &&
      this.socket.readyState === WebSocket.OPEN &&
      this.socket.bufferedAmount > 2 * hashChunkBytes
    ) {
      if (signal.aborted) {
        this.fail();
        throw abortError();
      }
      if (Date.now() >= deadline) {
        this.fail();
        throw this.channelError();
      }
      await new Promise((resolve) => window.setTimeout(resolve, 10));
    }
    if (signal.aborted) {
      this.fail();
      throw abortError();
    }
    if (!this.socket || this.socket.readyState !== WebSocket.OPEN || this.unusable) {
      throw this.channelError();
    }
  }

  private waitForOpen(socket: WebSocket, signal?: AbortSignal): Promise<void> {
    return new Promise((resolve, reject) => {
      const cleanup = (): void => {
        window.clearTimeout(timer);
        signal?.removeEventListener("abort", aborted);
        socket.removeEventListener("open", opened);
        socket.removeEventListener("error", failed);
        socket.removeEventListener("close", failed);
      };
      const opened = (): void => {
        cleanup();
        resolve();
      };
      const failed = (): void => {
        cleanup();
        this.fail();
        reject(this.channelError());
      };
      const aborted = (): void => {
        cleanup();
        this.close();
        reject(abortError());
      };
      const timer = window.setTimeout(failed, uploadHandshakeTimeoutMs);
      signal?.addEventListener("abort", aborted, { once: true });
      socket.addEventListener("open", opened, { once: true });
      socket.addEventListener("error", failed, { once: true });
      socket.addEventListener("close", failed, { once: true });
    });
  }

  private receive(event: MessageEvent): void {
    if (typeof event.data !== "string") {
      this.fail();
      return;
    }
    let message: UploadMessage;
    try {
      message = JSON.parse(event.data) as UploadMessage;
    } catch {
      this.fail();
      return;
    }
    if (
      this.hostedUpload &&
      message.type === "upload_progress" &&
      message.request_id === this.hostedUpload.requestID
    ) {
      const forwarded = message.verified_size;
      if (
        !Number.isSafeInteger(forwarded) ||
        forwarded === undefined ||
        forwarded <= this.hostedUpload.forwarded ||
        forwarded > this.hostedUpload.sent ||
        forwarded > this.hostedUpload.total
      ) {
        this.fail();
        return;
      }
      this.hostedUpload.forwarded = forwarded;
      if (!this.hostedUpload.canceled) {
        this.hostedUpload.onprogress({
          processed: forwarded,
          total: this.hostedUpload.total,
          ...(this.hostedUpload.submitted ? { submitted: true } : {}),
        });
      }
      this.waiter?.onUploadProgress?.(message);
      return;
    }
    if (!this.waiter) {
      if (this.transmitting && message.type === "error" && message.request_id === this.transmitting)
        this.earlyProblem = message;
      this.fail();
      return;
    }
    const waiter = this.waiter;
    waiter.resolve(message);
  }

  private requireMessage(message: UploadMessage, requestID: string, type?: string): void {
    if (message.request_id !== requestID || (type && message.type !== type)) {
      throw this.protocolError();
    }
  }

  private throwProblem(message: UploadMessage): void {
    if (message.type === "error") {
      throw new APIError(
        message.detail || "Browser upload failed.",
        message.status ?? 500,
        message.code ?? "",
        undefined,
        [],
        undefined,
        undefined,
        undefined,
        typeof message.approval_url === "string" ? message.approval_url : undefined,
      );
    }
  }

  private protocolError(): Error {
    this.fail();
    return new UploadChannelError("The verified upload channel returned an invalid response.");
  }

  private channelError(): Error {
    return new UploadChannelError("The verified upload channel ended.");
  }

  private fail(): void {
    this.retire(true);
  }

  private retire(notify: boolean, code?: number, reason?: string): void {
    if (this.unusable) return;
    this.unusable = true;
    if (code !== undefined) this.socket?.close(code, reason);
    else this.socket?.close();
    this.socket = null;
    const waiter = this.waiter;
    waiter?.reject(this.channelError());
    if (notify) this.onfailure();
  }
}
