import { sha256 } from "@noble/hashes/sha2.js";
import { bytesToHex, utf8ToBytes } from "@noble/hashes/utils.js";
import {
  SavedQueryFiltersSchemaFlagsItem,
  SavedQueryFiltersSchemaLabelsItem,
  type MissLogFilters,
} from "./generated/docbank.js";
import { timestampComparable } from "./format.js";

const maxInputBytes = 128 * 1024;
const maxCanonicalBytes = 64 * 1024;
const maxJSONDepth = 16;
const maxSafeInteger = 9_007_199_254_740_991;
const mediaFamilies = [
  "email",
  "document",
  "spreadsheet",
  "presentation",
  "image",
  "audio_video",
  "text",
  "source_code",
  "web",
  "calendar",
  "archive",
  "cad",
  "unknown",
] as const;
const textCoverageValues = [
  "complete",
  "partial",
  "failed",
  "unprocessed",
  "none",
  "unavailable",
] as const;
const qualityFields = [
  "focus_min",
  "focus_max",
  "blur_min",
  "blur_max",
  "brightness_min",
  "brightness_max",
  "framing_min",
  "framing_max",
  "aesthetics_min",
  "aesthetics_max",
  "color_red_min",
  "color_red_max",
  "color_green_min",
  "color_green_max",
  "color_blue_min",
  "color_blue_max",
] as const;
const optionalFilterFields = new Set([
  ...qualityFields,
  "document_date",
  "unevaluated",
  "paths",
  "exclude_paths",
  "collection_ids",
  "exclude_collection_ids",
  "tag_ids",
  "exclude_tag_ids",
  "person_ids",
  "people",
  "no_tags",
  "media_families",
  "mime_types",
  "extensions",
  "modified_after",
  "modified_before",
  "size_min",
  "size_max",
  "text_coverage",
  "rating_min",
  "rating_max",
  "flags",
  "labels",
  "has_duplicates",
  "collapse_duplicates",
  "kinds",
  "cameras",
  "lenses",
  "locations",
  "iso_min",
  "iso_max",
  "capture_after",
  "capture_before",
  "gps_bounds",
  "asset_ids",
  "set_ids",
]);
export const uuidV4Pattern =
  /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
const extensionPattern = /^[a-z0-9][a-z0-9_-]{0,31}$/;
const colorPattern = /^#[0-9a-f]{6}$/;
const encoder = new TextEncoder();

export type MediaFamily = (typeof mediaFamilies)[number];
export type TextCoverage = (typeof textCoverageValues)[number];

export const personRoles = [
  "author",
  "last_saved_by",
  "custodian",
  "sender",
  "recipient",
  "copied",
  "blind_copy",
  "organizer",
  "attendee",
  "participant",
  "speaker",
  "depicted",
] as const;
export type PersonRole = (typeof personRoles)[number];
export interface PersonFilter {
  person_id: string;
  roles: PersonRole[];
}

export interface QuerySort {
  field:
    | "name"
    | "path"
    | "modified_at"
    | "size"
    | "media_type"
    | "relevance"
    | "capture_time"
    | "import_time"
    | "added_time"
    | "document_date";
  direction: "asc" | "desc";
}

export interface GPSBounds {
  south: string;
  west: string;
  north: string;
  east: string;
}

export interface DocumentDateFilter {
  from: string;
  to: string;
  kinds?: string[];
  precisions?: ("exact" | "day" | "coarse")[];
}

export interface QueryFilters {
  document_date?: DocumentDateFilter;
  unevaluated?: boolean;
  focus_min?: string;
  focus_max?: string;
  blur_min?: string;
  blur_max?: string;
  brightness_min?: string;
  brightness_max?: string;
  framing_min?: string;
  framing_max?: string;
  aesthetics_min?: string;
  aesthetics_max?: string;
  color_red_min?: string;
  color_red_max?: string;
  color_green_min?: string;
  color_green_max?: string;
  color_blue_min?: string;
  color_blue_max?: string;

  rating_min?: number;
  rating_max?: number;
  flags?: SavedQueryFiltersSchemaFlagsItem[];
  labels?: SavedQueryFiltersSchemaLabelsItem[];
  kinds?: ("photo" | "video")[];
  cameras?: string[];
  lenses?: string[];
  locations?: string[];
  iso_min?: number;
  iso_max?: number;
  capture_after?: string;
  capture_before?: string;
  gps_bounds?: GPSBounds;
  asset_ids?: string[];
  set_ids?: string[];
  paths?: string[];
  exclude_paths?: string[];
  collection_ids?: string[];
  exclude_collection_ids?: string[];
  person_ids?: string[];
  people?: PersonFilter[];
  tag_ids?: string[];
  exclude_tag_ids?: string[];
  no_tags?: boolean;
  media_families?: MediaFamily[];
  mime_types?: string[];
  extensions?: string[];
  modified_after?: string;
  modified_before?: string;
  size_min?: number;
  size_max?: number;
  text_coverage?: TextCoverage[];
  has_duplicates?: boolean;
  collapse_duplicates?: boolean;
}

export interface Query {
  v: 1;
  text: string;
  syntax: "simple" | "advanced";
  mode: "lexical" | "semantic" | "hybrid";
  filters: QueryFilters;
  sort: QuerySort;
  timezone?: string;
}

export interface HighlightTerm {
  text: string;
  color: string;
}

export interface HighlightSet {
  v: 1;
  terms: HighlightTerm[];
}

