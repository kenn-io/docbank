import { sha256 } from "@noble/hashes/sha2.js";
import { bytesToHex } from "@noble/hashes/utils.js";
import { buildRecipientPackage, discardRecipientPackages } from "./generated/docbank.js";
import type { BatesExport, RecipientPackageDownload } from "./generated/docbank.js";
import type { NumberingInputs } from "./redactionNumbering.js";
import {
  decodePreparation,
  decodeReview,
  maxRedactionJSON,
  parseRedactionMasksFile,
  requireRedaction as check,
  redactionObject as object,
  redactionInteger as integer,
  redactionHash as hash,
} from "./redaction.js";
import { pageDigest, type PageBinding } from "./pages.js";

const root = "/api/daemon/web-download/file";
const metadataLimit = 256 << 10;
export const maxRecipientPackageDocuments = 16;
export const maxRecipientPackagePages = 64;
export const maxRecipientPackageBytes = 512 << 20;
export const maxRecipientPackageRequestBytes = 17 << 20;
const uuidV4 = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
const sha256Hex = /^[0-9a-f]{64}$/;
const textDecoder = new TextDecoder("utf-8", { fatal: true });
const textEncoder = new TextEncoder();

export interface RecipientPackageEntry {
  inputs: NumberingInputs;
  artifact: BatesExport;
}

interface NumberedRecipeBindings {
  preparation_sha256: string;
  decisions_sha256: string;
  review_sha256: string;
  resolved_sha256: string;
  page_count: number;
}

function numberedRecipeBindings(artifact: BatesExport): NumberedRecipeBindings | null {
  if (!artifact.namespace || !artifact.recipe || typeof artifact.recipe !== "object") return null;
  if (Array.isArray(artifact.recipe)) return null;
  const r = artifact.recipe as Record<string, unknown>;
  if (r.contract !== "native-pdf-numbered/v1") return null;
  if (
    typeof r.preparation_sha256 !== "string" ||
    !sha256Hex.test(r.preparation_sha256) ||
    typeof r.decisions_sha256 !== "string" ||
    !sha256Hex.test(r.decisions_sha256) ||
    typeof r.review_sha256 !== "string" ||
    !sha256Hex.test(r.review_sha256) ||
    typeof r.resolved_sha256 !== "string" ||
    !sha256Hex.test(r.resolved_sha256) ||
    typeof r.page_count !== "number" ||
    !Number.isSafeInteger(r.page_count) ||
    r.page_count !== artifact.page_count
  )
    return null;
  return {
    preparation_sha256: r.preparation_sha256,
    decisions_sha256: r.decisions_sha256,
    review_sha256: r.review_sha256,
    resolved_sha256: r.resolved_sha256,
    page_count: r.page_count,
  };
}

export function isNumberedRedactionExport(artifact: BatesExport): boolean {
  return artifact.state === "verified" && numberedRecipeBindings(artifact) !== null;
}

function parseJSONFile(bytes: Uint8Array, label: string, maxBytes: number): unknown {
  if (bytes.byteLength > maxBytes) throw new Error(`${label} file exceeds the 16 MiB limit.`);
  let text: string;
  try {
    text = textDecoder.decode(bytes);
  } catch {
    throw new Error(`${label} file is not valid UTF-8 JSON.`);
  }
  try {
    return JSON.parse(text);
  } catch {
    throw new Error(`${label} file is not valid JSON.`);
  }
}

function readPreparationSelection(raw: unknown): PageBinding {
  if (!raw || typeof raw !== "object" || Array.isArray(raw))
    throw new Error("Preparation file is not a valid Docbank preparation.");
  const sel = (raw as Record<string, unknown>).selection;
  if (!sel || typeof sel !== "object" || Array.isArray(sel))
    throw new Error("Preparation file is not a valid Docbank preparation.");
  const o = sel as Record<string, unknown>;
  const src = o.source;
  if (!src || typeof src !== "object" || Array.isArray(src))
    throw new Error("Preparation file is not a valid Docbank preparation.");
  const s = src as Record<string, unknown>;
  if (
    typeof o.node_id !== "number" ||
    !Number.isSafeInteger(o.node_id) ||
    o.node_id < 1 ||
    typeof o.revision !== "number" ||
    !Number.isSafeInteger(o.revision) ||
    o.revision < 1 ||
    typeof s.version_id !== "string" ||
    !uuidV4.test(s.version_id) ||
    typeof s.sha256 !== "string" ||
    !sha256Hex.test(s.sha256) ||
    typeof s.size !== "number" ||
    !Number.isSafeInteger(s.size) ||
    s.size < 1
  )
    throw new Error("Preparation file is not a valid Docbank preparation.");
  return {
    node_id: o.node_id,
    revision: o.revision,
    source: { version_id: s.version_id, sha256: s.sha256, size: s.size },
  };
}

