import {
  createWorkspaceQuery,
  getPhotoTimeline,
  readWorkspaceQueryPage,
  type WorkspaceQueryCreateRequestFacetsItem,
  type PhotoBrowsePage,
} from "./generated/docbank.js";
import { sha256Digest } from "./crypto.js";
import {
  canonicalQuery,
  canonicalQueryBody,
  normalizeCaptureDate,
  parseQuery,
  queryFingerprint as fingerprintQuery,
  type Query,
  personRoles,
  type PersonRole,
} from "./query.js";
import { snapshotTargetRevision, type SnapshotReceiptOverlay } from "./snapshotOverlays.js";

export type SnapshotOptions = {
  photos?: boolean;
  profile?: string;
  page_size?: 50 | 100 | 250;
  facets?: string[];
};

export interface SnapshotRow {
  matched_roles?: (PersonRole | "mentioned")[];
  flag?: "" | "pick" | "reject";
  asset_id?: string;
  node_id: number;
  content_version_id: string;
  blob_hash: string;
  size: number;
  revision: number;
  name: string;
  path: string;
  mime_type: string;
  media_family:
    | "email"
    | "document"
    | "spreadsheet"
    | "presentation"
    | "image"
    | "audio_video"
    | "text"
    | "source_code"
    | "web"
    | "calendar"
    | "archive"
    | "cad"
    | "unknown";
  modified_at: string;
  sort_key: string;
  tags: { id: string; name: string; revision: number }[];
  collection_ids: string[];
  display_collection_id?: string;
  display_collection_label?: string | null;
  coverage_state?: "complete" | "partial" | "failed" | "unprocessed" | "none" | "unavailable";
  coverage_build_id?: string;
  coverage_attachment_id?: string;
  excerpt?: string;
}

type PhotoSearchStatus = Pick<
  PhotoBrowsePage,
  "requested_mode" | "actual_mode" | "fallback_reason" | "truncated" | "coverage_incomplete"
>;

export interface WorkspaceQueryResponse extends PhotoSearchStatus {
  timezone?: string;
  timezone_defaulted?: boolean;
  query: Query;
  dependencies: { kind: "tag" | "collection" | "saved" | "person"; id: string; revision: number }[];
  query_fingerprint: string;
  member_hash: string;
  snapshot_fingerprint: string;
  generation: { kind: "native" | "rendition"; generation_id?: string };
  coverage: {
    configuration: "configured" | "unconfigured" | "profile_required";
    profile_fingerprint?: string;
    text_default_differs?: boolean;
  };
  observed_at: string;
  page_size: 50 | 100 | 250;
  total: number;
  total_bytes: number;
  rows: SnapshotRow[];
  facets: {
    dimension:
      | "collections"
      | "tags"
      | "media_family"
      | "extension"
      | "modified"
      | "size"
      | "text_coverage"
      | "duplicates"
      | "person_role"
      | "camera"
      | "lens"
      | "year"
      | "location"
      | "set"
      | "rating"
      | "flag"
      | "label";
    available: boolean;
    reason?: string;
    total?: number | null;
    values: {
      key: string;
      label: string;
      count: number;
      selected: boolean;
      roles?: PersonRole[];
      selected_person_ids?: string[];
    }[];
    missing?: number | null;
    other?: number | null;
  }[];
  snapshot: true;
  snapshot_id: string;
  created_at: string;
  expires_at: string;
  previous_cursor?: string;
  next_cursor?: string;
}

export type SnapshotPage = WorkspaceQueryResponse;
export type SnapshotMember = Pick<
  SnapshotRow,
  "flag" | "asset_id" | "node_id" | "content_version_id" | "blob_hash" | "size" | "revision"
>;
export type VerifiedSnapshotTargets = { snapshot: SnapshotPage; members: SnapshotMember[] };

const maxResponseBytes = 32 * 1024 * 1024;
const maxSnapshotMembers = 250_000;
const maxRowBytes = 64 * 1024;
const maxCursorBytes = 2048;
const snapshotAbsoluteLifetimeMilliseconds = 30 * 60 * 1000;
const uuidV4 = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
const sha256 = /^[0-9a-f]{64}$/;
const prefixedSHA256 = /^sha256:[0-9a-f]{64}$/;
const snapshotIdentity = /^[0-9a-f]{32}$/;
const timestamp =
  /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.(\d{1,9}))?(Z|[+-]\d{2}:\d{2})$/;
const mediaFamilies = new Set<SnapshotRow["media_family"]>([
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
]);
const coverageStates = new Set<NonNullable<SnapshotRow["coverage_state"]>>([
  "complete",
  "partial",
  "failed",
  "unprocessed",
  "none",
  "unavailable",
]);
const dependencyKinds = new Set(["tag", "collection", "saved", "person"]);
const facetDimensions = new Set<WorkspaceQueryResponse["facets"][number]["dimension"]>([
  "collections",
  "tags",
  "media_family",
  "extension",
  "modified",
  "size",
  "text_coverage",
  "duplicates",
  "person_role",
  "camera",
  "lens",
  "year",
  "location",
  "set",
  "rating",
  "flag",
  "label",
]);
const encoder = new TextEncoder();

