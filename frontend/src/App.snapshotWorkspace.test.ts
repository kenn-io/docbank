import * as actions from "./action-events.js";
import { createHash } from "node:crypto";
import { afterEach, expect, it, vi } from "vite-plus/test";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/svelte";
import { reviewHighlights, unconfiguredRendition } from "./test/inspector.js";
import App from "./App.svelte";
import { canonicalQuery, type Query } from "./query.js";
import { receiptFor } from "./test/receiptFor.js";
import type { SnapshotPage, SnapshotRow } from "./snapshots.js";
import { root } from "./version-test-fixtures.js";

afterEach(() => {
  cleanup();
  history.replaceState(null, "", "/");
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  Reflect.deleteProperty(Element.prototype, "scrollIntoView");
});

const initialQuery: Query = {
  v: 1,
  text: "report AND NOT tag:obsolete",
  syntax: "advanced",
  mode: "lexical",
  filters: { exclude_tag_ids: ["11111111-1111-4111-8111-111111111111"], paths: ["/records"] },
  sort: { field: "path", direction: "asc" },
};

function row(index: number, name = `report-${index}.pdf`): SnapshotRow {
  return {
    node_id: index,
    content_version_id: `00000000-0000-4000-8000-${String(index).padStart(12, "0")}`,
    blob_hash: "a".repeat(64),
    size: 1000 + index,
    revision: 3,
    name,
    path: `/records/${name}`,
    mime_type: "application/pdf",
    media_family: "document",
    modified_at: "2026-09-11T12:00:00Z",
    sort_key: name,
    tags: [{ id: "22222222-2222-4222-8222-222222222222", name: "frozen", revision: 2 }],
    collection_ids: ["33333333-3333-4333-8333-333333333333"],
  };
}

function snapshot(
  query: Query,
  rows: SnapshotRow[],
  cursors: { previous_cursor?: string; next_cursor?: string },
  total = 101,
  pageSize: SnapshotPage["page_size"] = 100,
): SnapshotPage {
  return {
    query,
    dependencies: [],
    query_fingerprint: `sha256:${createHash("sha256").update(canonicalQuery(query)).digest("hex")}`,
    member_hash: "b".repeat(64),
    snapshot_fingerprint: `sha256:${"c".repeat(64)}`,
    generation: { kind: "native" },
    coverage: { configuration: "unconfigured" },
    observed_at: "2026-09-11T12:34:00Z",
    page_size: pageSize,
    total,
    total_bytes: total * 2006,
    rows,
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
    ].map((dimension) =>
      dimension === "extension"
        ? {
            dimension,
            available: true,
            total,
            missing: 0,
            other: 0,
            values: [
              {
                key: "pdf",
                label: "pdf",
                count: total,
                selected: query.filters.extensions?.includes("pdf") ?? false,
              },
            ],
          }
        : {
            dimension: dimension as SnapshotPage["facets"][number]["dimension"],
            available: false,
            reason: "time_budget_exceeded",
            values: [],
          },
    ),
    snapshot: true,
    snapshot_id: "0123456789abcdef0123456789abcdef",
    created_at: "2026-09-11T12:34:00Z",
    expires_at: "2026-09-11T13:04:00Z",
    ...cursors,
  };
}

it.each([
  "step",
  "expired",
  "denied",
  "closed",
  "locked",
  "denied after page error",
  "step after page error",
] as const)(
  "keeps the frozen reader and its list in sync when the next step is %s",
  async (outcome) => {
    history.replaceState(
      null,
      "",
      `/#web_session=synthetic&web_upload_secret=proof&query=${encodeURIComponent(JSON.stringify(initialQuery))}`,
    );
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    );
    Object.defineProperty(Element.prototype, "scrollIntoView", {
      configurable: true,
      value: vi.fn(),
    });
    const first = snapshot(
      initialQuery,
      Array.from({ length: 50 }, (_, i) => row(i + 1)),
      { next_cursor: "last" },
      51,
      50,
    );
    const lastRow = row(51);
    const last = snapshot(initialQuery, [lastRow], { previous_cursor: "first" }, 51, 50);
    const cursors: string[] = [];
    const downloads: unknown[] = [];
    let release: ((response: Response) => void) | undefined;
    let pendingSignal: AbortSignal | null | undefined;
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === "/api/v1/path?path=%2F") return Response.json(root);
      if (url.includes("/children")) return Response.json({ directory: root, items: [], total: 0 });
      if (url === "/api/v1/queries/parse")
        return Response.json({
          query: initialQuery,
          query_fingerprint: first.query_fingerprint,
          dependencies: [],
        });
      if (url === "/api/v1/workspace/queries") return Response.json(first);
      if (url.endsWith("/pages")) {
        const { cursor } = JSON.parse(String(init?.body));
        cursors.push(cursor);
        if (outcome === "expired" || outcome.includes("page error"))
          return Response.json(
            { detail: "Page unavailable" },
            { status: outcome === "expired" ? 410 : 500 },
          );
        return Response.json(last);
      }
      const id = Number(/^\/api\/v1\/nodes\/(\d+)$/.exec(url)?.[1]);
      if (id) {
        if (id === 49 && outcome === "denied after page error")
          return Response.json({ detail: "File unavailable" }, { status: 403 });
        if (id === 51 && outcome === "denied")
          return Response.json({ detail: "File unavailable" }, { status: 403 });
        if (id === 51 && (outcome === "locked" || outcome === "closed")) {
          pendingSignal = init?.signal;
          return new Promise<Response>((resolve) => {
            release = resolve;
          });
        }
        const file = row(id);
        return Response.json({
          ...root,
          id,
          parent_id: root.id,
          kind: "file",
          name: file.name,
          path: file.path,
          revision: 4,
          size: file.size,
          current_version_id: row(102).content_version_id,
          blob_hash: file.blob_hash,
          mime_type: file.mime_type,
        });
      }
      if (url === "/api/daemon/web-download") {
        downloads.push(JSON.parse(String(init?.body)));
        return Response.json({ detail: "No download in fixture" }, { status: 503 });
      }
      return Response.json({ items: [], total: 0 });
    });
    render(App);
    await fireEvent.click(await screen.findByRole("combobox", { name: "Documents per page: 100" }));
    await fireEvent.click(screen.getByRole("option", { name: "50" }));
    await fireEvent.click(screen.getByRole("button", { name: "Search" }));
    const original = (await screen.findByRole("cell", { name: "/records/report-50.pdf" })).closest(
      "tr",
    )!;
    await fireEvent.click(original);
    await fireEvent.dblClick(original);
    const dialog = await screen.findByRole("dialog", { name: "Read report-50.pdf" });
    const nav = within(within(dialog).getByRole("navigation", { name: "Reader navigation" }));
    const next = nav.getByRole<HTMLButtonElement>("button", { name: "Next" });
    const previous = nav.getByRole<HTMLButtonElement>("button", { name: "Previous" });
    const close = within(dialog).getByRole("button", { name: "Close" });
    await fireEvent.click(next);
    if (outcome === "closed" || outcome === "locked") {
      await waitFor(() => expect(release).toBeTypeOf("function"));
      expect(next.disabled).toBe(false);
      await fireEvent.click(next);
      expect(cursors).toEqual(["last"]);
      await fireEvent.click(
        outcome === "closed"
          ? close
          : screen.getByRole("button", { name: "Lock web session", hidden: true }),
      );
      expect(pendingSignal?.aborted).toBe(true);
      expect(screen.queryByRole("dialog", { name: /^Read/ })).toBeNull();
      if (outcome === "closed") {
        expect(document.activeElement).toBe(original);
        expect(original.getAttribute("aria-selected")).toBe("true");
        await fireEvent.dblClick(original);
        await screen.findByRole("dialog", { name: "Read report-50.pdf" });
      }
      // The old request can finish even after fetch is asked to cancel it.
      const rejected = Response.json({ detail: "Late step failure" }, { status: 503 });
      vi.spyOn(rejected, "json").mockResolvedValue({ detail: "Late step failure" });
      await act(async () => {
        release?.(rejected);
        await new Promise((resolve) => setTimeout(resolve));
      });
      expect(screen.queryAllByText("Late step failure")).toHaveLength(0);
      return;
    }
    if (outcome === "step") {
      expect(await screen.findByRole("dialog", { name: "Read report-51.pdf" })).toBe(dialog);
      expect(nav.getByText("Document 51 of 51")).toBeTruthy();
      await waitFor(() =>
        expect(downloads).toContainEqual(
          expect.objectContaining({
            node_id: 51,
            version_id: lastRow.content_version_id,
            revision: 4,
          }),
        ),
      );
      await fireEvent.click(close);
      expect(document.activeElement).toBe(
        screen.getByRole("cell", { name: "/records/report-51.pdf" }).closest("tr"),
      );
      return;
    }
    if (outcome === "denied after page error" || outcome === "step after page error") {
      const pageError = await within(dialog).findByText("Page unavailable");
      if (outcome === "denied after page error") {
        expect(pageError.closest("[role=alert]")).not.toBeNull();
        expect(nav.getByText("Document 50 of 51")).toBeTruthy();
        expect(cursors).toEqual(["last"]);
      }
      await act(() => new Promise((resolve) => setTimeout(resolve)));
      await fireEvent.click(previous);
      if (outcome === "step after page error") {
        await within(dialog).findByText("Document 49 of 51");
        expect(within(dialog).queryByText("Page unavailable")).toBeNull();
      } else {
        expect(
          (await within(dialog).findByText("File unavailable")).closest("[role=alert]"),
        ).not.toBeNull();
        expect(within(dialog).queryByText("Page unavailable")).toBeNull();
        expect(nav.getByText("Document 50 of 51")).toBeTruthy();
      }
      return;
    }
    if (outcome === "expired") {
      await within(dialog).findByText("These results expired. Run the query again to continue.");
      expect(previous.disabled).toBe(true);
      expect(next.disabled).toBe(true);
    } else {
      expect(
        (await within(dialog).findByText("File unavailable")).closest("[role=alert]"),
      ).not.toBeNull();
      expect(cursors).toEqual(["last"]);
    }
    expect(nav.getByText("Document 50 of 51")).toBeTruthy();
    expect(original.getAttribute("aria-selected")).toBe("true");
  },
);