export function parseQuery(raw: string): Query {
  preflightJSON(raw, true);
  const input: unknown = JSON.parse(raw);
  const object = requireObject(input, "query");
  requireOnlyKeys(object, ["v", "text", "syntax", "mode", "filters", "sort", "timezone"], "query");

  const filtersInput = object.filters === undefined ? {} : requireObject(object.filters, "filters");
  requireOnlyKeys(filtersInput, [...optionalFilterFields], "filters");
  const sortInput = object.sort === undefined ? {} : requireObject(object.sort, "sort");
  requireOnlyKeys(sortInput, ["field", "direction"], "sort");

  const normalized = normalizeQuery({
    v: optionalInteger(object.v, 1, "v"),
    text: optionalString(object.text, "", "text"),
    syntax: optionalString(object.syntax, "simple", "syntax") as Query["syntax"],
    mode: optionalString(object.mode, "lexical", "mode") as Query["mode"],
    filters: parseFilters(filtersInput),
    timezone: optionalNullableString(object.timezone, "timezone"),
    sort: {
      field: optionalString(sortInput.field, "name", "sort.field") as QuerySort["field"],
      direction: optionalString(
        sortInput.direction,
        "asc",
        "sort.direction",
      ) as QuerySort["direction"],
    },
  });
  canonicalQuery(normalized);
  return normalized;
}

export function canonicalQuery(value: Query): string {
  return canonicalForm(value).encoded;
}

/** The canonical query as a request body: the object that `canonicalQuery` encodes. */
export function canonicalQueryBody(value: Query): Query {
  return canonicalForm(value).body;
}

function copyFilter<K extends keyof QueryFilters>(
  to: QueryFilters,
  from: QueryFilters,
  field: K,
): void {
  to[field] = from[field];
}

function canonicalForm(value: Query): { body: Query; encoded: string } {
  const normalized = normalizeQuery(value);
  const filters: QueryFilters = {};
  for (const field of qualityFields) {
    if (normalized.filters[field] !== undefined) copyFilter(filters, normalized.filters, field);
  }
  if (normalized.filters.document_date) filters.document_date = normalized.filters.document_date;
  if (normalized.filters.unevaluated) filters.unevaluated = true;
  if (normalized.filters.collapse_duplicates) filters.collapse_duplicates = true;
  if (normalized.filters.collection_ids?.length)
    filters.collection_ids = normalized.filters.collection_ids;
  if (normalized.filters.exclude_collection_ids?.length)
    filters.exclude_collection_ids = normalized.filters.exclude_collection_ids;
  if (normalized.filters.exclude_paths?.length)
    filters.exclude_paths = normalized.filters.exclude_paths;
  if (normalized.filters.exclude_tag_ids?.length)
    filters.exclude_tag_ids = normalized.filters.exclude_tag_ids;
  if (normalized.filters.extensions?.length) filters.extensions = normalized.filters.extensions;
  if (normalized.filters.has_duplicates) filters.has_duplicates = true;
  if (normalized.filters.media_families?.length)
    filters.media_families = normalized.filters.media_families;
  if (normalized.filters.mime_types?.length) filters.mime_types = normalized.filters.mime_types;
  if (normalized.filters.modified_after) filters.modified_after = normalized.filters.modified_after;
  if (normalized.filters.modified_before)
    filters.modified_before = normalized.filters.modified_before;
  if (normalized.filters.no_tags) filters.no_tags = true;
  if (normalized.filters.person_ids?.length) filters.person_ids = normalized.filters.person_ids;
  if (normalized.filters.people?.length) filters.people = normalized.filters.people;
  if (normalized.filters.paths?.length) filters.paths = normalized.filters.paths;
  if (normalized.filters.size_max !== undefined) filters.size_max = normalized.filters.size_max;
  if (normalized.filters.size_min) filters.size_min = normalized.filters.size_min;
  if (normalized.filters.tag_ids?.length) filters.tag_ids = normalized.filters.tag_ids;
  if (normalized.filters.text_coverage?.length)
    filters.text_coverage = normalized.filters.text_coverage;
  for (const field of [
    "kinds",
    "cameras",
    "lenses",
    "locations",
    "asset_ids",
    "set_ids",
    "flags",
    "labels",
  ] as const) {
    if (normalized.filters[field]?.length) copyFilter(filters, normalized.filters, field);
  }
  for (const field of [
    "rating_min",
    "rating_max",
    "iso_min",
    "iso_max",
    "capture_after",
    "capture_before",
    "gps_bounds",
  ] as const) {
    if (normalized.filters[field] !== undefined) copyFilter(filters, normalized.filters, field);
  }
  // Keys follow canonical order, so the body encodes to the canonical bytes.
  const sortedFilters: QueryFilters = {};
  const fields = Object.keys(filters) as (keyof QueryFilters)[];
  for (const field of fields.sort(compareUnicodeScalars)) copyFilter(sortedFilters, filters, field);
  const body: Query = {
    filters: sortedFilters,
    mode: normalized.mode,
    sort: { direction: normalized.sort.direction, field: normalized.sort.field },
    syntax: normalized.syntax,
    text: normalized.text,
    ...(normalized.timezone === undefined ? {} : { timezone: normalized.timezone }),
    v: normalized.v,
  };
  const encoded = JSON.stringify(body);
  requireCanonicalBound(encoded, "query");
  return { body, encoded };
}

export async function queryFingerprint(value: Query): Promise<string> {
  return `sha256:${bytesToHex(sha256(utf8ToBytes(canonicalQuery(value))))}`;
}

function truncateCodePoints(value: string, max: number): string {
  const points = Array.from(value);
  return points.length > max ? points.slice(0, max).join("") : value;
}

