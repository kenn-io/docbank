// @vitest-environment node
import { snapshotEnvelope } from "./snapshot-test-fixtures.js";
import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import { parseQuery, queryFingerprint, type Query } from "./query.js";
import {
  captureSnapshotTargets,
  createSnapshot,
  fetchPhotoTimeline,
  readSnapshotPage,
  snapshotMemberHash,
  type SnapshotPage,
  type SnapshotRow,
} from "./snapshots.js";

const version2 = "22222222-2222-4222-8222-222222222222";
const version10 = "10101010-1010-4010-8010-101010101010";
const snapshotID = "0123456789abcdef0123456789abcdef";
const blob2 = "2".repeat(64);
const blob10 = "a".repeat(64);
const tagID = "11111111-1111-4111-8111-111111111111";
const query = parseQuery("{}");

async function sha256OfUTF8(text: string): Promise<string> {
  const bytes = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(text));
  return Array.from(new Uint8Array(bytes), (byte) => byte.toString(16).padStart(2, "0")).join("");
}

function row(nodeID: number, version: string, blob: string, size: number): SnapshotRow {
  return {
    node_id: nodeID,
    content_version_id: version,
    blob_hash: blob,
    size,
    revision: nodeID,
    name: `synthetic-${nodeID}.txt`,
    path: `/synthetic-${nodeID}.txt`,
    mime_type: "text/plain",
    media_family: "text",
    modified_at: "2026-09-11T00:00:00Z",
    sort_key: `synthetic-${nodeID}.txt`,
    tags: [{ id: tagID, name: "Synthetic", revision: 2 }],
    collection_ids: [tagID],
    display_collection_id: tagID,
    display_collection_label: null,
    coverage_state: "complete",
    coverage_build_id: "build-synthetic",
    coverage_attachment_id: "attachment-synthetic",
    excerpt: "Synthetic excerpt",
  };
}

async function page(overrides: Record<string, unknown> = {}): Promise<Record<string, unknown>> {
  const rows = (overrides.rows as SnapshotRow[] | undefined) ?? [row(2, version2, blob2, 20)];
  return snapshotEnvelope(query, rows, {
    dependencies: [{ kind: "tag", id: tagID, revision: 2 }],
    member_hash: await sha256OfUTF8("2:" + version2 + "\n"),
    snapshot_fingerprint: `sha256:${"f".repeat(64)}`,
    generation: { kind: "rendition", generation_id: "generation-synthetic" },
    coverage: { configuration: "configured", profile_fingerprint: "c".repeat(64) },
    observed_at: "2026-09-11T00:00:00Z",
    page_size: 50,
    facets: [
      {
        dimension: "tags",
        available: true,
        values: [{ key: tagID, label: "Synthetic", count: 1, selected: false }],
        total: 1,
        missing: 0,
        other: 0,
      },
    ],
    snapshot: true,
    snapshot_id: snapshotID,
    created_at: "2026-09-11T00:00:00Z",
    expires_at: "2026-09-11T00:15:00Z",
    ...overrides,
  });
}

function jsonResponse(value: unknown): Response {
  return new Response(JSON.stringify(value), {
    status: 200,
    headers: { "Content-Type": "application/json" },
  });
}

afterEach(() => vi.restoreAllMocks());

