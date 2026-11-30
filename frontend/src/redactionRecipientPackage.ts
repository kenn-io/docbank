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
const uuidV4 = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
const sha256Hex = /^[0-9a-f]{64}$/;
const textDecoder = new TextDecoder("utf-8", { fatal: true });
const textEncoder = new TextEncoder();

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

export function decodeRecipientPackage(
  value: unknown,
  inputs: NumberingInputs,
  artifact: BatesExport,
): RecipientPackageDownload {
  const o = object(
    value,
    [
      "contract",
      "id",
      "allocation_id",
      "receipt",
      "size",
      "sha256",
      "expires_at",
      "url",
      "name",
      "verification",
    ],
    ["$schema"],
  );
  check(
    o.contract === "native-pdf-recipient-download/v1" &&
      o.verification === "masks_text_and_numbers" &&
      o.allocation_id === artifact.allocation_id &&
      o.name === "recipient.zip" &&
      typeof o.id === "string" &&
      /^[0-9a-f]{48}$/.test(o.id) &&
      typeof o.expires_at === "string" &&
      Number.isFinite(Date.parse(o.expires_at)),
  );
  integer(o.size, 1, 512 << 20);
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
  check(
    receipt.contract === "native-pdf-recipient-package/v1" &&
      receipt.document_count === 1 &&
      receipt.page_count === artifact.page_count &&
      Array.isArray(receipt.documents) &&
      receipt.documents.length === 1,
  );
  const d = object(receipt.documents[0], [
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
      d.ordinal === 1 &&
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
    check(new TextEncoder().encode(label).length <= 256 && !/[,\r\n]/.test(label));
  const file = (value: unknown, path: string, max: number) => {
    const f = object(value, ["path", "size", "sha256"]);
    check(f.path === path);
    integer(f.size, 1, max);
    hash(f.sha256);
    return f;
  };
  const pdf = file(d.pdf, "VOL001/PDF/000001.pdf", 512 << 20);
  check(pdf.size === artifact.size && pdf.sha256 === artifact.blob_sha256);
  const text = file(d.text, "VOL001/TEXT/000001.txt", 16 << 20),
    expected = recipientText(inputs);
  check(text.size === expected.size && text.sha256 === expected.sha256);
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
  inputs: NumberingInputs,
  artifact: BatesExport,
  signal: AbortSignal,
) {
  recipientText(inputs);
  const value = await buildRecipientPackage(
    {
      allocation_id: artifact.allocation_id,
      preparation: inputs.preparation,
      masks: inputs.masks,
      review_sha256: inputs.review.sha256,
    },
    { session, signal, responseLimit: metadataLimit },
  );
  return decodeRecipientPackage(value, inputs, artifact);
}

export function releaseRecipientPackage(session: string, signal?: AbortSignal, keepalive = false) {
  return discardRecipientPackages({ session, signal, keepalive });
}