function malformed(reason: string): never {
  throw new Error(`Malformed snapshot receipt: ${reason}.`);
}

function record(value: unknown, field: string): Record<string, unknown> {
  if (typeof value !== "object" || value === null || Array.isArray(value))
    malformed(`${field} must be an object`);
  return value as Record<string, unknown>;
}

function keys(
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

function validUnicode(value: string): boolean {
  for (let index = 0; index < value.length; index++) {
    const unit = value.charCodeAt(index);
    if (unit >= 0xd800 && unit <= 0xdbff) {
      const next = value.charCodeAt(++index);
      if (!(next >= 0xdc00 && next <= 0xdfff)) return false;
    } else if (unit >= 0xdc00 && unit <= 0xdfff) {
      return false;
    }
  }
  return true;
}

function string(value: unknown, field: string): string {
  if (typeof value !== "string" || !validUnicode(value))
    malformed(`${field} must be a Unicode string`);
  return value;
}

function optionalString(value: unknown, field: string): string | undefined {
  return value === undefined ? undefined : string(value, field);
}

function integer(value: unknown, field: string, minimum = 0): number {
  if (typeof value !== "number" || !Number.isSafeInteger(value) || value < minimum) {
    malformed(`${field} must be a safe integer of at least ${minimum}`);
  }
  return value;
}

function dateTime(value: unknown, field: string): string {
  const raw = string(value, field);
  const match = timestamp.exec(raw);
  if (!match) malformed(`${field} is not RFC3339`);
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
    malformed(`${field} is not RFC3339`);
  const local = new Date(0);
  local.setUTCHours(hour, minute, second, Number(fractionRaw.padEnd(3, "0").slice(0, 3)));
  local.setUTCFullYear(year, month - 1, day);
  if (
    local.getUTCFullYear() !== year ||
    local.getUTCMonth() !== month - 1 ||
    local.getUTCDate() !== day
  ) {
    malformed(`${field} is not RFC3339`);
  }
  if (zone !== "Z") {
    const zoneHour = Number(zone.slice(1, 3));
    const zoneMinute = Number(zone.slice(4, 6));
    if (zoneHour > 23 || zoneMinute > 59) malformed(`${field} is not RFC3339`);
  }
  if (!Number.isFinite(Date.parse(raw))) malformed(`${field} is not RFC3339`);
  return raw;
}

function cursor(value: unknown, field: string): string | undefined {
  if (value === undefined) return undefined;
  const raw = string(value, field);
  if (raw.length === 0 || encoder.encode(raw).length > maxCursorBytes)
    malformed(`${field} is outside its byte bound`);
  return raw;
}

function parseTag(value: unknown, index: number): SnapshotRow["tags"][number] {
  const tag = record(value, `row.tags[${index}]`);
  keys(tag, ["id", "name", "revision"], [], `row.tags[${index}]`);
  const id = string(tag.id, `row.tags[${index}].id`);
  if (!uuidV4.test(id)) malformed(`row.tags[${index}].id is invalid`);
  return {
    id,
    name: string(tag.name, `row.tags[${index}].name`),
    revision: integer(tag.revision, `row.tags[${index}].revision`, 1),
  };
}

function parseRoles(
  value: unknown,
  field: string,
  allowMention: boolean,
): (PersonRole | "mentioned")[] {
  if (!Array.isArray(value) || value.length > (allowMention ? 16 : personRoles.length - 1))
    malformed(`${field} exceeds its bound`);
  const valid: readonly string[] = allowMention ? [...personRoles, "mentioned"] : personRoles;
  if (!value.every((role) => typeof role === "string" && valid.includes(role)))
    malformed(`${field} contains an invalid role`);
  if (new Set(value).size !== value.length) malformed(`${field} repeats a role`);
  return value as (PersonRole | "mentioned")[];
}

function parseRow(value: unknown, index: number): SnapshotRow {
  const raw = record(value, `rows[${index}]`);
  keys(
    raw,
    [
      "node_id",
      "content_version_id",
      "blob_hash",
      "size",
      "revision",
      "name",
      "path",
      "mime_type",
      "media_family",
      "modified_at",
      "sort_key",
      "tags",
      "collection_ids",
    ],
    [
      "display_collection_id",
      "display_collection_label",
      "coverage_state",
      "coverage_build_id",
      "coverage_attachment_id",
      "excerpt",
      "asset_id",
      "flag",
      "matched_roles",
    ],
    `rows[${index}]`,
  );
  if (encoder.encode(JSON.stringify(raw)).length > maxRowBytes)
    malformed(`rows[${index}] exceeds 64 KiB`);
  const contentVersionID = string(raw.content_version_id, `rows[${index}].content_version_id`);
  const blobHash = string(raw.blob_hash, `rows[${index}].blob_hash`);
  const mediaFamily = string(
    raw.media_family,
    `rows[${index}].media_family`,
  ) as SnapshotRow["media_family"];
  if (!uuidV4.test(contentVersionID)) malformed(`rows[${index}].content_version_id is invalid`);
  if (!sha256.test(blobHash)) malformed(`rows[${index}].blob_hash is invalid`);
  if (!mediaFamilies.has(mediaFamily)) malformed(`rows[${index}].media_family is invalid`);
  if (!Array.isArray(raw.tags)) malformed(`rows[${index}].tags must be an array`);
  const tags = raw.tags.map((tag, tagIndex) => parseTag(tag, tagIndex));
  if (new Set(tags.map((tag) => tag.id)).size !== tags.length)
    malformed(`rows[${index}].tags repeat an identity`);
  if (!Array.isArray(raw.collection_ids))
    malformed(`rows[${index}].collection_ids must be an array`);
  const collectionIDs = raw.collection_ids.map((id, collectionIndex) => {
    const parsed = string(id, `rows[${index}].collection_ids[${collectionIndex}]`);
    if (!uuidV4.test(parsed))
      malformed(`rows[${index}].collection_ids[${collectionIndex}] is invalid`);
    return parsed;
  });
  if (new Set(collectionIDs).size !== collectionIDs.length)
    malformed(`rows[${index}].collection_ids repeat an identity`);
  const displayCollectionID = optionalString(
    raw.display_collection_id,
    `rows[${index}].display_collection_id`,
  );
  if (displayCollectionID !== undefined && !uuidV4.test(displayCollectionID)) {
    malformed(`rows[${index}].display_collection_id is invalid`);
  }
  const displayCollectionLabel =
    raw.display_collection_label === null
      ? null
      : optionalString(raw.display_collection_label, `rows[${index}].display_collection_label`);
  const coverageState = optionalString(
    raw.coverage_state,
    `rows[${index}].coverage_state`,
  ) as SnapshotRow["coverage_state"];
  if (coverageState !== undefined && !coverageStates.has(coverageState))
    malformed(`rows[${index}].coverage_state is invalid`);
  const assetID = optionalString(raw.asset_id, `rows[${index}].asset_id`);
  if (assetID !== undefined && !uuidV4.test(assetID))
    malformed(`rows[${index}].asset_id is invalid`);
  const flag = optionalString(raw.flag, `rows[${index}].flag`);
  if (assetID !== undefined && !["", "pick", "reject"].includes(flag!))
    malformed(`rows[${index}].flag is invalid`);
  if (assetID === undefined && flag !== undefined)
    malformed(`rows[${index}].flag requires a photo identity`);
  return {
    ...(raw.matched_roles === undefined
      ? {}
      : { matched_roles: parseRoles(raw.matched_roles, `rows[${index}].matched_roles`, true) }),
    ...(flag === undefined ? {} : { flag: flag as SnapshotRow["flag"] }),
    ...(assetID === undefined ? {} : { asset_id: assetID }),
    node_id: integer(raw.node_id, `rows[${index}].node_id`, 1),
    content_version_id: contentVersionID,
    blob_hash: blobHash,
    size: integer(raw.size, `rows[${index}].size`),
    revision: integer(raw.revision, `rows[${index}].revision`, 1),
    name: string(raw.name, `rows[${index}].name`),
    path: string(raw.path, `rows[${index}].path`),
    mime_type: string(raw.mime_type, `rows[${index}].mime_type`),
    media_family: mediaFamily,
    modified_at: dateTime(raw.modified_at, `rows[${index}].modified_at`),
    sort_key: string(raw.sort_key, `rows[${index}].sort_key`),
    tags,
    collection_ids: collectionIDs,
    ...(displayCollectionID === undefined ? {} : { display_collection_id: displayCollectionID }),
    ...(displayCollectionLabel === undefined
      ? {}
      : { display_collection_label: displayCollectionLabel }),
    ...(coverageState === undefined ? {} : { coverage_state: coverageState }),
    ...optionalMappedString(raw, "coverage_build_id", `rows[${index}].coverage_build_id`),
    ...optionalMappedString(raw, "coverage_attachment_id", `rows[${index}].coverage_attachment_id`),
    ...optionalMappedString(raw, "excerpt", `rows[${index}].excerpt`),
  };
}

function optionalMappedString(
  raw: Record<string, unknown>,
  key: "coverage_build_id" | "coverage_attachment_id" | "excerpt",
  field: string,
): Partial<Pick<SnapshotRow, "coverage_build_id" | "coverage_attachment_id" | "excerpt">> {
  const value = optionalString(raw[key], field);
  return value === undefined ? {} : { [key]: value };
}

export type CaptureDayFacet = Omit<WorkspaceQueryResponse["facets"][number], "dimension"> & {
  dimension: "capture_day";
};

function parseFacet(value: unknown, index: number): WorkspaceQueryResponse["facets"][number];
function parseFacet(value: unknown, index: number, counts: true): CaptureDayFacet;
function parseFacet(
  value: unknown,
  index: number,
  counts = false,
): WorkspaceQueryResponse["facets"][number] | CaptureDayFacet {
  const raw = record(value, `facets[${index}]`);
  keys(
    raw,
    ["dimension", "available", "values"],
    ["reason", "total", "missing", "other"],
    `facets[${index}]`,
  );
  const dimension = string(raw.dimension, `facets[${index}].dimension`) as
    | WorkspaceQueryResponse["facets"][number]["dimension"]
    | "capture_day";
  if (
    counts
      ? dimension !== "capture_day"
      : dimension === "capture_day" || !facetDimensions.has(dimension)
  )
    malformed(`facets[${index}].dimension is unknown`);
  if (typeof raw.available !== "boolean") malformed(`facets[${index}].available must be boolean`);
  if (!Array.isArray(raw.values) || raw.values.length > (counts ? maxSnapshotMembers : 114))
    malformed(`facets[${index}].values exceeds its bound`);
  const values = raw.values.map((value, valueIndex) => {
    const facetValue = record(value, `facets[${index}].values[${valueIndex}]`);
    keys(
      facetValue,
      ["key", "label", "count", "selected"],
      ["roles", "selected_person_ids"],
      `facets[${index}].values[${valueIndex}]`,
    );
    if (typeof facetValue.selected !== "boolean")
      malformed(`facets[${index}].values[${valueIndex}].selected must be boolean`);
    const selectedIDs = facetValue.selected_person_ids;
    if (
      selectedIDs !== undefined &&
      (!Array.isArray(selectedIDs) ||
        selectedIDs.length > 64 ||
        !selectedIDs.every((id) => typeof id === "string" && uuidV4.test(id)) ||
        new Set(selectedIDs).size !== selectedIDs.length)
    )
      malformed(`facets[${index}].values[${valueIndex}].selected_person_ids is invalid`);
    return {
      key: string(facetValue.key, `facets[${index}].values[${valueIndex}].key`),
      label: string(facetValue.label, `facets[${index}].values[${valueIndex}].label`),
      count: integer(facetValue.count, `facets[${index}].values[${valueIndex}].count`),
      selected: facetValue.selected,
      ...(selectedIDs === undefined ? {} : { selected_person_ids: selectedIDs as string[] }),
      ...(facetValue.roles === undefined
        ? {}
        : {
            roles: parseRoles(
              facetValue.roles,
              `facets[${index}].values[${valueIndex}].roles`,
              false,
            ) as PersonRole[],
          }),
    };
  });
  if (new Set(values.map((entry) => entry.key)).size !== values.length)
    malformed(`facets[${index}].values repeat a key`);
  const reason = optionalString(raw.reason, `facets[${index}].reason`);
  const count = (key: "total" | "missing" | "other"): number | null | undefined =>
    raw[key] === undefined || raw[key] === null
      ? (raw[key] as null | undefined)
      : integer(raw[key], `facets[${index}].${key}`);
  const total = count("total");
  const missing = count("missing");
  const other = count("other");
  if (raw.available) {
    if (reason !== undefined && reason !== "")
      malformed(`facets[${index}] has an unavailable reason`);
    if (total == null || missing == null || other == null)
      malformed(`facets[${index}] lacks available counts`);
    if (counts) {
      for (const value of values) {
        try {
          normalizeCaptureDate(value.key);
        } catch {
          malformed(`facets[${index}] has an invalid capture day`);
        }
      }
      const counted = values.reduce((sum, value) => sum + value.count, missing);
      if (!Number.isSafeInteger(counted) || counted !== total || other !== 0)
        malformed(`facets[${index}] has inconsistent capture-day counts`);
    }
  } else if (
    !reason ||
    (dimension === "person_role"
      ? values.some((value) => !value.selected || value.count !== 0)
      : values.length !== 0) ||
    total != null ||
    missing != null ||
    other != null
  ) {
    malformed(`facets[${index}] fabricates unavailable counts`);
  }
  return {
    dimension,
    available: raw.available,
    values,
    ...(reason === undefined ? {} : { reason }),
    ...(total === undefined ? {} : { total }),
    ...(missing === undefined ? {} : { missing }),
    ...(other === undefined ? {} : { other }),
  };
}

function parseQueryEvidence(raw: Record<string, unknown>, expectedQuery?: Query) {
  const queryRaw = record(raw.query, "query");
  let decodedQuery: Query;
  try {
    decodedQuery = parseQuery(JSON.stringify(queryRaw));
  } catch {
    malformed("query does not satisfy QueryV1");
  }
  if (
    expectedQuery !== undefined &&
    canonicalQuery(decodedQuery) !== canonicalQuery(expectedQuery)
  ) {
    malformed("query does not match the request");
  }
  if (!Array.isArray(raw.dependencies) || raw.dependencies.length > 256)
    malformed("dependencies exceeds its bound");
  const identities = new Set<string>();
  const dependencies = raw.dependencies.map((value, index) => {
    const dependency = record(value, `dependencies[${index}]`);
    keys(dependency, ["kind", "id", "revision"], [], `dependencies[${index}]`);
    const kind = string(
      dependency.kind,
      `dependencies[${index}].kind`,
    ) as WorkspaceQueryResponse["dependencies"][number]["kind"];
    const id = string(dependency.id, `dependencies[${index}].id`);
    if (!dependencyKinds.has(kind)) malformed(`dependencies[${index}].kind is unknown`);
    if (!uuidV4.test(id)) malformed(`dependencies[${index}].id is invalid`);
    const identity = `${kind}\0${id}`;
    if (identities.has(identity)) malformed(`dependencies[${index}] repeats an identity`);
    identities.add(identity);
    return {
      kind,
      id,
      revision: integer(dependency.revision, `dependencies[${index}].revision`, 1),
    };
  });
  const generationRaw = record(raw.generation, "generation");
  keys(generationRaw, ["kind"], ["generation_id"], "generation");
  const generationKind = string(generationRaw.kind, "generation.kind");
  const generationID = optionalString(generationRaw.generation_id, "generation.generation_id");
  if (generationKind !== "native" && generationKind !== "rendition")
    malformed("generation.kind is unknown");
  if (
    (generationKind === "native" && generationID !== undefined) ||
    (generationKind === "rendition" && !generationID)
  ) {
    malformed("generation authority is inconsistent");
  }
  const coverageRaw = record(raw.coverage, "coverage");
  keys(coverageRaw, ["configuration"], ["profile_fingerprint", "text_default_differs"], "coverage");
  const textDefaultDiffers = coverageRaw.text_default_differs;
  if (textDefaultDiffers !== undefined && typeof textDefaultDiffers !== "boolean")
    malformed("coverage.text_default_differs is invalid");
  const configuration = string(coverageRaw.configuration, "coverage.configuration");
  const profileFingerprint = optionalString(
    coverageRaw.profile_fingerprint,
    "coverage.profile_fingerprint",
  );
  if (!["configured", "unconfigured", "profile_required"].includes(configuration))
    malformed("coverage.configuration is unknown");
  if (
    (configuration === "configured" &&
      (profileFingerprint === undefined || !sha256.test(profileFingerprint))) ||
    (configuration !== "configured" && profileFingerprint !== undefined)
  )
    malformed("coverage authority is inconsistent");
  return {
    query: decodedQuery,
    dependencies,
    generation:
      generationKind === "native"
        ? { kind: "native" as const }
        : { kind: "rendition" as const, generation_id: generationID! },
    coverage: {
      ...(configuration === "configured"
        ? { configuration: "configured" as const, profile_fingerprint: profileFingerprint! }
        : { configuration: configuration as "unconfigured" | "profile_required" }),
      ...(textDefaultDiffers ? { text_default_differs: true } : {}),
    },
    observed_at: dateTime(raw.observed_at, "observed_at"),
  };
}

function photoSearchStatus(raw: Record<string, unknown>): PhotoSearchStatus {
  const status: PhotoSearchStatus = {};
  for (const field of ["requested_mode", "actual_mode", "fallback_reason"] as const) {
    if (raw[field] !== undefined) status[field] = string(raw[field], field);
  }
  for (const field of ["truncated", "coverage_incomplete"] as const) {
    if (raw[field] !== undefined) {
      if (typeof raw[field] !== "boolean") malformed(`${field} must be a boolean`);
      status[field] = raw[field];
    }
  }
  return status;
}

async function parseSnapshot(value: unknown, expectedQuery?: Query): Promise<SnapshotPage> {
  const raw = record(value, "receipt");
  keys(
    raw,
    [
      "query",
      "dependencies",
      "query_fingerprint",
      "member_hash",
      "snapshot_fingerprint",
      "generation",
      "coverage",
      "observed_at",
      "page_size",
      "total",
      "total_bytes",
      "rows",
      "facets",
      "snapshot",
      "snapshot_id",
      "created_at",
      "expires_at",
    ],
    [
      "$schema",
      "timezone",
      "timezone_defaulted",
      "previous_cursor",
      "next_cursor",
      "requested_mode",
      "actual_mode",
      "fallback_reason",
      "truncated",
      "coverage_incomplete",
    ],
    "receipt",
  );
  if (raw.$schema !== undefined && string(raw.$schema, "receipt.$schema").length === 0)
    malformed("receipt.$schema is invalid");
  // A dated receipt carries both the zone used and whether it was defaulted.
  const dated = raw.timezone !== undefined || raw.timezone_defaulted !== undefined;
  if (
    dated &&
    (typeof raw.timezone !== "string" ||
      raw.timezone.length === 0 ||
      typeof raw.timezone_defaulted !== "boolean")
  )
    throw new Error("Invalid search response. Try again.");
  const evidence = parseQueryEvidence(raw, expectedQuery);
  const decodedQuery = evidence.query;
  const queryFingerprint = string(raw.query_fingerprint, "query_fingerprint");
  if (
    !prefixedSHA256.test(queryFingerprint) ||
    queryFingerprint !== (await fingerprintQuery(decodedQuery))
  ) {
    malformed("query fingerprint is inconsistent");
  }
  const pageSize = integer(raw.page_size, "page_size", 1);
  if (pageSize !== 50 && pageSize !== 100 && pageSize !== 250)
    malformed("page_size is unsupported");
  const total = integer(raw.total, "total");
  const totalBytes = integer(raw.total_bytes, "total_bytes");
  if (total > maxSnapshotMembers) malformed("total exceeds 250,000 members");
  if (!Array.isArray(raw.rows) || raw.rows.length > pageSize || raw.rows.length > total)
    malformed("rows exceeds its page bounds");
  if (total === 0 ? raw.rows.length !== 0 : raw.rows.length === 0)
    malformed("rows is inconsistent with total");
  const rows = raw.rows.map((value, index) => parseRow(value, index));
  if (!Array.isArray(raw.facets) || raw.facets.length > 9) malformed("facets exceeds its bound");
  const facets = raw.facets.map((value, index) => parseFacet(value, index));
  if (new Set(facets.map((facet) => facet.dimension)).size !== facets.length)
    malformed("facets repeat a dimension");
  if (raw.snapshot !== true) malformed("snapshot authority is absent");
  const memberHash = string(raw.member_hash, "member_hash");
  const snapshotFingerprint = string(raw.snapshot_fingerprint, "snapshot_fingerprint");
  const snapshotID = string(raw.snapshot_id, "snapshot_id");
  if (
    !sha256.test(memberHash) ||
    !prefixedSHA256.test(snapshotFingerprint) ||
    !snapshotIdentity.test(snapshotID)
  ) {
    malformed("snapshot identity is invalid");
  }
  const createdAt = dateTime(raw.created_at, "created_at");
  const expiresAt = dateTime(raw.expires_at, "expires_at");
  const lifetime = Date.parse(expiresAt) - Date.parse(createdAt);
  if (lifetime < 0 || lifetime > snapshotAbsoluteLifetimeMilliseconds)
    malformed("expiry exceeds the snapshot lifetime");
  return {
    ...evidence,
    ...(dated
      ? { timezone: raw.timezone as string, timezone_defaulted: raw.timezone_defaulted as boolean }
      : {}),
    ...photoSearchStatus(raw),
    query_fingerprint: queryFingerprint,
    member_hash: memberHash,
    snapshot_fingerprint: snapshotFingerprint,
    page_size: pageSize,
    total,
    total_bytes: totalBytes,
    rows,
    facets,
    snapshot: true,
    snapshot_id: snapshotID,
    created_at: createdAt,
    expires_at: expiresAt,
    ...(cursor(raw.previous_cursor, "previous_cursor") === undefined
      ? {}
      : { previous_cursor: cursor(raw.previous_cursor, "previous_cursor")! }),
    ...(cursor(raw.next_cursor, "next_cursor") === undefined
      ? {}
      : { next_cursor: cursor(raw.next_cursor, "next_cursor")! }),
  };
}

async function boundedJSON(response: Response): Promise<unknown> {
  const length = response.headers.get("Content-Length");
  if (length !== null && /^\d+$/.test(length) && Number(length) > maxResponseBytes) {
    throw new Error("Snapshot response exceeds 32 MiB.");
  }
  if (response.body === null)
    throw new Error("Malformed snapshot receipt: response body is missing.");
  const reader = response.body.getReader();
  const chunks: Uint8Array[] = [];
  let total = 0;
  try {
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      total += value.byteLength;
      if (total > maxResponseBytes) {
        await reader.cancel();
        throw new Error("Snapshot response exceeds 32 MiB.");
      }
      chunks.push(value);
    }
  } finally {
    reader.releaseLock();
  }
  const bytes = new Uint8Array(total);
  let offset = 0;
  for (const chunk of chunks) {
    bytes.set(chunk, offset);
    offset += chunk.byteLength;
  }
  let text: string;
  try {
    text = new TextDecoder("utf-8", { fatal: true }).decode(bytes);
    return JSON.parse(text) as unknown;
  } catch {
    malformed("response is not valid UTF-8 JSON");
  }
}