it("navigates frozen documents across pages and stops at the boundary or expiry", async () => {
  const action = vi.spyOn(actions, "reportAction").mockImplementation(() => {});
  const searchAction = vi.spyOn(actions, "reportSearch").mockImplementation(() => {});
  const failure = vi.spyOn(actions, "reportFailure").mockImplementation(() => {});
  history.replaceState(
    null,
    "",
    `/#web_session=synthetic&web_upload_secret=proof&query=${encodeURIComponent(JSON.stringify(initialQuery))}`,
  );
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  Object.defineProperty(Element.prototype, "scrollIntoView", {
    configurable: true,
    value: vi.fn(),
  });
  const first = snapshot(
    initialQuery,
    Array.from({ length: 50 }, (_, index) => row(index + 1)),
    { next_cursor: "next" },
    51,
    50,
  );
  const last = snapshot(initialQuery, [row(51)], { previous_cursor: "previous" }, 51, 50);
  // Coverage measured with a profile the Text tab does not read by default.
  first.coverage = last.coverage = {
    configuration: "configured",
    profile_fingerprint: "d".repeat(64),
    text_default_differs: true,
  };
  const textRequests: object[] = [];
  const root = {
    id: 1000,
    name: "",
    kind: "dir",
    path: "/",
    revision: 1,
    size: 0,
    created_at: "2026-09-11T00:00:00Z",
    modified_at: "2026-09-11T00:00:00Z",
  };
  const json = (value: unknown, status = 200) =>
    new Response(JSON.stringify(value), {
      status,
      headers: { "Content-Type": "application/json" },
    });
  const cursors: string[] = [];
  let highlightRequests = 0;
  let highlightSetReads = 0;
  const highlightSet = await reviewHighlights(first.created_at);
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const url = String(input);
    if (url === "/api/v1/path?path=%2F") return json(root);
    if (url === "/api/v1/nodes/1000/children?limit=1000&offset=0")
      return json({ directory: root, items: [], total: 0, limit: 1000, offset: 0 });
    if (url === "/api/v1/tags?limit=1000&offset=0") {
      return json({ items: [], total: 0, limit: 1000, offset: 0 });
    }
    if (url === "/api/v1/saved-queries?limit=1000&offset=0&kind=highlight_set") {
      highlightSetReads++;
      return json({ items: [highlightSet], total: 1, limit: 1000, offset: 0 });
    }
    if (url === "/api/v1/queries/parse")
      return json({
        query: initialQuery,
        query_fingerprint: first.query_fingerprint,
        dependencies: [],
      });
    if (url === "/api/v1/queries/highlights") {
      highlightRequests++;
      return json({
        query_fingerprint: first.query_fingerprint,
        dependencies: [],
        terms: ["report"],
      });
    }
    if (url === "/api/v1/workspace/queries") {
      const { query } = JSON.parse(String(init?.body));
      return json({
        ...snapshot(query, first.rows, { next_cursor: "next" }, 51, 50),
        snapshot_id: first.snapshot_id,
        coverage: first.coverage,
      });
    }
    if (url === "/api/v1/renditions/text") {
      const request = JSON.parse(String(init?.body));
      textRequests.push(request);
      return unconfiguredRendition({
        node_id: request.node_id,
        revision: request.revision,
        version_id: request.version_id,
        blob_hash: request.blob_hash,
        size: request.size,
        media_type: "application/pdf",
      });
    }
    if (url === `/api/v1/workspace/queries/${first.snapshot_id}/pages`) {
      const { cursor } = JSON.parse(String(init?.body));
      cursors.push(cursor);
      return cursor === "next"
        ? json(last)
        : json({ code: "snapshot_gone", detail: "Snapshot expired" }, 410);
    }
    const node = /^\/api\/v1\/nodes\/(\d+)$/.exec(url);
    if (node) {
      const selected = row(Number(node[1]));
      return json({
        ...root,
        id: selected.node_id,
        parent_id: root.id,
        kind: "file",
        name: selected.name,
        path: selected.path,
        revision: selected.revision,
        size: selected.size,
        current_version_id: selected.content_version_id,
        blob_hash: selected.blob_hash,
        mime_type: selected.mime_type,
      });
    }
    if (/^\/api\/v1\/nodes\/\d+\/tags\?/.test(url))
      return json({ items: [], total: 0, limit: 1000, offset: 0 });
    if (url.startsWith("/api/v1/audit/status?node_id="))
      return json({ enabled: false, scopes: [] });
    throw new Error(`unexpected request: ${url}`);
  });

  render(App);
  await fireEvent.click(await screen.findByRole("combobox", { name: "Documents per page: 100" }));
  await fireEvent.click(screen.getByRole("option", { name: "50" }));
  await fireEvent.click(screen.getByRole("button", { name: "Search" }));
  await screen.findByText("Document 1 of 51");
  expect(searchAction).toHaveBeenCalledExactlyOnceWith("synthetic", "text", false);
  searchAction.mockClear();
  await waitFor(() => expect(highlightRequests).toBe(1));
  const opened = screen.getByRole("cell", { name: "/records/report-50.pdf" }).closest("tr")!;
  await fireEvent.click(opened, { detail: 1 });
  await fireEvent.click(opened, { detail: 2 });
  await fireEvent.dblClick(opened, { detail: 2 });
  await fireEvent.click(
    within(await screen.findByRole("dialog", { name: "Read report-50.pdf" })).getByRole("button", {
      name: "Close",
    }),
  );
  await screen.findByText("Document 50 of 51");
  expect(action).toHaveBeenCalledExactlyOnceWith("synthetic", "document_opened");
  expect(opened.getAttribute("aria-selected")).toBe("true");
  action.mockClear();
  await fireEvent.click(
    within(screen.getByRole("navigation", { name: "Document navigation" })).getByRole("button", {
      name: "Next",
    }),
  );
  await screen.findByText("Document 51 of 51");
  expect(cursors).toEqual(["next"]);
  expect(screen.getByRole("region", { name: "Verified content of report-51.pdf" })).toBeTruthy();
  const lastNavigation = within(screen.getByRole("navigation", { name: "Document navigation" }));
  expect((lastNavigation.getByRole("button", { name: "Next" }) as HTMLButtonElement).disabled).toBe(
    true,
  );
  await fireEvent.click(lastNavigation.getByRole("button", { name: "Previous" }));
  await screen.findByText("These results expired. Run the query again to continue.");
  // A page that fails while paging is not a submitted search.
  expect(failure).not.toHaveBeenCalled();
  const expiredNavigation = within(screen.getByRole("navigation", { name: "Document navigation" }));
  for (const name of ["Previous", "Next"]) {
    expect((expiredNavigation.getByRole("button", { name }) as HTMLButtonElement).disabled).toBe(
      true,
    );
  }
  expect(cursors).toEqual(["next", "previous"]);
  expect(action).not.toHaveBeenCalled();
  expect(highlightRequests).toBe(1);
  await fireEvent.click(screen.getByRole("tab", { name: "Text" }));
  // Highlight choices appear only beside readable text; VerifiedPreview covers that menu.
  await screen.findByText("Text extraction isn't set up.");
  expect(highlightSetReads).toBeGreaterThan(0);
  expect(textRequests.at(-1)).not.toHaveProperty("observed");

  first.snapshot_id = "1123456789abcdef0123456789abcdef";
  await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
  await fireEvent.click(screen.getByRole("button", { name: "Search" }));
  await screen.findByText("Document 1 of 51");
  await waitFor(() => expect(highlightRequests).toBe(2));
  expect(searchAction).toHaveBeenCalledExactlyOnceWith("synthetic", "text", false);
  searchAction.mockClear();
  const results = screen.getByRole("region", { name: "Frozen query results" });
  await fireEvent.click(within(results).getByRole("button", { name: "Document" }));
  await screen.findByText("Document 1 of 51");
  expect(action).not.toHaveBeenCalled();
});