export function parseSavedRecipientReviewFiles(
  files: { preparation: Uint8Array; masks: Uint8Array; review: Uint8Array },
  artifact: BatesExport,
): NumberingInputs {
  const bindings = numberedRecipeBindings(artifact);
  if (!bindings)
    throw new Error("Recipient ZIPs are available only for completed numbered redactions.");
  const rawPrep = parseJSONFile(files.preparation, "Preparation", maxRedactionJSON);
  let preparation;
  try {
    preparation = decodePreparation(rawPrep, readPreparationSelection(rawPrep));
  } catch (cause) {
    if (cause instanceof Error && cause.message.startsWith("Preparation file")) throw cause;
    throw new Error("Preparation file is not a valid Docbank preparation.");
  }
  const prepDigest = pageDigest({
    ...preparation,
    selection: { node_id: preparation.selection.node_id, source: preparation.selection.source },
  });
  if (prepDigest !== bindings.preparation_sha256)
    throw new Error("Preparation file does not match this kept PDF.");
  const masks = parseRedactionMasksFile(files.masks, preparation);
  const rawReview = parseJSONFile(files.review, "Review", maxRedactionJSON);
  let review;
  try {
    review = decodeReview(rawReview, preparation, masks);
  } catch {
    throw new Error("Review file does not match the preparation and masks files.");
  }
  if (
    review.preparation_sha256 !== bindings.preparation_sha256 ||
    review.decisions_sha256 !== bindings.decisions_sha256 ||
    review.resolved.sha256 !== bindings.resolved_sha256 ||
    review.sha256 !== bindings.review_sha256 ||
    review.resolved.page_count !== bindings.page_count
  )
    throw new Error("Review files do not match this kept PDF.");
  const inputs: NumberingInputs = { preparation, masks, review };
  recipientText(inputs);
  const requestSize = textEncoder.encode(
    JSON.stringify({
      allocation_id: artifact.allocation_id,
      preparation,
      masks,
      review_sha256: review.sha256,
    }),
  ).length;
  if (requestSize > maxRedactionJSON)
    throw new Error("Review files exceed the 16 MiB upload limit.");
  return inputs;
}

export function recipientText(inputs: NumberingInputs): { size: number; sha256: string } {
  const plan = inputs.review.resolved;
  integer(plan.page_count, 1, 16);
  const chunks: string[] = [];
  let page = 1,
    size = plan.page_count;
  const encoder = new TextEncoder();
  for (const run of plan.runs) {
    integer(run.page, page, plan.page_count);
    check(typeof run.text === "string");
    size += encoder.encode(run.text).length;
    check(size <= 16 << 20);
    while (page < run.page) {
      chunks.push("\f");
      page++;
    }
    chunks.push(run.text);
  }
  while (page++ <= plan.page_count) chunks.push("\f");
  return { size, sha256: bytesToHex(sha256(encoder.encode(chunks.join("")))) };
}

export function validateRecipientPackageBatch(entries: readonly RecipientPackageEntry[]): void {
  if (entries.length < 1) throw new Error("Select at least one completed numbered redaction.");
  if (entries.length > maxRecipientPackageDocuments)
    throw new Error(`Recipient ZIPs accept at most ${maxRecipientPackageDocuments} documents.`);
  const allocations = new Set<string>();
  const labels = new Set<string>();
  let totalPages = 0;
  let totalBytes = 0;
  for (const { inputs, artifact } of entries) {
    if (allocations.has(artifact.allocation_id))
      throw new Error("Each completed numbered redaction can appear only once in a recipient ZIP.");
    allocations.add(artifact.allocation_id);
    if (
      artifact.page_count < 1 ||
      artifact.page_count > 16 ||
      artifact.pages.length !== artifact.page_count
    )
      throw new Error("Each document in a recipient ZIP must have between 1 and 16 pages.");
    totalPages += artifact.page_count;
    if (totalPages > maxRecipientPackagePages)
      throw new Error(`Recipient ZIPs accept at most ${maxRecipientPackagePages} pages in total.`);
    if (artifact.size >= maxRecipientPackageBytes - totalBytes)
      throw new Error("Selected PDFs exceed the 512 MiB recipient ZIP limit.");
    totalBytes += artifact.size;
    for (const page of artifact.pages) {
      if (!page.label || textEncoder.encode(page.label).length > 256 || /[,\r\n]/.test(page.label))
        throw new Error(`Label "${page.label}" cannot be imported in a recipient ZIP.`);
      if (labels.has(page.label))
        throw new Error(`Duplicate Bates label "${page.label}" across selected documents.`);
      labels.add(page.label);
    }
    recipientText(inputs);
  }
  const requestSize = textEncoder.encode(
    JSON.stringify({
      documents: entries.map(({ inputs, artifact }) => ({
        allocation_id: artifact.allocation_id,
        preparation: inputs.preparation,
        masks: inputs.masks,
        review_sha256: inputs.review.sha256,
      })),
    }),
  ).length;
  if (requestSize > maxRecipientPackageRequestBytes)
    throw new Error("Selected review files exceed the 17 MiB upload limit.");
}

