// @vitest-environment node
import { webcrypto } from "node:crypto";
import { IDBFactory, IDBKeyRange } from "fake-indexeddb";
import { afterEach, beforeEach, expect, it, vi } from "vite-plus/test";
import { ActionJournal } from "./actionJournal.js";
import { encodeRecovery, prepareAction } from "./actionRecovery.js";
import {
  snapshotMemberHash,
  type SnapshotMember,
  type WorkspaceQueryResponse,
} from "./snapshots.js";
import * as snapshots from "./snapshots.js";
import { SnapshotWorkspace } from "./snapshotWorkspace.svelte.js";
import { snapshotEnvelope } from "./snapshot-test-fixtures.js";
import { parseQuery } from "./query.js";
import { rowHasReader } from "./documentReader.js";

const vaultID = "11111111-1111-4111-8111-111111111111";
const member: SnapshotMember = {
  node_id: 7,
  content_version_id: "33333333-3333-4333-8333-333333333333",
  blob_hash: "a".repeat(64),
  size: 42,
  revision: 3,
};

beforeEach(() => {
  vi.stubGlobal("crypto", webcrypto);
  vi.stubGlobal("indexedDB", new IDBFactory());
  vi.stubGlobal("IDBKeyRange", IDBKeyRange);
  vi.spyOn(globalThis, "fetch").mockImplementation(async () =>
    Response.json({ vault_id: vaultID }),
  );
});

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

async function prepareOne() {
  return prepareAction(
    vaultID,
    {
      snapshot: {
        snapshot_id: "b".repeat(32),
        snapshot_fingerprint: `sha256:${"c".repeat(64)}`,
        query_fingerprint: `sha256:${"d".repeat(64)}`,
        member_hash: await snapshotMemberHash([member]),
        total: 1,
        total_bytes: member.size,
      } as WorkspaceQueryResponse,
      members: [member],
    },
    "22222222-2222-4222-8222-222222222222",
    true,
  );
}

async function retainSendingAction(): Promise<string> {
  const prepared = await prepareOne();
  const journal = await ActionJournal.open(vaultID);
  await journal.prepare(prepared);
  await journal.verifyCheckpoint(await encodeRecovery(prepared));
  await journal.markSending(0);
  return prepared.action_id;
}

it("reports a retained run with unknown progress state as unreadable", async () => {
  await retainSendingAction();
  await new Promise<void>((resolve, reject) => {
    const open = indexedDB.open("docbank-action-journal-v1", 1);
    open.onerror = () => reject(open.error);
    open.onsuccess = () => {
      const database = open.result;
      const transaction = database.transaction("actions", "readwrite");
      const store = transaction.objectStore("actions");
      const read = store.get(vaultID);
      read.onsuccess = () => store.put({ ...read.result, state: "from-a-newer-build" });
      transaction.oncomplete = () => {
        database.close();
        resolve();
      };
      transaction.onerror = () => reject(transaction.error);
    };
  });
  const workspace = new SnapshotWorkspace(() => "session", vi.fn(), vi.fn());

  await workspace.refreshRetained();

  expect(workspace.retained).toBe("unreadable");
});

it("notices an unfinished run without touching its in-flight batch", async () => {
  const actionID = await retainSendingAction();
  const workspace = new SnapshotWorkspace(() => "session", vi.fn(), vi.fn());

  await workspace.refreshRetained();

  const retained = workspace.retained;
  expect(retained !== null && retained !== "unreadable" && retained.action_id).toBe(actionID);
  // Another tab may still be sending; only opening the run for resume may mark it uncertain.
  expect((await ActionJournal.peek(vaultID))?.batches[0].state).toBe("sending");

  await workspace.abandonAction();
  expect(workspace.retained).toBeNull();
  await workspace.refreshRetained();
  expect(workspace.retained).toBeNull();
});