function normalizedOptions(
  options: SnapshotOptions,
): SnapshotOptions & { facets?: WorkspaceQueryCreateRequestFacetsItem[] } {
  if (typeof options !== "object" || options === null || Array.isArray(options))
    throw new Error("Snapshot options are invalid.");
  const profile = options.profile;
  if (
    profile !== undefined &&
    (typeof profile !== "string" || !validUnicode(profile) || encoder.encode(profile).length > 128)
  ) {
    throw new Error("Snapshot profile exceeds its bound.");
  }
  if (options.page_size !== undefined && ![50, 100, 250].includes(options.page_size))
    throw new Error("Snapshot page size is invalid.");
  if (
    options.facets !== undefined &&
    (!Array.isArray(options.facets) || options.facets.length > 9)
  ) {
    throw new Error("Snapshot facets exceed their bound.");
  }
  const facets = options.facets?.map((value) => {
    if (
      typeof value !== "string" ||
      !facetDimensions.has(value as WorkspaceQueryResponse["facets"][number]["dimension"])
    ) {
      throw new Error("Snapshot facets contain an unknown dimension.");
    }
    return value as WorkspaceQueryCreateRequestFacetsItem;
  });
  if (facets !== undefined && new Set(facets).size !== facets.length)
    throw new Error("Snapshot facets repeat a dimension.");
  return {
    ...(options.photos === undefined ? {} : { photos: options.photos }),
    ...(profile === undefined ? {} : { profile }),
    ...(options.page_size === undefined ? {} : { page_size: options.page_size }),
    ...(facets === undefined ? {} : { facets }),
  };
}

