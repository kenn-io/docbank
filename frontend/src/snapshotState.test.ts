// @vitest-environment node
import { afterEach, describe, expect, it, vi } from "vite-plus/test";
import { APIError } from "./api-transport.js";
import { parseQuery, queryFingerprint } from "./query.js";
import { SnapshotSession, type SnapshotState } from "./snapshotState.js";
import * as snapshots from "./snapshots.js";

const query = parseQuery("{}");
const otherQuery = parseQuery('{"text":"new"}');
const version = "22222222-2222-4222-8222-222222222222";

function snapshotRow(nodeID: number): Record<string, unknown> {
  return {
    node_id: nodeID,
    content_version_id: `00000000-0000-4000-8000-${String(nodeID).padStart(12, "0")}`,
    blob_hash: nodeID.toString(16).padStart(64, "0"),
    size: nodeID,
    revision: nodeID,
    name: `synthetic-${nodeID}.txt`,
    path: `/synthetic-${nodeID}.txt`,
    mime_type: "text/plain",
    media_family: "text",
    modified_at: "2026-09-11T00:00:00Z",
    sort_key: `synthetic-${nodeID}.txt`,
    tags: [],
    collection_ids: [],
  };
}

async function receipt(overrides: Record<string, unknown> = {}): Promise<Record<string, unknown>> {
  const selectedQuery = (overrides.query as typeof query | undefined) ?? query;
  return {
    query: selectedQuery,
    dependencies: [],
    query_fingerprint: await queryFingerprint(selectedQuery),
    member_hash: "a".repeat(64),
    snapshot_fingerprint: `sha256:${"b".repeat(64)}`,
    generation: { kind: "native" },
    coverage: { configuration: "unconfigured" },
    observed_at: "2026-09-11T00:00:00Z",
    page_size: 50,
    total: 1,
    total_bytes: 10,
    rows: [{ ...snapshotRow(2), content_version_id: version, blob_hash: "c".repeat(64), size: 10 }],
    facets: [],
    snapshot: true,
    snapshot_id: "0123456789abcdef0123456789abcdef",
    created_at: "2026-09-11T00:00:00Z",
    expires_at: "2026-09-11T00:15:00Z",
    ...overrides,
  };
}

function response(value: unknown): Response {
  return new Response(JSON.stringify(value), {
    status: 200,
    headers: { "Content-Type": "application/json" },
  });
}