export function missLogFiltersFromQuery(value: Query, corpus?: "photos"): MissLogFilters {
  const canonical = canonicalQueryBody(value);
  const filters = canonical.filters;
  const activeFields = Object.keys(filters);
  const out: MissLogFilters = {
    ...(corpus ? { corpus } : {}),
    syntax: canonical.syntax,
  };
  if (filters.tag_ids?.length === 1) out.tag_id = truncateCodePoints(filters.tag_ids[0], 128);
  if (filters.mime_types?.length === 1)
    out.mime_type = truncateCodePoints(filters.mime_types[0], 128);
  if (filters.paths?.length === 1) out.under_path = truncateCodePoints(filters.paths[0], 512);
  if (filters.modified_after) out.modified_since = truncateCodePoints(filters.modified_after, 64);
  if (filters.modified_before)
    out.modified_before = truncateCodePoints(filters.modified_before, 64);
  if (activeFields.length > 0) {
    out.active_fields = activeFields;
    out.scope_fingerprint = `sha256:${bytesToHex(sha256(utf8ToBytes(JSON.stringify(filters))))}`;
  }
  return out;
}

export function parseHighlightSet(raw: string): HighlightSet {
  preflightJSON(raw, false);
  const input: unknown = JSON.parse(raw);
  const object = requireObject(input, "highlight set");
  requireOnlyKeys(object, ["v", "terms"], "highlight set");
  if (!Array.isArray(object.terms)) throw new Error("highlight terms are required");
  const terms = object.terms.map((value, index) => {
    const term = requireObject(value, `terms[${index}]`);
    requireOnlyKeys(term, ["text", "color"], `terms[${index}]`);
    return {
      text: requireString(term.text, `terms[${index}].text`),
      color: requireString(term.color, `terms[${index}].color`),
    };
  });
  const normalized = normalizeHighlightSet({ v: optionalInteger(object.v, 1, "v"), terms });
  canonicalHighlightSet(normalized);
  return normalized;
}

export function canonicalHighlightSet(value: HighlightSet): string {
  const normalized = normalizeHighlightSet(value);
  const encoded = JSON.stringify({
    terms: normalized.terms.map((term) => ({ color: term.color, text: term.text })),
    v: normalized.v,
  });
  requireCanonicalBound(encoded, "highlight set");
  return encoded;
}

export async function highlightSetFingerprint(value: HighlightSet): Promise<string> {
  return `sha256:${bytesToHex(sha256(utf8ToBytes(canonicalHighlightSet(value))))}`;
}

function parsePeople(value: unknown): PersonFilter[] | undefined {
  if (value === undefined || value === null) return undefined;
  if (!Array.isArray(value)) throw new Error("People filters must be a list.");
  return value.map((item) => {
    const entry = requireObject(item, "filters.people");
    requireOnlyKeys(entry, ["person_id", "roles"], "filters.people");
    const roles = optionalStringArray(entry.roles, "filters.people.roles");
    if (!roles) throw new Error("filters.people.roles is required");
    return {
      person_id: requireString(entry.person_id, "filters.people.person_id"),
      roles: roles as PersonRole[],
    };
  });
}

function normalizePeople(value: PersonFilter[] | undefined): PersonFilter[] | undefined {
  if (value === undefined || value === null) return undefined;
  if (!Array.isArray(value)) throw new Error("People filters must be a list.");
  if (value.length > 64) throw new Error("Use at most 64 people filters.");
  const entries = value.map((entry) => {
    if (!entry || !uuidV4Pattern.test(entry.person_id))
      throw new Error("filters.people.person_id is invalid");
    const roles = normalizeSet(
      entry.roles,
      64,
      (role): role is PersonRole => (personRoles as readonly string[]).includes(role),
      "filters.people.roles",
    );
    if (!roles?.length) throw new Error("filters.people.roles is required");
    return { person_id: entry.person_id, roles };
  });
  entries.sort((a, b) => {
    if (a.person_id !== b.person_id) return a.person_id < b.person_id ? -1 : 1;
    const left = a.roles.join("\0");
    const right = b.roles.join("\0");
    return left === right ? 0 : left < right ? -1 : 1;
  });
  const unique = entries.filter(
    (entry, index) =>
      index === 0 ||
      entry.person_id !== entries[index - 1].person_id ||
      entry.roles.join("\0") !== entries[index - 1].roles.join("\0"),
  );
  return unique.length ? unique : undefined;
}

