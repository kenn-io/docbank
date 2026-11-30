import { APIError, sessionJSON, sessionResponse } from "./api-transport.js";
import { decodePageFrame, pageDigest, type PageBinding } from "./pages.js";
import { checkMaskBudget } from "./pdfTextSelection.js";
import type {
  PDFRedactionBox,
  PDFRedactionPage,
  RedactionPreparation,
  RedactionMask,
  RedactionReview,
  RedactionPreview,
  PDFRedactionSelector,
} from "./generated/docbank.js";

export const redactionRoot = "/api/v1/redaction";
export const maxRedactionJSON = 16 << 20;
export const maxRedactionMaskBytes = 1 << 20;
const uuidV4 = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
const sha256Hex = /^[0-9a-f]{64}$/;
const maskEncoder = new TextEncoder();
const maskDecoder = new TextDecoder("utf-8", { fatal: true });
export function requireRedaction(condition: unknown): asserts condition {
  if (!condition) throw new Error("The redaction response disagrees with this document or review.");
}
export function redactionObject(
  value: unknown,
  keys: string[],
  optional: string[] = [],
): Record<string, unknown> {
  requireRedaction(!!value && typeof value === "object" && !Array.isArray(value));
  const o = value as Record<string, unknown>;
  requireRedaction(
    keys.every((k) => Object.hasOwn(o, k)) &&
      Object.keys(o).every((k) => keys.includes(k) || optional.includes(k)),
  );
  return o;
}
export function redactionInteger(value: unknown, min = 0, max = Number.MAX_SAFE_INTEGER): number {
  requireRedaction(
    typeof value === "number" && Number.isSafeInteger(value) && value >= min && value <= max,
  );
  return value;
}
export function redactionHash(value: unknown): string {
  requireRedaction(typeof value === "string" && /^[0-9a-f]{64}$/.test(value));
  return value;
}
function array(value: unknown, max = 1000000): unknown[] {
  requireRedaction(Array.isArray(value) && value.length <= max);
  return value;
}
const same = (a: unknown, b: unknown) => pageDigest(a) === pageDigest(b);
function span(value: unknown, max: number) {
  const o = redactionObject(value, ["start", "end"]);
  redactionInteger(o.start, 0, max);
  redactionInteger(o.end, o.start as number, max);
}
export function checkRedactionBox(value: unknown, pages: PDFRedactionPage[]): PDFRedactionBox {
  const o = redactionObject(value, ["page", "frame_sha256", "x0", "y0", "x1", "y1"]);
  const p = pages[redactionInteger(o.page, 1, pages.length) - 1]!;
  requireRedaction(o.frame_sha256 === p.frame_sha256);
  const x0 = redactionInteger(o.x0, 0, p.width),
    y0 = redactionInteger(o.y0, 0, p.height);
  redactionInteger(o.x1, x0 + 1, p.width);
  redactionInteger(o.y1, y0 + 1, p.height);
  return o as unknown as PDFRedactionBox;
}
function checkPages(value: unknown): PDFRedactionPage[] {
  const pages = array(value, 16);
  requireRedaction(pages.length > 0);
  for (const [i, p] of pages.entries()) {
    const o = redactionObject(p, ["number", "frame_sha256", "width", "height", "span"]);
    requireRedaction(o.number === i + 1);
    redactionHash(o.frame_sha256);
    redactionInteger(o.width, 1, 1 << 30);
    redactionInteger(o.height, 1, 1 << 30);
    span(o.span, maxRedactionJSON);
  }
  return pages as PDFRedactionPage[];
}

