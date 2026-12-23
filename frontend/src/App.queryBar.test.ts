import { createHash } from "node:crypto";
import { afterEach, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/svelte";
import App from "./App.svelte";
import { canonicalQuery, parseQuery } from "./query.js";
import { snapshotEnvelope } from "./snapshot-test-fixtures.js";
import { node, root } from "./version-test-fixtures.js";

const query = {
  v: 1,
  text: "name:manual OR saved:review",
  syntax: "advanced",
  mode: "lexical",
  filters: { exclude_tag_ids: ["11111111-1111-4111-8111-111111111111"] },
  sort: { field: "size", direction: "desc" },
};
afterEach(() => {
  cleanup();
  localStorage.clear();
  history.replaceState(null, "", "/");
  Reflect.deleteProperty(Element.prototype, "scrollIntoView");
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

function start(withQuery = true, withSimilar = false, mount = true) {
  history.replaceState(
    null,
    "",
    `/#web_session=synthetic&web_upload_secret=proof${withQuery ? `&query=${encodeURIComponent(JSON.stringify(query))}` : ""}`,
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
  const fetch = vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const url = String(input);
    if (url === "/api/v1/processing/profiles" && withSimilar)
      return Response.json([
        {
          name: "private",
          fingerprint: "a".repeat(64),
          rendition: true,
          embedding_bindings: ["e"],
          query_embedding_bindings: [],
        },
      ]);
    if (url === "/api/v1/workspace/queries") {
      const request = JSON.parse(String(init?.body));
      return new Response(
        JSON.stringify(
          await snapshotEnvelope(parseQuery(JSON.stringify(request.query)), [], {
            page_size: request.page_size,
            facets: (request.facets ?? []).map((dimension: string) => ({
              dimension,
              available: true,
              total: 0,
              missing: 0,
              other: 0,
              values: [],
            })),
          }),
        ),
      );
    }
    if (url === "/api/v1/queries/parse")
      return new Response(
        JSON.stringify({
          query: JSON.parse(String(init?.body)),
          query_fingerprint: `sha256:${createHash("sha256").update(String(init?.body)).digest("hex")}`,
          dependencies: [],
        }),
      );
    const value = url.includes("/path?")
      ? root
      : url.includes("/children?")
        ? { directory: root, items: [], total: 0, limit: 1000, offset: 0 }
        : { items: [], total: 0, limit: url.includes("saved-queries") ? 100 : 1000, offset: 0 };
    return new Response(JSON.stringify(value));
  });
  if (mount) render(App);
  return fetch;
}

it("opens URL intent and passes the entire edited query to Save without executing", async () => {
  const fetch = start();
  await screen.findByRole("dialog", { name: "Filters and sort" });
  expect((screen.getByLabelText("Query syntax") as HTMLTextAreaElement).value).toBe(query.text);
  await fireEvent.input(screen.getByLabelText("Query syntax"), {
    target: { value: "NOT tag:missing" },
  });
  await waitFor(() =>
    expect(JSON.parse(new URLSearchParams(location.hash.slice(1)).get("query")!)).toEqual({
      ...query,
      text: "NOT tag:missing",
    }),
  );
  await fireEvent.click(screen.getByRole("button", { name: "Save…" }));
  await screen.findByRole("dialog", { name: "Searches" });
  expect(screen.queryByRole("dialog", { name: "Filters and sort" })).toBeNull();
  await fireEvent.click(screen.getByText("Edit as JSON"));
  expect(
    JSON.parse((screen.getByLabelText("Complete query JSON") as HTMLTextAreaElement).value),
  ).toEqual({ ...query, text: "NOT tag:missing" });
  await fireEvent.click(screen.getByRole("button", { name: "Close" }));
  await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
  expect((screen.getByLabelText("Query syntax") as HTMLTextAreaElement).value).toBe(
    "NOT tag:missing",
  );
  expect(
    fetch.mock.calls.some(
      ([url, init]) =>
        String(url).startsWith("/api/v1/search") ||
        (String(url) === "/api/v1/workspace/queries" && init?.method === "POST"),
    ),
  ).toBe(false);
  await fireEvent.click(screen.getByRole("button", { name: "Search" }));
  await waitFor(() =>
    expect(
      fetch.mock.calls.filter(
        ([url, init]) => String(url) === "/api/v1/workspace/queries" && init?.method === "POST",
      ),
    ).toHaveLength(1),
  );
});

it.each(["Escape", "outside click", "Filter"])(
  "retains unfinished edits after closing with %s and clears the indicator when restored",
  async (close) => {
    start(false);
    await screen.findByRole("searchbox", { name: "Search documents" });
    await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
    await fireEvent.input(screen.getByLabelText("Filters JSON"), {
      target: { value: '{"size_min":2}' },
    });
    if (close === "Escape") {
      await fireEvent.keyDown(document.activeElement ?? document.body, { key: "Escape" });
    } else if (close === "outside click") {
      const overlay = screen.getByRole("dialog", { name: "Filters and sort" }).parentElement!;
      await fireEvent.pointerDown(overlay, { pointerId: 1 });
      await fireEvent.pointerUp(overlay, { pointerId: 1 });
      await fireEvent.click(overlay);
    } else {
      await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
    }
    expect(screen.queryByRole("dialog", { name: "Filters and sort" })).toBeNull();
    expect(screen.getByRole("button", { name: "Filter" }).textContent).toContain("•");
    await fireEvent.focusIn(screen.getByRole("button", { name: "Filter" }));
    expect((await screen.findByRole("tooltip")).textContent).toBe("Unapplied changes");
    await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
    expect((screen.getByLabelText("Filters JSON") as HTMLTextAreaElement).value).toBe(
      '{"size_min":2}',
    );
    await fireEvent.input(screen.getByLabelText("Filters JSON"), { target: { value: "{}" } });
    await fireEvent.keyDown(document.activeElement ?? document.body, { key: "Escape" });
    expect(screen.getByRole("button", { name: "Filter" }).textContent).not.toContain("•");
    expect(new URLSearchParams(location.hash.slice(1)).has("query")).toBe(false);
  },
);

it("runs the top bar with the page size chosen in Advanced", async () => {
  const fetch = start(false);
  const search = await screen.findByRole("searchbox", { name: "Search documents" });
  await fireEvent.input(search, { target: { value: "annual report" } });
  await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
  await fireEvent.click(screen.getByRole("combobox", { name: "Documents per page: 100" }));
  await fireEvent.click(screen.getByRole("option", { name: "250" }));
  await fireEvent.keyDown(document.activeElement ?? document.body, { key: "Escape" });
  await fireEvent.submit(search.closest("form")!);
  await waitFor(() =>
    expect(fetch.mock.calls.some(([url]) => String(url) === "/api/v1/workspace/queries")).toBe(
      true,
    ),
  );
  const body = JSON.parse(
    String(
      fetch.mock.calls.find(([url]) => String(url) === "/api/v1/workspace/queries")?.[1]?.body,
    ),
  );
  expect(body.page_size).toBe(250);
});

it("keeps a saved plain-words search's filters when the search text changes", async () => {
  const saved = parseQuery(
    JSON.stringify({ text: "invoice", filters: { extensions: ["pdf"] }, sort: { field: "size" } }),
  );
  const canonical = canonicalQuery(saved);
  const record = {
    id: "11111111-1111-4111-8111-111111111111",
    name: "Invoices",
    description: "",
    kind: "query",
    payload: JSON.parse(canonical),
    revision: 1,
    fingerprint: `sha256:${createHash("sha256").update(canonical).digest("hex")}`,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
  };
  const searches: unknown[] = [];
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
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const url = String(input);
    if (url === "/api/v1/workspace/queries") {
      const body = JSON.parse(String(init?.body));
      searches.push(body.query);
      return new Response(
        JSON.stringify(await snapshotEnvelope(parseQuery(JSON.stringify(body.query)), [])),
      );
    }
    if (url.includes("saved-queries"))
      return new Response(JSON.stringify({ items: [record], total: 1, limit: 100, offset: 0 }));
    const value = url.includes("/path?")
      ? root
      : url.includes("/children?")
        ? { directory: root, items: [], total: 0, limit: 1000, offset: 0 }
        : { items: [], total: 0, limit: 1000, offset: 0 };
    return new Response(JSON.stringify(value));
  });
  render(App);
  await fireEvent.click(await screen.findByRole("button", { name: "Searches" }));
  await fireEvent.click(await screen.findByRole("button", { name: "Run Invoices" }));
  await waitFor(() => expect(searches).toHaveLength(1));
  const search = await screen.findByRole("searchbox", { name: "Search documents" });
  await fireEvent.input(search, { target: { value: "receipts" } });
  await fireEvent.submit(search.closest("form")!);
  await waitFor(() => expect(searches).toHaveLength(2));
  expect(searches[1]).toMatchObject({ text: "receipts", filters: { extensions: ["pdf"] } });
});