function parseFilters(input: Record<string, unknown>): QueryFilters {
  return {
    document_date: input.document_date == null ? undefined : parseDocumentDate(input.document_date),
    kinds: optionalStringArray(input.kinds, "filters.kinds") as QueryFilters["kinds"],
    cameras: optionalStringArray(input.cameras, "filters.cameras"),
    lenses: optionalStringArray(input.lenses, "filters.lenses"),
    locations: optionalStringArray(input.locations, "filters.locations"),
    set_ids: optionalStringArray(input.set_ids, "filters.set_ids"),
    asset_ids: optionalStringArray(input.asset_ids, "filters.asset_ids"),
    ...Object.fromEntries(
      qualityFields.map((field) => [
        field,
        optionalNullableString(input[field], `filters.${field}`),
      ]),
    ),
    unevaluated: optionalBoolean(input.unevaluated, "filters.unevaluated"),
    rating_min: optionalNullableInteger(input.rating_min, "filters.rating_min"),
    rating_max: optionalNullableInteger(input.rating_max, "filters.rating_max"),
    flags: optionalStringArray(input.flags, "filters.flags") as QueryFilters["flags"],
    labels: optionalStringArray(input.labels, "filters.labels") as QueryFilters["labels"],
    iso_min: optionalNullableInteger(input.iso_min, "filters.iso_min"),
    iso_max: optionalNullableInteger(input.iso_max, "filters.iso_max"),
    capture_after: optionalNullableString(input.capture_after, "filters.capture_after"),
    capture_before: optionalNullableString(input.capture_before, "filters.capture_before"),
    gps_bounds:
      input.gps_bounds === undefined || input.gps_bounds === null
        ? undefined
        : normalizeGPSBounds(input.gps_bounds),
    paths: optionalStringArray(input.paths, "filters.paths"),
    exclude_paths: optionalStringArray(input.exclude_paths, "filters.exclude_paths"),
    collection_ids: optionalStringArray(input.collection_ids, "filters.collection_ids"),
    exclude_collection_ids: optionalStringArray(
      input.exclude_collection_ids,
      "filters.exclude_collection_ids",
    ),
    person_ids: optionalStringArray(input.person_ids, "filters.person_ids"),
    people: parsePeople(input.people),
    tag_ids: optionalStringArray(input.tag_ids, "filters.tag_ids"),
    exclude_tag_ids: optionalStringArray(input.exclude_tag_ids, "filters.exclude_tag_ids"),
    no_tags: optionalBoolean(input.no_tags, "filters.no_tags"),
    media_families: optionalStringArray(input.media_families, "filters.media_families") as
      | MediaFamily[]
      | undefined,
    mime_types: optionalStringArray(input.mime_types, "filters.mime_types"),
    extensions: optionalStringArray(input.extensions, "filters.extensions"),
    modified_after: optionalNullableString(input.modified_after, "filters.modified_after"),
    modified_before: optionalNullableString(input.modified_before, "filters.modified_before"),
    size_min: optionalNullableInteger(input.size_min, "filters.size_min"),
    size_max: optionalNullableInteger(input.size_max, "filters.size_max"),
    text_coverage: optionalStringArray(input.text_coverage, "filters.text_coverage") as
      | TextCoverage[]
      | undefined,
    has_duplicates: optionalBoolean(input.has_duplicates, "filters.has_duplicates"),
    collapse_duplicates: optionalBoolean(input.collapse_duplicates, "filters.collapse_duplicates"),
  };
}

function parseDocumentDate(value: unknown): DocumentDateFilter {
  const obj = requireObject(value, "filters.document_date");
  requireOnlyKeys(obj, ["from", "to", "kinds", "precisions"], "filters.document_date");
  const from = optionalString(obj.from, "", "filters.document_date.from");
  const to = optionalString(obj.to, "", "filters.document_date.to");
  const validDate = (date: string) =>
    /^\d{4}-\d{2}-\d{2}$/.test(date) &&
    !date.startsWith("0000-") &&
    !Number.isNaN(Date.parse(date)) &&
    new Date(date).toISOString().slice(0, 10) === date;
  if (!validDate(from) || !validDate(to) || from > to)
    throw new Error("document date range is invalid");
  const kinds = normalizeSet(
    optionalStringArray(obj.kinds, "kinds"),
    64,
    // The server owns the date-kind vocabulary; this keeps canonical order only.
    (v) => /^[a-z][a-z_]{0,63}$/.test(v),
    "kinds",
  );
  const precisions = normalizeSet(
    optionalStringArray(obj.precisions, "precisions"),
    64,
    (v) => ["exact", "day", "coarse"].includes(v),
    "precisions",
  ) as DocumentDateFilter["precisions"];
  return {
    from,
    ...(kinds?.length ? { kinds } : {}),
    ...(precisions?.length ? { precisions } : {}),
    to,
  };
}

function normalizeQuery(value: Omit<Query, "v"> & { v: number }): Query {
  const v = value.v;
  const syntax = value.syntax;
  const mode = value.mode;
  const sort = value.sort;
  if (v !== 1) throw new Error("query version must be 1");
  validateUnicode(value.text, "query text");
  if (scalarLength(value.text) > 8192) throw new Error("query text exceeds 8192 Unicode scalars");
  if (!(["simple", "advanced"] as string[]).includes(syntax))
    throw new Error("query syntax is unknown");
  if (!(["lexical", "semantic", "hybrid"] as string[]).includes(mode))
    throw new Error("query mode is unknown");
  if (
    !(
      [
        "name",
        "path",
        "modified_at",
        "size",
        "media_type",
        "relevance",
        "capture_time",
        "import_time",
        "added_time",
        "document_date",
      ] as string[]
    ).includes(sort.field) ||
    !(["asc", "desc"] as string[]).includes(sort.direction)
  )
    throw new Error("query sort is invalid");
  return {
    v,
    text: value.text,
    syntax,
    mode,
    filters: normalizeFilters(value.filters ?? {}),
    sort,
    ...(value.timezone === undefined ? {} : { timezone: value.timezone }),
  };
}