it("shows a retained run instead of enumerating results for a new Tag all", async () => {
  const actionID = await retainSendingAction();
  const workspace = new SnapshotWorkspace(() => "session", vi.fn(), vi.fn());
  const query = parseQuery(JSON.stringify({ text: "report" }));
  const rows = Array.from({ length: 100 }, (_, index) => ({
    ...member,
    node_id: index + 1,
    name: `report-${index + 1}.txt`,
    path: `/report-${index + 1}.txt`,
    mime_type: "text/plain",
    media_family: "text" as const,
    modified_at: "2026-10-01T00:00:00Z",
    sort_key: `report-${index + 1}.txt`,
    tags: [],
    collection_ids: [],
  }));
  vi.mocked(fetch).mockImplementation(async (input) =>
    String(input) === "/api/v1/workspace/queries"
      ? Response.json(
          await snapshotEnvelope(query, rows, {
            page_size: 100,
            total: 101,
            total_bytes: 101 * member.size,
            member_hash: await snapshotMemberHash([...rows, { ...member, node_id: 101 }]),
            next_cursor: "next-page",
          }),
        )
      : Response.json({ vault_id: vaultID }),
  );
  await workspace.run(query, { page_size: 100 });
  await workspace.refreshRetained();
  vi.mocked(fetch).mockClear();
  workspace.openActions("query");

  await workspace.startAction({
    scope: "query",
    tagID: "22222222-2222-4222-8222-222222222222",
    assign: true,
  });

  const retained = workspace.retained;
  expect(retained !== null && retained !== "unreadable" && retained.action_id).toBe(actionID);
  expect(workspace.actionsOpen).toBe(false);
  expect(workspace.actionError).toBe("");
  expect(workspace.recoveryAction).toBeNull();
  // Only the vault identity was read; no result page was enumerated.
  expect(vi.mocked(fetch).mock.calls.map(([url]) => String(url))).toEqual(["/api/v1/audit/status"]);
  // The retained run is untouched.
  expect((await ActionJournal.peek(vaultID))?.action_id).toBe(actionID);
});

it("applies a readable step only while its original snapshot selection is current", async () => {
  const workspace = new SnapshotWorkspace(() => "session", vi.fn(), vi.fn());
  const query = parseQuery(JSON.stringify({ text: "report" }));
  const rows = ["a.pdf", "photo.png", "z.md"].map((name, index) => ({
    ...member,
    node_id: index + 1,
    name,
    path: `/${name}`,
    mime_type: ["application/pdf", "image/png", "text/markdown"][index]!,
    media_family: "document" as const,
    modified_at: "2026-10-01T00:00:00Z",
    sort_key: name,
    tags: [],
    collection_ids: [],
  }));
  vi.mocked(fetch).mockImplementation(async (input) =>
    String(input) === "/api/v1/workspace/queries"
      ? Response.json(await snapshotEnvelope(query, rows, { page_size: 100 }))
      : Response.json({ vault_id: vaultID }),
  );
  await workspace.run(query, { page_size: 100 });
  const signal = new AbortController().signal;
  const state = workspace.state;
  expect(workspace.canNavigate("next", rowHasReader)).toBe(true);
  const step = await workspace.stepDocument("next", rowHasReader, signal);
  expect(step?.row.name).toBe("z.md");
  expect(workspace.state).toBe(state);
  expect(workspace.selectedID).toBe(1);
  await workspace.navigateDocument("next");
  expect(workspace.selectedID).toBe(2);
  expect(step?.apply()).toBe(false);
  const next = await workspace.stepDocument("next", rowHasReader, signal);
  expect(next?.apply()).toBe(true);
  expect(workspace.selectedID).toBe(3);
  const previous = await workspace.stepDocument("previous", rowHasReader, signal);
  workspace.reset();
  expect(previous?.apply()).toBe(false);
  await workspace.run(query, { page_size: 100 });
  const beforeRerun = await workspace.stepDocument("next", rowHasReader, signal);
  await workspace.run(query, { page_size: 100 });
  expect(workspace.selectedID).toBe(1);
  expect(beforeRerun?.apply()).toBe(false);
  expect(workspace.selectedID).toBe(1);
});

it("remembers when the remaining snapshot pages have no readable documents", async () => {
  const workspace = new SnapshotWorkspace(() => "session", vi.fn(), vi.fn());
  const query = parseQuery(JSON.stringify({ text: "report" }));
  const pdf = {
    ...member,
    name: "report.pdf",
    path: "/report.pdf",
    mime_type: "application/pdf",
    media_family: "document" as const,
    modified_at: "2026-10-01T00:00:00Z",
    sort_key: "report.pdf",
    tags: [],
    collection_ids: [],
  };
  const image = {
    ...pdf,
    node_id: 8,
    name: "photo.png",
    path: "/photo.png",
    mime_type: "image/png",
  };
  const authority = { page_size: 1, total: 2, total_bytes: 84 };
  const first = (await snapshotEnvelope(query, [pdf], {
    ...authority,
    next_cursor: "last",
  })) as unknown as snapshots.SnapshotPage;
  const last = (await snapshotEnvelope(query, [image], {
    ...authority,
    previous_cursor: "first",
  })) as unknown as snapshots.SnapshotPage;
  const create = vi.spyOn(snapshots, "createSnapshot").mockResolvedValue(first);
  const readPage = vi.spyOn(snapshots, "readSnapshotPage").mockResolvedValue(last);

  await workspace.run(query, { page_size: 50 });
  const signal = new AbortController().signal;
  expect(workspace.canNavigate("next", rowHasReader)).toBe(true);
  expect(await workspace.stepDocument("next", rowHasReader, signal)).toBeUndefined();
  expect(workspace.canNavigate("next", rowHasReader)).toBe(false);
  expect(workspace.selectedID).toBe(pdf.node_id);

  expect(await workspace.stepDocument("next", rowHasReader, signal)).toBeUndefined();
  expect(readPage).toHaveBeenCalledTimes(1);

  create.mockResolvedValueOnce({ ...first, snapshot_id: "d".repeat(32) });
  await workspace.run(query, { page_size: 50 });
  expect(workspace.canNavigate("next", rowHasReader)).toBe(true);
  await workspace.run(query, { page_size: 50 });
  expect(workspace.canNavigate("next", rowHasReader)).toBe(true);

  await workspace.stepDocument("next", rowHasReader, signal);
  workspace.reset();
  await workspace.run(query, { page_size: 50 });
  expect(workspace.canNavigate("next", rowHasReader)).toBe(true);
});