describe("snapshot transport and receipt validation", () => {
  it("rejects a photo snapshot row without its flag", async () => {
    const photoRow = { ...row(2, version2, blob2, 20), asset_id: tagID, flag: "" as const };
    const fetcher = vi.spyOn(globalThis, "fetch");
    fetcher.mockResolvedValueOnce(jsonResponse(await page({ rows: [photoRow], facets: [] })));
    const accepted = await createSnapshot(
      "session",
      query,
      { photos: true, page_size: 50 },
      new AbortController().signal,
    );
    expect(accepted.rows[0]!.flag).toBe("");
    const { flag: _flag, ...missingFlag } = photoRow;
    fetcher.mockResolvedValueOnce(jsonResponse(await page({ rows: [missingFlag], facets: [] })));
    await expect(
      createSnapshot(
        "session",
        query,
        { photos: true, page_size: 50 },
        new AbortController().signal,
      ),
    ).rejects.toThrow("rows[0].flag is invalid");
  });

  it("accepts a person dependency", async () => {
    const dependencies = [{ kind: "person", id: tagID, revision: 4 }];
    const receipt = await page({ dependencies });
    vi.spyOn(globalThis, "fetch").mockResolvedValue(jsonResponse(receipt));
    const result = await createSnapshot(
      "session",
      query,
      { profile: "archive", page_size: 50, facets: ["tags"] },
      new AbortController().signal,
    );
    expect(result.query).toEqual(query);
    expect(result.dependencies).toEqual(dependencies);
  });

  it("posts the complete canonical create request and maps the real wire shape", async () => {
    const controller = new AbortController();
    const receipt = await page();
    const fetchMock = vi.spyOn(globalThis, "fetch").mockResolvedValue(jsonResponse(receipt));

    const { $schema: _schema, ...expected } = receipt;
    await expect(
      createSnapshot(
        "session",
        query,
        {
          profile: "archive",
          page_size: 50,
          facets: ["tags"],
        },
        controller.signal,
      ),
    ).resolves.toEqual(expected);

    const [url, init] = fetchMock.mock.calls[0] ?? [];
    expect(url).toBe("/api/v1/workspace/queries");
    expect(init?.method).toBe("POST");
    expect(init?.signal).toBe(controller.signal);
    expect(new Headers(init?.headers).get("Content-Type")).toBe("application/json");
    expect(JSON.parse(String(init?.body))).toEqual({
      query,
      profile: "archive",
      page_size: 50,
      facets: ["tags"],
    });
  });

  it.each([
    [
      "an unknown envelope field",
      async () => ({ ...(await page()), future: true }),
      "receipt has missing or unknown fields",
    ],
    [
      "a missing receipt field",
      async () => {
        const value = await page();
        delete value.member_hash;
        return value;
      },
      "receipt has missing or unknown fields",
    ],
    [
      "an unsafe total",
      async () => page({ total: Number.MAX_SAFE_INTEGER + 1 }),
      "total must be a safe integer of at least 0",
    ],
    [
      "empty rows with a nonzero total",
      async () => page({ rows: [], total: 51 }),
      "rows is inconsistent with total",
    ],
    [
      "an unsafe row identity",
      async () =>
        page({
          rows: [row(Number.MAX_SAFE_INTEGER + 1, version2, blob2, 20)],
          total: 1,
          total_bytes: 20,
        }),
      "rows[0].node_id must be a safe integer of at least 1",
    ],
    [
      "an oversized serialized row",
      async () =>
        page({
          rows: [{ ...row(2, version2, blob2, 20), excerpt: "x".repeat(65_536) }],
          total: 1,
          total_bytes: 20,
        }),
      "rows[0] exceeds 64 KiB",
    ],
    [
      "invented unavailable counts",
      async () =>
        page({
          facets: [
            {
              dimension: "tags",
              available: false,
              reason: "time_budget_exceeded",
              values: [],
              total: 0,
            },
          ],
        }),
      "facets[0] fabricates unavailable counts",
    ],
    [
      "missing unavailable reason",
      async () =>
        page({
          facets: [{ dimension: "tags", available: false, values: [] }],
        }),
      "facets[0] fabricates unavailable counts",
    ],
    [
      "unknown nested row field",
      async () =>
        page({
          rows: [{ ...row(2, version2, blob2, 20), future: true }],
          total: 1,
          total_bytes: 20,
        }),
      "rows[0] has missing or unknown fields",
    ],
  ])("rejects %s", async (_name, makeReceipt, error) => {
    vi.spyOn(globalThis, "fetch").mockResolvedValue(jsonResponse(await makeReceipt()));
    await expect(
      createSnapshot(
        "session",
        query,
        { profile: "archive", page_size: 50, facets: ["tags"] },
        new AbortController().signal,
      ),
    ).rejects.toThrow(`Malformed snapshot receipt: ${error}.`);
  });

  it.each([
    ["a string timezone_defaulted", { timezone: "UTC", timezone_defaulted: "false" }],
    ["timezone_defaulted without a zone", { timezone_defaulted: false }],
    ["a zone without timezone_defaulted", { timezone: "UTC" }],
  ])("shows a plain retry message for a receipt with %s", async (_name, zone) => {
    vi.spyOn(globalThis, "fetch").mockResolvedValue(jsonResponse(await page(zone)));
    await expect(
      createSnapshot(
        "session",
        query,
        { profile: "archive", page_size: 50, facets: ["tags"] },
        new AbortController().signal,
      ),
    ).rejects.toThrow(/^Invalid search response\. Try again\.$/);
  });

  it.each([true, false])(
    "keeps a dated receipt's zone when timezone_defaulted is %s",
    async (defaulted) => {
      vi.spyOn(globalThis, "fetch").mockResolvedValue(
        jsonResponse(await page({ timezone: "America/Toronto", timezone_defaulted: defaulted })),
      );
      const snapshot = await createSnapshot(
        "session",
        query,
        { profile: "archive", page_size: 50, facets: ["tags"] },
        new AbortController().signal,
      );
      expect(snapshot).toMatchObject({
        timezone: "America/Toronto",
        timezone_defaulted: defaulted,
      });
    },
  );

  it("rejects a receipt for a different query", async () => {
    const other = parseQuery('{"text":"different"}');
    vi.spyOn(globalThis, "fetch").mockResolvedValue(
      jsonResponse(
        await page({
          query: other,
          query_fingerprint: await queryFingerprint(other),
        }),
      ),
    );
    await expect(
      createSnapshot(
        "session",
        query,
        { page_size: 50, facets: ["tags"] },
        new AbortController().signal,
      ),
    ).rejects.toThrow(/query does not match the request/i);
  });

  it("bounds chunked successful response decoding to 32 MiB", async () => {
    const chunk = new Uint8Array(8 * 1024 * 1024);
    const body = new ReadableStream<Uint8Array>({
      start(stream) {
        for (let index = 0; index < 4; index++) stream.enqueue(chunk);
        stream.enqueue(new Uint8Array([1]));
        stream.close();
      },
    });
    vi.spyOn(globalThis, "fetch").mockResolvedValue(new Response(body, { status: 200 }));
    await expect(
      createSnapshot("session", query, {}, new AbortController().signal),
    ).rejects.toThrow(/32 MiB/i);
  });

  it("binds a page to the requested snapshot and cursor direction", async () => {
    const first = (await page({
      total: 2,
      total_bytes: 30,
      next_cursor: "next-1",
    })) as unknown as SnapshotPage;
    vi.spyOn(globalThis, "fetch").mockResolvedValue(
      jsonResponse(
        await page({
          total: 2,
          total_bytes: 30,
          rows: [row(10, version10, blob10, 10)],
          previous_cursor: "previous-1",
          expires_at: "2026-09-11T00:16:00Z",
        }),
      ),
    );

    await expect(
      readSnapshotPage("session", first, "next-1", new AbortController().signal),
    ).resolves.toMatchObject({ rows: [{ node_id: 10 }], previous_cursor: "previous-1" });
  });

  it.each([
    [
      "wrong snapshot ID",
      { snapshot_id: "fedcba9876543210fedcba9876543210", previous_cursor: "previous-1" },
      /page does not match immutable snapshot authority/,
    ],
    [
      "wrong member identity",
      { member_hash: "0".repeat(64), previous_cursor: "previous-1" },
      /page does not match immutable snapshot authority/,
    ],
    [
      "wrong snapshot identity",
      { snapshot_fingerprint: `sha256:${"0".repeat(64)}`, previous_cursor: "previous-1" },
      /page does not match immutable snapshot authority/,
    ],
    ["missing reverse cursor", {}, /page cursor direction is inconsistent/],
  ])("rejects a page with %s", async (_name, overrides, error) => {
    const first = (await page({
      total: 2,
      total_bytes: 30,
      next_cursor: "next-1",
    })) as unknown as SnapshotPage;
    vi.spyOn(globalThis, "fetch").mockResolvedValue(
      jsonResponse(
        await page({
          total: 2,
          total_bytes: 30,
          rows: [row(10, version10, blob10, 10)],
          ...overrides,
        }),
      ),
    );
    await expect(
      readSnapshotPage("session", first, "next-1", new AbortController().signal),
    ).rejects.toThrow(error);
  });

  it("requires the requested cursor to belong to the supplied page", async () => {
    const fetchMock = vi.spyOn(globalThis, "fetch");
    await expect(
      readSnapshotPage(
        "session",
        (await page({ next_cursor: "next-1" })) as unknown as SnapshotPage,
        "unrelated",
        new AbortController().signal,
      ),
    ).rejects.toThrow(/cursor/i);
    expect(fetchMock).not.toHaveBeenCalled();
  });
});