export function decodeRecipientPackage(
  value: unknown,
  entries: readonly RecipientPackageEntry[],
): RecipientPackageDownload {
  check(entries.length >= 1 && entries.length <= maxRecipientPackageDocuments);
  const o = object(
    value,
    ["contract", "id", "receipt", "size", "sha256", "expires_at", "url", "name", "verification"],
    ["$schema"],
  );
  check(
    o.contract === "native-pdf-recipient-download/v1" &&
      o.verification === "masks_text_and_numbers" &&
      o.name === "recipient.zip" &&
      typeof o.id === "string" &&
      /^[0-9a-f]{48}$/.test(o.id) &&
      typeof o.expires_at === "string" &&
      Number.isFinite(Date.parse(o.expires_at)),
  );
  integer(o.size, 1, maxRecipientPackageBytes);
  hash(o.sha256);
  check(typeof o.url === "string" && o.url.startsWith(root + "?"));
  const url = new URL(o.url, "https://download.invalid");
  const ticket = url.searchParams.get("ticket");
  check(
    url.pathname === root &&
      !url.hash &&
      url.searchParams.size === 1 &&
      ticket !== null &&
      /^[A-Za-z0-9_-]{43}$/.test(ticket) &&
      o.url === root + "?ticket=" + ticket,
  );
  const receipt = object(o.receipt, [
    "contract",
    "document_count",
    "page_count",
    "dat_profile",
    "opt_profile",
    "load_file",
    "page_map",
    "mapping",
    "documents",
  ]);
  const totalPages = entries.reduce((sum, entry) => sum + entry.artifact.page_count, 0);
  check(
    receipt.contract === "native-pdf-recipient-package/v1" &&
      receipt.document_count === entries.length &&
      receipt.page_count === totalPages &&
      Array.isArray(receipt.documents) &&
      receipt.documents.length === entries.length,
  );
  const file = (entryValue: unknown, path: string, max: number) => {
    const f = object(entryValue, ["path", "size", "sha256"]);
    check(f.path === path);
    integer(f.size, 1, max);
    hash(f.sha256);
    return f;
  };
  for (let index = 0; index < entries.length; index++) {
    const { inputs, artifact } = entries[index]!;
    const ordinal = index + 1;
    const stem = String(ordinal).padStart(6, "0");
    const d = object(receipt.documents[index], [
      "ordinal",
      "document_id",
      "allocation_id",
      "namespace_id",
      "artifact_manifest_sha256",
      "recipe_sha256",
      "review_sha256",
      "page_count",
      "labels",
      "pdf",
      "text",
    ]);
    const labels = artifact.pages.map((p) => p.label);
    check(
      artifact.namespace &&
        d.ordinal === ordinal &&
        d.document_id === labels[0] &&
        d.allocation_id === artifact.allocation_id &&
        d.namespace_id === artifact.namespace.namespace_id &&
        d.artifact_manifest_sha256 === artifact.manifest_sha256 &&
        d.recipe_sha256 === artifact.recipe_sha256 &&
        d.review_sha256 === inputs.review.sha256 &&
        d.page_count === artifact.page_count &&
        pageDigest(d.labels) === pageDigest(labels),
    );
    for (const label of labels)
      check(textEncoder.encode(label).length <= 256 && !/[,\r\n]/.test(label));
    const pdf = file(d.pdf, `VOL001/PDF/${stem}.pdf`, maxRecipientPackageBytes);
    check(pdf.size === artifact.size && pdf.sha256 === artifact.blob_sha256);
    const text = file(d.text, `VOL001/TEXT/${stem}.txt`, 16 << 20),
      expected = recipientText(inputs);
    check(text.size === expected.size && text.sha256 === expected.sha256);
  }
  file(receipt.load_file, "VOL001/DATA.DAT", metadataLimit);
  file(receipt.page_map, "VOL001/DATA.OPT", metadataLimit);
  file(receipt.mapping, "mapping.json", metadataLimit);
  const profileKeys = [
    "id",
    "field",
    "qualifier",
    "newline_in_field",
    "header_row",
    "columns",
    "encoding",
    "date_format",
    "declared_timezone",
  ];
  const dat = object(receipt.dat_profile, profileKeys),
    opt = object(receipt.opt_profile, profileKeys);
  check(
    dat.id === "dat-concordance-v1" &&
      dat.field === 20 &&
      dat.qualifier === 254 &&
      dat.newline_in_field === 174 &&
      dat.header_row === true &&
      pageDigest(dat.columns) ===
        pageDigest(["DOCID", "LABELSET", "BEGBATES", "ENDBATES", "PDF", "TEXT", "PAGECOUNT"]),
  );
  check(
    opt.id === "opt-standard-v1" &&
      opt.field === 44 &&
      opt.qualifier === 0 &&
      opt.newline_in_field === 0 &&
      opt.header_row === false &&
      pageDigest(opt.columns) ===
        pageDigest([
          "ImageKey",
          "VolumeName",
          "ImagePath",
          "DocumentBreak",
          "FolderBreak",
          "BoxBreak",
          "PageCount",
        ]),
  );
  for (const profile of [dat, opt])
    check(
      profile.encoding === "utf-8" &&
        profile.date_format === "" &&
        profile.declared_timezone === "",
    );
  return o as unknown as RecipientPackageDownload;
}