function validateFirstPage(page: SnapshotPage, options: SnapshotOptions): void {
  if (page.previous_cursor !== undefined) malformed("first page has a previous cursor");
  const expectedRows = Math.min(page.page_size, page.total);
  if (
    page.rows.length !== expectedRows ||
    (page.next_cursor !== undefined) !== expectedRows < page.total
  ) {
    malformed("first page rows and cursor are inconsistent");
  }
  if (page.page_size !== (options.page_size ?? 100))
    malformed("page_size does not match the request");
  const requestedFacets = options.facets ?? [];
  if (
    page.facets.length !== requestedFacets.length ||
    page.facets.some((facet, index) => facet.dimension !== requestedFacets[index])
  ) {
    malformed("facets do not match the request");
  }
}

export async function createSnapshot(
  session: string,
  query: Query,
  options: SnapshotOptions,
  signal: AbortSignal,
): Promise<SnapshotPage> {
  const normalized = normalizedOptions(options);
  const response = await createWorkspaceQuery(
    { query: canonicalQueryBody(query), ...normalized },
    { session, signal },
  );
  const result = await parseSnapshot(await boundedJSON(response), query);
  validateFirstPage(result, normalized);
  return result;
}

export type PhotoTimelineCounts = Pick<
  WorkspaceQueryResponse,
  "query" | "dependencies" | "generation" | "coverage" | "observed_at"