it("keeps rapid runs bound to the accepted frozen snapshot while live observations load separately", async () => {
  history.replaceState(
    null,
    "",
    `/#web_session=synthetic&web_upload_secret=proof&query=${encodeURIComponent(JSON.stringify(initialQuery))}`,
  );
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  const root = {
    id: 1000,
    name: "",
    kind: "dir",
    path: "/",
    revision: 1,
    size: 0,
    created_at: "2026-09-11T00:00:00Z",
    modified_at: "2026-09-11T00:00:00Z",
  };
  const json = (value: unknown, status = 200) =>
    new Response(JSON.stringify(value), {
      status,
      headers: { "Content-Type": "application/json" },
    });
  let resolveOld!: (response: Response) => void;
  const oldRun = new Promise<Response>((resolve) => {
    resolveOld = resolve;
  });
  const requests: string[] = [];
  let creates = 0;
  const workspaceBodies: { query: Query; page_size: number; facets: string[] }[] = [];

  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const url = String(input);
    requests.push(url);
    if (url === "/api/v1/path?path=%2F") return json(root);
    if (url === "/api/v1/nodes/1000/children?limit=1000&offset=0")
      return json({ directory: root, items: [], total: 0, limit: 1000, offset: 0 });
    if (url === "/api/v1/tags?limit=1000&offset=0")
      return json({ items: [], total: 0, limit: 1000, offset: 0 });
    if (url === "/api/v1/queries/parse") {
      const query = JSON.parse(String(init?.body)) as Query;
      return json({
        query,
        query_fingerprint: `sha256:${createHash("sha256").update(canonicalQuery(query)).digest("hex")}`,
        dependencies: [],
      });
    }
    if (url === "/api/v1/workspace/queries") {
      creates += 1;
      const body = JSON.parse(String(init?.body)) as {
        query: Query;
        page_size: number;
        facets: string[];
      };
      workspaceBodies.push(body);
      const query = body.query;
      if (creates === 1) return oldRun;
      return json(snapshot(query, [row(1, "new-result.pdf")], {}, 1));
    }
    if (url === "/api/v1/nodes/1") {
      return json({
        id: 1,
        parent_id: 1000,
        name: "new-result.pdf",
        kind: "file",
        current_version_id: "99999999-9999-4999-8999-999999999999",
        blob_hash: "d".repeat(64),
        size: 2000,
        mime_type: "application/pdf",
        revision: 9,
        created_at: "2026-09-11T12:00:00Z",
        modified_at: "2026-09-11T12:40:00Z",
        path: "/records/new-result.pdf",
      });
    }
    if (url === "/api/v1/nodes/1/tags?limit=1000&offset=0") {
      return json({ items: [], total: 0, limit: 1000, offset: 0 });
    }
    if (url === "/api/v1/audit/status?node_id=1") {
      return json({ enabled: false, scopes: [] });
    }
    throw new Error(`unexpected request: ${url}`);
  });

  render(App);
  await screen.findByRole("dialog", { name: "Filters and sort" });
  await fireEvent.click(screen.getByRole("button", { name: "Search" }));
  await waitFor(() => expect(creates).toBe(1));
  await fireEvent.input(screen.getByLabelText("Query syntax"), {
    target: { value: "new query" },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Search" }));
  await screen.findByRole("cell", { name: "/records/new-result.pdf" });
  resolveOld(json(snapshot(initialQuery, [row(1, "old-result.pdf")], {}, 1)));
  await Promise.resolve();
  expect(screen.queryByRole("cell", { name: "/records/old-result.pdf" })).toBeNull();
  expect(screen.getByText("1 result")).toBeTruthy();
  expect(workspaceBodies.at(-1)?.query).toMatchObject({
    text: "new query",
    syntax: "advanced",
    filters: {
      paths: ["/records"],
      exclude_tag_ids: ["11111111-1111-4111-8111-111111111111"],
    },
  });
  expect(workspaceBodies.at(-1)).toMatchObject({
    page_size: 100,
  });

  expect(creates).toBe(2);
  await fireEvent.click(screen.getByRole("cell", { name: "/records/new-result.pdf" }));
  await waitFor(() => expect(requests.some((url) => url.includes("/nodes/1/tags"))).toBe(true));
  expect(requests.some((url) => url.includes("/nodes/1/tags"))).toBe(true);
  expect(requests.some((url) => url.includes("audit/status?node_id=1"))).toBe(true);
  expect(requests.some((url) => url === "/api/daemon/web-download")).toBe(false);
  expect(screen.getByText("a".repeat(64))).toBeTruthy();
  await fireEvent.click(screen.getAllByRole("button", { name: "Clear search" }).at(-1)!);
  await waitFor(() =>
    expect(screen.queryByRole("region", { name: "Frozen query results" })).toBeNull(),
  );
  expect(new URLSearchParams(location.hash.slice(1)).has("query")).toBe(false);
});