function normalizeFilters(value: QueryFilters): QueryFilters {
  const result: QueryFilters = {
    document_date:
      value.document_date === undefined ? undefined : parseDocumentDate(value.document_date),
    kinds: normalizeSet(
      value.kinds,
      64,
      (v) => v === "photo" || v === "video",
      "kinds",
    ) as QueryFilters["kinds"],
    rating_min: normalizeRating(value.rating_min),
    rating_max: normalizeRating(value.rating_max),
    flags: normalizeSet(value.flags, 64, validPhotoFlag, "flags"),
    labels: normalizeSet(value.labels, 64, validPhotoColorLabel, "labels"),
    cameras: normalizeSet(value.cameras, 64, validPhotoLabel, "cameras"),
    lenses: normalizeSet(value.lenses, 64, validPhotoLabel, "lenses"),
    locations: normalizeSet(value.locations, 64, validPhotoLabel, "locations"),
    set_ids: normalizeSet(value.set_ids, 64, (v) => uuidV4Pattern.test(v), "set_ids"),
    asset_ids: normalizeSet(value.asset_ids, 64, (v) => uuidV4Pattern.test(v), "asset_ids"),
    ...Object.fromEntries(
      qualityFields.map((field) => [field, normalizeQualityScore(value[field])]),
    ),
    unevaluated: Boolean(value.unevaluated) || undefined,
    iso_min: normalizeSize(value.iso_min, "iso_min"),
    iso_max: normalizeSize(value.iso_max, "iso_max"),
    capture_after: normalizeCaptureDate(value.capture_after),
    capture_before: normalizeCaptureDate(value.capture_before),
    gps_bounds: value.gps_bounds === undefined ? undefined : normalizeGPSBounds(value.gps_bounds),
    paths: normalizeSet(value.paths, 64, validVirtualPath, "paths"),
    exclude_paths: normalizeSet(value.exclude_paths, 64, validVirtualPath, "exclude_paths"),
    collection_ids: normalizeSet(
      value.collection_ids,
      64,
      (item) => uuidV4Pattern.test(item),
      "collection_ids",
    ),
    exclude_collection_ids: normalizeSet(
      value.exclude_collection_ids,
      64,
      (item) => uuidV4Pattern.test(item),
      "exclude_collection_ids",
    ),
    people: normalizePeople(value.people),
    person_ids: normalizeSet(
      value.person_ids,
      64,
      (item) => uuidV4Pattern.test(item),
      "person_ids",
    ),
    tag_ids: normalizeSet(value.tag_ids, 64, (item) => uuidV4Pattern.test(item), "tag_ids"),
    exclude_tag_ids: normalizeSet(
      value.exclude_tag_ids,
      64,
      (item) => uuidV4Pattern.test(item),
      "exclude_tag_ids",
    ),
    no_tags: Boolean(value.no_tags) || undefined,
    media_families: normalizeSet(
      value.media_families,
      13,
      (item) => (mediaFamilies as readonly string[]).includes(item),
      "media_families",
    ) as MediaFamily[] | undefined,
    mime_types: normalizeSet(value.mime_types, 64, validConcreteMIME, "mime_types"),
    extensions: normalizeSet(
      value.extensions,
      32,
      (item) => extensionPattern.test(item),
      "extensions",
    ),
    modified_after: normalizeTimestamp(value.modified_after, "modified_after"),
    modified_before: normalizeTimestamp(value.modified_before, "modified_before"),
    size_min: normalizeSize(value.size_min, "size_min") || undefined,
    size_max: normalizeSize(value.size_max, "size_max"),
    text_coverage: normalizeSet(
      value.text_coverage,
      6,
      (item) => (textCoverageValues as readonly string[]).includes(item),
      "text_coverage",
    ) as TextCoverage[] | undefined,
    has_duplicates: Boolean(value.has_duplicates) || undefined,
    collapse_duplicates: Boolean(value.collapse_duplicates) || undefined,
  };
  for (let i = 0; i < qualityFields.length; i += 2) {
    const lo = result[qualityFields[i]],
      hi = result[qualityFields[i + 1]];
    if (lo !== undefined && hi !== undefined && lo > hi)
      throw new Error("quality minimum exceeds maximum");
  }
  if (
    result.rating_min !== undefined &&
    result.rating_max !== undefined &&
    result.rating_min > result.rating_max
  )
    throw new Error("rating_min exceeds rating_max");
  if (
    result.iso_min !== undefined &&
    result.iso_max !== undefined &&
    result.iso_min > result.iso_max
  )
    throw new Error("iso_min exceeds iso_max");
  if (
    result.capture_after &&
    result.capture_before &&
    result.capture_after >= result.capture_before
  )
    throw new Error("capture_after must precede capture_before");
  if (result.no_tags && result.tag_ids?.length) throw new Error("no_tags conflicts with tag_ids");
  if (
    result.modified_after &&
    result.modified_before &&
    timestampComparable(result.modified_after) >= timestampComparable(result.modified_before)
  ) {
    throw new Error("modified_after must precede modified_before");
  }
  if (result.size_max !== undefined && (result.size_min ?? 0) > result.size_max)
    throw new Error("size_min exceeds size_max");
  return result;
}

function normalizeHighlightSet(value: Omit<HighlightSet, "v"> & { v: number }): HighlightSet {
  const v = value.v;
  if (v !== 1) throw new Error("highlight set version must be 1");
  if (!Array.isArray(value.terms) || value.terms.length < 1 || value.terms.length > 64) {
    throw new Error("highlight set must contain 1 to 64 terms");
  }
  const seen = new Set<string>();
  const terms = value.terms.map((term) => {
    validateUnicode(term.text, "highlight text");
    const length = scalarLength(term.text);
    if (length < 1 || length > 256) throw new Error("highlight text is outside its length bounds");
    if (!colorPattern.test(term.color))
      throw new Error("highlight color must be lowercase #rrggbb");
    if (seen.has(term.text)) throw new Error("highlight text is duplicated");
    seen.add(term.text);
    return { text: term.text, color: term.color };
  });
  return { v, terms };
}

function validPhotoFlag(value: string): value is SavedQueryFiltersSchemaFlagsItem {
  return Object.values(SavedQueryFiltersSchemaFlagsItem).some((flag) => flag === value);
}

function validPhotoColorLabel(value: string): value is SavedQueryFiltersSchemaLabelsItem {
  return Object.values(SavedQueryFiltersSchemaLabelsItem).some((label) => label === value);
}