export function decodePreparation(value: unknown, expected: PageBinding): RedactionPreparation {
  const o = redactionObject(
    value,
    ["contract", "selection", "frames", "evidence", "evidence_sha256", "map"],
    ["$schema"],
  );
  requireRedaction(o.contract === "native-pdf-preparation/v1" && same(o.selection, expected));
  const map = redactionObject(o.map, [
    "contract",
    "sha256",
    "pdf_sha256",
    "evidence_sha256",
    "text",
    "pages",
    "atoms",
    "units",
    "gaps",
  ]);
  requireRedaction(
    map.contract === "aligned-text/v1" &&
      map.pdf_sha256 === expected.source.sha256 &&
      map.evidence_sha256 === o.evidence_sha256 &&
      typeof map.text === "string",
  );
  const { sha256: mapHash, ...mapIdentity } = map;
  requireRedaction(redactionHash(mapHash) === pageDigest(mapIdentity));
  const pages = checkPages(map.pages),
    frames = array(o.frames, 16);
  requireRedaction(frames.length === pages.length);
  frames.forEach((f, i) => {
    const frame = decodePageFrame(f, expected.source, i + 1),
      p = pages[i]!;
    requireRedaction(
      pageDigest(frame) === p.frame_sha256 && frame.width === p.width && frame.height === p.height,
    );
  });
  const textSize = new TextEncoder().encode(map.text as string).length;
  for (const atom of array(map.atoms)) {
    const a = redactionObject(atom, ["span", "boxes"]);
    span(a.span, textSize);
    array(a.boxes).forEach((b) => checkRedactionBox(b, pages));
  }
  requireRedaction(array(map.units).length === 0);
  for (const gap of array(map.gaps)) {
    const g = redactionObject(gap, ["box", "anchor"], ["unordered"]);
    checkRedactionBox(g.box, pages);
    redactionInteger(g.anchor, 0, textSize);
    requireRedaction(g.unordered === undefined || typeof g.unordered === "boolean");
  }
  const evidence = redactionObject(o.evidence, [
    "contract",
    "source",
    "page_runtime_fingerprint",
    "renderer_sha256",
    "pages",
  ]);
  requireRedaction(
    evidence.contract === "native-pdf-evidence/v1" && same(evidence.source, expected.source),
  );
  redactionHash(evidence.page_runtime_fingerprint);
  redactionHash(evidence.renderer_sha256);
  requireRedaction(redactionHash(o.evidence_sha256) === pageDigest(evidence));
  const observations = array(evidence.pages, 16);
  requireRedaction(observations.length === pages.length);
  for (const [i, p] of observations.entries()) {
    const e = redactionObject(p, ["number", "glyphs", "non_text_bounds"]);
    requireRedaction(e.number === i + 1);
    for (const g of array(e.glyphs)) {
      const glyph = redactionObject(g, ["text", "bounds", "gap_reason"]);
      requireRedaction(typeof glyph.text === "string" && typeof glyph.gap_reason === "string");
      requireRedaction(array(glyph.bounds, 4).length === 4);
      (glyph.bounds as unknown[]).forEach((n) => redactionInteger(n, -Number.MAX_SAFE_INTEGER));
    }
    for (const b of array(e.non_text_bounds)) {
      requireRedaction(array(b, 4).length === 4);
      (b as unknown[]).forEach((n) => redactionInteger(n, -Number.MAX_SAFE_INTEGER));
    }
  }
  const { $schema: _, ...prep } = o;
  return prep as unknown as RedactionPreparation;
}