it("reruns supported facets and sorting from the complete accepted query", async () => {
  history.replaceState(
    null,
    "",
    `/#web_session=synthetic&web_upload_secret=proof&query=${encodeURIComponent(JSON.stringify(initialQuery))}`,
  );
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  const root = {
    id: 1000,
    name: "",
    kind: "dir",
    path: "/",
    revision: 1,
    size: 0,
    created_at: "2026-09-11T00:00:00Z",
    modified_at: "2026-09-11T00:00:00Z",
  };
  const json = (value: unknown) =>
    new Response(JSON.stringify(value), { headers: { "Content-Type": "application/json" } });
  const bodies: { query: Query; page_size: number; facets: string[] }[] = [];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const url = String(input);
    if (url === "/api/v1/path?path=%2F") return json(root);
    if (url === "/api/v1/nodes/1000/children?limit=1000&offset=0")
      return json({
        directory: root,
        items: [{ ...root, id: 2000, name: "live-folder", path: "/live-folder" }],
        total: 1,
        limit: 1000,
        offset: 0,
      });
    if (url === "/api/v1/tags?limit=1000&offset=0")
      return json({ items: [], total: 0, limit: 1000, offset: 0 });
    if (url === "/api/v1/queries/parse") {
      const query = JSON.parse(String(init?.body)) as Query;
      return json({
        query,
        query_fingerprint: `sha256:${createHash("sha256").update(canonicalQuery(query)).digest("hex")}`,
        dependencies: [],
      });
    }
    if (url === "/api/v1/workspace/queries") {
      const body = JSON.parse(String(init?.body)) as {
        query: Query;
        page_size: number;
        facets: string[];
      };
      bodies.push(body);
      const rows = body.query.filters.extensions?.includes("pdf")
        ? [row(1)]
        : [row(1), { ...row(2, "report-2.txt"), mime_type: "text/plain" }];
      const page = snapshot(body.query, rows, {}, rows.length);
      if (rows.length === 2) {
        page.facets.find((facet) => facet.dimension === "extension")!.values = [
          { key: "pdf", label: "pdf", count: 1, selected: false },
          { key: "txt", label: "txt", count: 1, selected: false },
        ];
      }
      return json(page);
    }
    throw new Error(`unexpected request: ${url}`);
  });

  render(App);
  await screen.findByRole("dialog", { name: "Filters and sort" });
  await fireEvent.click(await screen.findByRole("cell", { name: "live-folder" }));
  await fireEvent.click(screen.getByRole("button", { name: "Search" }));
  await screen.findByRole("button", { name: "pdf, 1 documents" });
  await fireEvent.click(screen.getByRole("button", { name: "pdf, 1 documents" }));
  await screen.findByRole("button", { name: "pdf, 1 documents, selected" });
  expect(bodies.at(-1)?.query).toMatchObject({
    text: initialQuery.text,
    syntax: "advanced",
    filters: {
      paths: ["/records"],
      exclude_tag_ids: ["11111111-1111-4111-8111-111111111111"],
      extensions: ["pdf"],
    },
  });
  const results = screen.getByRole("region", { name: "Frozen query results" });
  await fireEvent.click(within(results).getByRole("button", { name: "Document" }));
  await waitFor(() => expect(bodies).toHaveLength(3));
  await screen.findByRole("region", { name: "Frozen query results" });
  await fireEvent.keyDown(window, { key: "Enter" });
  expect(screen.getByRole("region", { name: "Frozen query results" })).toBeTruthy();
  expect(bodies.at(-1)?.query.sort).toEqual({ field: "name", direction: "asc" });
  expect(bodies.at(-1)).toMatchObject({
    page_size: 100,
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
    ],
  });

  await waitFor(() =>
    expect((screen.getByRole("button", { name: "Tag all…" }) as HTMLButtonElement).disabled).toBe(
      false,
    ),
  );
  await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
  await fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
  expect(
    (screen.getByRole("searchbox", { name: "Search documents" }) as HTMLInputElement).value,
  ).toBe(initialQuery.text);
  await fireEvent.click(screen.getByRole("button", { name: "Search" }));
  await waitFor(() => expect(bodies).toHaveLength(4));
  expect(bodies[3].query).toEqual(bodies[2].query);
});

it("hides the live detail card when a snapshot has no selected row", async () => {
  history.replaceState(null, "", "/#web_session=synthetic&web_upload_secret=proof");
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  const root = {
    id: 1000,
    name: "",
    kind: "dir",
    path: "/",
    revision: 1,
    size: 0,
    created_at: "2026-09-11T00:00:00Z",
    modified_at: "2026-09-11T00:00:00Z",
  };
  const json = (value: unknown) => new Response(JSON.stringify(value));
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const url = String(input);
    if (url === "/api/v1/path?path=%2F") return json(root);
    if (url.includes("/children?"))
      return json({
        directory: root,
        items: [{ ...root, id: 2000, name: "live-folder", path: "/live-folder" }],
        total: 1,
        limit: 1000,
        offset: 0,
      });
    if (url === "/api/v1/tags?limit=1000&offset=0")
      return json({ items: [], total: 0, limit: 1000, offset: 0 });
    if (url === "/api/v1/workspace/queries")
      return json(snapshot(JSON.parse(String(init?.body)).query, [], {}, 0));
    throw new Error(`unexpected request: ${url}`);
  });
  render(App);
  await fireEvent.click(await screen.findByRole("cell", { name: "live-folder" }));
  expect(screen.getByLabelText("Folder details for live-folder")).toBeTruthy();
  await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
  await fireEvent.click(screen.getByRole("button", { name: "Search" }));
  await screen.findByRole("region", { name: "Frozen query results" });
  expect(screen.queryByLabelText("Folder details for live-folder")).toBeNull();
});