function normalizeSet<T extends string>(
  values: readonly string[] | undefined,
  limit: number,
  valid: (value: string) => value is T,
  field: string,
): T[] | undefined;
function normalizeSet(
  values: readonly string[] | undefined,
  limit: number,
  valid: (value: string) => boolean,
  field: string,
): string[] | undefined;
function normalizeSet(
  values: readonly string[] | undefined,
  limit: number,
  valid: (value: string) => boolean,
  field: string,
): string[] | undefined {
  if (values === undefined || values === null) return undefined;
  if (!Array.isArray(values) || values.length > limit)
    throw new Error(`${field} exceeds its supplied-entry bound`);
  for (const value of values) {
    if (typeof value !== "string") throw new Error(`${field} must contain strings`);
    validateUnicode(value, field);
    if (!valid(value)) throw new Error(`${field} contains an invalid value`);
  }
  const result = [...new Set(values)].sort(compareUnicodeScalars);
  return result.length ? result : undefined;
}

function compareUnicodeScalars(left: string, right: string): number {
  const leftScalars = Array.from(left, (value) => value.codePointAt(0)!);
  const rightScalars = Array.from(right, (value) => value.codePointAt(0)!);
  for (let index = 0; index < Math.min(leftScalars.length, rightScalars.length); index++) {
    if (leftScalars[index] !== rightScalars[index]) return leftScalars[index] - rightScalars[index];
  }
  return leftScalars.length - rightScalars.length;
}

function validVirtualPath(value: string): boolean {
  if (value === "/") return true;
  if (!value.startsWith("/") || value.endsWith("/") || value.includes("\0")) return false;
  return value
    .slice(1)
    .split("/")
    .every((segment) => segment !== "" && segment !== "." && segment !== "..");
}

function validConcreteMIME(value: string): boolean {
  if (value !== value.toLowerCase()) return false;
  const slash = value.indexOf("/");
  return (
    slash > 0 &&
    slash === value.lastIndexOf("/") &&
    validMIMEToken(value.slice(0, slash), false) &&
    validMIMEToken(value.slice(slash + 1), false)
  );
}

function validMIMEToken(value: string, allowWildcard: boolean): boolean {
  if (value === "") return false;
  for (const character of value) {
    const code = character.charCodeAt(0);
    if (
      code <= 0x20 ||
      code >= 0x7f ||
      '()<>@,;:\\"/[]?='.includes(character) ||
      (!allowWildcard && character === "*")
    )
      return false;
  }
  return true;
}

function normalizeSize(value: number | undefined, field: string): number | undefined {
  if (value === undefined) return undefined;
  if (!Number.isSafeInteger(value) || value < 0 || value > maxSafeInteger)
    throw new Error(`${field} is not a safe nonnegative integer`);
  return value;
}

function normalizeTimestamp(value: string | undefined, field: string): string | undefined {
  if (value === undefined) return undefined;
  validateUnicode(value, field);
  const match =
    /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.(\d{1,9}))?(Z|[+-]\d{2}:\d{2})$/.exec(
      value,
    );
  if (!match) throw new Error(`${field} is not RFC3339`);
  const [, yearRaw, monthRaw, dayRaw, hourRaw, minuteRaw, secondRaw, fractionRaw = "", zone] =
    match;
  const [year, month, day, hour, minute, second] = [
    yearRaw,
    monthRaw,
    dayRaw,
    hourRaw,
    minuteRaw,
    secondRaw,
  ].map(Number);
  if (month < 1 || month > 12 || hour > 23 || minute > 59 || second > 59)
    throw new Error(`${field} is not RFC3339`);
  const local = new Date(0);
  local.setUTCHours(hour, minute, second, Number(fractionRaw.padEnd(3, "0").slice(0, 3)));
  local.setUTCFullYear(year, month - 1, day);
  if (
    local.getUTCFullYear() !== year ||
    local.getUTCMonth() !== month - 1 ||
    local.getUTCDate() !== day
  )
    throw new Error(`${field} is not RFC3339`);
  let offsetMinutes = 0;
  if (zone !== "Z") {
    const offsetHour = Number(zone.slice(1, 3));
    const offsetMinute = Number(zone.slice(4, 6));
    if (offsetHour > 23 || offsetMinute > 59) throw new Error(`${field} is not RFC3339`);
    offsetMinutes = (offsetHour * 60 + offsetMinute) * (zone[0] === "+" ? 1 : -1);
  }
  const utc = new Date(local.getTime() - offsetMinutes * 60_000);
  const utcYear = utc.getUTCFullYear();
  if (utcYear < 0 || utcYear > 9999) throw new Error(`${field} normalizes outside RFC3339`);
  const date = `${String(utcYear).padStart(4, "0")}-${String(utc.getUTCMonth() + 1).padStart(2, "0")}-${String(utc.getUTCDate()).padStart(2, "0")}`;
  const clock = `${String(utc.getUTCHours()).padStart(2, "0")}:${String(utc.getUTCMinutes()).padStart(2, "0")}:${String(utc.getUTCSeconds()).padStart(2, "0")}`;
  const fraction = fractionRaw.replace(/0+$/, "");
  return `${date}T${clock}${fraction ? `.${fraction}` : ""}Z`;
}

function requireObject(value: unknown, field: string): Record<string, unknown> {
  if (typeof value !== "object" || value === null || Array.isArray(value))
    throw new Error(`${field} must be an object`);
  return value as Record<string, unknown>;
}

function requireOnlyKeys(
  value: Record<string, unknown>,
  allowed: readonly string[],
  field: string,
): void {
  const keys = new Set(allowed);
  for (const key of Object.keys(value))
    if (!keys.has(key)) throw new Error(`${field} contains an unknown member`);
}

function requireString(value: unknown, field: string): string {
  if (typeof value !== "string") throw new Error(`${field} must be a string`);
  validateUnicode(value, field);
  return value;
}

