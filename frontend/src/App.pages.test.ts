import { afterEach, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/svelte";
import App from "./App.svelte";
import { productionPackage } from "./package-test-fixtures.js";
import { root } from "./version-test-fixtures.js";
import { queryFingerprint, type Query } from "./query.js";
import { savedSmartSet } from "./photo-test-fixtures.js";
import { snapshotEnvelope } from "./snapshot-test-fixtures.js";

const query: Query = {
  v: 1,
  text: "alpha",
  syntax: "simple",
  mode: "lexical",
  filters: {},
  sort: { field: "name", direction: "asc" },
};

afterEach(() => {
  cleanup();
  localStorage.clear();
  sessionStorage.clear();
  history.replaceState(null, "", "/");
  Reflect.deleteProperty(Element.prototype, "scrollIntoView");
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

async function savedQueriesPage() {
  const fingerprint = await queryFingerprint(query);
  return Response.json({
    items: [
      savedSmartSet(query, fingerprint, {
        name: "Alpha documents",
        description: "Synthetic definition",
        created_at: "2026-09-20T12:00:00Z",
        updated_at: "2026-09-20T12:00:00Z",
      }),
    ],
    total: 1,
    limit: 100,
    offset: 0,
  });
}

function start(
  path = "/",
  fragment = "",
  packages?: Promise<Response>,
  respond?: (url: URL, init?: RequestInit) => Response | undefined,
) {
  history.replaceState(
    null,
    "",
    `${path}#web_session=synthetic&web_upload_secret=proof${fragment}`,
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
    const response = respond?.(new URL(url, location.origin), init);
    if (response) return response;
    if (url === "/api/v1/processing/profiles")
      return Response.json(
        ["archive", "default"].map((name) => ({
          name,
          fingerprint: "a".repeat(64),
          rendition: true,
          embedding_bindings: [],
          query_embedding_bindings: [],
          reranking_available: false,
        })),
      );
    if (url.includes("/path?")) return Response.json(root);
    if (url.includes("/children?"))
      return Response.json({ directory: root, items: [], total: 0, limit: 1000, offset: 0 });
    if (url === "/api/v1/collections?limit=100&offset=0")
      return Response.json({
        items: [
          {
            id: "11111111-1111-4111-8111-111111111111",
            source_kind: "cli",
            source_description: "/synthetic/Discovery",
            started_at: "2026-09-20T12:00:00Z",
            file_count: 1,
            total_bytes: 10,
            label: "Discovery",
            label_revision: 1,
            label_updated_at: "2026-09-20T12:00:00Z",
          },
        ],
        total: 1,
        limit: 100,
        offset: 0,
      });
    if (url.startsWith("/api/v1/packages?")) {
      if (packages) return (await packages).clone();
      return Response.json({
        items: [productionPackage()],
        limit: 250,
      });
    }
    return Response.json({
      items: [],
      total: 0,
      limit: url.includes("saved-queries") ? 100 : 1000,
      offset: 0,
    });
  });
  render(App);
  return fetch;
}

it.each([
  ["Searches", "Searches", "/searches"],
  ["Productions", "Productions", "/productions"],
  ["Imports", "Imports", "/imports"],
  ["Recoverable trash", "Trash", "/trash"],
])("navigates to %s and restores it with browser history", async (label, title, path) => {
  start();
  await screen.findByText("No documents yet");
  const button = await screen.findByRole("button", { name: label });
  await fireEvent.click(button);
  const main = await screen.findByRole("main", { name: title });
  expect(screen.getAllByRole("main")).toHaveLength(1);
  expect(within(main).getByRole("heading", { name: title, level: 1 })).toBeTruthy();
  expect(screen.queryByText("No documents yet")).toBeNull();
  expect(button.getAttribute("aria-current")).toBe("page");
  expect(location.pathname).toBe(path);
  expect(screen.queryByRole("button", { name: "Export" })).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: "Open navigation" }));
  expect(screen.getByRole("button", { name: "Close navigation" })).toBeTruthy();
  await fireEvent.click(button);
  expect(screen.queryByRole("button", { name: "Close navigation" })).toBeNull();
  history.back();
  await waitFor(() => expect(location.pathname).toBe("/"));
  await screen.findByText("No documents yet");
  history.forward();
  await waitFor(() => expect(location.pathname).toBe(path));
  expect(await screen.findByRole("main", { name: title })).toBeTruthy();
});