it("refreshes live metadata and download authority after tagging an inspected frozen row", async () => {
  history.replaceState(
    null,
    "",
    `/#web_session=synthetic&web_upload_secret=proof&query=${encodeURIComponent(JSON.stringify(initialQuery))}`,
  );
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  Object.defineProperty(Element.prototype, "scrollIntoView", {
    configurable: true,
    value: vi.fn(),
  });
  vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => undefined);
  const frozen = row(1);
  const root = {
    id: 1000,
    name: "",
    kind: "dir",
    path: "/",
    revision: 1,
    size: 0,
    created_at: "2026-09-11T00:00:00Z",
    modified_at: "2026-09-11T00:00:00Z",
  };
  const tag = {
    id: "55555555-5555-4555-8555-555555555555",
    name: "Reviewed",
    revision: 1,
    assignment_count: 0,
  };
  let changed = false;
  const prepared: Record<string, unknown>[] = [];
  const json = (value: unknown, status = 200) =>
    new Response(JSON.stringify(value), {
      status,
      headers: { "Content-Type": "application/json" },
    });
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const url = String(input);
    if (url === "/api/v1/path?path=%2F") return json(root);
    if (url.includes("/children?"))
      return json({ directory: root, items: [], total: 0, limit: 1000, offset: 0 });
    if (url === "/api/v1/tags?limit=1000&offset=0")
      return json({ items: [tag], total: 1, limit: 1000, offset: 0 });
    if (url === "/api/v1/workspace/queries") return json(snapshot(initialQuery, [frozen], {}, 1));
    if (url === "/api/v1/nodes/1")
      return json({
        ...root,
        id: 1,
        parent_id: 1000,
        kind: "file",
        name: frozen.name,
        path: frozen.path,
        revision: changed ? 4 : 3,
        current_version_id: frozen.content_version_id,
        blob_hash: frozen.blob_hash,
        size: frozen.size,
        mime_type: frozen.mime_type,
      });
    if (url === "/api/v1/nodes/1/tags?limit=1000&offset=0") {
      return json({
        items: [...frozen.tags, ...(changed ? [tag] : [])],
        total: changed ? 2 : 1,
        limit: 1000,
        offset: 0,
      });
    }
    if (url === "/api/v1/audit/status?node_id=1") return json({ enabled: false, scopes: [] });
    if (url === `/api/v1/tags/${tag.id}`) return json(tag);
    if (url === "/api/v1/batch/tags/preview")
      return json({
        tag_id: tag.id,
        tag_revision: changed ? 2 : 1,
        nodes: [{ node_id: 1, revision: changed ? 4 : 3, assigned: changed }],
      });
    if (url === "/api/v1/batch/tags") {
      const request = JSON.parse(String(init?.body));
      changed = true;
      return json(await receiptFor(request));
    }
    if (url === "/api/daemon/web-download") {
      const request = JSON.parse(String(init?.body));
      prepared.push(request);
      if (request.revision !== (changed ? 4 : 3))
        return json({ detail: "Stale download revision" }, 409);
      return new Response(
        `${JSON.stringify({
          phase: "ready",
          received: frozen.size,
          total: frozen.size,
          url: "/api/daemon/web-download/file?ticket=synthetic",
          name: frozen.name,
          version_id: frozen.content_version_id,
          blob_hash: frozen.blob_hash,
        })}\n`,
      );
    }
    throw new Error(`unexpected request: ${url}`);
  });
  render(App);
  await fireEvent.click(await screen.findByRole("button", { name: "Search" }));
  await screen.findByRole("button", { name: "Download" });
  await fireEvent.click(screen.getByRole("checkbox", { name: `Select ${frozen.path}` }));
  await fireEvent.click(screen.getByRole("button", { name: "Tag selected…" }));
  await fireEvent.input(screen.getByRole("combobox", { name: "Tag" }), {
    target: { value: "Rev" },
  });
  await fireEvent.click(screen.getByRole("option", { name: "Reviewed (0)" }));
  await fireEvent.click(await screen.findByRole("button", { name: "Apply" }));
  await screen.findByText("Added “Reviewed” to 1 document.");
  await fireEvent.click(screen.getByRole("button", { name: "Done" }));
  const current = screen.getByRole("region", { name: "Current details" });
  await waitFor(() =>
    expect(within(current).getByRole("group", { name: "Current tags" }).textContent).toContain(
      "Reviewed",
    ),
  );
  expect(screen.getByRole("region", { name: "Saved tags" })).toBeTruthy();
  await fireEvent.click(screen.getByRole("button", { name: "Download" }));
  await waitFor(() =>
    expect(prepared.at(-1)).toMatchObject({
      revision: 4,
      version_id: frozen.content_version_id,
      blob_hash: frozen.blob_hash,
    }),
  );
});

it("reports a submitted frozen run that finds nothing or fails, and reruns a failed one", async () => {
  const searchAction = vi.spyOn(actions, "reportSearch").mockImplementation(() => {});
  const failure = vi.spyOn(actions, "reportFailure").mockImplementation(() => {});
  history.replaceState(
    null,
    "",
    `/#web_session=synthetic&web_upload_secret=proof&query=${encodeURIComponent(JSON.stringify(initialQuery))}`,
  );
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  Object.defineProperty(Element.prototype, "scrollIntoView", {
    configurable: true,
    value: vi.fn(),
  });
  const root = { id: 1000, name: "", kind: "dir", path: "/", revision: 1, size: 0 };
  const json = (value: unknown, status = 200) =>
    new Response(JSON.stringify(value), {
      status,
      headers: { "Content-Type": "application/json" },
    });
  const empty = snapshot(initialQuery, [], {}, 0);
  let runs = 0;
  const pageSizes: number[] = [];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const url = String(input);
    if (url === "/api/v1/path?path=%2F") return json(root);
    if (url.startsWith("/api/v1/nodes/1000/children"))
      return json({ directory: root, items: [], total: 0, limit: 1000, offset: 0 });
    if (url.startsWith("/api/v1/tags?") || url.startsWith("/api/v1/saved-queries?"))
      return json({ items: [], total: 0, limit: 1000, offset: 0 });
    if (url === "/api/v1/queries/parse")
      return json({
        query: initialQuery,
        query_fingerprint: empty.query_fingerprint,
        dependencies: [],
      });
    if (url === "/api/v1/queries/highlights")
      return json({ query_fingerprint: empty.query_fingerprint, dependencies: [], terms: [] });
    if (url === "/api/v1/workspace/queries") {
      const { page_size } = JSON.parse(String(init?.body));
      pageSizes.push(page_size);
      runs++;
      return runs === 2 || runs === 4
        ? json({ ...empty, page_size })
        : json({ code: "internal", detail: "synthetic failure" }, runs === 5 ? 401 : 500);
    }
    throw new Error(`unexpected request: ${url}`);
  });

  render(App);
  await fireEvent.click(await screen.findByRole("button", { name: "Search" }));
  await waitFor(() =>
    expect(failure).toHaveBeenCalledExactlyOnceWith("synthetic", "search", expect.any(Error)),
  );
  expect(searchAction).not.toHaveBeenCalled();
  await screen.findByText("Can't load documents");
  expect(screen.getByText("Error code: 500 internal")).toBeTruthy();
  expect(screen.queryByText("0 results")).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: "Try again" }));
  await waitFor(() =>
    expect(searchAction).toHaveBeenCalledExactlyOnceWith("synthetic", "text", true),
  );
  expect(await screen.findByText("0 results")).toBeTruthy();
  expect(await screen.findByText("Adjust the search or clear filters.")).toBeTruthy();
  expect(screen.queryByText("Can't load documents")).toBeNull();
  // A search that fails after an empty one shows the failure and retries what was asked.
  await fireEvent.click(screen.getByRole("combobox", { name: "Documents per page: 100" }));
  await fireEvent.click(screen.getByRole("option", { name: "50" }));
  await fireEvent.click(screen.getByRole("button", { name: "Search" }));
  await screen.findByText("Can't load documents");
  expect(screen.queryByText("0 results")).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: "Try again" }));
  expect(await screen.findByText("0 results")).toBeTruthy();
  expect(pageSizes).toEqual([100, 100, 50, 50]);
  // A rejected session sends the person to sign in rather than counting a failed search.
  await fireEvent.click(screen.getByRole("button", { name: "Search" }));
  await waitFor(() => expect(runs).toBe(5));
  await screen.findByText(/session expired or was rejected/);
  expect(failure).toHaveBeenCalledTimes(2);
  expect(searchAction).toHaveBeenCalledTimes(2);
});