it("returns compact typed filter context and distinct scope fingerprints on empty runs", async () => {
  const workspace = new SnapshotWorkspace(() => "session", vi.fn(), vi.fn());
  const runEmpty = async (query: ReturnType<typeof parseQuery>) => {
    vi.mocked(fetch).mockImplementation(async (input) =>
      String(input) === "/api/v1/workspace/queries"
        ? Response.json(await snapshotEnvelope(query, [], { page_size: 100 }))
        : Response.json({ vault_id: vaultID }),
    );
    return workspace.run(query, { page_size: 100 });
  };

  const unfiltered = await runEmpty(parseQuery(JSON.stringify({ text: "report" })));
  expect(unfiltered).toMatchObject({
    type: "text",
    empty: true,
    receipt: {
      query: "report",
      requested_mode: "lexical",
      actual_mode: "lexical",
      filters: { syntax: "simple" },
    },
  });
  expect(
    unfiltered?.type === "text" && unfiltered.receipt.filters?.scope_fingerprint,
  ).toBeUndefined();

  const filtered = await runEmpty(
    parseQuery(JSON.stringify({ text: "report", filters: { size_min: 20, paths: ["/work"] } })),
  );
  expect(filtered).toMatchObject({
    type: "text",
    empty: true,
    receipt: {
      query: "report",
      requested_mode: "lexical",
      actual_mode: "lexical",
      filters: {
        syntax: "simple",
        under_path: "/work",
        active_fields: ["paths", "size_min"],
      },
    },
  });
  expect(filtered?.type === "text" ? filtered.receipt.filters?.scope_fingerprint : "").toMatch(
    /^sha256:[0-9a-f]{64}$/,
  );

  const filterOnlyA = await runEmpty(
    parseQuery(JSON.stringify({ text: "", filters: { size_min: 20 } })),
  );
  const filterOnlyB = await runEmpty(
    parseQuery(JSON.stringify({ text: "", filters: { size_min: 50 } })),
  );
  expect(filterOnlyA).toMatchObject({
    type: "text",
    empty: true,
    receipt: {
      query: "",
      filters: {
        syntax: "simple",
        active_fields: ["size_min"],
      },
    },
  });
  expect(filterOnlyA?.type === "text" && filterOnlyB?.type === "text").toBe(true);
  if (filterOnlyA?.type === "text" && filterOnlyB?.type === "text") {
    expect(filterOnlyA.receipt.filters?.scope_fingerprint).toMatch(/^sha256:[0-9a-f]{64}$/);
    expect(filterOnlyB.receipt.filters?.scope_fingerprint).toMatch(/^sha256:[0-9a-f]{64}$/);
    expect(filterOnlyA.receipt.filters?.scope_fingerprint).not.toBe(
      filterOnlyB.receipt.filters?.scope_fingerprint,
    );
  }
});

it("opens an imported run in place of a finished one", async () => {
  await retainSendingAction();
  const journal = await ActionJournal.open(vaultID);
  const finished = (await journal.load())!;
  const batch = finished.batches[0];
  await journal.recordReceipt(0, {
    version: 1,
    operation_id: batch.operation_id,
    request_digest: batch.request_digest,
    tag_id: finished.tag_id,
    assign: true,
    tag_revision: 2,
    assignment_count: 1,
    completed_at: "2026-10-01T00:00:00.000000000Z",
    nodes: [{ node_id: 7, expected_revision: 3, revision: 4, changed: true }],
  });
  expect((await journal.load())?.state).toBe("complete");
  const imported = await prepareOne();
  const workspace = new SnapshotWorkspace(() => "session", vi.fn(), vi.fn());

  await workspace.importAction(await encodeRecovery(imported));

  expect(workspace.actionError).toBe("");
  expect(workspace.recoveryAction?.action_id).toBe(imported.action_id);
  expect((await ActionJournal.peek(vaultID))?.action_id).toBe(imported.action_id);
});