describe("exact snapshot target capture", () => {
  const captureRows = Array.from({ length: 51 }, (_, index) => {
    const nodeID = index + 1;
    const suffix = String(nodeID).padStart(12, "0");
    return row(
      nodeID,
      `00000000-0000-4000-8000-${suffix}`,
      nodeID.toString(16).padStart(64, "0"),
      nodeID,
    );
  });

  async function captureHash(): Promise<string> {
    return sha256OfUTF8(
      captureRows.map((item) => `${item.node_id}:${item.content_version_id}\n`).join(""),
    );
  }

  async function twoPageFirst(overrides: Record<string, unknown> = {}): Promise<SnapshotPage> {
    return (await page({
      rows: captureRows.slice(0, 50),
      total: 51,
      total_bytes: 1326,
      member_hash: await captureHash(),
      next_cursor: "next-1",
      ...overrides,
    })) as unknown as SnapshotPage;
  }

  async function second(overrides: Record<string, unknown> = {}): Promise<Record<string, unknown>> {
    return page({
      rows: captureRows.slice(50),
      total: 51,
      total_bytes: 1326,
      member_hash: await captureHash(),
      previous_cursor: "previous-1",
      ...overrides,
    });
  }

  it("hashes numeric node/version identities independent of input order", async () => {
    const expected = await sha256OfUTF8("2:v2\n10:v10\n");
    await expect(
      snapshotMemberHash([
        { node_id: 10, content_version_id: "v10" },
        { node_id: 2, content_version_id: "v2" },
      ]),
    ).resolves.toBe(expected);
  });

  it("copies and verifies every member before returning mutation-ready targets", async () => {
    const first = await twoPageFirst();
    const fetchMock = vi.spyOn(globalThis, "fetch").mockResolvedValue(jsonResponse(await second()));
    const progress = vi.fn();
    const result = await captureSnapshotTargets(
      "session",
      first,
      new AbortController().signal,
      {
        1: { expectedRevision: 1, revision: 4 },
        51: { expectedRevision: 48, revision: 49 },
      },
      progress,
    );
    expect(progress.mock.calls).toEqual([
      [50, 51],
      [51, 51],
    ]);

    expect(result.snapshot).toBe(first);
    expect(result.members).toHaveLength(51);
    expect(result.members[0]).toEqual({
      node_id: 1,
      content_version_id: captureRows[0].content_version_id,
      blob_hash: captureRows[0].blob_hash,
      size: 1,
      revision: 4,
    });
    expect(result.members[50]).toEqual({
      node_id: 51,
      content_version_id: captureRows[50].content_version_id,
      blob_hash: captureRows[50].blob_hash,
      size: 51,
      revision: 51,
    });
    expect(first.rows[0].revision).toBe(1);
    expect(await snapshotMemberHash(result.members)).toBe(first.member_hash);
    expect(fetchMock.mock.calls.every(([url]) => String(url).includes("/workspace/queries/"))).toBe(
      true,
    );
    expect(
      fetchMock.mock.calls.filter(([url]) => String(url).endsWith("/batch/tags")),
    ).toHaveLength(0);
  });

  it.each([
    [
      "wrong member hash",
      async (first: SnapshotPage) => {
        first.member_hash = "0".repeat(64);
        return second({ member_hash: first.member_hash });
      },
      "Snapshot capture member hash does not match its receipt.",
    ],
    [
      "duplicate members",
      async () => second({ rows: [captureRows[0]] }),
      "Snapshot capture contains a duplicate member.",
    ],
    [
      "wrong row count",
      async () => second({ rows: [captureRows[49], captureRows[50]] }),
      "Snapshot page row count is inconsistent.",
    ],
    [
      "wrong bytes",
      async () => second({ rows: [{ ...captureRows[50], size: 52 }] }),
      "Snapshot capture byte total does not match its receipt.",
    ],
    [
      "premature next cursor",
      async () => second({ next_cursor: "next-2" }),
      "Snapshot final page has a next cursor.",
    ],
  ])("rejects %s without sending a mutation", async (_name, makeSecond, error) => {
    const first = await twoPageFirst();
    const fetchMock = vi
      .spyOn(globalThis, "fetch")
      .mockResolvedValue(jsonResponse(await makeSecond(first)));
    await expect(
      captureSnapshotTargets("session", first, new AbortController().signal),
    ).rejects.toThrow(error);
    expect(
      fetchMock.mock.calls.filter(([url]) => String(url).endsWith("/batch/tags")),
    ).toHaveLength(0);
  });

  it("rejects capture from a later page so earlier members cannot be omitted", async () => {
    const later = (await second()) as unknown as SnapshotPage;
    const fetchMock = vi.spyOn(globalThis, "fetch");
    await expect(
      captureSnapshotTargets("session", later, new AbortController().signal),
    ).rejects.toThrow(/first page/i);
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("refuses populations above 250000 before paging", async () => {
    const fetchMock = vi.spyOn(globalThis, "fetch");
    await expect(
      captureSnapshotTargets(
        "session",
        (await page({ total: 250_001 })) as unknown as SnapshotPage,
        new AbortController().signal,
      ),
    ).rejects.toThrow(/250,000/i);
    expect(fetchMock).not.toHaveBeenCalled();
  });
});
it("decodes photo timeline counts without accepting snapshot authority", async () => {
  const values = Array.from({ length: 120 }, (_, index) => {
    const date = new Date("2024-01-01T00:00:00Z");
    date.setUTCDate(date.getUTCDate() + index);
    const key = date.toISOString().slice(0, 10);
    return { key, label: key, count: 1, selected: false };
  });
  const full = await page();
  const counts = {
    change_seq: 3,
    query: full.query,
    dependencies: full.dependencies,
    generation: full.generation,
    coverage: full.coverage,
    observed_at: full.observed_at,
    facets: [
      { dimension: "capture_day", available: true, total: 122, missing: 2, other: 0, values },
    ],
  };
  const fetcher = vi.fn().mockResolvedValue(jsonResponse(counts));
  vi.stubGlobal("fetch", fetcher);
  const result = await fetchPhotoTimeline("session", query, new AbortController().signal);
  expect(result.facets[0].values).toHaveLength(120);
  expect(result.facets[0].missing).toBe(2);
  expect(String(fetcher.mock.calls[0][0])).toMatch(/\/api\/v1\/photos\/assets\/timeline$/);
  expect(Object.keys(JSON.parse(String(fetcher.mock.calls[0][1]?.body)))).toEqual(["query"]);
  for (const key of ["2024-02-30", "0000-01-01"]) {
    const dated = values.map((value, index) =>
      index === 0 ? { ...value, key, label: key } : value,
    );
    fetcher.mockResolvedValue(
      jsonResponse({ ...counts, facets: [{ ...counts.facets[0], values: dated }] }),
    );
    await expect(
      fetchPhotoTimeline("session", query, new AbortController().signal),
    ).rejects.toThrow("invalid capture day");
  }
  for (const change of [{ total: 123 }, { missing: 3 }, { other: 1 }]) {
    fetcher.mockResolvedValue(
      jsonResponse({ ...counts, facets: [{ ...counts.facets[0], ...change }] }),
    );
    await expect(
      fetchPhotoTimeline("session", query, new AbortController().signal),
    ).rejects.toThrow("inconsistent capture-day counts");
  }
  fetcher.mockResolvedValue(jsonResponse({ ...counts, snapshot_id: "123" }));
  await expect(fetchPhotoTimeline("session", query, new AbortController().signal)).rejects.toThrow(
    "unknown fields",
  );
  fetcher.mockResolvedValue(jsonResponse(counts));
  await expect(createSnapshot("session", query, {}, new AbortController().signal)).rejects.toThrow(
    "unknown fields",
  );
  fetcher.mockResolvedValue(
    jsonResponse({
      ...full,
      facets: [{ dimension: "tags", available: true, total: 120, missing: 0, other: 0, values }],
    }),
  );
  await expect(
    createSnapshot(
      "session",
      query,
      { page_size: 50, facets: ["tags"] },
      new AbortController().signal,
    ),
  ).rejects.toThrow("values exceeds its bound");
});

it("retains photo ranking status on snapshot continuation pages", async () => {
  const meaning = parseQuery(
    '{"mode":"semantic","text":"sunset","sort":{"field":"relevance","direction":"desc"}}',
  );
  const status = {
    requested_mode: "semantic",
    actual_mode: "semantic",
    truncated: true,
    coverage_incomplete: true,
  };
  const first = (await page({
    query: meaning,
    query_fingerprint: await queryFingerprint(meaning),
    total: 2,
    total_bytes: 30,
    rows: [{ ...row(2, version2, blob2, 20), asset_id: tagID, flag: "" }],
    facets: [],
    next_cursor: "next-1",
    ...status,
  })) as unknown as SnapshotPage;
  const fetcher = vi.spyOn(globalThis, "fetch");
  fetcher.mockResolvedValue(
    jsonResponse(
      await page({
        query: meaning,
        query_fingerprint: await queryFingerprint(meaning),
        total: 2,
        total_bytes: 30,
        rows: [{ ...row(10, version10, blob10, 10), asset_id: version10, flag: "" }],
        facets: [],
        previous_cursor: "previous-1",
        ...status,
      }),
    ),
  );
  const result = await readSnapshotPage("session", first, "next-1", new AbortController().signal);
  expect(result).toMatchObject(status);
  expect(fetcher.mock.calls[0]?.[0]).toBe(`/api/v1/workspace/queries/${snapshotID}/pages`);
});

it("accepts selected people on unavailable facets without counts", async () => {
  const person = {
    key: tagID,
    label: "Synthetic",
    count: 0,
    selected: true,
    selected_person_ids: [tagID],
  };
  const facet = {
    dimension: "person_role",
    available: false,
    reason: "people_evidence_incomplete",
    values: [person],
  };
  const fetcher = vi.spyOn(globalThis, "fetch");
  const read = () =>
    createSnapshot(
      "session",
      query,
      { page_size: 50, facets: ["person_role"] },
      new AbortController().signal,
    );
  fetcher.mockResolvedValueOnce(jsonResponse(await page({ facets: [facet] })));
  expect((await read()).facets[0]!.values).toEqual([person]);
  for (const invalid of [
    { ...facet, missing: 0 },
    { ...facet, other: 0 },
    { ...facet, values: [{ ...person, count: 1 }] },
    { ...facet, values: [{ ...person, selected: false }] },
    { ...facet, dimension: "tags" },
  ]) {
    fetcher.mockResolvedValueOnce(jsonResponse(await page({ facets: [invalid] })));
    await expect(read()).rejects.toThrow("facets[0] fabricates unavailable counts");
  }
});

it("parses people evidence and rejects an invalid matched role", async () => {
  const safeRoles = [
    "author",
    "last_saved_by",
    "custodian",
    "sender",
    "recipient",
    "copied",
    "organizer",
    "attendee",
    "participant",
    "speaker",
    "depicted",
  ];
  const person = {
    key: tagID,
    label: "Synthetic",
    count: 1,
    selected: true,
    roles: safeRoles,
    selected_person_ids: [version2, tagID],
  };
  const good = { ...row(2, version2, blob2, 20), matched_roles: ["sender"] };
  const facet = {
    dimension: "person_role",
    available: true,
    values: [person],
    total: 1,
    missing: 0,
    other: 0,
  };
  const fetcher = vi.spyOn(globalThis, "fetch");
  fetcher.mockResolvedValueOnce(jsonResponse(await page({ rows: [good], facets: [facet] })));
  const receipt = await createSnapshot(
    "session",
    query,
    { page_size: 50, facets: ["person_role"] },
    new AbortController().signal,
  );
  expect(receipt.rows[0]!.matched_roles).toEqual(["sender"]);
  expect(receipt.facets[0]!.values[0]!.roles).toEqual(safeRoles);
  expect(receipt.facets[0]!.values[0]!.selected_person_ids).toEqual([version2, tagID]);
  fetcher.mockResolvedValueOnce(
    jsonResponse(await page({ rows: [{ ...good, matched_roles: ["bogus"] }], facets: [facet] })),
  );
  await expect(
    createSnapshot(
      "session",
      query,
      { page_size: 50, facets: ["person_role"] },
      new AbortController().signal,
    ),
  ).rejects.toThrow("rows[0].matched_roles contains an invalid role");
});
