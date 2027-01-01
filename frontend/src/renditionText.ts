import { sha256 } from "@noble/hashes/sha2.js";
import { bytesToHex } from "@noble/hashes/utils.js";
import { APIError } from "./api-transport.js";
import * as generated from "./generated/docbank.js";
import { readExactBody, digestHeaderMatches } from "./download.js";
import { parseMediaType } from "./query.js";
import { parseRenditionMarkdown } from "./receipts.js";
import type { SelectedSource } from "./selectedSource.js";

export type RenditionTextState =
  | "ready"
  | "verified_empty"
  | "failed"
  | "unprocessed"
  | "unconfigured"
  | "profile_required"
  | "historical_unavailable";

export interface RenditionObservation {
  configuration: "configured" | "unconfigured" | "profile_required";
  profileFingerprint?: string;
  generationID?: string;
  coverageState?: "complete" | "partial" | "failed" | "unprocessed" | "none" | "unavailable";
  attachmentID?: string;
  buildID?: string;
}

interface Reading {
  profile: { fingerprint: string };
  generationID: string;
  attachmentID: string;
  buildID: string;
  artifact: { id: string; sha256: string; size: number; mediaType: string; pages?: number[] };
}

export interface ReadyRenditionText extends Reading {
  state: "ready";
  profile: { name: string; configuration: "configured"; fingerprint: string };
  suppliedBy?: string;
  scanned?: Reading;
  pagesWithoutText?: number[];
  pageCoverage?: "unavailable";
}

export type RenditionTextResolution =
  | ReadyRenditionText
  | {
      state: Exclude<RenditionTextState, "ready">;
      profile: {
        name: string;
        configuration: RenditionObservation["configuration"];
        fingerprint: string;
      };
      generationID: string;
      attachmentID: string;
      buildID: string;
      pagesWithoutText?: number[];
      pageCoverage?: "unavailable";
    };