function optionalString(value: unknown, fallback: string, field: string): string {
  return value === undefined ? fallback : requireString(value, field);
}

function optionalNullableString(value: unknown, field: string): string | undefined {
  return value === undefined || value === null ? undefined : requireString(value, field);
}

function optionalInteger(value: unknown, fallback: number, field: string): number {
  if (value === undefined) return fallback;
  if (typeof value !== "number" || !Number.isSafeInteger(value))
    throw new Error(`${field} must be a safe integer`);
  return value;
}

function optionalNullableInteger(value: unknown, field: string): number | undefined {
  return value === undefined || value === null ? undefined : optionalInteger(value, 0, field);
}

function optionalBoolean(value: unknown, field: string): boolean | undefined {
  if (value === undefined || value === null) return undefined;
  if (typeof value !== "boolean") throw new Error(`${field} must be a boolean`);
  return value;
}

function optionalStringArray(value: unknown, field: string): string[] | undefined {
  if (value === undefined || value === null) return undefined;
  if (!Array.isArray(value) || !value.every((item) => typeof item === "string"))
    throw new Error(`${field} must be an array of strings`);
  return [...value];
}

function scalarLength(value: string): number {
  return Array.from(value).length;
}

function validateUnicode(value: string, field: string): void {
  for (let index = 0; index < value.length; index++) {
    const code = value.charCodeAt(index);
    if (code >= 0xd800 && code <= 0xdbff) {
      const next = value.charCodeAt(++index);
      if (!(next >= 0xdc00 && next <= 0xdfff))
        throw new Error(`${field} contains an invalid Unicode surrogate`);
    } else if (code >= 0xdc00 && code <= 0xdfff) {
      throw new Error(`${field} contains an invalid Unicode surrogate`);
    }
  }
}

function requireCanonicalBound(encoded: string, kind: string): void {
  if (encoder.encode(encoded).byteLength > maxCanonicalBytes)
    throw new Error(`canonical ${kind} exceeds 64 KiB`);
}

class StrictJSONScanner {
  private index = 0;
  constructor(
    private readonly input: string,
    private readonly allowFilterNull: boolean,
  ) {}

  scan(): void {
    this.skipWhitespace();
    this.value([], 0);
    this.skipWhitespace();
    if (this.index !== this.input.length) throw new Error("input contains trailing JSON");
  }

  private value(path: string[], depth: number): void {
    this.skipWhitespace();
    const character = this.input[this.index];
    if (character === "{") return this.object(path, depth + 1);
    if (character === "[") return this.array(path, depth + 1);
    if (character === '"') {
      this.string();
      return;
    }
    if (character === "t") return this.literal("true");
    if (character === "f") return this.literal("false");
    if (character === "n") {
      this.literal("null");
      if (
        !(
          this.allowFilterNull &&
          path.length === 2 &&
          path[0] === "filters" &&
          optionalFilterFields.has(path[1])
        )
      ) {
        throw new Error("null is allowed only for optional query filters");
      }
      return;
    }
    this.number();
  }

  private object(path: string[], depth: number): void {
    if (depth > maxJSONDepth) throw new Error("JSON nesting exceeds 16 levels");
    this.index++;
    this.skipWhitespace();
    const names = new Set<string>();
    if (this.input[this.index] === "}") {
      this.index++;
      return;
    }
    while (true) {
      if (this.input[this.index] !== '"') throw new Error("object name must be a string");
      const name = this.string();
      if (names.has(name)) throw new Error("duplicate object member");
      names.add(name);
      this.skipWhitespace();
      if (this.input[this.index++] !== ":") throw new Error("object member is missing a colon");
      this.value([...path, name], depth);
      this.skipWhitespace();
      const delimiter = this.input[this.index++];
      if (delimiter === "}") return;
      if (delimiter !== ",") throw new Error("object member is missing a delimiter");
      this.skipWhitespace();
    }
  }

  private array(path: string[], depth: number): void {
    if (depth > maxJSONDepth) throw new Error("JSON nesting exceeds 16 levels");
    this.index++;
    this.skipWhitespace();
    if (this.input[this.index] === "]") {
      this.index++;
      return;
    }
    while (true) {
      this.value([...path, "[]"], depth);
      this.skipWhitespace();
      const delimiter = this.input[this.index++];
      if (delimiter === "]") return;
      if (delimiter !== ",") throw new Error("array value is missing a delimiter");
      this.skipWhitespace();
    }
  }

  private string(): string {
    const start = this.index++;
    while (this.index < this.input.length) {
      const code = this.input.charCodeAt(this.index++);
      if (code === 0x22) {
        const value = JSON.parse(this.input.slice(start, this.index)) as string;
        validateUnicode(value, "JSON string");
        return value;
      }
      if (code < 0x20) throw new Error("JSON string contains a control character");
      if (code === 0x5c) {
        const escape = this.input[this.index++];
        if (escape === "u") {
          const hex = this.input.slice(this.index, this.index + 4);
          if (!/^[0-9a-fA-F]{4}$/.test(hex))
            throw new Error("JSON string contains an invalid escape");
          this.index += 4;
        } else if (!'"\\/bfnrt'.includes(escape ?? "")) {
          throw new Error("JSON string contains an invalid escape");
        }
      }
    }
    throw new Error("JSON string is unterminated");
  }

  private literal(literal: string): void {
    if (this.input.slice(this.index, this.index + literal.length) !== literal)
      throw new Error("invalid JSON literal");
    this.index += literal.length;
  }