it("keeps frozen results and the selection when the All files lookup fails", async () => {
  history.replaceState(
    null,
    "",
    `/#web_session=synthetic&web_upload_secret=proof&query=${encodeURIComponent(JSON.stringify(initialQuery))}`,
  );
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  Object.defineProperty(Element.prototype, "scrollIntoView", {
    configurable: true,
    value: vi.fn(),
  });
  const root = { id: 1000, name: "", kind: "dir", path: "/", revision: 1, size: 0 };
  const frozen = [row(1), row(2)];
  const filed = { id: 9, name: "Filed", kind: "dir", path: "/Filed", revision: 1, size: 0 };
  let matches = frozen;
  let lookupFails = false;
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const url = String(input);
    if (url === "/api/v1/path?path=%2F")
      return lookupFails
        ? Response.json({ detail: "synthetic failure" }, { status: 500 })
        : Response.json(root);
    if (url.startsWith("/api/v1/nodes/1000/children"))
      return Response.json({
        directory: root,
        items: [filed],
        total: 1,
        limit: 1000,
        offset: 0,
      });
    if (url.startsWith("/api/v1/tags?") || url.startsWith("/api/v1/saved-queries?"))
      return Response.json({ items: [], total: 0, limit: 1000, offset: 0 });
    if (url === "/api/v1/processing/profiles") return Response.json([]);
    if (url === "/api/v1/queries/parse")
      return Response.json({
        query: initialQuery,
        query_fingerprint: snapshot(initialQuery, [], {}, 0).query_fingerprint,
        dependencies: [],
      });
    if (url === "/api/v1/queries/highlights")
      return Response.json({
        query_fingerprint: snapshot(initialQuery, [], {}, 0).query_fingerprint,
        dependencies: [],
        terms: [],
      });
    if (url === "/api/v1/workspace/queries")
      return Response.json(
        snapshot(JSON.parse(String(init?.body)).query, matches, {}, matches.length),
      );
    return Response.json({ detail: "not under test" }, { status: 404 });
  });

  render(App);
  await screen.findAllByText(filed.name);
  await fireEvent.click(await screen.findByRole("button", { name: "Search" }));
  const select = await screen.findByRole("checkbox", { name: `Select ${frozen[1]!.path}` });
  await fireEvent.click(select);
  lookupFails = true;
  await fireEvent.click(screen.getByRole("button", { name: "All files" }));
  expect(await screen.findByText("synthetic failure")).toBeTruthy();
  expect(screen.getByText("2 results")).toBeTruthy();
  expect(
    screen.getByRole<HTMLInputElement>("checkbox", { name: `Select ${frozen[1]!.path}` }).checked,
  ).toBe(true);
  // The next frozen run clears the lookup error.
  matches = [];
  await fireEvent.click(screen.getByRole("button", { name: /^Size/ }));
  await screen.findByText("0 results");
  expect(screen.queryByText("synthetic failure")).toBeNull();
  // With nothing frozen on screen, the failed lookup takes the whole list.
  await fireEvent.click(screen.getByRole("button", { name: "All files" }));
  expect(await screen.findByText("Error code: 500")).toBeTruthy();
  expect(screen.queryByText("0 results")).toBeNull();
  expect(screen.queryAllByText(filed.name)).toEqual([]);
});

it("keeps each frozen run's empty outcome after a newer run supersedes it", async () => {
  const { SnapshotWorkspace } = await import("./snapshotWorkspace.svelte.js");
  const workspace = new SnapshotWorkspace(() => "synthetic", vi.fn(), vi.fn());
  const options = {
    facets: snapshot(initialQuery, [], {}, 0).facets.map((facet) => facet.dimension),
  };
  let resolveOld!: (value: Response) => void;
  let runs = 0;
  vi.spyOn(globalThis, "fetch").mockImplementation(async () => {
    if (++runs === 1)
      return new Promise<Response>((resolve) => {
        resolveOld = resolve;
      });
    return Response.json(
      snapshot(initialQuery, runs === 2 ? [] : [row(2)], {}, runs === 2 ? 0 : 1),
    );
  });
  const old = workspace.run(initialQuery, options);
  const accepted = await workspace.run(initialQuery, options);
  const newer = workspace.run(initialQuery, options);
  resolveOld(Response.json(snapshot(initialQuery, [row(1)], {}, 1)));
  expect(await old).toBeUndefined();
  expect(accepted).toMatchObject({ type: "text", empty: true });
  expect(await newer).toMatchObject({ type: "text", empty: false });
  workspace.reset();
});