it("keeps empty Productions open with its sidebar item current", async () => {
  start("/productions", "", Promise.resolve(Response.json({ items: [], limit: 250 })));
  await screen.findByText("No productions yet");
  expect(location.pathname).toBe("/productions");
  expect(screen.getByRole("button", { name: "Productions" }).getAttribute("aria-current")).toBe(
    "page",
  );
});

it.each([
  ["Searches", "/searches", "/api/v1/search-exports?"],
  ["Searches", "/searches", "/api/v1/saved-queries?"],
  ["Productions", "/productions", "/api/v1/bates/exports?"],
  ["Imports", "/imports", "/api/v1/collections?"],
  ["Recoverable trash", "/trash", "/api/v1/trash?"],
])("keeps %s at %s when %s returns 401", async (label, path, endpoint) => {
  const fetch = start();
  await screen.findByText("No documents yet");
  const original = fetch.getMockImplementation()!;
  fetch.mockImplementation(async (input, init) => {
    if (String(input).startsWith(endpoint))
      return Response.json({ detail: "Session expired" }, { status: 401 });
    return original(input, init);
  });
  const entries = history.length;
  await fireEvent.click(await screen.findByRole("button", { name: label }));
  await screen.findByText("Open your Docbank");
  expect(location.pathname).toBe(path);
  expect(history.length).toBe(entries + 1);
});

it("goes from empty Imports to All files", async () => {
  const fetch = start();
  await screen.findByText("No documents yet");
  const original = fetch.getMockImplementation()!;
  fetch.mockImplementation(async (input, init) => {
    if (String(input).startsWith("/api/v1/collections?"))
      return Response.json({ items: [], total: 0, limit: 100, offset: 0 });
    return original(input, init);
  });
  await fireEvent.click(await screen.findByRole("button", { name: "Imports" }));
  await screen.findByText("No imports yet");
  expect(screen.queryByText(/docbank document add/)).toBeNull();
  await fireEvent.click(screen.getByRole("button", { name: "Go to All files" }));
  await screen.findByText("No documents yet");
  expect(location.pathname).toBe("/");
  expect(screen.getAllByRole("button", { name: "Add" }).length).toBeGreaterThan(0);
});

it("retains unfinished Advanced input and execution settings across Imports navigation", async () => {
  start();
  await screen.findByText("No documents yet");
  await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
  await fireEvent.click(
    await screen.findByRole("combobox", { name: "Processing profile: Default" }),
  );
  await fireEvent.click(screen.getByRole("option", { name: "archive" }));
  await fireEvent.click(screen.getByRole("combobox", { name: "Documents per page: 100" }));
  await fireEvent.click(screen.getByRole("option", { name: "250" }));
  await fireEvent.input(screen.getByLabelText("Filters JSON"), {
    target: { value: '{"size_min":' },
  });
  await fireEvent.keyDown(document.activeElement ?? document.body, { key: "Escape" });
  await fireEvent.click(screen.getByRole("button", { name: "Imports" }));
  await screen.findByRole("main", { name: "Imports" });
  await fireEvent.click(screen.getByRole("button", { name: "All files" }));
  await screen.findByText("No documents yet");
  await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
  expect((screen.getByLabelText("Filters JSON") as HTMLTextAreaElement).value).toBe('{"size_min":');
  expect(screen.getByRole("combobox", { name: "Processing profile: archive" })).toBeTruthy();
  expect(screen.getByRole("combobox", { name: "Documents per page: 250" })).toBeTruthy();
});