export function decodeReview(
  value: unknown,
  prep: RedactionPreparation,
  masks: RedactionMask[],
): RedactionReview {
  const o = redactionObject(
    value,
    [
      "contract",
      "selection",
      "observed_node_revision",
      "preparation_sha256",
      "decisions_sha256",
      "recipe",
      "resolved",
      "sha256",
    ],
    ["$schema"],
  );
  const selection = { node_id: prep.selection.node_id, source: prep.selection.source };
  requireRedaction(o.contract === "native-pdf-redaction-review/v1" && same(o.selection, selection));
  redactionInteger(o.observed_node_revision, 1);
  requireRedaction(o.preparation_sha256 === pageDigest({ ...prep, selection }));
  const decisions = masks
    .map((m) => ({
      id: m.id,
      member_id: selection.source.version_id,
      action: "redact",
      reason: "",
      label: "",
      uncertain: false,
      selector: m.selector,
    }))
    .sort((a, b) => a.id.localeCompare(b.id));
  requireRedaction(o.decisions_sha256 === pageDigest(decisions));
  const recipe = redactionObject(o.recipe, [
    "contract",
    "dpi",
    "font_sha256",
    "max_axis",
    "max_pixels",
    "max_staging_bytes",
    "padding_pixels",
    "page_timeout_seconds",
    "qualified_peak_rss_bytes",
    "renderer_sha256",
    "wasm_memory_bytes",
    "writer_version",
  ]);
  requireRedaction(recipe.contract === "raster-redaction/v1");
  redactionHash(recipe.font_sha256);
  redactionHash(recipe.renderer_sha256);
  for (const key of [
    "dpi",
    "max_axis",
    "max_pixels",
    "max_staging_bytes",
    "padding_pixels",
    "page_timeout_seconds",
    "qualified_peak_rss_bytes",
    "wasm_memory_bytes",
  ])
    redactionInteger(recipe[key]);
  requireRedaction(recipe.dpi === 300 && typeof recipe.writer_version === "string");
  const resolved = redactionObject(o.resolved, [
    "contract",
    "sha256",
    "map_sha256",
    "recipe_sha256",
    "page_count",
    "pages",
    "gaps",
    "redact_boxes",
    "removed",
    "runs",
    "uncertain_decision_ids",
    "regions",
  ]);
  requireRedaction(
    resolved.contract === "redaction-plan/v1" &&
      resolved.map_sha256 === prep.map.sha256 &&
      resolved.recipe_sha256 === pageDigest(recipe),
  );
  const pages = checkPages(resolved.pages);
  requireRedaction(same(pages, prep.map.pages) && resolved.page_count === pages.length);
  array(resolved.redact_boxes).forEach((b) => checkRedactionBox(b, pages));
  requireRedaction(same(resolved.gaps, prep.map.gaps));
  array(resolved.removed);
  array(resolved.runs);
  array(resolved.uncertain_decision_ids);
  array(resolved.regions);
  const { sha256: resolvedSHA, ...resolvedIdentity } = resolved;
  requireRedaction(redactionHash(resolvedSHA) === pageDigest(resolvedIdentity));
  const { $schema: _, observed_node_revision: __, sha256: reviewSHA, ...identity } = o;
  requireRedaction(redactionHash(reviewSHA) === pageDigest(identity));
  const { $schema: ___, ...review } = o;
  return review as unknown as RedactionReview;
}

export function decodeExpansion(
  value: unknown,
  prep: RedactionPreparation,
  masks: RedactionMask[],
): RedactionMask {
  const o = redactionObject(
    value,
    ["code", "decision_ids", "expanded"],
    ["expanded_boxes", "expanded_map_sha256", "expanded_spans"],
  );
  requireRedaction(
    o.code === "selection_expansion_required" && o.expanded_map_sha256 === prep.map.sha256,
  );
  const ids = array(o.decision_ids, 1);
  requireRedaction(ids.length === 1 && masks.some((m) => m.id === ids[0]));
  const original = masks.find((m) => m.id === ids[0])!;
  let textBytes: Uint8Array | undefined;
  const textSpan = (value: unknown) => {
    const bytes = (textBytes ??= maskEncoder.encode(prep.map.text));
    span(value, bytes.length);
    const s = value as { start: number; end: number };
    requireRedaction(
      s.start < s.end &&
        isUTF8Boundary(bytes, s.start) &&
        isUTF8Boundary(bytes, s.end) &&
        textMaskPages(prep, s).length > 0,
    );
    maskDecoder.decode(bytes.subarray(s.start, s.end));
    return s;
  };
  let expanded = o.expanded;
  if (expanded === null) {
    requireRedaction(original.selector.kind === "text");
    const spans = array(o.expanded_spans, 1024).map(textSpan);
    const source = original.selector.span!;
    requireRedaction(spansCover(spans, source));
    expanded = { kind: "rectangle", map_sha256: prep.map.sha256, boxes: o.expanded_boxes };
  }
  const selector = redactionObject(
    expanded,
    ["kind", "map_sha256"],
    ["boxes", "pages", "span", "unit_id"],
  );
  requireRedaction(selector.map_sha256 === prep.map.sha256);
  if (selector.kind === "rectangle") {
    const boxes = array(selector.boxes, 1024);
    requireRedaction(boxes.length > 0);
    boxes.forEach((b) => checkRedactionBox(b, prep.map.pages));
    requireRedaction(
      selector.pages === undefined && selector.span === undefined && selector.unit_id === undefined,
    );
  } else if (selector.kind === "text") {
    const s = textSpan(selector.span);
    if (original.selector.kind === "text")
      requireRedaction(
        s.start <= original.selector.span!.start && s.end >= original.selector.span!.end,
      );
    requireRedaction(
      selector.boxes === undefined &&
        selector.pages === undefined &&
        selector.unit_id === undefined,
    );
  } else if (selector.kind === "page") {
    const pages = array(selector.pages, 16);
    requireRedaction(pages.length > 0);
    pages.forEach((p) => redactionInteger(p, 1, prep.frames.length));
    requireRedaction(
      selector.boxes === undefined && selector.span === undefined && selector.unit_id === undefined,
    );
  } else requireRedaction(false);
  const result = { id: ids[0] as string, selector: selector as unknown as PDFRedactionSelector };
  checkMaskBudget(masks.map((m) => (m.id === result.id ? result : m)));
  return result;
}