> & { facets: CaptureDayFacet[] };

export async function fetchPhotoTimeline(
  session: string,
  query: Query,
  signal: AbortSignal,
): Promise<PhotoTimelineCounts> {
  const response = await getPhotoTimeline(
    { query: canonicalQueryBody(query) },
    { session, signal },
  );
  const raw = record(await boundedJSON(response), "timeline");
  keys(
    raw,
    ["query", "dependencies", "generation", "coverage", "observed_at", "facets"],
    ["$schema"],
    "timeline",
  );
  if (!Array.isArray(raw.facets) || raw.facets.length !== 1)
    malformed("timeline response is inconsistent");
  const facet = parseFacet(raw.facets[0], 0, true);
  return { ...parseQueryEvidence(raw, query), facets: [facet] };
}

function sameAuthority(left: SnapshotPage, right: SnapshotPage): boolean {
  return (
    canonicalQuery(left.query) === canonicalQuery(right.query) &&
    JSON.stringify(left.dependencies) === JSON.stringify(right.dependencies) &&
    left.timezone === right.timezone &&
    left.timezone_defaulted === right.timezone_defaulted &&
    left.query_fingerprint === right.query_fingerprint &&
    left.member_hash === right.member_hash &&
    left.snapshot_fingerprint === right.snapshot_fingerprint &&
    JSON.stringify(left.generation) === JSON.stringify(right.generation) &&
    JSON.stringify(left.coverage) === JSON.stringify(right.coverage) &&
    left.observed_at === right.observed_at &&
    left.page_size === right.page_size &&
    left.total === right.total &&
    left.total_bytes === right.total_bytes &&
    JSON.stringify(left.facets) === JSON.stringify(right.facets) &&
    left.snapshot_id === right.snapshot_id &&
    left.created_at === right.created_at
  );
}