it("retains edits made while a submitted search is still running", async () => {
  history.replaceState(
    null,
    "",
    `/#web_session=synthetic&web_upload_secret=proof&query=${encodeURIComponent(JSON.stringify(initialQuery))}`,
  );
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  Object.defineProperty(Element.prototype, "scrollIntoView", {
    configurable: true,
    value: vi.fn(),
  });
  const root = {
    id: 1000,
    name: "",
    kind: "dir",
    path: "/",
    revision: 1,
    size: 0,
    created_at: "2026-09-11T00:00:00Z",
    modified_at: "2026-09-11T00:00:00Z",
  };
  let complete!: (response: Response) => void;
  const pending = new Promise<Response>((resolve) => {
    complete = resolve;
  });
  let running = false;
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const url = String(input);
    const json = (value: unknown) => new Response(JSON.stringify(value));
    if (url.includes("/path?")) return json(root);
    if (url.includes("/children?"))
      return json({ directory: root, items: [], total: 0, limit: 1000, offset: 0 });
    if (url === "/api/v1/queries/parse") {
      const query = JSON.parse(String(init?.body));
      return json({
        query,
        query_fingerprint: `sha256:${createHash("sha256").update(canonicalQuery(query)).digest("hex")}`,
        dependencies: [],
      });
    }
    if (url === "/api/v1/workspace/queries") {
      running = true;
      return pending;
    }
    return json({ items: [], total: 0, limit: 1000, offset: 0 });
  });
  render(App);
  await screen.findByRole("dialog", { name: "Filters and sort" });
  await fireEvent.click(screen.getByRole("button", { name: "Search" }));
  await waitFor(() => expect(running).toBe(true));
  await fireEvent.input(screen.getByLabelText("Filters JSON"), {
    target: { value: '{"size_min":' },
  });
  await fireEvent.click(screen.getByRole("combobox", { name: "Documents per page: 100" }));
  await fireEvent.click(screen.getByRole("option", { name: "50" }));
  complete(new Response(JSON.stringify(snapshot(initialQuery, [], {}, 0))));
  await screen.findByRole("region", { name: "Frozen query results" });
  expect((screen.getByLabelText("Filters JSON") as HTMLTextAreaElement).value).toBe('{"size_min":');
  await fireEvent.keyDown(document.activeElement ?? document.body, { key: "Escape" });
  await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
  expect(screen.getByRole("combobox", { name: "Documents per page: 50" })).toBeTruthy();
  expect((screen.getByLabelText("Filters JSON") as HTMLTextAreaElement).value).toBe('{"size_min":');
});

it("resolves referenced import names when paging interrupts a pending read", async () => {
  history.replaceState(
    null,
    "",
    `/#web_session=synthetic&web_upload_secret=proof&query=${encodeURIComponent(JSON.stringify(initialQuery))}`,
  );
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  const collectionID = "33333333-3333-4333-8333-333333333333";
  const collection = {
    id: collectionID,
    source_kind: "cli",
    source_description: "/synthetic/import",
    started_at: "2026-09-11T12:00:00Z",
    file_count: 2,
    total_bytes: 2000,
    label: "Synthetic import",
    label_revision: 1,
    label_updated_at: "2026-09-11T12:00:00Z",
  };
  let release!: () => void;
  const pending = new Promise<void>((resolve) => {
    release = resolve;
  });
  let first = snapshot(
    initialQuery,
    Array.from({ length: 100 }, (_, index) => ({
      ...row(index + 1),
      display_collection_id: collectionID,
    })),
    { next_cursor: "next" },
  );
  let last = snapshot(initialQuery, [{ ...row(101), display_collection_id: collectionID }], {
    previous_cursor: "previous",
  });
  const json = (value: unknown) => new Response(JSON.stringify(value));
  const fetch = vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const url = String(input);
    if (url === `/api/v1/collections/${collectionID}`) {
      await pending;
      return json(collection);
    }
    if (url.startsWith("/api/v1/collections?")) {
      await pending;
      return json({ items: [collection], total: 1, limit: 100, offset: 0 });
    }
    if (url === "/api/v1/workspace/queries") {
      const { query } = JSON.parse(String(init?.body));
      first = {
        ...first,
        query,
        query_fingerprint: `sha256:${createHash("sha256").update(canonicalQuery(query)).digest("hex")}`,
      };
      last = { ...last, query, query_fingerprint: first.query_fingerprint };
      return json(first);
    }
    if (url === `/api/v1/workspace/queries/${first.snapshot_id}/pages`) return json(last);
    if (url === "/api/v1/queries/parse") {
      const query = JSON.parse(String(init?.body));
      return json({
        query,
        query_fingerprint: `sha256:${createHash("sha256").update(canonicalQuery(query)).digest("hex")}`,
        dependencies: [],
      });
    }
    if (url.includes("/path?"))
      return json({
        id: 1000,
        name: "",
        kind: "dir",
        path: "/",
        revision: 1,
        size: 0,
        created_at: first.created_at,
        modified_at: first.created_at,
      });
    if (url.includes("/children?")) return json({ items: [], total: 0, limit: 1000, offset: 0 });
    return json({ items: [], total: 0, limit: 1000, offset: 0 });
  });
  render(App);
  await fireEvent.click(await screen.findByRole("button", { name: "Search" }));
  await screen.findByRole("cell", { name: "/records/report-1.pdf" });
  await waitFor(() =>
    expect(fetch.mock.calls.some(([url]) => String(url).includes("/collections"))).toBe(true),
  );
  await fireEvent.click(screen.getByRole("button", { name: "Next page" }));
  await screen.findByRole("cell", { name: "/records/report-101.pdf" });
  release();
  expect(await screen.findByText("Synthetic import")).toBeTruthy();
  expect(
    fetch.mock.calls.filter(([url]) => String(url).startsWith("/api/v1/collections?")),
  ).toHaveLength(0);
});

it("keeps a tagged snapshot and its selection when the inspector removes the active tag", async () => {
  history.replaceState(null, "", "/#web_session=synthetic&web_upload_secret=proof");
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  Object.defineProperty(Element.prototype, "scrollIntoView", {
    configurable: true,
    value: vi.fn(),
  });
  const frozen = row(1);
  const tag = { ...frozen.tags[0], assignment_count: 1 };
  const root = { id: 1000, name: "", kind: "dir", path: "/", revision: 1, size: 0 };
  const live = {
    ...root,
    id: 1,
    parent_id: 1000,
    kind: "file",
    name: frozen.name,
    path: frozen.path,
    revision: 3,
    current_version_id: frozen.content_version_id,
    blob_hash: frozen.blob_hash,
    size: frozen.size,
    mime_type: frozen.mime_type,
  };
  const json = (value: unknown) => new Response(JSON.stringify(value));
  const requests: string[] = [];
  let removed = false;
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const url = String(input);
    requests.push(url);
    if (url.includes("/path?")) return json(root);
    if (url.includes("/children?"))
      return json({ directory: root, items: [], total: 0, limit: 1000, offset: 0 });
    if (url.startsWith("/api/v1/tags?"))
      return json({ items: [tag], total: 1, limit: 1000, offset: 0 });
    if (url.startsWith(`/api/v1/tags/${tag.id}/nodes?`))
      return json({
        items: [{ node: live, path: live.path }],
        total: 1,
        limit: 1000,
        offset: 0,
        omitted_trashed: 0,
      });
    if (url === "/api/v1/workspace/queries")
      return json(snapshot(JSON.parse(String(init?.body)).query, [frozen], {}, 1));
    if (url === "/api/v1/nodes/1") return json({ ...live, revision: removed ? 4 : 3 });
    if (url.startsWith("/api/v1/nodes/1/tags?"))
      return json({ items: removed ? [] : [tag], total: removed ? 0 : 1, limit: 1000, offset: 0 });
    if (url === `/api/v1/nodes/1/tags/${tag.id}` && init?.method === "DELETE") {
      removed = true;
      return json({
        node: { ...live, revision: 4 },
        tag: { ...tag, revision: 3, assignment_count: 0 },
        changed: true,
      });
    }
    if (url.startsWith("/api/v1/audit/status?")) return json({ enabled: false, scopes: [] });
    if (url === "/api/v1/queries/parse") {
      const query = JSON.parse(String(init?.body));
      return json({
        query,
        query_fingerprint: `sha256:${createHash("sha256").update(canonicalQuery(query)).digest("hex")}`,
        dependencies: [],
      });
    }
    return json({ items: [], total: 0, limit: 1000, offset: 0 });
  });
  render(App);
  await waitFor(() =>
    expect(
      (
        screen.getByRole("combobox", {
          name: "Browse or filter by tag: All tags",
        }) as HTMLButtonElement
      ).disabled,
    ).toBe(false),
  );
  await fireEvent.click(
    await screen.findByRole("combobox", { name: "Browse or filter by tag: All tags" }),
  );
  await fireEvent.click(await screen.findByRole("option", { name: "frozen (1)" }));
  await screen.findByText("Documents tagged");
  await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
  await fireEvent.click(screen.getByRole("button", { name: "Search" }));
  await screen.findByRole("region", { name: "Frozen query results" });
  await fireEvent.click(screen.getByRole("checkbox", { name: `Select ${frozen.path}` }));
  await fireEvent.click(await screen.findByRole("button", { name: "Manage" }));
  const dialog = await screen.findByRole("dialog", {
    name: `Manage tags for ${frozen.name}`,
  });
  const before = requests.length;
  await fireEvent.click(await within(dialog).findByRole("button", { name: "Remove tag frozen" }));
  await waitFor(() =>
    expect(screen.queryByRole("button", { name: "Remove tag frozen" })).toBeNull(),
  );
  expect(screen.getByRole("region", { name: "Frozen query results" })).toBeTruthy();
  expect(screen.getByText("1 selected")).toBeTruthy();
  expect(screen.getByRole("region", { name: "Saved tags" }).textContent).toContain("frozen");
  expect(
    within(screen.getByRole("region", { name: "Current details" })).queryByRole("group", {
      name: "Current tags",
    }),
  ).toBeNull();
  expect(
    requests
      .slice(before)
      .some(
        (url) =>
          url.includes(`/tags/${tag.id}/nodes`) ||
          url.startsWith("/api/v1/search") ||
          url === "/api/v1/workspace/queries",
      ),
  ).toBe(false);
});