const sha = /^[0-9a-f]{64}$/;
const states = new Set<RenditionTextState>([
  "ready",
  "verified_empty",
  "failed",
  "unprocessed",
  "unconfigured",
  "profile_required",
  "historical_unavailable",
]);
const configurations = new Set<RenditionObservation["configuration"]>([
  "configured",
  "unconfigured",
  "profile_required",
]);
const maxTextBytes = 16 * 1024 * 1024;
const imageUnderstandingProvider = "compatible-vision.understand-v1";
const punctuationEscape = /\\([!-/:-@[-`{-~])/;
// One forward pass: a section fenced as F\nText\nF, F longer than any
// backtick run in Text, yields Text unread; labels outside unescape punctuation.
const literalBlocks = new RegExp(
  `${/^(`{3,})\n([\s\S]*?)\n\1$/.source}|${punctuationEscape.source}`,
  "gm",
);
// Other providers' text: code blocks and spans stay as written, the rest unescapes.
// An unclosed backtick run is consumed whole, so no span opens inside it.
const codeOrEscape = new RegExp(
  `${/(`+)(?!`)(?:[\s\S]*?(?<!`)\1(?!`))?/.source}|${punctuationEscape.source}`,
  "g",
);

function malformed(reason: string): never {
  throw new Error(`Malformed rendition text receipt: ${reason}.`);
}

function object(value: unknown, field: string): Record<string, unknown> {
  if (value === null || typeof value !== "object" || Array.isArray(value))
    malformed(`${field} must be an object`);
  return value as Record<string, unknown>;
}

function exactKeys(
  value: Record<string, unknown>,
  required: readonly string[],
  optional: readonly string[],
  field: string,
): void {
  const allowed = new Set([...required, ...optional]);
  if (
    required.some((key) => !Object.hasOwn(value, key)) ||
    Object.keys(value).some((key) => !allowed.has(key))
  ) {
    malformed(`${field} has missing or unknown fields`);
  }
}

function safeInteger(value: unknown, field: string, minimum: number): number {
  if (typeof value !== "number" || !Number.isSafeInteger(value) || value < minimum)
    malformed(`${field} is invalid`);
  return value;
}

function string(value: unknown, field: string): string {
  if (typeof value !== "string" || /[\uD800-\uDFFF]/u.test(value)) malformed(`${field} is invalid`);
  return value;
}

const suppliedProfiles = new Set(["supplied-transcript", "supplied-captions"]);

// A named request gets that reader, or the text that stands in for it.
function acceptedName(
  name: string,
  requested: string,
  suppliedBy: string | undefined,
  webPageFallback: boolean,
): boolean {
  return (
    !requested ||
    name === requested ||
    suppliedBy !== undefined ||
    suppliedProfiles.has(name) ||
    (webPageFallback && name === "docbank-web-page-text")
  );
}

// A saved result that recorded no rendition may get supplied recording text or built-in text.
function pinnedObservation(
  observed: RenditionObservation | undefined,
  profileName: string,
  substituted: boolean,
  supplied: boolean,
): RenditionObservation | undefined {
  if (supplied) return undefined;
  const recorded = observed?.attachmentID || observed?.buildID;
  return !recorded && (substituted || suppliedProfiles.has(profileName)) ? undefined : observed;
}

function changedProfile(
  observed: RenditionObservation | undefined,
  configuration: string,
  fingerprint: string,
): boolean {
  return (
    !!observed &&
    (configuration !== observed.configuration ||
      (observed.profileFingerprint !== undefined && fingerprint !== observed.profileFingerprint))
  );
}

export async function resolveRenditionText(
  session: string,
  source: SelectedSource,
  authorizationRevision: number,
  profileName: string,
  observed: RenditionObservation | undefined,
  signal: AbortSignal,
  webPageFallback = false,
): Promise<RenditionTextResolution> {
  const raw = object(
    await generated.resolveRenditionText(
      {
        node_id: source.nodeID,
        revision: authorizationRevision,
        version_id: source.versionID,
        blob_hash: source.blobHash,
        size: source.size,
        ...(profileName ? { profile: profileName } : {}),
        ...(profileName && webPageFallback ? { allow_web_page_fallback: true } : {}),
        ...(observed
          ? {
              observed: {
                configuration: observed.configuration,
                ...(observed.profileFingerprint
                  ? { profile_fingerprint: observed.profileFingerprint }
                  : {}),
                ...(observed.generationID ? { generation_id: observed.generationID } : {}),
                ...(observed.coverageState ? { coverage_state: observed.coverageState } : {}),
                ...(observed.attachmentID ? { attachment_id: observed.attachmentID } : {}),
                ...(observed.buildID ? { build_id: observed.buildID } : {}),
              },
            }
          : {}),
      },
      { session, signal },
    ),
    "receipt",
  );
  exactKeys(
    raw,
    ["state", "source", "profile", "generation_id", "attachment_id", "build_id"],
    ["$schema", "artifact", "supplied_by", "scanned", "pages_without_text", "page_coverage"],
    "receipt",
  );
  if (raw.$schema !== undefined && string(raw.$schema, "receipt.$schema").length === 0) {
    malformed("receipt.$schema is invalid");
  }

  const state = string(raw.state, "state") as RenditionTextState;
  if (!states.has(state)) malformed("state is unknown");
  const receivedSource = object(raw.source, "source");
  exactKeys(
    receivedSource,
    ["node_id", "revision", "version_id", "blob_hash", "size", "media_type"],
    [],
    "source",
  );
  if (
    safeInteger(receivedSource.node_id, "source.node_id", 1) !== source.nodeID ||
    safeInteger(receivedSource.revision, "source.revision", 1) !== authorizationRevision ||
    string(receivedSource.version_id, "source.version_id") !== source.versionID ||
    string(receivedSource.blob_hash, "source.blob_hash") !== source.blobHash ||
    safeInteger(receivedSource.size, "source.size", 0) !== source.size ||
    string(receivedSource.media_type, "source.media_type") !== source.mimeType
  ) {
    malformed("source does not match the selected version");
  }

  const receivedProfile = object(raw.profile, "profile");
  exactKeys(receivedProfile, ["name", "configuration", "fingerprint"], [], "profile");
  const name = string(receivedProfile.name, "profile.name");
  const configuration = string(
    receivedProfile.configuration,
    "profile.configuration",
  ) as RenditionObservation["configuration"];
  const fingerprint = string(receivedProfile.fingerprint, "profile.fingerprint");
  // Built-in text in place of a saved result's reader always has its own fingerprint.
  const substituted =
    !profileName &&
    (parseMediaType(source.mimeType) === "application/pdf" || name === "docbank-web-page-text") &&
    configuration === "configured" &&
    fingerprint !== observed?.profileFingerprint;
  const suppliedBy =
    raw.supplied_by === undefined ? undefined : string(raw.supplied_by, "supplied_by");
  const pinned = pinnedObservation(observed, name, substituted, suppliedBy !== undefined);
  if (
    !configurations.has(configuration) ||
    !acceptedName(name, profileName, suppliedBy, webPageFallback) ||
    (fingerprint !== "" && !sha.test(fingerprint)) ||
    changedProfile(pinned, configuration, fingerprint)
  ) {
    malformed("profile does not match the accepted selection");
  }
  const generationID = identity(raw.generation_id, "generation_id");
  const attachmentID = identity(raw.attachment_id, "attachment_id");
  const buildID = identity(raw.build_id, "build_id");
  if (
    (pinned?.generationID && generationID !== pinned.generationID) ||
    (pinned?.attachmentID && attachmentID !== pinned.attachmentID) ||
    (pinned?.buildID && buildID !== pinned.buildID)
  ) {
    malformed("rendition identities do not match the accepted snapshot");
  }
  let pagesWithoutText: number[] | undefined;
  if (raw.page_coverage !== undefined && raw.page_coverage !== "unavailable")
    malformed("page_coverage is invalid");
  const pageCoverage = raw.page_coverage as "unavailable" | undefined;
  if (raw.pages_without_text !== undefined) {
    if (!Array.isArray(raw.pages_without_text)) malformed("pages_without_text is invalid");
    pagesWithoutText = raw.pages_without_text.map((page) =>
      safeInteger(page, "pages_without_text", 1),
    );
  }
  const profile = { name, configuration, fingerprint };
  if (state !== "ready") {
    if (raw.artifact !== undefined) malformed("non-ready state contains an artifact");
    return { state, profile, generationID, attachmentID, buildID, pagesWithoutText, pageCoverage };
  }
  if (configuration !== "configured" || !sha.test(fingerprint))
    malformed("ready state has no configured profile");
  const mixed = raw.scanned !== undefined;
  const artifact = parseArtifact(raw, mixed);
  let scanned: Reading | undefined;
  if (mixed) {
    const scan = object(raw.scanned, "scanned");
    const fields = ["profile_fingerprint", "attachment_id", "build_id", "artifact"];
    exactKeys(scan, fields, [], "scanned");
    scanned = {
      profile: { fingerprint: identity(scan.profile_fingerprint, "scanned.profile_fingerprint") },
      generationID: "",
      attachmentID: identity(scan.attachment_id, "scanned.attachment_id"),
      buildID: identity(scan.build_id, "scanned.build_id"),
      artifact: parseArtifact(scan, true),
    };
  }
  const details = { generationID, attachmentID, buildID, pagesWithoutText, pageCoverage };
  return {
    state,
    profile: { name, configuration, fingerprint },
    ...details,
    artifact,
    scanned,
    suppliedBy,
  };
}

function parseArtifact(raw: Record<string, unknown>, mixed: boolean) {
  const receivedArtifact = object(raw.artifact, "artifact");
  const fields = ["id", "sha256", "size", "media_type"];
  exactKeys(receivedArtifact, fields, mixed ? ["pages"] : [], "artifact");
  const id = string(receivedArtifact.id, "artifact.id");
  const artifactHash = string(receivedArtifact.sha256, "artifact.sha256");
  const size = safeInteger(receivedArtifact.size, "artifact.size", 0);
  const mediaType = string(receivedArtifact.media_type, "artifact.media_type");
  if (
    [...id].length < 1 ||
    [...id].length > 128 ||
    !sha.test(artifactHash) ||
    (size > maxTextBytes && !raw.profile_fingerprint) ||
    mediaType !== "text/markdown; charset=utf-8" ||
    !raw.attachment_id ||
    !raw.build_id
  ) {
    malformed("artifact authority is invalid");
  }
  const result = { id, sha256: artifactHash, size, mediaType };
  if (!mixed) return result;
  const pages = receivedArtifact.pages;
  if (!Array.isArray(pages)) malformed("missing PDF pages");
  return { ...result, pages: pages.map((page) => safeInteger(page, "page", 1)) };
}

function identity(value: unknown, field: string): string {
  const result = string(value, field);
  if (result !== "" && !sha.test(result)) malformed(`${field} is invalid`);
  return result;
}

export async function readVerifiedRenditionText(
  session: string,
  source: SelectedSource,
  authorizationRevision: number,
  ready: ReadyRenditionText,
  signal: AbortSignal,
  onScanFailed: () => void,
): Promise<string> {
  const read = (r: Reading, readSignal = signal) =>
    readSections(session, source, authorizationRevision, r, readSignal);
  const typed = await read(ready);
  if (!ready.scanned) return typed[0].text;
  let extra: typeof typed = [];
  try {
    if (ready.scanned.artifact.size > maxTextBytes) throw new Error("Scanned text is too large.");
    const scanSignal = AbortSignal.any([signal, AbortSignal.timeout(5000)]);
    extra = (await read(ready.scanned, scanSignal)).filter(
      (s) => !ready.artifact.pages?.includes(s.page),
    );
  } catch (cause) {
    if (signal.aborted || (cause instanceof APIError && cause.status === 401)) throw cause;
    onScanFailed();
  }
  const sections = typed.concat(extra).sort((a, b) => a.page - b.page);
  return sections.map((s) => s.text).join(separator) + "\n";
}

const separator = "\n\n---\n\n";
const openingFence = /`{3,}\n/y;

// A page saved as plain text is one block, whose fence is longer than any
// backtick run in it. Only such a page can hold the separator itself.
function literalPageEnd(markdown: string, start: number) {
  openingFence.lastIndex = start;
  const fence = openingFence.exec(markdown)?.[0].trimEnd();
  if (!fence) return start;
  const close = markdown.indexOf(`\n${fence}`, start + fence.length);
  const end = close + 1 + fence.length;
  const whole = end === markdown.length || markdown.startsWith(separator, end);
  return close >= 0 && whole ? end : start;
}

function splitPages(markdown: string) {
  const pages: string[] = [];
  let start = 0;
  for (;;) {
    const end = markdown.indexOf(separator, literalPageEnd(markdown, start));
    if (end < 0) return [...pages, markdown.slice(start)];
    pages.push(markdown.slice(start, end));
    start = end + separator.length;
  }
}

async function readSections(
  session: string,
  source: SelectedSource,
  authorizationRevision: number,
  ready: Reading,
  signal: AbortSignal,
) {
  const response = await generated.readRenditionText(
    {
      node_id: source.nodeID,
      revision: authorizationRevision,
      version_id: source.versionID,
      blob_hash: source.blobHash,
      size: source.size,
      profile_fingerprint: ready.profile.fingerprint,
      attachment_id: ready.attachmentID,
      build_id: ready.buildID,
      artifact_id: ready.artifact.id,
      ...(ready.generationID ? { generation_id: ready.generationID } : {}),
    },
    { session, headers: { Accept: "text/markdown" }, signal },
  );
  const headers = response.headers;
  if (
    headers.get("Content-Type")?.toLowerCase() !== ready.artifact.mediaType ||
    headers.get("Content-Length") !== String(ready.artifact.size) ||
    headers.get("X-Docbank-Rendition-SHA256") !== ready.artifact.sha256 ||
    headers.get("X-Docbank-Rendition-Size") !== String(ready.artifact.size) ||
    headers.get("X-Docbank-Rendition-Profile") !== ready.profile.fingerprint ||
    headers.get("X-Docbank-Rendition-Generation") !== ready.generationID ||
    headers.get("X-Docbank-Rendition-Attachment") !== ready.attachmentID ||
    headers.get("X-Docbank-Rendition-Build") !== ready.buildID ||
    headers.get("X-Docbank-Rendition-Artifact") !== ready.artifact.id
  ) {
    throw new Error("The received text disagreed with the selected rendition.");
  }
  const bytes = await readExactBody(
    response,
    ready.artifact.size,
    signal,
    "The received text disagreed with the selected rendition.",
  );
  const computed = bytesToHex(sha256(bytes));
  if (computed !== ready.artifact.sha256 || !digestHeaderMatches(headers, computed)) {
    throw new Error("The received text disagreed with the selected rendition.");
  }
  let artifact: string;
  try {
    artifact = new TextDecoder("utf-8", { fatal: true }).decode(bytes);
  } catch {
    throw new Error("The verified text rendition is not valid UTF-8.");
  }
  const parsed = parseRenditionMarkdown(artifact);
  if (parsed.buildID !== ready.buildID || parsed.source.sha256 !== source.blobHash) {
    throw new Error("The received text disagreed with the selected rendition.");
  }
  const pages = ready.artifact.pages;
  const sections = pages ? splitPages(parsed.markdown.replace(/\n$/, "")) : [parsed.markdown];
  if (pages && pages.length !== sections.length) malformed("PDF page count mismatch");
  const provider = headers.get("X-Docbank-Rendition-Provider-ID");
  return sections.map((section, i) => ({
    page: pages?.[i] ?? 1,
    text: unescapeText(section, provider === imageUnderstandingProvider),
  }));
}

// Reads one block of plain text, or a transcript's blocks. Text saved by an
// earlier version has no such blocks.
function literalText(markdown: string) {
  const end = markdown.endsWith("\n") ? "\n" : "";
  const blocks = splitPages(markdown.slice(0, markdown.length - end.length));
  if (blocks.some((block) => literalPageEnd(block, 0) !== block.length || !block)) return undefined;
  const texts = blocks.map((block) =>
    block.slice(block.indexOf("\n") + 1, block.lastIndexOf("\n")),
  );
  return texts.join(separator) + end;
}

function unescapeText(markdown: string, imageUnderstanding: boolean) {
  const literal = literalText(markdown);
  if (literal !== undefined) return literal;
  if (!imageUnderstanding)
    return markdown.replace(
      codeOrEscape,
      (match, _ticks: string | undefined, punctuation: string | undefined) => punctuation ?? match,
    );
  return markdown.replace(
    literalBlocks,
    (_match, fence: string | undefined, text: string, punctuation: string) =>
      fence === undefined ? punctuation : text,
  );
}