export async function readSnapshotPage(
  session: string,
  snapshot: SnapshotPage,
  requestedCursor: string,
  signal: AbortSignal,
): Promise<SnapshotPage> {
  if (
    typeof requestedCursor !== "string" ||
    requestedCursor.length === 0 ||
    encoder.encode(requestedCursor).length > maxCursorBytes
  ) {
    throw new Error("Snapshot cursor is outside its bound.");
  }
  const forward = requestedCursor === snapshot.next_cursor;
  const backward = requestedCursor === snapshot.previous_cursor;
  if (forward === backward)
    throw new Error("Snapshot cursor does not belong to the supplied page.");
  const response = await readWorkspaceQueryPage(
    snapshot.snapshot_id,
    { cursor: requestedCursor },
    { session, signal },
  );
  const result = await parseSnapshot(await boundedJSON(response), snapshot.query);
  if (!sameAuthority(snapshot, result))
    malformed("page does not match immutable snapshot authority");
  if (Date.parse(result.expires_at) < Date.parse(snapshot.expires_at))
    malformed("page expiry moved backward");
  if (
    (forward && result.previous_cursor === undefined) ||
    (backward && result.next_cursor === undefined)
  ) {
    malformed("page cursor direction is inconsistent");
  }
  return result;
}

export async function snapshotMemberHash(
  members: readonly Pick<SnapshotMember, "asset_id" | "node_id" | "content_version_id">[],
): Promise<string> {
  const ordered = members
    .map((member) => ({
      asset_id: member.asset_id,
      node_id: integer(member.node_id, "member.node_id", 1),
      content_version_id: string(member.content_version_id, "member.content_version_id"),
    }))
    .sort(
      (left, right) =>
        left.node_id - right.node_id ||
        left.content_version_id.localeCompare(right.content_version_id),
    );
  const text = ordered
    .map(
      (member) =>
        `${member.node_id}:${member.content_version_id}\n${member.asset_id ? `asset:${member.asset_id}\n` : ""}`,
    )
    .join("");
  const digest = await sha256Digest(encoder.encode(text));
  return Array.from(new Uint8Array(digest), (byte) => byte.toString(16).padStart(2, "0")).join("");
}