function isPlainObject(value: unknown): value is Record<string, unknown> {
  return !!value && typeof value === "object" && !Array.isArray(value);
}

function hasExactKeys(object: Record<string, unknown>, keys: string[]): boolean {
  const actual = Object.keys(object);
  return actual.length === keys.length && keys.every((key) => Object.hasOwn(object, key));
}

function isSafeIntInRange(value: unknown, min: number, max: number): value is number {
  return typeof value === "number" && Number.isSafeInteger(value) && value >= min && value <= max;
}

function isUTF8Boundary(bytes: Uint8Array, offset: number): boolean {
  return (
    offset === bytes.length ||
    (offset >= 0 && offset < bytes.length && (bytes[offset]! & 0xc0) !== 0x80)
  );
}

function spansCover(
  spans: { start: number; end: number }[],
  target: { start: number; end: number },
): boolean {
  const sorted = [...spans].sort((a, b) => a.start - b.start || a.end - b.end);
  let covered = target.start;
  for (const s of sorted) {
    if (s.end <= covered) continue;
    if (s.start > covered) return false;
    covered = Math.max(covered, s.end);
    if (covered >= target.end) return true;
  }
  return false;
}

export function textMaskPages(
  prep: RedactionPreparation,
  span: { start: number; end: number },
): number[] {
  return prep.map.pages
    .filter((p) => p.span.start < span.end && p.span.end > span.start)
    .map((p) => p.number);
}