it("keeps search and help shortcuts on Imports after running a saved search", async () => {
  const fetch = start();
  const original = fetch.getMockImplementation()!;
  fetch.mockImplementation(async (input, init) => {
    if (String(input) === "/api/v1/saved-queries?limit=100&offset=0") return savedQueriesPage();
    if (String(input) === "/api/v1/workspace/queries" && init?.method === "POST")
      return Response.json(await snapshotEnvelope(query, [], { page_size: 100 }));
    return original(input, init);
  });
  await fireEvent.click(await screen.findByRole("button", { name: "Searches" }));
  await fireEvent.click(await screen.findByRole("button", { name: "Run Alpha documents" }));
  await waitFor(() => expect(location.pathname).toBe("/"));
  await screen.findByText("0 results");
  await fireEvent.click(await screen.findByRole("button", { name: "Imports" }));
  await screen.findByRole("main", { name: "Imports" });
  const search = screen.getByRole("searchbox", { name: "Search documents" });
  await fireEvent.keyDown(window, { key: "/" });
  expect(document.activeElement).toBe(search);
  await fireEvent.keyDown(screen.getByRole("heading", { name: "Imports", level: 1 }), {
    key: "?",
    shiftKey: true,
  });
  expect(await screen.findByRole("dialog", { name: "Keyboard shortcuts" })).toBeTruthy();
});

it.each([
  ["empty", "   ", "/imports"],
  ["non-empty", "alpha", "/"],
])("handles a %s search submitted from Imports", async (_kind, text, path) => {
  const fetch = start("/imports");
  await screen.findByRole("main", { name: "Imports" });
  const search = screen.getByRole("searchbox", { name: "Search documents" });
  await fireEvent.input(search, { target: { value: text } });
  const push = vi.spyOn(history, "pushState");
  fetch.mockClear();
  await fireEvent.submit(search.closest("form")!);
  await waitFor(() => expect(location.pathname).toBe(path));
  if (path === "/imports") {
    expect(push).not.toHaveBeenCalled();
    expect(fetch.mock.calls.some(([input]) => String(input).includes("/api/v1/search?"))).toBe(
      false,
    );
  } else {
    expect(screen.queryByRole("main", { name: "Imports" })).toBeNull();
  }
});

it("opens Advanced on the first click after loading Imports with a query", async () => {
  start("/imports", `&query=${encodeURIComponent(JSON.stringify(query))}`);
  await screen.findByRole("main", { name: "Imports" });
  expect(screen.queryByRole("dialog", { name: "Filters and sort" })).toBeNull();
  expect(screen.getByRole("button", { name: "Filter" }).getAttribute("aria-expanded")).toBe(
    "false",
  );
  await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
  expect(await screen.findByRole("dialog", { name: "Filters and sort" })).toBeTruthy();
  expect(location.pathname).toBe("/");
});

it("keeps Imports through a Documents and Photos round trip", async () => {
  start("/imports");
  await screen.findByRole("main", { name: "Imports" });
  await fireEvent.click(screen.getByRole("button", { name: "Photos" }));
  expect(location.pathname).toBe("/photos");
  await fireEvent.click(screen.getByRole("button", { name: "Documents" }));
  expect(await screen.findByRole("main", { name: "Imports" })).toBeTruthy();
  expect(location.pathname).toBe("/imports");
});

it("seeds Run report from the current search", async () => {
  start("/searches");
  const main = await screen.findByRole("main", { name: "Searches" });
  expect(within(main).getByRole("heading", { name: "Reports", level: 2 })).toBeTruthy();
  const search = screen.getByRole("searchbox", { name: "Search documents" });
  await fireEvent.input(search, { target: { value: "alpha" } });
  await fireEvent.click(screen.getByRole("button", { name: "Run report" }));
  expect(screen.getByRole("textbox", { name: "Expression for term 1" })).toHaveProperty(
    "value",
    "alpha",
  );
});

function serveSettings(fetch: ReturnType<typeof start>) {
  const original = fetch.getMockImplementation()!;
  fetch.mockImplementation(async (input, init) => {
    const url = String(input);
    if (url === "/api/v1/settings")
      return Response.json({ backup_folder: "", date_search_timezone: "" });
    if (url === "/api/v1/backup/schedule")
      return Response.json({ effective_interval_seconds: 0, effective_keep_last: 0, revision: 1 });
    if (url === "/api/v1/photos/settings")
      return Response.json({ burst_gap_seconds: 3, revision: 1 });
    return original(input, init);
  });
}