export async function captureSnapshotTargets(
  session: string,
  first: SnapshotPage,
  signal: AbortSignal,
  confirmedRevisions: Readonly<
    Record<number, Pick<SnapshotReceiptOverlay, "revision" | "expectedRevision">>
  > = {},
  onprogress?: (loaded: number, total: number) => void,
): Promise<VerifiedSnapshotTargets> {
  if (first.previous_cursor !== undefined)
    throw new Error("Snapshot capture requires the accepted first page.");
  if (first.total > maxSnapshotMembers)
    throw new Error("Snapshot capture is limited to 250,000 members.");
  const members: SnapshotMember[] = [];
  const identities = new Set<string>();
  const cursors = new Set<string>();
  let page = first;
  let bytes = 0;
  for (;;) {
    const expectedRows = Math.min(page.page_size, first.total - members.length);
    if (page.rows.length !== expectedRows)
      throw new Error("Snapshot page row count is inconsistent.");
    for (const row of page.rows) {
      const identity = `${row.node_id}\0${row.content_version_id}`;
      if (identities.has(identity))
        throw new Error("Snapshot capture contains a duplicate member.");
      identities.add(identity);
      members.push({
        ...(row.flag === undefined ? {} : { flag: row.flag }),
        ...(row.asset_id === undefined ? {} : { asset_id: row.asset_id }),
        node_id: row.node_id,
        content_version_id: row.content_version_id,
        blob_hash: row.blob_hash,
        size: row.size,
        revision: row.revision,
      });
      bytes += row.size;
      if (!Number.isSafeInteger(bytes)) throw new Error("Snapshot capture byte total is unsafe.");
    }
    onprogress?.(members.length, first.total);
    if (members.length === first.total) {
      if (page.next_cursor !== undefined) throw new Error("Snapshot final page has a next cursor.");
      break;
    }
    if (page.next_cursor === undefined || cursors.has(page.next_cursor))
      throw new Error("Snapshot page cursor is inconsistent.");
    cursors.add(page.next_cursor);
    page = await readSnapshotPage(session, page, page.next_cursor, signal);
  }
  if (bytes !== first.total_bytes)
    throw new Error("Snapshot capture byte total does not match its receipt.");
  if ((await snapshotMemberHash(members)) !== first.member_hash)
    throw new Error("Snapshot capture member hash does not match its receipt.");
  for (const member of members) {
    member.revision = snapshotTargetRevision(member, confirmedRevisions);
  }
  return { snapshot: first, members };
}