it("uses submitted top-bar text after repairing retained invalid filters", async () => {
  const fetch = start(false);
  const search = await screen.findByRole("searchbox", { name: "Search documents" });
  await fireEvent.input(search, { target: { value: "old text" } });
  await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
  await fireEvent.input(screen.getByLabelText("Filters JSON"), {
    target: { value: '{"size_min":' },
  });
  await fireEvent.keyDown(document.activeElement ?? document.body, { key: "Escape" });
  await fireEvent.input(search, { target: { value: "new text" } });
  await fireEvent.submit(search.closest("form")!);
  await screen.findByRole("dialog", { name: "Filters and sort" });
  expect(screen.getAllByRole("alert").length).toBeGreaterThan(0);
  expect(fetch.mock.calls.some(([url]) => String(url) === "/api/v1/workspace/queries")).toBe(false);
  expect((screen.getByLabelText("Filters JSON") as HTMLTextAreaElement).value).toBe('{"size_min":');
  await fireEvent.input(screen.getByLabelText("Filters JSON"), {
    target: { value: '{"size_min":10}' },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Search" }));
  await waitFor(() =>
    expect(fetch.mock.calls.some(([url]) => String(url) === "/api/v1/workspace/queries")).toBe(
      true,
    ),
  );
  const request = fetch.mock.calls.find(([url]) => String(url) === "/api/v1/workspace/queries")!;
  expect(JSON.parse(String(request[1]?.body)).query).toMatchObject({
    text: "new text",
    filters: { size_min: 10 },
  });
});

it("mounts a large result list in steps while every action sees all rows", async () => {
  const frames = new Map<number, FrameRequestCallback>();
  let nextFrame = 0;
  vi.stubGlobal("requestAnimationFrame", (callback: FrameRequestCallback) => {
    frames.set(++nextFrame, callback);
    return nextFrame;
  });
  vi.stubGlobal("cancelAnimationFrame", (id: number) => frames.delete(id));
  const fillIn = () =>
    waitFor(() => {
      for (const [id, callback] of frames) {
        frames.delete(id);
        callback(0);
      }
      expect(document.querySelectorAll("tr[data-live-node]")).toHaveLength(300);
    });
  const fetch = start(false, true);
  const previous = fetch.getMockImplementation()!;
  const hits = Array.from({ length: 300 }, (_, index) => {
    const name = `result-${String(index).padStart(3, "0")}.txt`;
    const node = {
      id: index + 2,
      parent_id: 1,
      name,
      kind: "file",
      current_version_id: `${String(index).padStart(8, "0")}-3333-4333-8333-333333333333`,
      blob_hash: "c".repeat(64),
      size: 1,
      revision: 1,
      created_at: "2026-01-01T00:00:00Z",
      modified_at: "2026-01-01T00:00:00Z",
      path: `/${name}`,
    };
    return { node, path: node.path, match: "name" };
  });
  fetch.mockImplementation((input, init) => {
    const url = String(input);
    if (url.startsWith("/api/v1/search?"))
      return Promise.resolve(Response.json({ hits, limit: 1000, truncated: false }));
    if (url === "/api/v1/processing/plans")
      return Promise.resolve(
        Response.json({
          vault_uid: "33333333-3333-4333-8333-333333333333",
          selector: JSON.parse(String(init?.body)).selector,
        }),
      );
    if (url === "/api/v1/search/similar") return Promise.resolve(Response.json({}));
    return previous(input, init);
  });
  const search = await screen.findByRole("searchbox", { name: "Search documents" });
  const submit = async (text: string) => {
    await fireEvent.input(search, { target: { value: text } });
    await fireEvent.submit(search.closest("form")!);
    await screen.findByRole("cell", { name: "/result-000.txt" });
  };
  await submit("result");
  expect(document.querySelectorAll("tr[data-live-node]")).toHaveLength(50);

  await fireEvent.click(screen.getByRole("cell", { name: "/result-049.txt" }));
  await fireEvent.keyDown(document.body, { key: "j" });
  await waitFor(() => expect(document.activeElement?.getAttribute("data-live-node")).toBe("52"));
  expect(document.querySelectorAll("tr[data-live-node]")).toHaveLength(51);

  await fireEvent.click(screen.getByRole("checkbox", { name: "Select visible documents" }));
  expect(screen.getByText("300 selected on this page")).toBeTruthy();
  const downloads: Blob[] = [];
  vi.spyOn(URL, "createObjectURL").mockImplementation((blob) => {
    downloads.push(blob as Blob);
    return "blob:results";
  });
  vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => {});
  vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
  await fireEvent.click(screen.getByRole("button", { name: "Export page CSV" }));
  expect((await downloads[0]!.text()).split("\r\n").filter(Boolean)).toHaveLength(301);

  await fireEvent.click(
    screen.getByRole("button", { name: "Find documents similar to result-000.txt" }),
  );
  await waitFor(() =>
    expect(fetch.mock.calls.some(([url]) => String(url) === "/api/v1/search/similar")).toBe(true),
  );
  const similar = fetch.mock.calls.find(([url]) => String(url) === "/api/v1/search/similar")!;
  expect(JSON.parse(String(similar[1]?.body)).fence.content_version_ids).toEqual(
    hits.map((hit) => hit.node.current_version_id),
  );
  await fireEvent.click(screen.getByRole("button", { name: "Close similar documents" }));

  await fillIn();
  await fireEvent.click(screen.getByRole("button", { name: "Refresh current view" }));
  await waitFor(() =>
    expect(
      fetch.mock.calls.filter(([url]) => String(url).startsWith("/api/v1/search?")),
    ).toHaveLength(2),
  );
  await waitFor(() => expect(document.querySelectorAll("tr[data-live-node]")).toHaveLength(300));

  await submit("results");
  expect(document.querySelectorAll("tr[data-live-node]")).toHaveLength(50);
});

const tagID = "33333333-3333-4333-8333-333333333333";
const reports = { ...root, id: 2, parent_id: root.id, name: "Reports", path: "/Reports" };
const fileA = {
  ...node,
  id: 3,
  parent_id: reports.id,
  name: "alpha.txt",
  path: "/Reports/alpha.txt",
};
const fileZ = { ...fileA, id: 4, name: "zulu.txt", path: "/Reports/zulu.txt" };
const modifiedDescending = canonicalQuery(
  parseQuery(
    JSON.stringify({
      v: 1,
      text: "",
      syntax: "simple",
      mode: "lexical",
      filters: {},
      sort: { field: "modified_at", direction: "desc" },
    }),
  ),
);

// A vault with one folder, one tag on it, and one saved search sorted by Modified, newest first.
function startWithFolder(saved = modifiedDescending) {
  const fetch = start(false, false, false);
  const backend = fetch.getMockImplementation()!;
  fetch.mockImplementation(async (input, init) => {
    const url = String(input);
    if (url.includes(`/nodes/${reports.id}/children?`))
      return Response.json({
        directory: reports,
        items: [fileA, fileZ],
        total: 2,
        limit: 1000,
        offset: 0,
      });
    if (url.includes("/children?"))
      return Response.json({ directory: root, items: [reports], total: 1, limit: 1000, offset: 0 });
    if (url === "/api/v1/tags?limit=1000&offset=0")
      return Response.json({
        items: [{ id: tagID, name: "tax", revision: 1, assignment_count: 1 }],
        total: 1,
        limit: 1000,
        offset: 0,
      });
    if (url === `/api/v1/tags/${tagID}/nodes?limit=1000&offset=0&live_only=true`)
      return Response.json({
        items: [{ node: reports, path: "/Reports" }],
        total: 1,
        limit: 1000,
        offset: 0,
        omitted_trashed: 0,
      });
    if (url.includes("saved-queries"))
      return Response.json({
        items: [
          {
            id: "44444444-4444-4444-8444-444444444444",
            name: "Newest",
            kind: "query",
            description: "",
            payload: JSON.parse(saved),
            revision: 1,
            fingerprint: `sha256:${createHash("sha256").update(saved).digest("hex")}`,
            created_at: "2026-01-01T00:00:00Z",
            updated_at: "2026-01-01T00:00:00Z",
          },
        ],
        total: 1,
        limit: 100,
        offset: 0,
      });
    if (url === "/api/v1/workspace/queries") {
      const request = JSON.parse(String(init?.body));
      return Response.json(
        await snapshotEnvelope(
          parseQuery(JSON.stringify(request.query)),
          [
            {
              node_id: fileA.id,
              content_version_id: fileA.current_version_id!,
              blob_hash: fileA.blob_hash!,
              size: fileA.size,
              revision: fileA.revision,
              name: fileA.name,
              path: fileA.path,
              mime_type: fileA.mime_type!,
              media_family: "document" as const,
              modified_at: fileA.modified_at,
              sort_key: fileA.name,
              tags: [],
              collection_ids: [],
            },
          ],
          {
            page_size: request.page_size ?? 100,
            facets: (request.facets ?? []).map((dimension: string) => ({
              dimension,
              available: true,
              total: 1,
              missing: 1,
              other: 0,
              values: [],
            })),
          },
        ),
      );
    }
    return backend(input, init);
  });
  render(App);
  return fetch;
}

const sortOf = (name: RegExp) =>
  screen.getByRole("columnheader", { name }).getAttribute("aria-sort");
const advanced = () => fireEvent.click(screen.getByRole("button", { name: "Filter" }));
const escape = () => fireEvent.keyDown(document.activeElement ?? document.body, { key: "Escape" });
const changeFilter = () =>
  fireEvent.input(screen.getByLabelText("Filters JSON"), { target: { value: '{"size_min":2}' } });

async function chooseModifiedDescending() {
  await fireEvent.click(screen.getByRole("combobox", { name: /^Sort by:/ }));
  await fireEvent.click(screen.getByRole("option", { name: "Modified" }));
  await fireEvent.click(screen.getByRole("combobox", { name: /^Direction:/ }));
  await fireEvent.click(screen.getByRole("option", { name: "Descending" }));
}

async function searchInDialog() {
  const dialog = screen.getByRole("dialog", { name: "Filters and sort" });
  const button = within(dialog).getByRole("button", { name: "Search" }) as HTMLButtonElement;
  await waitFor(() => expect(button.disabled).toBe(false));
  await fireEvent.click(button);
  await screen.findByRole("region", { name: "Frozen query results" });
}

async function searchFromBox() {
  await fireEvent.submit(
    screen.getByRole("searchbox", { name: "Search documents" }).closest("form")!,
  );
  await screen.findByRole("region", { name: "Frozen query results" });
}

async function clearToFolder() {
  await fireEvent.click(screen.getByRole("button", { name: "Clear search" }));
  await screen.findByRole("cell", { name: "Reports" });
}

async function openTax() {
  await fireEvent.click(
    screen.getByRole("combobox", { name: "Browse or filter by tag: All tags" }),
  );
  await fireEvent.click(await screen.findByRole("option", { name: "tax (1)" }));
  await screen.findByRole("cell", { name: "/Reports" });
}

it("keeps an Advanced order run in a tag, then a column clicked on Advanced results", async () => {
  startWithFolder();
  await screen.findByRole("cell", { name: "Reports" });
  await openTax();
  await advanced();
  await chooseModifiedDescending();
  await searchInDialog();
  await fireEvent.click(screen.getByRole("button", { name: "Clear search" }));
  await screen.findByRole("cell", { name: "/Reports" });
  expect(sortOf(/Modified/)).toBe("descending");
  await advanced();
  await changeFilter();
  await searchInDialog();
  await fireEvent.click(
    within(screen.getByRole("columnheader", { name: /Size/ })).getByRole("button"),
  );
  await waitFor(() => expect(sortOf(/Size/)).toBe("descending"));
  await fireEvent.click(screen.getByRole("button", { name: "Clear search" }));
  await screen.findByRole("cell", { name: "/Reports" });
  expect(sortOf(/Size/)).toBe("descending");
});

it("keeps an Advanced order run from the search box, unless a column is clicked after it", async () => {
  startWithFolder();
  await screen.findByRole("cell", { name: "Reports" });
  await advanced();
  await chooseModifiedDescending();
  await changeFilter();
  await escape();
  // Other edits keep the draft pending; the pick sorts the list already.
  expect(screen.getByRole("button", { name: "Filter" }).textContent).toContain("•");
  expect(sortOf(/Modified/)).toBe("descending");
  // A column clicked after the pick wins over it.
  await fireEvent.click(
    within(screen.getByRole("columnheader", { name: /Size/ })).getByRole("button"),
  );
  await searchFromBox();
  await clearToFolder();
  expect(sortOf(/Size/)).toBe("descending");
  // A pick still pending when the search runs is the one kept.
  await advanced();
  await chooseModifiedDescending();
  await changeFilter();
  await searchFromBox();
  await clearToFolder();
  expect(sortOf(/Modified/)).toBe("descending");
});

it("keeps the old order after a cancelled Sort by change and a later search", async () => {
  startWithFolder();
  await screen.findByRole("cell", { name: "Reports" });
  await advanced();
  await chooseModifiedDescending();
  await fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  await advanced();
  await changeFilter();
  await searchInDialog();
  await clearToFolder();
  expect(sortOf(/Document/)).toBe("ascending");
  expect(localStorage.getItem("docbank.fileListSort")).toBeNull();
});

it("re-sorts the open folder, tag, and folder opened from a tag when Advanced closes", async () => {
  startWithFolder();
  await screen.findByRole("cell", { name: "Reports" });
  // A folder re-sorts on close, and the next folder opens in that order.
  await advanced();
  await chooseModifiedDescending();
  await escape();
  expect(sortOf(/Modified/)).toBe("descending");
  await fireEvent.dblClick(screen.getByRole("cell", { name: "Reports" }));
  await waitFor(() => expect(sortOf(/Modified/)).toBe("descending"));
  // A tag re-sorts on close.
  await openTax();
  await advanced();
  await fireEvent.click(screen.getByRole("combobox", { name: /^Sort by:/ }));
  await fireEvent.click(screen.getByRole("option", { name: "Size" }));
  await fireEvent.click(screen.getByRole("combobox", { name: /^Direction:/ }));
  await fireEvent.click(screen.getByRole("option", { name: "Descending" }));
  await escape();
  expect(sortOf(/Size/)).toBe("descending");
  // A folder opened from a tag sorts by name, not path.
  await fireEvent.dblClick(screen.getByRole("cell", { name: "/Reports" }));
  await waitFor(() => expect(screen.queryByRole("cell", { name: "/Reports" })).toBeNull());
  await screen.findByRole("cell", { name: "alpha.txt" });
  const names = () =>
    [...document.querySelectorAll("tr[data-live-node]")].map((row) => row.textContent ?? "");
  const order = () => {
    const [a, z] = [
      names().findIndex((t) => t.includes("alpha.txt")),
      names().findIndex((t) => t.includes("zulu.txt")),
    ];
    return a < z ? "a-z" : "z-a";
  };
  await advanced();
  await fireEvent.click(screen.getByRole("combobox", { name: /^Sort by:/ }));
  await fireEvent.click(screen.getByRole("option", { name: "Name" }));
  await fireEvent.click(screen.getByRole("combobox", { name: /^Direction:/ }));
  await fireEvent.click(screen.getByRole("option", { name: "Descending" }));
  await escape();
  expect(sortOf(/Document/)).toBe("descending");
  expect(order()).toBe("z-a");
});

it("leaves a sort-only Advanced draft out of a later plain search", async () => {
  const fetch = startWithFolder();
  await screen.findByRole("cell", { name: "Reports" });
  await advanced();
  await chooseModifiedDescending();
  await escape();
  expect(screen.getByRole("button", { name: "Filter" }).textContent).not.toContain("•");
  const searchBox = screen.getByRole("searchbox", { name: "Search documents" });
  await fireEvent.input(searchBox, { target: { value: "receipt" } });
  await fireEvent.submit(searchBox.closest("form")!);
  const requested = () =>
    fetch.mock.calls.map(([input]) =>
      typeof input === "string" ? input : input instanceof URL ? input.href : input.url,
    );
  await waitFor(() =>
    expect(requested().some((url) => url.startsWith("/api/v1/search?"))).toBe(true),
  );
  expect(requested()).not.toContain("/api/v1/workspace/queries");
});

it("keeps a Document date pick pending in Advanced, which has no list column", async () => {
  startWithFolder();
  await screen.findByRole("cell", { name: "Reports" });
  await advanced();
  await fireEvent.click(screen.getByRole("combobox", { name: /^Sort by:/ }));
  await fireEvent.click(screen.getByRole("option", { name: "Document date" }));
  await escape();
  expect(screen.getByRole("button", { name: "Filter" }).textContent).toContain("•");
  await advanced();
  expect(screen.getByRole("combobox", { name: "Sort by: Document date" })).toBeTruthy();
});

it("keeps the Sort by pick when Filters JSON is invalid", async () => {
  startWithFolder();
  await screen.findByRole("cell", { name: "Reports" });
  await advanced();
  await fireEvent.input(screen.getByLabelText("Filters JSON"), { target: { value: "{" } });
  await chooseModifiedDescending();
  await escape();
  await fireEvent.dblClick(screen.getByRole("cell", { name: "Reports" }));
  await waitFor(() => expect(sortOf(/Modified/)).toBe("descending"));
  expect(localStorage.getItem("docbank.fileListSort")).toBe("modified:desc");
});

it("drops a Sort by change that a saved search replaced", async () => {
  startWithFolder();
  await screen.findByRole("cell", { name: "Reports" });
  await advanced();
  await chooseModifiedDescending();
  await fireEvent.click(screen.getByRole("button", { name: "Save…" }));
  await fireEvent.click(await screen.findByRole("button", { name: "Run Newest" }));
  await screen.findByRole("region", { name: "Frozen query results" });
  await searchFromBox();
  await clearToFolder();
  expect(sortOf(/Document/)).toBe("ascending");
  expect(localStorage.getItem("docbank.fileListSort")).toBeNull();
});

it.each([
  [
    { text: "", filters: { tag_ids: [tagID] } },
    undefined,
    `This search can't run because it filters by a tag that doesn't exist. Choose Filter, open More, and remove or replace only "${tagID}" in "tag_ids" in Filters JSON. Fix any saved search that uses it too (Searches, Rename, then Edit as JSON).`,
  ],
  [
    {
      text: "",
      filters: {
        tag_ids: ["44444444-4444-4444-8444-444444444444"],
        exclude_tag_ids: [tagID, "55555555-5555-4555-8555-555555555555"],
      },
    },
    undefined,
    `This search can't run because it filters by a tag that doesn't exist. Choose Filter, open More, and remove or replace only "${tagID}" in "exclude_tag_ids" in Filters JSON. Fix any saved search that uses it too (Searches, Rename, then Edit as JSON).`,
  ],
  [
    { text: "lease AND tag:legal", syntax: "advanced" },
    { offset: 14, end: 19 },
    "This search can't run because “tag:legal” doesn't match any tag. In the search box, replace it, or remove it and any AND, OR, or NOT joining it. Fix any saved search that uses it too (Searches, Rename, then Edit as JSON).",
  ],
  [
    { text: "tag:(legal OR nothing)", syntax: "advanced" },
    { offset: 5, end: 10 },
    "This search can't run because “tag:legal” doesn't match any tag. In the search box, replace it, or remove it and any AND, OR, or NOT joining it. Fix any saved search that uses it too (Searches, Rename, then Edit as JSON).",
  ],
  [
    { text: "name:lease AND tag:((kept OR nothing) AND NOT legal)", syntax: "advanced" },
    { offset: 46, end: 51 },
    "This search can't run because “tag:legal” doesn't match any tag. In the search box, replace it, or remove it and any AND, OR, or NOT joining it. Fix any saved search that uses it too (Searches, Rename, then Edit as JSON).",
  ],
  [
    { text: "lease AND saved:chosen", syntax: "advanced" },
    { offset: 16, end: 22 },
    "This search can't run because “saved:chosen” uses a tag that doesn't exist. In Searches, choose Rename, then Edit as JSON, on that saved search or one it uses. Replace the tag, or remove it and any AND, OR, or NOT joining it.",
  ],
  [
    { text: "saved:Review", syntax: "advanced" },
    { offset: 6, end: 12 },
    `This search can't run because “saved:Review” uses a tag that doesn't exist: "${tagID}". In Searches, choose Rename, then Edit as JSON, on that saved search or one it uses. Replace the tag, or remove it and any AND, OR, or NOT joining it.`,
    `unknown tag reference: ${tagID}`,
  ],
  [
    { text: 'tag:("saved:work" OR legal)', syntax: "advanced" },
    { offset: 21, end: 26 },
    "This search can't run because “tag:legal” doesn't match any tag. In the search box, replace it, or remove it and any AND, OR, or NOT joining it. Fix any saved search that uses it too (Searches, Rename, then Edit as JSON).",
  ],
  [
    { text: 'tag:("a\\" saved:b" OR legal)', syntax: "advanced" },
    { offset: 22, end: 27 },
    "This search can't run because “tag:legal” doesn't match any tag. In the search box, replace it, or remove it and any AND, OR, or NOT joining it. Fix any saved search that uses it too (Searches, Rename, then Edit as JSON).",
  ],
] as const)(
  "says how to fix a saved search whose tag is missing: %j",
  async (query, position, message, detail?: string) => {
    const fetch = startWithFolder(canonicalQuery(parseQuery(JSON.stringify(query))));
    const backend = fetch.getMockImplementation()!;
    fetch.mockImplementation(async (input, init) => {
      if (String(input) === "/api/v1/workspace/queries")
        return Response.json(
          {
            code: "invalid_query",
            detail:
              detail ?? (position ? "unknown tag reference" : `unknown tag reference: ${tagID}`),
            position,
          },
          { status: 422 },
        );
      return backend(input, init);
    });
    await fireEvent.click(await screen.findByRole("button", { name: "Searches" }));
    await fireEvent.click(await screen.findByRole("button", { name: "Run Newest" }));
    expect(await screen.findByText(message)).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Try again" })).toBeNull();
  },
);
