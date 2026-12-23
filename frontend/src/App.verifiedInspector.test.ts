import { createHash } from "node:crypto";
import { afterEach, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen } from "@testing-library/svelte";
import App from "./App.svelte";
import { refreshDefinitionViews } from "./savedQueries.js";
import { canonicalQuery, highlightSetFingerprint, parseQuery, type HighlightSet } from "./query.js";
import type { SnapshotPage, SnapshotRow } from "./snapshots.js";

afterEach(() => {
  cleanup();
  history.replaceState(null, "", "/");
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

it("inspects and downloads a frozen snapshot version under separately labeled live authority", async () => {
  const bytes = new TextEncoder().encode("Pinned historical evidence\n");
  const selectedHash = createHash("sha256").update(bytes).digest("hex");
  const selectedVersion = "11111111-1111-4111-8111-111111111111";
  const query = parseQuery("{}");
  const row: SnapshotRow = {
    node_id: 7,
    content_version_id: selectedVersion,
    blob_hash: selectedHash,
    size: bytes.length,
    revision: 3,
    name: "historical.txt",
    path: "/records/historical.txt",
    mime_type: "text/plain; charset=utf-8",
    media_family: "text",
    modified_at: "2026-09-01T12:00:00Z",
    sort_key: "historical.txt",
    tags: [
      {
        id: "22222222-2222-4222-8222-222222222222",
        name: "original",
        revision: 2,
      },
    ],
    collection_ids: ["33333333-3333-4333-8333-333333333333"],
    display_collection_id: "33333333-3333-4333-8333-333333333333",
    display_collection_label: "September import",
  };
  const page: SnapshotPage = {
    query,
    dependencies: [],
    query_fingerprint: `sha256:${createHash("sha256").update(canonicalQuery(query)).digest("hex")}`,
    member_hash: selectedHash,
    snapshot_fingerprint: `sha256:${"c".repeat(64)}`,
    generation: { kind: "native" },
    coverage: { configuration: "unconfigured" },
    observed_at: "2026-09-11T12:34:00Z",
    page_size: 100,
    total: 1,
    total_bytes: bytes.length,
    rows: [row],
    facets: [
      "collections",
      "tags",
      "media_family",
      "extension",
      "modified",
      "size",
      "text_coverage",
      "duplicates",
      "person_role",
    ].map((dimension) => ({
      dimension: dimension as SnapshotPage["facets"][number]["dimension"],
      available: false,
      reason: "not_requested",
      values: [],
    })),
    snapshot: true,
    snapshot_id: "0123456789abcdef0123456789abcdef",
    created_at: "2026-09-11T12:34:00Z",
    expires_at: "2026-09-11T13:04:00Z",
  };
  const root = {
    id: 1,
    name: "",
    kind: "dir",
    size: 0,
    revision: 1,
    path: "/",
    created_at: "2026-09-11T00:00:00Z",
    modified_at: "2026-09-11T00:00:00Z",
  };
  const liveNode = {
    id: 7,
    parent_id: 2,
    name: "renamed-current.txt",
    path: "/live/renamed-current.txt",
    kind: "file",
    current_version_id: "99999999-9999-4999-8999-999999999999",
    blob_hash: "d".repeat(64),
    size: 9,
    mime_type: "text/plain",
    revision: 9,
    created_at: "2026-09-01T12:00:00Z",
    modified_at: "2026-09-11T12:30:00Z",
  };
  const preparedBodies: unknown[] = [];
  history.replaceState(
    null,
    "",
    `/#web_session=synthetic&web_upload_secret=proof&query=${encodeURIComponent(JSON.stringify(query))}`,
  );
  const payload: HighlightSet = { v: 1, terms: [{ text: "evidence", color: "#ffcc00" }] };
  const highlights = {
    id: "44444444-4444-4444-8444-444444444444",
    name: "Review terms",
    description: "",
    kind: "highlight_set",
    payload,
    fingerprint: await highlightSetFingerprint(payload),
    revision: 1,
    created_at: page.created_at,
    updated_at: page.created_at,
  };
  let items: (typeof highlights)[] | null = [];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const url = String(input);
    if (url === "/api/v1/saved-queries?limit=1000&offset=0&kind=highlight_set") {
      if (!items) return new Response(null, { status: 503 });
      return Response.json({ items, total: items.length, limit: 1000, offset: 0 });
    }
    if (url === "/api/v1/path?path=%2F") return Response.json(root);
    if (url === "/api/v1/nodes/1/children?limit=1000&offset=0")
      return Response.json({
        directory: root,
        items: [],
        total: 0,
        limit: 1000,
        offset: 0,
      });
    if (url === "/api/v1/tags?limit=1000&offset=0")
      return Response.json({ items: [], total: 0, limit: 1000, offset: 0 });
    if (url === "/api/v1/renditions/text")
      return Response.json({
        state: "unconfigured",
        source: {
          node_id: row.node_id,
          revision: liveNode.revision,
          version_id: selectedVersion,
          blob_hash: selectedHash,
          size: bytes.length,
          media_type: row.mime_type,
        },
        profile: { name: "", configuration: "unconfigured", fingerprint: "" },
        generation_id: "",
        attachment_id: "",
        build_id: "",
      });
    if (url === "/api/v1/queries/parse")
      return Response.json({
        query,
        query_fingerprint: page.query_fingerprint,
        dependencies: [],
      });
    if (url === "/api/v1/workspace/queries") return Response.json(page);
    if (url === "/api/v1/nodes/7") return Response.json(liveNode);
    if (url.startsWith("/api/v1/nodes/7/versions?"))
      return Response.json({ items: [], total: 0, limit: 1000, offset: 0 });
    if (url === "/api/v1/nodes/7/tags?limit=1000&offset=0")
      return Response.json({
        items: [
          {
            id: "44444444-4444-4444-8444-444444444444",
            name: "live now",
            revision: 4,
            assignment_count: 1,
          },
        ],
        total: 1,
        limit: 1000,
        offset: 0,
      });
    if (url === "/api/v1/audit/status?node_id=7")
      return Response.json({
        enabled: false,
        vault_id: "vault",
        operation_sequence_high_water: 0,
        allocation_entry_count: 0,
        scopes: [],
        membership: {
          node_id: 7,
          path: liveNode.path,
          trashed: false,
          protected: false,
          scope_ids: [],
          baseline_digests: [],
        },
      });
    if (url === "/api/daemon/web-download" && init?.method === "POST") {
      preparedBodies.push(JSON.parse(String(init.body)));
      return new Response(
        `${JSON.stringify({
          phase: "ready",
          received: bytes.length,
          total: bytes.length,
          url: "/api/daemon/web-download/file?ticket=preview",
          name: row.name,
          version_id: selectedVersion,
          blob_hash: selectedHash,
        })}\n`,
      );
    }
    if (url === "/api/daemon/web-download/file?ticket=preview")
      return new Response(bytes, {
        headers: {
          "Content-Type": row.mime_type,
          "Content-Length": String(bytes.length),
          "Content-Digest": `sha-256=:${createHash("sha256").update(bytes).digest("base64")}:`,
          "X-Docbank-Content-Version": selectedVersion,
          "X-Docbank-Blob-Hash": selectedHash,
          "X-Docbank-Blob-Size": String(bytes.length),
        },
      });
    if (url.startsWith("/api/daemon/web-download?ticket=") && init?.method === "DELETE")
      return new Response(null, { status: 204 });
    throw new Error(`unexpected request: ${url}`);
  });

  render(App);
  await screen.findByRole("dialog", { name: "Filters and sort" });
  await fireEvent.click(screen.getByRole("button", { name: "Search" }));

  expect(await screen.findByText("Pinned historical evidence")).toBeTruthy();
  await fireEvent.click(screen.getByRole("tab", { name: "Text" }));
  expect(screen.queryByTitle("Saved highlight set")).toBeNull();
  items = [highlights];
  await refreshDefinitionViews("synthetic");
  await fireEvent.click(await screen.findByTitle("Saved highlight set"));
  await fireEvent.click(screen.getByRole("option", { name: "Review terms" }));
  expect(screen.getByText("evidence").closest("mark")).toBeTruthy();
  items = null;
  await expect(refreshDefinitionViews("synthetic")).rejects.toThrow();
  expect(screen.queryByTitle("Saved highlight set")).toBeNull();
  items = [highlights];
  await refreshDefinitionViews("synthetic");
  expect(await screen.findByTitle("Saved highlight set")).toBeTruthy();
  items = [];
  await refreshDefinitionViews("synthetic");
  expect(screen.queryByTitle("Saved highlight set")).toBeNull();
  const download = screen.getByRole("button", { name: "Download" });
  expect(download.closest("header")?.querySelector("h2")?.textContent).toBe("historical.txt");
  expect(screen.getByRole("region", { name: "Saved tags" })).toBeTruthy();
  expect(screen.getByRole("region", { name: "Current details" })).toBeTruthy();
  expect(screen.getByText("September import")).toBeTruthy();
  expect(screen.getAllByText("live now").length).toBeGreaterThan(0);
  expect(screen.getByText("/live/renamed-current.txt")).toBeTruthy();
  expect(preparedBodies[0]).toEqual({
    node_id: 7,
    revision: 9,
    version_id: selectedVersion,
    blob_hash: selectedHash,
    size: bytes.length,
    purpose: "preview",
  });
  await fireEvent.click(screen.getByRole("button", { name: "All versions" }));
  expect(
    await screen.findByRole("dialog", {
      name: "Version history for /live/renamed-current.txt",
    }),
  ).toBeTruthy();
});