export async function prepareRecipientPackage(
  session: string,
  entries: readonly RecipientPackageEntry[],
  signal: AbortSignal,
) {
  validateRecipientPackageBatch(entries);
  const value = await buildRecipientPackage(
    {
      documents: entries.map(({ inputs, artifact }) => ({
        allocation_id: artifact.allocation_id,
        preparation: inputs.preparation,
        masks: inputs.masks,
        review_sha256: inputs.review.sha256,
      })),
    },
    { session, signal, responseLimit: metadataLimit },
  );
  return decodeRecipientPackage(value, entries);
}

export function releaseRecipientPackage(session: string, signal?: AbortSignal, keepalive = false) {
  return discardRecipientPackages({ session, signal, keepalive });
}

function coverSheetCode(value: string): string {
  let fence = "`";
  while (value.includes(fence)) fence += "`";
  if (value.startsWith("`") || value.endsWith("`") || value.startsWith(" ") || value.endsWith(" "))
    return `${fence} ${value} ${fence}`;
  return `${fence}${value}${fence}`;
}

function coverSheetTableCode(value: string): string {
  return coverSheetCode(value.replaceAll("|", "\\|"));
}

export function formatRecipientCoverSheet(result: RecipientPackageDownload): string {
  const receipt = result.receipt;
  const receiptSHA256 = pageDigest(receipt);
  const lines = [
    "# Delivery Cover Sheet",
    "",
    `- **Archive:** ${coverSheetCode(result.name)}`,
    `- **Archive size:** ${result.size} bytes`,
    `- **Archive SHA-256:** \`${result.sha256}\``,
    `- **Receipt SHA-256:** \`${receiptSHA256}\``,
    `- **Contract:** \`${receipt.contract}\``,
    `- **Documents:** ${receipt.document_count}`,
    `- **Pages:** ${receipt.page_count}`,
    "- **Verification:** `masks_text_and_numbers`",
    "",
    "## Package contents",
    "",
    `- **Load file (\`dat-concordance-v1\`, UTF-8):** \`${receipt.load_file.path}\` (${receipt.load_file.size} bytes, SHA-256 \`${receipt.load_file.sha256}\`)`,
    `- **Page map (\`opt-standard-v1\`, UTF-8):** \`${receipt.page_map.path}\` (${receipt.page_map.size} bytes, SHA-256 \`${receipt.page_map.sha256}\`)`,
    `- **Field mapping:** \`${receipt.mapping.path}\` (${receipt.mapping.size} bytes, SHA-256 \`${receipt.mapping.sha256}\`)`,
    `- **Receipt:** \`receipt.json\` (SHA-256 \`${receiptSHA256}\`)`,
    "",
    "## Delivered documents",
    "",
    "| # | Document ID | Begin Bates | End Bates | Pages | PDF | PDF SHA-256 | Text | Text SHA-256 |",
    "| ---: | --- | --- | --- | ---: | --- | --- | --- | --- |",
    ...receipt.documents.map((d) => {
      const first = d.labels[0] ?? "";
      const last = d.labels.at(-1) ?? "";
      return `| ${d.ordinal} | ${coverSheetTableCode(d.document_id)} | ${coverSheetTableCode(first)} | ${coverSheetTableCode(last)} | ${d.page_count} | \`${d.pdf.path}\` | \`${d.pdf.sha256}\` | \`${d.text.path}\` | \`${d.text.sha256}\` |`;
    }),
    "",
    "## Verification boundary",
    "",
    "PDF masks, reviewed text, and visible Bates labels were checked against the sender's private reviews when this archive was built. Unmasked image content and producer identity are not proven. Compare the whole-archive SHA-256 above against the delivered ZIP before importing.",
    "",
  ];
  return lines.join("\n");
}