it("restores Settings sections through browser history", async () => {
  serveSettings(start());
  await screen.findByText("No documents yet");
  const nav = screen.getByRole("navigation", { name: "Docbank navigation" });
  await fireEvent.click(within(nav).getByRole("button", { name: "Settings" }));
  const settings = await screen.findByRole("main", { name: "Settings" });
  const current = () => within(settings).getByRole("button", { current: true }).textContent?.trim();
  expect(current()).toBe("Backups");
  await fireEvent.click(within(settings).getByRole("button", { name: "Photos" }));
  await fireEvent.click(screen.getByRole("button", { name: "Settings" }));
  expect(current()).toBe("Backups");
  history.back();
  await waitFor(() => expect(current()).toBe("Photos"));
  history.forward();
  await waitFor(() => expect(current()).toBe("Backups"));
  history.back();
  await waitFor(() => expect(current()).toBe("Photos"));
  history.back();
  await screen.findByText("No documents yet");
});

it("keeps the kept query in the URL after returning from Settings", async () => {
  serveSettings(start("/", `&query=${encodeURIComponent(JSON.stringify(query))}`));
  await screen.findByRole("button", { name: "Settings" });
  await fireEvent.click(screen.getByRole("button", { name: "Settings" }));
  await screen.findByRole("main", { name: "Settings" });
  await fireEvent.click(screen.getByRole("button", { name: "All files" }));
  await waitFor(() => expect(screen.queryByRole("main", { name: "Settings" })).toBeNull());
  expect(new URLSearchParams(location.hash.slice(1)).has("query")).toBe(true);
});

it("opens the section named by a System link again", async () => {
  serveSettings(start());
  await screen.findByText("No documents yet");
  const openFromSystem = async () => {
    await fireEvent.click(screen.getByRole("button", { name: "System" }));
    const system = await screen.findByRole("dialog", { name: "System" });
    const links = within(within(system).getByRole("navigation", { name: "Settings" }));
    await fireEvent.click(links.getByRole("link", { name: "Search by meaning" }));
    return screen.findByRole("main", { name: "Settings" });
  };
  let settings = await openFromSystem();
  expect(within(settings).getByRole("button", { current: true }).textContent?.trim()).toBe(
    "Search by meaning",
  );
  await fireEvent.click(within(settings).getByRole("button", { name: "Photos" }));
  settings = await openFromSystem();
  expect(within(settings).getByRole("button", { current: true }).textContent?.trim()).toBe(
    "Search by meaning",
  );
});

it("offers tags from every page and new tags when adding a watched folder", async () => {
  const tag = (name: string) => ({ id: `tag-${name}`, name, revision: 1, assignment_count: 0 });
  const catalog = [tag("Alpha"), tag("Beta"), tag("Receipts"), tag("Travel")];
  start("/settings", "", undefined, (url, init) => {
    if (url.pathname === "/api/v1/backup/schedule")
      return Response.json({ effective_interval_seconds: 0, effective_keep_last: 0, revision: 1 });
    if (url.pathname === "/api/v1/settings/watches")
      return Response.json({ items: [], revision: "one", restart_required: false });
    if (url.pathname === "/api/v1/tags" && init?.method === "POST") {
      const created = tag((JSON.parse(String(init.body)) as { name: string }).name);
      catalog.push(created);
      return Response.json(created);
    }
    if (url.pathname === "/api/v1/tags") {
      const offset = Number(url.searchParams.get("offset"));
      return Response.json({ items: catalog.slice(offset, offset + 2), total: catalog.length });
    }
  });
  const settings = await screen.findByRole("main", { name: "Settings" });
  await fireEvent.click(within(settings).getByRole("button", { name: "Watched folders" }));
  await fireEvent.click(await screen.findByRole("button", { name: "Add folder" }));
  const search = async (value: string) => {
    const picker = screen.getByRole("combobox", { name: "Add tag" });
    await waitFor(() => expect(picker).toHaveProperty("disabled", false));
    await fireEvent.input(picker, { target: { value } });
  };
  await search("rece");
  await fireEvent.click(await screen.findByRole("option", { name: /Receipts/ }));
  expect(await screen.findByRole("button", { name: "Remove Receipts" })).toBeTruthy();
  await search("Projects");
  await fireEvent.click(await screen.findByRole("option", { name: "Create “Projects”" }));
  expect(await screen.findByRole("button", { name: "Remove Projects" })).toBeTruthy();
  await fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  await fireEvent.click(screen.getByRole("button", { name: "Add folder" }));
  await search("Projects");
  expect(await screen.findByRole("option", { name: "Projects (0)" })).toBeTruthy();
});