export function decodeRedactionMasks(value: unknown, prep: RedactionPreparation): RedactionMask[] {
  if (!Array.isArray(value)) throw new Error("Mask file must be a JSON array of masks.");
  if (value.length === 0) throw new Error("Mask file must contain at least one mask.");
  if (value.length > 256) throw new Error("Mask file exceeds the 256-mask limit.");
  const seen = new Set<string>();
  const textBytes = maskEncoder.encode(prep.map.text);
  const masks: RedactionMask[] = [];
  for (const item of value) {
    if (!isPlainObject(item) || !hasExactKeys(item, ["id", "selector"]))
      throw new Error("Mask file contains an invalid mask entry.");
    if (typeof item.id !== "string" || !uuidV4.test(item.id))
      throw new Error("Each mask ID must be a lowercase UUIDv4.");
    if (seen.has(item.id)) throw new Error("Mask file contains duplicate mask IDs.");
    seen.add(item.id);
    if (!isPlainObject(item.selector))
      throw new Error("Mask file contains an invalid selector for this PDF.");
    const selector = item.selector;
    if (typeof selector.map_sha256 !== "string" || !sha256Hex.test(selector.map_sha256))
      throw new Error("Mask file contains an invalid selector for this PDF.");
    if (selector.map_sha256 !== prep.map.sha256)
      throw new Error("These masks are for a different PDF or version.");
    if (selector.kind === "text") {
      if (!hasExactKeys(selector, ["kind", "map_sha256", "span"]) || !isPlainObject(selector.span))
        throw new Error("Mask file contains an invalid text selector.");
      const s = selector.span;
      if (
        !hasExactKeys(s, ["start", "end"]) ||
        !isSafeIntInRange(s.start, 0, textBytes.length) ||
        !isSafeIntInRange(s.end, s.start + 1, textBytes.length) ||
        !isUTF8Boundary(textBytes, s.start) ||
        !isUTF8Boundary(textBytes, s.end)
      )
        throw new Error("Mask file contains an invalid text span for this PDF.");
      masks.push({
        id: item.id,
        selector: {
          kind: "text",
          map_sha256: selector.map_sha256,
          span: { start: s.start, end: s.end },
        },
      });
    } else if (selector.kind === "rectangle") {
      if (
        !hasExactKeys(selector, ["kind", "map_sha256", "boxes"]) ||
        !Array.isArray(selector.boxes) ||
        selector.boxes.length === 0 ||
        selector.boxes.length > 1024
      )
        throw new Error("Mask file contains an invalid rectangle selector.");
      const boxes: PDFRedactionBox[] = [];
      for (const box of selector.boxes) {
        if (
          !isPlainObject(box) ||
          !hasExactKeys(box, ["page", "frame_sha256", "x0", "y0", "x1", "y1"])
        )
          throw new Error("Mask file contains an invalid rectangle box.");
        if (!isSafeIntInRange(box.page, 1, prep.map.pages.length))
          throw new Error("Mask file references a page outside this PDF.");
        if (typeof box.frame_sha256 !== "string" || !sha256Hex.test(box.frame_sha256))
          throw new Error("Mask file contains an invalid rectangle box.");
        const p = prep.map.pages[box.page - 1]!;
        if (box.frame_sha256 !== p.frame_sha256)
          throw new Error("These masks are for a different PDF or version.");
        if (
          !isSafeIntInRange(box.x0, 0, p.width) ||
          !isSafeIntInRange(box.y0, 0, p.height) ||
          !isSafeIntInRange(box.x1, box.x0 + 1, p.width) ||
          !isSafeIntInRange(box.y1, box.y0 + 1, p.height)
        )
          throw new Error("Mask file contains a rectangle outside its page bounds.");
        boxes.push({
          page: box.page,
          frame_sha256: p.frame_sha256,
          x0: box.x0,
          y0: box.y0,
          x1: box.x1,
          y1: box.y1,
        });
      }
      masks.push({
        id: item.id,
        selector: { kind: "rectangle", map_sha256: selector.map_sha256, boxes },
      });
    } else if (selector.kind === "page") {
      if (
        !hasExactKeys(selector, ["kind", "map_sha256", "pages"]) ||
        !Array.isArray(selector.pages) ||
        selector.pages.length === 0 ||
        selector.pages.length > prep.map.pages.length
      )
        throw new Error("Mask file contains an invalid page selector.");
      const pages: number[] = [];
      let previous = 0;
      for (const pageNumber of selector.pages) {
        if (!isSafeIntInRange(pageNumber, 1, prep.map.pages.length) || pageNumber <= previous)
          throw new Error("Mask file contains an invalid page selector for this PDF.");
        previous = pageNumber;
        pages.push(pageNumber);
      }
      masks.push({
        id: item.id,
        selector: { kind: "page", map_sha256: selector.map_sha256, pages },
      });
    } else {
      throw new Error("Mask file contains an unsupported selector kind.");
    }
  }
  checkMaskBudget(masks);
  return masks;
}

export function parseRedactionMasksFile(
  bytes: Uint8Array,
  prep: RedactionPreparation,
): RedactionMask[] {
  if (bytes.byteLength > maxRedactionMaskBytes)
    throw new Error("Mask file exceeds the 1 MiB limit.");
  let text: string;
  try {
    text = maskDecoder.decode(bytes);
  } catch {
    throw new Error("Mask file is not valid UTF-8 JSON.");
  }
  let parsed: unknown;
  try {
    parsed = JSON.parse(text);
  } catch {
    throw new Error("Mask file is not valid JSON.");
  }
  return decodeRedactionMasks(parsed, prep);
}

export async function prepareRedaction(
  session: string,
  selection: PageBinding,
  signal: AbortSignal,
) {
  return decodePreparation(
    await sessionJSON<unknown>(`${redactionRoot}/prepare`, {
      session,
      signal,
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ selection }),
      responseLimit: maxRedactionJSON,
    }),
    selection,
  );
}
export async function resolveRedaction(
  session: string,
  preparation: RedactionPreparation,
  masks: RedactionMask[],
  signal: AbortSignal,
) {
  return decodeReview(
    await sessionJSON<unknown>(`${redactionRoot}/resolve`, {
      session,
      signal,
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ preparation, masks }),
      responseLimit: maxRedactionJSON,
    }),
    preparation,
    masks,
  );
}
export async function discardRedaction(
  session: string,
  preview: RedactionPreview,
  keepalive = false,
) {
  try {
    await sessionResponse(`${redactionRoot}/previews/${preview.id}`, {
      session,
      method: "DELETE",
      keepalive,
    });
  } catch (cause) {
    if (!(cause instanceof APIError && cause.status === 410)) throw cause;
  }
}