  private number(): void {
    const match = /^-?(?:0|[1-9]\d*)(?:\.\d+)?(?:[eE][+-]?\d+)?/.exec(this.input.slice(this.index));
    if (!match) throw new Error("invalid JSON value");
    const lexeme = match[0];
    this.index += lexeme.length;
    if (/[.eE]/.test(lexeme)) throw new Error("JSON numbers must use whole-number lexemes");
    if (!Number.isSafeInteger(Number(lexeme)))
      throw new Error("JSON integer exceeds the safe range");
  }

  private skipWhitespace(): void {
    while (/[\t\n\r ]/.test(this.input[this.index] ?? "")) this.index++;
  }
}

function preflightJSON(raw: string, allowFilterNull: boolean): void {
  if (encoder.encode(raw).byteLength > maxInputBytes) throw new Error("input exceeds 128 KiB");
  new StrictJSONScanner(raw, allowFilterNull).scan();
}

export function parseMediaType(value: string): string | null {
  const semicolon = value.indexOf(";");
  const essence = lowerASCII(
    trimASCIIWhitespace(value.slice(0, semicolon < 0 ? undefined : semicolon)),
  );
  if (essence === null) return null;
  if (!validConcreteMIME(essence)) return null;
  if (semicolon < 0) return essence;
  let index = semicolon;
  const names = new Set<string>();
  while (index < value.length) {
    if (value[index++] !== ";") return null;
    while (value[index] === " " || value[index] === "\t") index++;
    const nameStart = index;
    while (validMIMEToken(value[index] ?? "", true)) index++;
    const name = value.slice(nameStart, index).toLowerCase();
    if (!name || names.has(name)) return null;
    names.add(name);
    while (value[index] === " " || value[index] === "\t") index++;
    if (value[index++] !== "=") return null;
    while (value[index] === " " || value[index] === "\t") index++;
    if (value[index] === '"') {
      index++;
      let closed = false;
      while (index < value.length) {
        const character = value[index++];
        if (character === '"') {
          closed = true;
          break;
        }
        if (character === "\\") {
          if (index >= value.length || invalidMIMEQuotedCharacter(value[index])) return null;
          index++;
        } else if (invalidMIMEQuotedCharacter(character)) return null;
      }
      if (!closed) return null;
    } else {
      const valueStart = index;
      while (validMIMEToken(value[index] ?? "", true)) index++;
      if (index === valueStart) return null;
    }
    while (value[index] === " " || value[index] === "\t") index++;
    if (index < value.length && value[index] !== ";") return null;
  }
  return essence;
}

function trimASCIIWhitespace(value: string): string {
  return value.replace(/^[\t\n\v\f\r ]+|[\t\n\v\f\r ]+$/g, "");
}

function lowerASCII(value: string): string | null {
  let result = "";
  for (let index = 0; index < value.length; index++) {
    const code = value.charCodeAt(index);
    if (code >= 0x80) return null;
    result += code >= 0x41 && code <= 0x5a ? String.fromCharCode(code + 0x20) : value[index];
  }
  return result;
}

function invalidMIMEQuotedCharacter(character: string): boolean {
  const code = character.charCodeAt(0);
  return (code < 0x20 && character !== "\t") || code === 0x7f;
}

function validPhotoLabel(value: string): boolean {
  return value.length > 0 && scalarLength(value) <= 256 && !value.includes("\0");
}

export function normalizeCaptureDate(value: string | undefined): string | undefined {
  if (value === undefined) return undefined;
  if (!/^[0-9]{4}-[0-9]{2}-[0-9]{2}$/.test(value) || value.startsWith("0000"))
    throw new Error("capture date must be YYYY-MM-DD");
  normalizeTimestamp(`${value}T00:00:00Z`, "capture date");
  return value;
}

function normalizeCoordinate(value: unknown, limit: number): string {
  if (typeof value !== "string" || value.length > 64 || !/^-?[0-9]+(?:\.[0-9]+)?$/.test(value))
    throw new Error("coordinate must be a bounded decimal string");
  const number = Number(value);
  if (!Number.isFinite(number) || number < -limit || number > limit)
    throw new Error("coordinate outside geographic bounds");
  let sign = value.startsWith("-") ? "-" : "";
  const parts = (sign ? value.slice(1) : value).split(".");
  const whole = parts[0].replace(/^0+/, "") || "0";
  const fraction = (parts[1] || "").replace(/0+$/, "");
  if (whole === "0" && !fraction) sign = "";
  return `${sign}${whole}${fraction ? `.${fraction}` : ""}`;
}

function normalizeGPSBounds(value: unknown): GPSBounds {
  const input = requireObject(value, "gps_bounds");
  requireOnlyKeys(input, ["south", "west", "north", "east"], "gps_bounds");
  const result = {
    east: normalizeCoordinate(input.east, 180),
    north: normalizeCoordinate(input.north, 90),
    south: normalizeCoordinate(input.south, 90),
    west: normalizeCoordinate(input.west, 180),
  };
  if (Number(result.south) > Number(result.north)) throw new Error("south exceeds north");
  return result;
}

function normalizeQualityScore(value: string | undefined): string | undefined {
  if (value === undefined) return undefined;
  const invalid = new Error("quality score must be a decimal string within 0..1");
  if (typeof value !== "string" || value.startsWith("-")) throw invalid;
  let normalized: string;
  try {
    normalized = normalizeCoordinate(value, 1);
  } catch {
    throw invalid;
  }
  if (normalized !== "0" && normalized !== "1" && !normalized.startsWith("0.")) throw invalid;
  return normalized;
}

function normalizeRating(value: number | undefined): number | undefined {
  if (value !== undefined && (!Number.isInteger(value) || value < 0 || value > 5))
    throw new Error("rating must be 0 through 5");
  return value;
}