function tagInspectorFixture() {
  history.replaceState(null, "", "/#web_session=synthetic&web_upload_secret=proof");
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  Object.defineProperty(Element.prototype, "scrollIntoView", {
    configurable: true,
    value: vi.fn(),
  });
  const frozen = row(2);
  const tag = { ...frozen.tags[0], assignment_count: 1 };
  frozen.tags = [];
  const root = { id: 1000, name: "", kind: "dir", path: "/", revision: 1, size: 0 };
  const nodes = [1, 2].map((id) => {
    const source = row(id);
    return {
      ...root,
      id,
      parent_id: root.id,
      kind: "file",
      name: source.name,
      path: source.path,
      revision: 3,
      current_version_id: source.content_version_id,
      blob_hash: source.blob_hash,
      size: source.size,
      mime_type: source.mime_type,
      modified_at: source.modified_at,
    };
  });
  const assignments = new Set([1]);
  const json = (value: unknown, status = 200) => new Response(JSON.stringify(value), { status });
  const fetch = vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const url = String(input);
    if (url.includes("/path?")) return json(root);
    if (url.includes("/children?"))
      return json({ directory: root, items: [nodes[0]], total: 1, limit: 1000, offset: 0 });
    if (url.startsWith("/api/v1/tags?"))
      return json({ items: [tag], total: 1, limit: 1000, offset: 0 });
    if (url === "/api/v1/queries/parse") {
      const query = JSON.parse(String(init?.body));
      return json({
        query,
        query_fingerprint: `sha256:${createHash("sha256").update(canonicalQuery(query)).digest("hex")}`,
        dependencies: [],
      });
    }
    if (url === "/api/v1/workspace/queries")
      return json(snapshot(JSON.parse(String(init?.body)).query, [frozen], {}, 1));
    const match = /^\/api\/v1\/nodes\/(\d+)(\/tags\?.*)?$/.exec(url);
    if (match) {
      const node = nodes.find((node) => node.id === Number(match[1]))!;
      return match[2]
        ? json({
            items: assignments.has(node.id) ? [tag] : [],
            total: assignments.has(node.id) ? 1 : 0,
            limit: 1000,
            offset: 0,
          })
        : json(node);
    }
    if (url.startsWith("/api/v1/audit/status")) return json({ enabled: false, scopes: [] });
    throw new Error(`unexpected request: ${url} ${String(init?.method)}`);
  });
  return { frozen, tag, nodes, assignments, json, fetch };
}

it("uses the inspector's confirmed revision for Tag selected during Advanced search", async () => {
  const { tag, nodes, frozen, assignments, json, fetch } = tagInspectorFixture();
  const baseFetch = fetch.getMockImplementation()!;
  const submitted: unknown[] = [];
  fetch.mockImplementation(async (input, init) => {
    const url = String(input);
    if (url === `/api/v1/nodes/2/tags/${tag.id}` && init?.method === "PUT") {
      expect(new Headers(init.headers).get("If-Match")).toBe("3");
      nodes[1].revision = 4;
      assignments.add(2);
      return json({
        node: nodes[1],
        tag: { ...tag, revision: 3, assignment_count: 2 },
        changed: true,
      });
    }
    if (url === "/api/v1/batch/tags") {
      const request = JSON.parse(String(init?.body));
      submitted.push(request.nodes);
      if (request.nodes[0].revision !== nodes[1].revision)
        return json({ code: "stale_revision", detail: "stale_revision" }, 409);
      return json(await receiptFor(request, [2]));
    }
    return baseFetch(input, init);
  });
  render(App);
  await screen.findByRole("button", { name: "Remove tag frozen" });
  await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
  await fireEvent.click(screen.getByRole("button", { name: "Search" }));
  await fireEvent.click(await screen.findByRole("button", { name: "Add tag" }));
  const dialog = await screen.findByRole("dialog", { name: "Manage tags for report-2.pdf" });
  await fireEvent.input(within(dialog).getByRole("combobox", { name: "Tag to assign" }), {
    target: { value: "frozen" },
  });
  await fireEvent.click(await screen.findByRole("option", { name: "frozen (1)" }));
  await within(dialog).findByRole("button", { name: "Remove tag frozen" });
  await fireEvent.click(within(dialog).getByRole("button", { name: "Done" }));
  await fireEvent.click(screen.getByRole("checkbox", { name: `Select ${frozen.path}` }));
  await fireEvent.click(screen.getByRole("button", { name: "Tag selected…" }));
  await fireEvent.input(screen.getByRole("combobox", { name: "Tag" }), {
    target: { value: "frozen" },
  });
  await fireEvent.click(screen.getByRole("option", { name: "frozen (2)" }));
  await fireEvent.click(screen.getByRole("button", { name: "Apply" }));
  await waitFor(() => expect(submitted).toEqual([[{ node_id: 2, revision: 4 }]]));
  expect(await screen.findByText("All 1 document already had “frozen”.")).toBeTruthy();
  expect(screen.queryByText("stale_revision")).toBeNull();
  expect(frozen.revision).toBe(3);
  expect(within(screen.getByRole("region", { name: "Saved tags" })).getByText("None")).toBeTruthy();
});