function deferred<T>(): { promise: Promise<T>; resolve(value: T): void } {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

afterEach(() => vi.restoreAllMocks());

describe("snapshot request-epoch state", () => {
  it("publishes immutable loading and ready states with the accepted original first page", async () => {
    const states: Readonly<SnapshotState>[] = [];
    vi.spyOn(globalThis, "fetch").mockResolvedValue(
      response(
        await receipt({
          facets: [
            {
              dimension: "tags",
              available: true,
              values: [],
              total: 1,
              missing: 1,
              other: 0,
            },
          ],
        }),
      ),
    );
    const session = new SnapshotSession("session", (state) => states.push(state));

    await session.run(query, { page_size: 50, facets: ["tags"] });

    expect(states.map((state) => state.status)).toEqual(["idle", "loading", "ready"]);
    const ready = states.at(-1)!;
    expect(Object.isFrozen(ready)).toBe(true);
    expect(ready.firstPage).toBe(ready.page);
    expect(ready.query).toEqual(query);
    expect(ready.options).toEqual({ page_size: 50, facets: ["tags"] });
    expect(ready.offset).toBe(0);
  });

  it("pages and probes in both directions while retaining the accepted first page", async () => {
    const states: Readonly<SnapshotState>[] = [];
    const [first, middle, last] = await Promise.all(
      [
        { next_cursor: "middle" },
        { previous_cursor: "first", next_cursor: "last" },
        { previous_cursor: "middle" },
      ].map(
        async (cursors, index) =>
          (await receipt({
            ...cursors,
            rows: [snapshotRow(index + 1)],
            page_size: 1,
            total: 3,
            total_bytes: 6,
          })) as unknown as snapshots.SnapshotPage,
      ),
    );
    vi.spyOn(snapshots, "createSnapshot").mockResolvedValue(first!);
    vi.spyOn(snapshots, "readSnapshotPage").mockImplementation(async (_session, _page, cursor) => {
      if (cursor === "first") return first!;
      if (cursor === "middle") return middle!;
      if (cursor === "last") return last!;
      throw new Error(`Unexpected cursor: ${cursor}`);
    });
    const session = new SnapshotSession("session", (state) => states.push(state));

    await session.run(query, { page_size: 50 });
    const accepted = states.at(-1);
    await session.page("next");
    expect(states.at(-1)).toMatchObject({ status: "ready", offset: 1, page: middle });
    await session.page("previous");
    expect(states.at(-1)).toMatchObject({ status: "ready", offset: 0, page: first });

    const signal = new AbortController().signal;
    const readable = (page: snapshots.SnapshotPage) => page.rows[0]?.node_id !== 2;
    for (const [direction, target, offset] of [
      ["next", last, 2],
      ["previous", first, 0],
    ] as const) {
      const before = states.at(-1);
      const probe = await session.probe(direction, readable, signal);
      expect(states.at(-1)).toBe(before);
      expect(probe).toMatchObject({ page: target, offset });
      expect(probe && probe !== "none" && session.commit(probe)).toBe(true);
      expect(states.at(-1)).toMatchObject({ offset, page: target });
      expect(states.at(-1)?.firstPage).toBe(accepted?.firstPage);
    }
  });

  it("keeps 410 expired until an explicit run", async () => {
    const states: Readonly<SnapshotState>[] = [];
    const firstRows = Array.from({ length: 50 }, (_, index) => snapshotRow(index + 1));
    vi.spyOn(globalThis, "fetch")
      .mockResolvedValueOnce(
        response(
          await receipt({
            rows: firstRows,
            total: 51,
            total_bytes: 1326,
            next_cursor: "next-1",
          }),
        ),
      )
      .mockRejectedValueOnce(new APIError("gone", 410, "snapshot_gone"))
      .mockResolvedValueOnce(response(await receipt({ query: otherQuery })));
    const session = new SnapshotSession("session", (state) => states.push(state));

    await session.run(query, { page_size: 50 });
    await session.page("next");
    expect(states.at(-1)?.status).toBe("expired");
    const count = states.length;
    await session.page("next");
    expect(states).toHaveLength(count);
    await session.run(otherQuery, { page_size: 50 });
    expect(states.at(-1)).toMatchObject({ status: "ready", query: otherQuery });
  });

  it("retains the accepted page and retries after a transient paging failure", async () => {
    const states: Readonly<SnapshotState>[] = [];
    vi.spyOn(globalThis, "fetch")
      .mockResolvedValueOnce(
        response(
          await receipt({
            rows: Array.from({ length: 50 }, (_, index) => snapshotRow(index + 1)),
            total: 51,
            total_bytes: 1326,
            next_cursor: "next-1",
          }),
        ),
      )
      .mockRejectedValueOnce(new TypeError("Connection lost"))
      .mockResolvedValueOnce(
        response(
          await receipt({
            rows: [snapshotRow(51)],
            total: 51,
            total_bytes: 1326,
            previous_cursor: "previous-1",
          }),
        ),
      );
    const session = new SnapshotSession("session", (state) => states.push(state));
    await session.run(query, { page_size: 50 });
    const accepted = states.at(-1)!;
    await session.page("next");
    expect(states.at(-1)).toMatchObject({ ...accepted, error: new TypeError("Connection lost") });
    await session.page("next");
    expect(states.at(-1)).toMatchObject({ status: "ready", offset: 50 });
    expect(states.at(-1)!.error).toBeUndefined();
  });

  it("retains the accepted page and paging after a failed rerun", async () => {
    const states: Readonly<SnapshotState>[] = [];
    const first = await receipt({
      rows: Array.from({ length: 50 }, (_, index) => snapshotRow(index + 1)),
      total: 51,
      total_bytes: 1326,
      next_cursor: "next-1",
    });
    const last = await receipt({
      rows: [snapshotRow(51)],
      total: 51,
      total_bytes: 1326,
      previous_cursor: "previous-1",
    });
    const pending = deferred<Response>();
    vi.spyOn(globalThis, "fetch")
      .mockResolvedValueOnce(response(first))
      .mockResolvedValueOnce(response(last))
      .mockImplementationOnce(() => pending.promise)
      .mockResolvedValueOnce(response(first))
      .mockResolvedValueOnce(response(await receipt({ query: otherQuery })));
    const session = new SnapshotSession("session", (state) => states.push(state));
    await session.run(query, { page_size: 50 });
    await session.page("next");
    const accepted = states.at(-1)!;

    const rerun = session.run(otherQuery, { page_size: 100 });
    expect(states.at(-1)).toMatchObject({ ...accepted, status: "loading" });
    pending.resolve(new Response(JSON.stringify({ detail: "Query unavailable" }), { status: 422 }));
    await rerun;
    expect(states.at(-1)).toMatchObject(accepted);
    expect(states.at(-1)!.error?.message).toBe("Query unavailable");
    expect(states.at(-1)!.page).toBe(accepted.page);

    await session.page("previous");
    expect(states.at(-1)).toMatchObject({ status: "ready", offset: 0, query });
    await session.run(otherQuery, { page_size: 50 });
    expect(states.at(-1)).toMatchObject({ status: "ready", offset: 0, query: otherQuery });
    expect(states.at(-1)!.firstPage).not.toBe(accepted.firstPage);
  });

  it("does not publish a delayed decoded response after a newer run", async () => {
    const states: Readonly<SnapshotState>[] = [];
    const stale = deferred<Response>();
    vi.spyOn(globalThis, "fetch")
      .mockImplementationOnce(() => stale.promise)
      .mockResolvedValueOnce(response(await receipt({ query: otherQuery })));
    const session = new SnapshotSession("session", (state) => states.push(state));

    const oldRun = session.run(query, { page_size: 50 });
    await session.run(otherQuery, { page_size: 50 });
    stale.resolve(response(await receipt()));
    await oldRun;

    expect(states.at(-1)).toMatchObject({ status: "ready", query: otherQuery });
    expect(states.filter((state) => state.status === "ready")).toHaveLength(1);
  });

  it("suppresses delayed work after dispose", async () => {
    const states: Readonly<SnapshotState>[] = [];
    const pending = deferred<Response>();
    vi.spyOn(globalThis, "fetch").mockImplementation(() => pending.promise);
    const session = new SnapshotSession("session", (state) => states.push(state));
    const run = session.run(query, {});

    session.dispose();
    pending.resolve(response(await receipt()));
    await run;

    expect(states.map((state) => state.status)).toEqual(["idle", "loading"]);
  });
});
