import { createHash } from "node:crypto";
import { afterEach, expect, it, vi } from "vite-plus/test";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/svelte";
import App from "./App.svelte";
import * as appOpened from "./app-opened.js";
import * as actions from "./action-events.js";
import { batchTagRequestDigest } from "./batch-tags.js";
import { clearToasts } from "./toast.svelte.js";
import { VerifiedUploadChannel } from "./upload.js";

afterEach(() => {
  cleanup();
  history.replaceState(null, "", "/");
  vi.unstubAllGlobals();
  localStorage.clear();
  Reflect.deleteProperty(Element.prototype, "scrollIntoView");
  vi.restoreAllMocks();
  vi.useRealTimers();
});

it("supersedes an in-flight search when its tag filter changes", async () => {
  history.replaceState(null, "", "/#web_session=short-lived&web_upload_secret=proof");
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
  let resolveUnfiltered!: (response: Response) => void;
  const unfiltered = new Promise<Response>((resolve) => {
    resolveUnfiltered = resolve;
  });
  let resolveRoot!: (response: Response) => void;
  const initialRoot = new Promise<Response>((resolve) => {
    resolveRoot = resolve;
  });
  let resolveInitialTagBrowse!: (response: Response) => void;
  const initialTagBrowse = new Promise<Response>((resolve) => {
    resolveInitialTagBrowse = resolve;
  });
  const root = {
    id: 1,
    name: "",
    kind: "dir",
    size: 0,
    revision: 1,
    created_at: "2026-07-27T12:00:00Z",
    modified_at: "2026-07-27T12:00:00Z",
    path: "/",
  };
  const taxReport = {
    id: 3,
    parent_id: 2,
    name: "quarterly-tax-report.txt",
    kind: "file",
    current_version_id: "11111111-1111-4111-8111-111111111111",
    blob_hash: "a".repeat(64),
    size: 74,
    mime_type: "text/plain",
    revision: 3,
    created_at: "2026-07-27T12:00:00Z",
    modified_at: "2026-07-27T12:00:00Z",
  };
  const productReport = {
    ...taxReport,
    id: 4,
    name: "quarterly-product-report.txt",
    current_version_id: "22222222-2222-4222-8222-222222222222",
    blob_hash: "b".repeat(64),
  };
  const archiveDirectory = {
    id: 5,
    parent_id: 1,
    name: "Archive",
    kind: "dir",
    size: 0,
    revision: 1,
    created_at: "2026-07-27T12:00:00Z",
    modified_at: "2026-07-27T12:00:00Z",
    path: "/Archive",
  };
  const json = (value: unknown) =>
    new Response(JSON.stringify(value), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    });
  let tagCatalogReads = 0;
  let tagResolutionMode: "browse" | "renamed" | "missing" = "browse";
  let failNextTagBrowse = false;
  let renamedTagResolved = false;
  let missingTagResolved = false;
  let tagBrowseReads = 0;
  let unfilteredSearches = 0;
  let filteredSearches = 0;
  const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
    const url = String(input);
    if (url === "/api/v1/path?path=%2F") return initialRoot;
    if (url === "/api/v1/nodes/1/children?limit=1000&offset=0") {
      return json({ directory: root, items: [], total: 0, limit: 1000, offset: 0 });
    }
    if (url === "/api/v1/nodes/5/children?limit=1000&offset=0") {
      return json({
        directory: archiveDirectory,
        items: [],
        total: 0,
        limit: 1000,
        offset: 0,
      });
    }
    if (url === "/api/v1/tags?limit=1000&offset=0") {
      tagCatalogReads += 1;
      return json({
        items:
          tagCatalogReads === 1
            ? [
                {
                  id: "33333333-3333-4333-8333-333333333333",
                  name: "tax",
                  revision: 1,
                  assignment_count: 3,
                },
                {
                  id: "11111111-1111-4111-8111-111111111111",
                  name: "matter/acme/reviewed",
                  revision: 1,
                  assignment_count: 6,
                },
              ]
            : [
                {
                  id: "44444444-4444-4444-8444-444444444444",
                  name: "reviewed",
                  revision: 1,
                  assignment_count: 7,
                },
              ],
        total: tagCatalogReads === 1 ? 2 : 1001,
        limit: 1000,
        offset: 0,
      });
    }
    if (url === "/api/v1/tags/33333333-3333-4333-8333-333333333333") {
      if (tagResolutionMode === "missing") {
        missingTagResolved = true;
        return new Response(JSON.stringify({ status: 404, detail: "tag not found" }), {
          status: 404,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (tagResolutionMode === "renamed") {
        renamedTagResolved = true;
        return json({
          id: "33333333-3333-4333-8333-333333333333",
          name: "tax records",
          revision: 3,
          assignment_count: 3,
        });
      }
      return json({
        id: "33333333-3333-4333-8333-333333333333",
        name: "tax",
        revision: 1,
        assignment_count: 3,
      });
    }
    if (
      url ===
      "/api/v1/tags/33333333-3333-4333-8333-333333333333/nodes?limit=1000&offset=0&live_only=true"
    ) {
      tagBrowseReads += 1;
      if (tagBrowseReads === 1) return initialTagBrowse;
      if (failNextTagBrowse) {
        failNextTagBrowse = false;
        return new Response(
          JSON.stringify({ status: 503, detail: "tag catalog temporarily unavailable" }),
          {
            status: 503,
            headers: { "Content-Type": "application/json" },
          },
        );
      }
      return json({
        items: [{ node: taxReport, path: "/Reports/quarterly-tax-report.txt" }],
        total: 1,
        limit: 1000,
        offset: 0,
        omitted_trashed: 2,
      });
    }
    if (url === "/api/v1/search?q=quarterly&limit=1000") {
      unfilteredSearches += 1;
      if (unfilteredSearches === 1) return unfiltered;
      return json({
        hits: [
          {
            node: productReport,
            path: "/Reports/quarterly-product-report.txt",
            match: "name",
          },
        ],
        limit: 1000,
        truncated: false,
      });
    }
    if (
      url === "/api/v1/search?q=quarterly&limit=1000&tag_id=33333333-3333-4333-8333-333333333333"
    ) {
      filteredSearches += 1;
      return json({
        hits: [
          { node: taxReport, path: "/Reports/quarterly-tax-report.txt", match: "name" },
          { node: archiveDirectory, path: "/Archive", match: "name" },
        ],
        limit: 1000,
        truncated: false,
        tag_id: "33333333-3333-4333-8333-333333333333",
      });
    }
    if (url === "/api/v1/audit/status?node_id=3" || url === "/api/v1/audit/status?node_id=5") {
      return json({ enabled: false, scopes: [] });
    }
    if (
      url === "/api/v1/nodes/3/tags?limit=1000&offset=0" ||
      url === "/api/v1/nodes/5/tags?limit=1000&offset=0"
    ) {
      return json({ items: [], total: 0, limit: 1000, offset: 0 });
    }
    throw new Error(`unexpected request: ${url}`);
  });

  render(App);
  const input = await screen.findByRole("searchbox", { name: "Search documents" });
  const tagSelector = await screen.findByRole("combobox", {
    name: "Browse or filter by tag: All tags",
  });
  expect(tagSelector.hasAttribute("disabled")).toBe(true);
  resolveRoot(json(root));
  await screen.findByText("No documents yet");
  expect(tagSelector.hasAttribute("disabled")).toBe(false);

  await fireEvent.click(
    screen.getByRole("combobox", { name: "Browse or filter by tag: All tags" }),
  );
  expect(screen.getByText("matter/acme")).toBeTruthy();
  const groupedOption = screen.getByRole("option", {
    name: "matter/acme/reviewed (6)",
  });
  expect(groupedOption.textContent).not.toContain("matter/acme/reviewed");
  expect(groupedOption.querySelector<HTMLElement>("[data-tag-swatch]")?.style.backgroundColor).toBe(
    "rgb(188, 76, 0)",
  );
  await fireEvent.click(screen.getByRole("option", { name: "tax (3)" }));
  await fireEvent.click(screen.getByRole("combobox", { name: "Browse or filter by tag: tax" }));
  await fireEvent.click(screen.getByRole("option", { name: "All tags" }));
  await screen.findByText("No documents yet");
  resolveInitialTagBrowse(
    json({
      items: [{ node: taxReport, path: "/Reports/quarterly-tax-report.txt" }],
      total: 1,
      limit: 1000,
      offset: 0,
      omitted_trashed: 2,
    }),
  );
  await waitFor(() => expect(screen.queryByText("Documents tagged")).toBeNull());

  failNextTagBrowse = true;
  await fireEvent.click(
    screen.getByRole("combobox", { name: "Browse or filter by tag: All tags" }),
  );
  await fireEvent.click(screen.getByRole("option", { name: "tax (3)" }));
  expect(await screen.findByText("Can't load documents")).toBeTruthy();
  expect(screen.getByRole("combobox", { name: "Browse or filter by tag: All tags" })).toBeTruthy();

  await fireEvent.click(
    screen.getByRole("combobox", { name: "Browse or filter by tag: All tags" }),
  );
  await fireEvent.click(screen.getByRole("option", { name: "tax (3)" }));
  expect(await screen.findByText("Documents tagged")).toBeTruthy();
  expect(screen.getByText("tax", { selector: "strong" })).toBeTruthy();
  expect(screen.getByRole("cell", { name: "/Reports/quarterly-tax-report.txt" })).toBeTruthy();
  expect(screen.queryByText("superseded-tax-report.txt")).toBeNull();
  expect(screen.getByText(/1 shown · 2 trashed omitted/)).toBeTruthy();

  await fireEvent.click(screen.getByRole("combobox", { name: "Browse or filter by tag: tax" }));
  await fireEvent.click(screen.getByRole("option", { name: "All tags" }));
  await screen.findByText("No documents yet");

  await fireEvent.input(input, { target: { value: "quarterly" } });
  await fireEvent.submit(input.closest("form")!);
  await waitFor(() =>
    expect(fetchMock.mock.calls.some(([url]) => String(url).includes("q=quarterly"))).toBe(true),
  );

  await fireEvent.click(
    screen.getByRole("combobox", { name: "Browse or filter by tag: All tags" }),
  );
  await fireEvent.click(screen.getByRole("option", { name: "tax (3)" }));
  expect(
    await screen.findByRole("cell", { name: "/Reports/quarterly-tax-report.txt" }),
  ).toBeTruthy();

  resolveUnfiltered(
    json({
      hits: [
        {
          node: productReport,
          path: "/Reports/quarterly-product-report.txt",
          match: "name",
        },
      ],
      limit: 1000,
      truncated: false,
    }),
  );
  await waitFor(() =>
    expect(
      screen.queryByRole("cell", { name: "/Reports/quarterly-product-report.txt" }),
    ).toBeNull(),
  );

  tagResolutionMode = "renamed";
  await fireEvent.click(screen.getByRole("button", { name: "Refresh current view" }));
  await waitFor(() =>
    expect(fetchMock.mock.calls.map(([url]) => String(url))).toContain(
      "/api/v1/tags/33333333-3333-4333-8333-333333333333",
    ),
  );
  await waitFor(() =>
    expect(
      screen.getByRole("combobox", { name: /^Browse or filter/ }).getAttribute("aria-label"),
    ).toBe("Browse or filter: showing 1 of 1001 tags: tax records"),
  );
  expect(renamedTagResolved).toBe(true);
  expect(screen.getByText("2 results")).toBeTruthy();

  await fireEvent.dblClick(screen.getByRole("cell", { name: "/Archive" }));
  expect(await screen.findByText("Empty folder")).toBeTruthy();
  const searchCalls = fetchMock.mock.calls.filter(([url]) =>
    String(url).startsWith("/api/v1/search?"),
  ).length;
  await fireEvent.click(
    screen.getByRole("combobox", {
      name: "Browse or filter: showing 1 of 1001 tags: tax records",
    }),
  );
  await fireEvent.click(screen.getByRole("option", { name: "All tags" }));
  expect(screen.getByText("Current folder")).toBeTruthy();
  expect(
    fetchMock.mock.calls.filter(([url]) => String(url).startsWith("/api/v1/search?")),
  ).toHaveLength(searchCalls);

  const back = screen.getByRole("button", { name: "Back to previous directory" });
  expect(back.hasAttribute("disabled")).toBe(false);
  const filteredSearchesBeforeBack = filteredSearches;
  tagResolutionMode = "missing";
  await fireEvent.click(back);
  await waitFor(() => expect(filteredSearches).toBe(filteredSearchesBeforeBack + 1));
  await waitFor(() => expect(tagCatalogReads).toBe(3));
  expect(
    screen.getByRole("combobox", { name: /^Browse or filter/ }).getAttribute("aria-label"),
  ).toContain("tax records");
  await waitFor(() => expect(missingTagResolved).toBe(true));
  await waitFor(() => expect(unfilteredSearches).toBe(2));
  expect(
    await screen.findByRole("cell", { name: "/Reports/quarterly-product-report.txt" }),
  ).toBeTruthy();
  expect(screen.getByText("1 result")).toBeTruthy();
  expect(screen.queryByText("2 results")).toBeNull();
  expect(
    screen.getByRole("combobox", {
      name: "Browse or filter: showing 1 of 1001 tags: All tags",
    }),
  ).toBeTruthy();
});

it.each(["browse", "search"] as const)(
  "reconciles the active tag %s across failed and superseded refreshes",
  async (view) => {
    history.replaceState(null, "", "/#web_session=short-lived&web_upload_secret=proof");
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
      id: 1,
      name: "",
      kind: "dir",
      size: 0,
      revision: 1,
      created_at: "2026-07-28T12:00:00Z",
      modified_at: "2026-07-28T12:00:00Z",
      path: "/",
    };
    const report = {
      id: 3,
      parent_id: 1,
      name: "quarterly-tax-report.txt",
      kind: "file",
      current_version_id: "11111111-1111-4111-8111-111111111111",
      blob_hash: "a".repeat(64),
      size: 74,
      mime_type: "text/plain",
      revision: 3,
      created_at: "2026-07-28T12:00:00Z",
      modified_at: "2026-07-28T12:00:00Z",
      path: "/quarterly-tax-report.txt",
    };
    const tax = {
      id: "33333333-3333-4333-8333-333333333333",
      name: "tax",
      revision: 1,
      assignment_count: 1,
    };
    const reviewed = {
      id: "44444444-4444-4444-8444-444444444444",
      name: "matter/acme/reviewed",
      revision: 1,
      assignment_count: 1,
    };
    const json = (value: unknown) =>
      new Response(JSON.stringify(value), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    let resolveRemovalSearch!: (response: Response) => void;
    const delayedRemovalSearch = new Promise<Response>((resolve) => {
      resolveRemovalSearch = resolve;
    });
    let resolveAddSearch!: (response: Response) => void;
    const delayedAddSearch = new Promise<Response>((resolve) => {
      resolveAddSearch = resolve;
    });
    let resolvePreMutationRefresh!: (response: Response) => void;
    const delayedPreMutationRefresh = new Promise<Response>((resolve) => {
      resolvePreMutationRefresh = resolve;
    });
    let assigned = true;
    let reviewedAssigned = true;
    let reviewedDeletes = 0;
    let browseReads = 0;
    let searchReads = 0;
    let targetAuditReads = 0;
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === "/api/v1/path?path=%2F") return json(root);
      if (url === "/api/v1/nodes/1/children?limit=1000&offset=0") {
        return json({
          directory: root,
          items: [report],
          total: 1,
          limit: 1000,
          offset: 0,
        });
      }
      if (url === "/api/v1/tags?limit=1000&offset=0") {
        return json({
          items: [
            { ...tax, assignment_count: assigned ? 1 : 0 },
            { ...reviewed, assignment_count: reviewedAssigned ? 1 : 0 },
          ],
          total: 2,
          limit: 1000,
          offset: 0,
        });
      }
      if (
        url ===
        "/api/v1/tags/33333333-3333-4333-8333-333333333333/nodes?limit=1000&offset=0&live_only=true"
      ) {
        browseReads += 1;
        if (view === "browse" && browseReads === 2) {
          return delayedPreMutationRefresh;
        }
        if (view === "browse" && browseReads === 3) {
          return new Response(
            JSON.stringify({
              status: 503,
              detail: "tag view temporarily unavailable",
            }),
            {
              status: 503,
              headers: { "Content-Type": "application/problem+json" },
            },
          );
        }
        if (view === "browse" && browseReads === 4) {
          return new Response(
            JSON.stringify({
              status: 503,
              detail: "re-added tag view temporarily unavailable",
            }),
            {
              status: 503,
              headers: { "Content-Type": "application/problem+json" },
            },
          );
        }
        return json({
          items: assigned ? [{ node: report, path: report.path }] : [],
          total: assigned ? 1 : 0,
          limit: 1000,
          offset: 0,
          omitted_trashed: 0,
        });
      }
      if (
        url === "/api/v1/search?q=quarterly&limit=1000&tag_id=33333333-3333-4333-8333-333333333333"
      ) {
        searchReads += 1;
        if (view === "search" && searchReads === 2) {
          return delayedPreMutationRefresh;
        }
        if (view === "search" && searchReads === 3) {
          return delayedRemovalSearch;
        }
        if (view === "search" && searchReads === 4) {
          return delayedAddSearch;
        }
        return json({
          hits: assigned ? [{ node: report, path: report.path, match: "name" }] : [],
          limit: 1000,
          truncated: false,
          tag_id: tax.id,
        });
      }
      if (url === "/api/v1/audit/status?node_id=3") {
        targetAuditReads += 1;
        return json({ enabled: false, scopes: [] });
      }
      if (url === "/api/v1/nodes/3") return json(report);
      if (url === "/api/v1/nodes/3/tags?limit=1000&offset=0") {
        const items = [...(assigned ? [tax] : []), ...(reviewedAssigned ? [reviewed] : [])];
        return json({
          items,
          total: items.length,
          limit: 1000,
          offset: 0,
        });
      }
      if (
        url === "/api/v1/nodes/3/tags/33333333-3333-4333-8333-333333333333" &&
        init?.method === "DELETE"
      ) {
        assigned = false;
        return json({
          tag: { ...tax, revision: 2, assignment_count: 0 },
          node: {
            ...report,
            revision: 4,
            modified_at: "2026-07-28T12:01:00Z",
          },
          changed: true,
        });
      }
      if (
        url === "/api/v1/nodes/3/tags/44444444-4444-4444-8444-444444444444" &&
        init?.method === "DELETE"
      ) {
        reviewedAssigned = false;
        reviewedDeletes += 1;
        return json({
          tag: { ...reviewed, revision: 2, assignment_count: 0 },
          node: {
            ...report,
            revision: 6,
            modified_at: "2026-07-28T12:03:00Z",
          },
          changed: true,
        });
      }
      if (
        url === "/api/v1/nodes/3/tags/33333333-3333-4333-8333-333333333333" &&
        init?.method === "PUT"
      ) {
        assigned = true;
        return json({
          tag: { ...tax, revision: 3, assignment_count: 1 },
          node: {
            ...report,
            revision: 5,
            modified_at: "2026-07-28T12:02:00Z",
          },
          changed: true,
        });
      }
      throw new Error(`unexpected request: ${url}`);
    });

    render(App);
    await screen.findByRole("cell", { name: "quarterly-tax-report.txt" });
    await fireEvent.click(
      screen.getByRole("combobox", { name: "Browse or filter by tag: All tags" }),
    );
    await fireEvent.click(screen.getByRole("option", { name: "tax (1)" }));
    await screen.findByText("Documents tagged");

    if (view === "search") {
      const input = screen.getByRole("searchbox", { name: "Search documents" });
      await fireEvent.input(input, { target: { value: "quarterly" } });
      await fireEvent.submit(input.closest("form")!);
      await screen.findByText("Search results");
    }

    await screen.findByRole("group", { name: "Assigned tags" });
    const reviewedName = screen.getByText("matter/acme/reviewed");
    const reviewedLabel = reviewedName.parentElement as HTMLElement;
    const reviewedVisual = reviewedLabel.querySelector<HTMLElement>("[aria-hidden='true']");
    expect(reviewedVisual?.textContent).toBe("reviewed");
    expect((reviewedVisual?.firstElementChild as HTMLElement).style.backgroundColor).toBe(
      "rgb(130, 80, 223)",
    );
    await fireEvent.click(screen.getByRole("button", { name: "Refresh current view" }));
    const manage = screen.getByRole("button", { name: "Manage" });
    expect(manage.hasAttribute("disabled")).toBe(true);
    expect(screen.queryByRole("dialog", { name: /Manage tags/ })).toBeNull();
    resolvePreMutationRefresh(
      view === "search"
        ? json({
            hits: [{ node: report, path: report.path, match: "name" }],
            limit: 1000,
            truncated: false,
            tag_id: tax.id,
          })
        : json({
            items: [{ node: report, path: report.path }],
            total: 1,
            limit: 1000,
            offset: 0,
            omitted_trashed: 0,
          }),
    );
    await waitFor(() => expect(manage.hasAttribute("disabled")).toBe(false));
    await fireEvent.click(screen.getByRole("button", { name: "Manage" }));
    const dialog = await screen.findByRole("dialog", {
      name: "Manage tags for quarterly-tax-report.txt",
    });
    const auditReadsBeforeRemoval = targetAuditReads;
    await fireEvent.click(within(dialog).getByRole("button", { name: "Remove tag tax" }));

    await waitFor(() =>
      expect(screen.queryByRole("cell", { name: "/quarterly-tax-report.txt" })).toBeNull(),
    );

    if (view === "browse") {
      expect(await screen.findByText("Can't load documents")).toBeTruthy();
      expect(browseReads).toBe(3);
      expect(targetAuditReads).toBe(auditReadsBeforeRemoval);
      const tagToAssign = screen.getByRole("combobox", {
        name: "Tag to assign",
      });
      await fireEvent.input(tagToAssign, { target: { value: "tax" } });
      await fireEvent.click(screen.getByRole("option", { name: "tax (0)" }));
      expect(await screen.findByRole("cell", { name: "/quarterly-tax-report.txt" })).toBeTruthy();
      expect(await screen.findByText("1 shown")).toBeTruthy();
      expect(await screen.findByText("re-added tag view temporarily unavailable")).toBeTruthy();
      expect(browseReads).toBe(4);
      return;
    }

    await waitFor(() => expect(searchReads).toBe(3));
    await waitFor(() =>
      expect(within(dialog).queryByRole("button", { name: "Remove tag tax" })).toBeNull(),
    );
    resolveRemovalSearch(
      json({
        hits: [],
        limit: 1000,
        truncated: false,
        tag_id: tax.id,
      }),
    );
    const tagToAssign = screen.getByRole("combobox", {
      name: "Tag to assign",
    });
    await waitFor(() => expect(tagToAssign.hasAttribute("disabled")).toBe(false));
    await fireEvent.input(tagToAssign, { target: { value: "tax" } });
    await fireEvent.click(screen.getByRole("option", { name: "tax (0)" }));
    await waitFor(() => expect(searchReads).toBe(4));
    const removeReviewed = within(dialog).getByRole("button", {
      name: "Remove tag matter/acme/reviewed",
    });
    expect(removeReviewed.hasAttribute("disabled")).toBe(true);
    await fireEvent.click(removeReviewed);
    expect(reviewedDeletes).toBe(0);

    resolveAddSearch(
      json({
        hits: [{ node: { ...report, revision: 5 }, path: report.path, match: "name" }],
        limit: 1000,
        truncated: false,
        tag_id: tax.id,
      }),
    );
    await waitFor(() => expect(removeReviewed.hasAttribute("disabled")).toBe(false));
    await fireEvent.click(removeReviewed);
    await waitFor(() => expect(reviewedDeletes).toBe(1));
    expect(await screen.findByRole("cell", { name: "/quarterly-tax-report.txt" })).toBeTruthy();
  },
);

it("trashes a nested child in one click and brings it back with Undo", async () => {
  history.replaceState(null, "", "/#web_session=short-lived&web_upload_secret=proof");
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
    id: 1,
    name: "",
    kind: "dir",
    size: 0,
    revision: 1,
    created_at: "2026-07-28T12:00:00Z",
    modified_at: "2026-07-28T12:00:00Z",
    path: "/",
  };
  const reports = {
    id: 2,
    parent_id: 1,
    name: "Reports",
    kind: "dir",
    size: 0,
    revision: 1,
    created_at: "2026-07-28T12:00:00Z",
    modified_at: "2026-07-28T12:00:00Z",
    path: "/Reports",
  };
  const quarterlyReport = {
    id: 3,
    parent_id: 2,
    name: "quarterly-report.txt",
    kind: "file",
    current_version_id: "11111111-1111-4111-8111-111111111111",
    blob_hash: "a".repeat(64),
    size: 74,
    mime_type: "text/plain",
    revision: 1,
    created_at: "2026-07-28T12:00:00Z",
    modified_at: "2026-07-28T12:00:00Z",
    path: "/Reports/quarterly-report.txt",
  };
  const json = (value: unknown) =>
    new Response(JSON.stringify(value), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    });
  let trashed = false;
  let finishTrash!: () => void;
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const url = String(input);
    if (url === "/api/v1/path?path=%2F") return json(root);
    if (url === "/api/v1/nodes/1/children?limit=1000&offset=0") {
      return json({ directory: root, items: [reports], total: 1, limit: 1000, offset: 0 });
    }
    if (url === "/api/v1/nodes/2/children?limit=1000&offset=0") {
      return json({
        directory: reports,
        items: trashed ? [] : [quarterlyReport],
        total: trashed ? 0 : 1,
        limit: 1000,
        offset: 0,
      });
    }
    if (url === "/api/v1/tags?limit=1000&offset=0") {
      return json({ items: [], total: 0, limit: 1000, offset: 0 });
    }
    if (url === "/api/v1/audit/status?node_id=3") {
      return json({ enabled: false, scopes: [] });
    }
    if (url === "/api/v1/nodes/3") return json(quarterlyReport);
    if (url === "/api/v1/nodes/3/tags?limit=1000&offset=0") {
      return json({ items: [], total: 0, limit: 1000, offset: 0 });
    }
    if (url === "/api/v1/nodes/3/trash" && init?.method === "POST") {
      await new Promise<void>((resolve) => {
        finishTrash = resolve;
      });
      trashed = true;
      return json({
        ...quarterlyReport,
        revision: 2,
        trashed_at: "2026-07-28T12:01:00Z",
      });
    }
    if (url === "/api/v1/nodes/3/restore" && init?.method === "POST") {
      trashed = false;
      return json({ ...quarterlyReport, revision: 3 });
    }
    throw new Error(`unexpected request: ${url}`);
  });

  render(App);
  await fireEvent.dblClick(await screen.findByRole("cell", { name: "Reports" }));
  await screen.findByRole("cell", { name: "quarterly-report.txt" });

  await fireEvent.click(screen.getByRole("button", { name: "Move to trash" }));

  try {
    expect(
      (screen.getByRole("button", { name: "Move to trash" }) as HTMLButtonElement).disabled,
    ).toBe(true);
  } finally {
    finishTrash();
  }
  expect(screen.queryByRole("dialog")).toBeNull();
  const notice = await screen.findByText("Moved “quarterly-report.txt” to trash");
  expect(notice).toBeTruthy();
  await waitFor(() =>
    expect(screen.queryByRole("cell", { name: "quarterly-report.txt" })).toBeNull(),
  );
  expect(screen.getByRole("navigation", { name: "Folder path" }).textContent).toContain("Reports");

  await fireEvent.click(screen.getByRole("button", { name: "Undo" }));
  expect(await screen.findByRole("cell", { name: "quarterly-report.txt" })).toBeTruthy();
  expect(screen.queryByText("Moved “quarterly-report.txt” to trash")).toBeNull();
});

it.each(["/Reports", "/Work/Reports/Quarterly"])(
  "returns to the live parent after trashing the searched folder from %s",
  async (viewedPath) => {
    clearToasts();
    prepareSelectionApp();
    const root = selectionNode(1, "", "dir", undefined);
    const work = selectionNode(4, "Work", "dir", 1);
    const reports = {
      ...selectionNode(2, "Reports", "dir", viewedPath === "/Reports" ? 1 : 4),
      path: viewedPath === "/Reports" ? "/Reports" : "/Work/Reports",
    };
    const quarterly = {
      ...selectionNode(5, "Quarterly", "dir", 2),
      path: `${reports.path}/Quarterly`,
    };
    const parent = viewedPath === "/Reports" ? root : work;
    let trashed = false;
    const staleReads = vi.fn();
    const json = (value: unknown, status = 200) => Response.json(value, { status });
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = String(input);
      if (url.startsWith("/api/v1/path?")) {
        const path = new URL(url, "http://example.com").searchParams.get("path");
        if (path === "/Work") return json(work);
        if (path === "/") return json(root);
        throw new Error(`unexpected path: ${path}`);
      }
      const children = url.match(/^\/api\/v1\/nodes\/(\d+)\/children\?/);
      if (children) {
        const id = Number(children[1]);
        if (trashed && (id === 2 || id === 5)) {
          staleReads(id);
          return json({ detail: "This directory was moved to trash or removed." }, 404);
        }
        const directory = [root, work, reports, quarterly].find((node) => node.id === id)!;
        const items = trashed
          ? id === 1 && parent.id === 4
            ? [work]
            : []
          : id === 1
            ? [parent.id === 1 ? reports : work]
            : id === 4
              ? [reports]
              : id === 2
                ? [quarterly]
                : [];
        return json({ directory, items, total: items.length, limit: 1000, offset: 0 });
      }
      if (url.startsWith("/api/v1/search?")) {
        return json({
          hits: trashed ? [] : [{ node: reports, path: reports.path, match: "name" }],
          limit: 1000,
          truncated: false,
        });
      }
      if (url === "/api/v1/nodes/2/trash" && init?.method === "POST") {
        trashed = true;
        return json({ ...reports, revision: 2, trashed_at: "2026-09-09T12:00:00Z" });
      }
      if (url === "/api/v1/tags?limit=1000&offset=0") {
        return json({ items: [], total: 0, limit: 1000, offset: 0 });
      }
      if (url === "/api/v1/audit/status?node_id=2") return json({ enabled: false, scopes: [] });
      if (url === "/api/v1/nodes/2/tags?limit=1000&offset=0") {
        return json({ items: [], total: 0, limit: 1000, offset: 0 });
      }
      throw new Error(`unexpected request: ${url}`);
    });
    render(App);
    if (parent.id === 4)
      await fireEvent.dblClick(await screen.findByRole("cell", { name: "Work" }));
    await fireEvent.dblClick(await screen.findByRole("cell", { name: "Reports" }));
    await screen.findByRole("cell", { name: "Quarterly" });
    if (viewedPath.endsWith("/Quarterly")) {
      await fireEvent.dblClick(screen.getByRole("cell", { name: "Quarterly" }));
      await waitFor(() =>
        expect(screen.getByRole("navigation", { name: "Folder path" }).textContent).toContain(
          "Quarterly",
        ),
      );
    }
    const search = screen.getByRole("searchbox", { name: "Search documents" });
    await fireEvent.input(search, { target: { value: "Reports" } });
    await fireEvent.submit(search.closest("form")!);
    await fireEvent.click(await screen.findByRole("cell", { name: reports.path }));
    await fireEvent.click(screen.getByRole("button", { name: "Document actions" }));
    await fireEvent.click(await screen.findByRole("menuitem", { name: "Move to trash" }));
    await screen.findByText("Moved “Reports” to trash");
    const clear = screen.queryByRole("button", { name: "Clear search" });
    if (clear) await fireEvent.click(clear);
    await waitFor(() => expect(screen.queryByRole("status", { name: "Loading vault" })).toBeNull());
    expect(staleReads).not.toHaveBeenCalled();
    await waitFor(() =>
      expect(screen.getByRole("navigation", { name: "Folder path" }).textContent).not.toContain(
        "Reports",
      ),
    );
    expect(
      screen.queryByText(
        /This folder was moved or removed|This directory was moved to trash or removed/,
      ),
    ).toBeNull();
    await waitFor(() =>
      expect(screen.getByRole("navigation", { name: "Folder path" }).textContent).toContain(
        parent.id === 4 ? "Work" : "All files",
      ),
    );
    expect(screen.getByRole("button", { name: "Undo" })).toBeTruthy();
  },
);

it("keeps the document listed and shows the reason when trashing fails", async () => {
  history.replaceState(null, "", "/#web_session=short-lived&web_upload_secret=proof");
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  const root = {
    id: 1,
    name: "",
    kind: "dir",
    size: 0,
    revision: 1,
    created_at: "2026-07-28T12:00:00Z",
    modified_at: "2026-07-28T12:00:00Z",
    path: "/",
  };
  const report = {
    id: 3,
    parent_id: 1,
    name: "report.txt",
    kind: "file",
    current_version_id: "11111111-1111-4111-8111-111111111111",
    blob_hash: "a".repeat(64),
    size: 74,
    mime_type: "text/plain",
    revision: 1,
    created_at: "2026-07-28T12:00:00Z",
    modified_at: "2026-07-28T12:00:00Z",
    path: "/report.txt",
  };
  const json = (value: unknown, status = 200) =>
    new Response(JSON.stringify(value), {
      status,
      headers: { "Content-Type": status === 200 ? "application/json" : "application/problem+json" },
    });
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const url = String(input);
    if (url === "/api/v1/path?path=%2F") return json(root);
    if (url === "/api/v1/nodes/1/children?limit=1000&offset=0") {
      return json({ directory: root, items: [report], total: 1, limit: 1000, offset: 0 });
    }
    if (url === "/api/v1/nodes/3/trash" && init?.method === "POST") {
      return json({ status: 403, detail: "audit protection forbids trashing" }, 403);
    }
    if (url === "/api/v1/nodes/3") return json(report);
    if (url === "/api/v1/audit/status?node_id=3") return json({ enabled: false, scopes: [] });
    return json({ items: [], total: 0, limit: 1000, offset: 0 });
  });

  render(App);
  await fireEvent.click(await screen.findByRole("cell", { name: "report.txt" }));
  await fireEvent.click(screen.getByRole("button", { name: "Move to trash" }));

  expect((await screen.findByRole("alert")).textContent).toContain(
    "audit protection forbids trashing",
  );
  expect(screen.getByRole("cell", { name: "report.txt" })).toBeTruthy();
});

function selectionNode(
  id: number,
  name: string,
  kind: "dir" | "file",
  parentID: number | undefined,
  revision = 1,
) {
  return {
    id,
    parent_id: parentID,
    name,
    kind,
    size: kind === "file" ? id * 10 : 0,
    mime_type: kind === "file" ? "text/plain" : undefined,
    current_version_id:
      kind === "file" ? `${String(id).padStart(8, "0")}-1111-4111-8111-111111111111` : undefined,
    blob_hash: kind === "file" ? id.toString(16).repeat(64).slice(0, 64) : undefined,
    revision,
    created_at: "2026-09-09T00:00:00Z",
    modified_at: "2026-09-09T00:00:00Z",
    path: kind === "dir" ? (id === 1 ? "/" : `/${name}`) : undefined,
  };
}

const listingURL = (input: Parameters<typeof fetch>[0]) =>
  String(input).replace(/(\/children\?limit=\d+&offset=0)&sort=.*$/, "$1");

function installSelectionBackend(rootHasFiles = true) {
  const root = selectionNode(1, "", "dir", undefined);
  const reports = selectionNode(2, "Reports", "dir", 1);
  const rootFile = selectionNode(3, "readme.txt", "file", 1);
  const alpha = selectionNode(10, "alpha.txt", "file", 2);
  const beta = selectionNode(11, "beta.txt", "file", 2);
  const gamma = selectionNode(12, "gamma.txt", "file", 2);
  const tax = {
    id: "33333333-3333-4333-8333-333333333333",
    name: "tax",
    revision: 1,
    assignment_count: 3,
  };
  let reportsReads = 0;
  const json = (value: unknown, status = 200) =>
    new Response(JSON.stringify(value), {
      status,
      headers: { "Content-Type": "application/json" },
    });
  const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const url = listingURL(input);
    if (url === "/api/v1/path?path=%2F") return json(root);
    if (url === "/api/v1/nodes/1/children?limit=1000&offset=0") {
      return json({
        directory: root,
        items: rootHasFiles ? [reports, rootFile] : [reports],
        total: rootHasFiles ? 2 : 1,
        limit: 1000,
        offset: 0,
      });
    }
    if (url === "/api/v1/nodes/2/children?limit=1000&offset=0") {
      reportsReads += 1;
      return json({
        directory: reports,
        items: reportsReads === 1 ? [alpha, beta, gamma] : [{ ...alpha, revision: 7 }, gamma],
        total: reportsReads === 1 ? 3 : 2,
        limit: 1000,
        offset: 0,
      });
    }
    if (url === "/api/v1/tags?limit=1000&offset=0") {
      return json({ items: [tax], total: 1, limit: 1000, offset: 0 });
    }
    if (url === `/api/v1/tags/${tax.id}` && init?.method === "PATCH") {
      return json({ ...tax, name: "taxes", revision: 2 });
    }
    if (url.startsWith("/api/v1/audit/status?node_id=")) {
      return json({ enabled: false, scopes: [] });
    }
    if (/^\/api\/v1\/nodes\/\d+\/tags\?limit=1000&offset=0$/.test(url)) {
      return json({ items: [], total: 0, limit: 1000, offset: 0 });
    }
    if (url === `/api/v1/tags/${tax.id}/nodes?limit=1000&offset=0&live_only=true`) {
      return json({
        items: [alpha, reports, rootFile].map((node) => ({
          node,
          path: node.path ?? (node.parent_id === 1 ? `/${node.name}` : `/Reports/${node.name}`),
        })),
        total: 3,
        limit: 1000,
        offset: 0,
      });
    }
    if (url.startsWith("/api/v1/search?")) {
      const requestedTag = new URL(`https://docbank.local${url}`).searchParams.get("tag_id");
      return json({
        hits: [
          {
            node: { ...alpha, revision: requestedTag ? 9 : 8 },
            path: "/Reports/alpha.txt",
            match: "name",
          },
        ],
        limit: 1000,
        truncated: false,
        tag_id: requestedTag ?? undefined,
      });
    }
    if (
      new URL(url, window.location.href).pathname === "/api/daemon/web-session" &&
      init?.method === "DELETE"
    ) {
      return new Response(null, { status: 204 });
    }
    throw new Error(`unexpected request: ${url}`);
  });
  return { fetchMock, getReportsReads: () => reportsReads };
}

function prepareSelectionApp(): void {
  history.replaceState(null, "", "/#web_session=short-lived&web_upload_secret=proof");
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
}

it("opens an export for the exact page selection without mutation revisions or unselected folders", async () => {
  prepareSelectionApp();
  const { fetchMock } = installSelectionBackend();
  const original = fetchMock.getMockImplementation()!;
  let exported: unknown;
  fetchMock.mockImplementation(async (input, init) => {
    if (String(input) === "/api/v1/exports/sources") {
      exported = JSON.parse(String(init?.body));
      return new Response(
        JSON.stringify({ detail: "Synthetic boundary stop", code: "export_role_unavailable" }),
        { status: 422, headers: { "Content-Type": "application/problem+json" } },
      );
    }
    return original(input, init);
  });
  render(App);
  await fireEvent.click(await screen.findByRole("checkbox", { name: "Select readme.txt" }));
  await fireEvent.click(screen.getByRole("button", { name: "Export selection" }));
  const drawer = await screen.findByRole("dialog", { name: "Verified export" });
  await fireEvent.click(within(drawer).getByRole("button", { name: "Download ZIP" }));
  await within(drawer).findByText("Synthetic boundary stop");
  expect(exported).toEqual({
    operation_id: expect.any(String),
    kind: "explicit",
    members: [
      {
        node_id: 3,
        version_id: "00000003-1111-4111-8111-111111111111",
        sha256: "3".repeat(64),
        size: 30,
      },
    ],
  });
  await fireEvent.click(within(drawer).getByRole("button", { name: "Close export" }));
  expect(screen.getByText("1 selected on this page")).toBeTruthy();
});

it("switches panels while retaining the admitted export and its selected source", async () => {
  prepareSelectionApp();
  const { fetchMock } = installSelectionBackend();
  const original = fetchMock.getMockImplementation()!;
  const { exportMemberHash } = await import("./exports.js");
  const hash = "a".repeat(64),
    future = "2099-01-01T00:00:00Z";
  const memberHash = await exportMemberHash([
    {
      node_id: 3,
      version_id: "00000003-1111-4111-8111-111111111111",
      sha256: "3".repeat(64),
      size: 30,
    },
  ]);
  let source: import("./exports.js").ExportSource;
  let plan: import("./exports.js").ExportPlan;
  let job: import("./exports.js").ExportJob;
  let starts = 0;
  const json = (value: unknown) =>
    new Response(JSON.stringify(value), { headers: { "Content-Type": "application/json" } });
  fetchMock.mockImplementation(async (input, init) => {
    const path = String(input),
      body = init?.body ? JSON.parse(String(init.body)) : undefined;
    if (path === "/api/daemon/jobs") return json({ items: [] });
    if (path === "/api/v1/exports/sources") {
      source = {
        id: body.operation_id,
        request_sha256: hash,
        kind: "explicit",
        state: "sealed",
        member_hash: memberHash,
        total: 1,
        source_bytes: 30,
        created_at: "2026-01-01T00:00:00Z",
        expires_at: future,
      };
      return json(source);
    }
    if (path === "/api/v1/exports/plans") {
      plan = {
        format: "docbank-bundle-v1",
        id: body.operation_id,
        vault_id: "11111111-1111-4111-8111-111111111111",
        toolchain: "go1.27",
        source,
        roles: body.roles,
        fingerprint: hash,
        total: 1,
        role_entries: 1,
        role_bytes: 30,
        metadata_bytes: 100,
        created_at: source.created_at,
        expires_at: future,
      };
      return json(plan);
    }
    if (path === `/api/v1/exports/plans/${plan?.id}/preview`)
      return json({
        plan_id: plan.id,
        fingerprint: hash,
        member_hash: memberHash,
        total: 1,
        roles: [
          { role: "original", available_members: 1, unavailable_members: 0, files: 1, bytes: 30 },
        ],
      });
    if (path === "/api/v1/exports/jobs") {
      starts++;
      job = {
        id: body.operation_id,
        plan_id: plan.id,
        fingerprint: hash,
        state: "queued",
        sequence: 1,
        completed_roles: 0,
        completed_bytes: 0,
        attempt: 0,
        created_at: source.created_at,
        deadline: future,
        expires_at: future,
      };
      return json(job);
    }
    if (path.startsWith(`/api/v1/exports/jobs/${job?.id}/events`))
      return new Response("", { headers: { "Content-Type": "application/x-ndjson" } });
    if (path === `/api/v1/exports/jobs/${job?.id}`) {
      return json(job);
    }
    return original(input, init);
  });
  render(App);
  await fireEvent.click(await screen.findByRole("checkbox", { name: "Select readme.txt" }));
  await fireEvent.click(screen.getByRole("button", { name: "Export selection" }));
  await fireEvent.click(await screen.findByRole("button", { name: "Download ZIP" }));
  await screen.findByRole("region", { name: "Export job" });
  await screen.findByText("Disconnected");
  await fireEvent.click(screen.getByRole("button", { name: "System" }));
  await fireEvent.click(screen.getByRole("tab", { name: "Running now" }));
  const jobs = await screen.findByRole("dialog", { name: "System" });
  expect(screen.queryByRole("dialog", { name: "Verified export" })).toBeNull();
  await fireEvent.click(within(jobs).getByRole("button", { name: "Close System" }));
  await fireEvent.click(screen.getByRole("checkbox", { name: "Select readme.txt" }));
  job = { ...job!, state: "canceled", sequence: 2 };
  await fireEvent.click(screen.getByRole("button", { name: "Export" }));
  await fireEvent.click(screen.getByRole("menuitem", { name: "Download files…" }));
  const reopened = await screen.findByRole("dialog", { name: "Verified export" });
  expect(within(reopened).getByText("Selected documents on this page")).toBeTruthy();
  expect(within(reopened).getByRole("region", { name: "Export job" })).toBeTruthy();
  expect(starts).toBe(1);
  await fireEvent.click(screen.getByRole("button", { name: "Lock web session" }));
  await screen.findByText("Open your Docbank");
  expect(screen.queryByRole("dialog", { name: "Verified export" })).toBeNull();
});

it("opens bounded tag assignment for the exact page selection", async () => {
  prepareSelectionApp();
  installSelectionBackend();
  render(App);
  await fireEvent.click(await screen.findByRole("checkbox", { name: "Select readme.txt" }));
  await fireEvent.click(screen.getByRole("button", { name: "Tag selected…" }));
  const dialog = await screen.findByRole("dialog", { name: "Tag selected documents" });
  expect(within(dialog).getByText("Adds a tag to 1 document.")).toBeTruthy();
  expect(
    (within(dialog).getByRole("button", { name: "Apply" }) as HTMLButtonElement).disabled,
  ).toBe(true);
  await fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
  expect(screen.queryByRole("dialog", { name: "Tag selected documents" })).toBeNull();
});

it("keeps the inspected source after batch tagging when the folder refresh fails", async () => {
  prepareSelectionApp();
  const { fetchMock } = installSelectionBackend();
  const backend = fetchMock.getMockImplementation()!;
  const tag = {
    id: "33333333-3333-4333-8333-333333333333",
    name: "tax",
    revision: 2,
    assignment_count: 4,
  };
  let changed = false;
  const json = (value: unknown, status = 200) =>
    new Response(JSON.stringify(value), {
      status,
      headers: { "Content-Type": "application/json" },
    });
  fetchMock.mockImplementation(async (input, init) => {
    const url = String(input);
    if (url === "/api/v1/nodes/3")
      return json(selectionNode(3, "readme.txt", "file", 1, changed ? 2 : 1));
    if (url === "/api/v1/nodes/3/tags?limit=1000&offset=0") {
      return json({ items: changed ? [tag] : [], total: changed ? 1 : 0, limit: 1000, offset: 0 });
    }
    if (changed && url === "/api/v1/nodes/1/children?limit=1000&offset=0") {
      return json({ detail: "Folder refresh unavailable" }, 503);
    }
    if (url === "/api/v1/batch/tags/preview") {
      return json({
        tag_id: tag.id,
        tag_revision: changed ? 2 : 1,
        nodes: [{ node_id: 3, revision: changed ? 2 : 1, assigned: changed }],
      });
    }
    if (url === "/api/v1/batch/tags") {
      const request = JSON.parse(String(init?.body));
      changed = true;
      return json({
        version: 1,
        operation_id: request.operation_id,
        request_digest: await batchTagRequestDigest(request),
        tag_id: tag.id,
        assign: true,
        tag_revision: 2,
        assignment_count: 4,
        completed_at: "2026-09-16T12:00:00.000000000Z",
        nodes: [{ node_id: 3, expected_revision: 1, revision: 2, changed: true }],
      });
    }
    return backend(input, init);
  });
  render(App);
  await fireEvent.click(await screen.findByRole("cell", { name: "readme.txt" }));
  await screen.findByRole("region", { name: "Verified content of readme.txt" });
  await fireEvent.click(screen.getByRole("checkbox", { name: "Select readme.txt" }));
  await fireEvent.click(screen.getByRole("button", { name: "Tag selected…" }));
  await fireEvent.input(screen.getByRole("combobox", { name: "Tag" }), {
    target: { value: "tax" },
  });
  await fireEvent.click(screen.getByRole("option", { name: /^tax \(\d+\)$/ }));
  await fireEvent.click(await screen.findByRole("button", { name: "Apply" }));

  await screen.findByText("Folder refresh unavailable");
  await waitFor(() =>
    expect(screen.getByRole("group", { name: "Assigned tags" }).textContent).toContain("tax"),
  );
  expect(screen.getByRole("region", { name: "Verified content of readme.txt" })).toBeTruthy();
});

it("refreshes inspected tags after closing an uncertain selection change", async () => {
  prepareSelectionApp();
  const { fetchMock } = installSelectionBackend();
  const backend = fetchMock.getMockImplementation()!;
  const tag = {
    id: "33333333-3333-4333-8333-333333333333",
    name: "tax",
    revision: 2,
    assignment_count: 4,
  };
  let changed = false;
  let inspectorFailed = false;
  const json = (value: unknown) => Response.json(value);
  fetchMock.mockImplementation(async (input, init) => {
    const url = String(input);
    if (url === `/api/v1/tags/${tag.id}`) return json(tag);
    if (url === "/api/v1/nodes/3")
      return json(selectionNode(3, "readme.txt", "file", 1, changed ? 2 : 1));
    if (url === "/api/v1/nodes/3/tags?limit=1000&offset=0") {
      if (!inspectorFailed) {
        inspectorFailed = true;
        return Response.json({ detail: "Inspector unavailable" }, { status: 503 });
      }
      return json({ items: changed ? [tag] : [], total: changed ? 1 : 0, limit: 1000, offset: 0 });
    }
    if (changed && url.includes("/children?"))
      return Response.json({ detail: "Folder unavailable" }, { status: 503 });
    if (url === "/api/v1/batch/tags") return new Response("unavailable", { status: 503 });
    return backend(input, init);
  });
  render(App);
  await fireEvent.click(await screen.findByRole("cell", { name: "readme.txt" }));
  await screen.findByRole("region", { name: "Verified content of readme.txt" });
  await screen.findByText("Inspector unavailable");
  await fireEvent.click(screen.getByRole("checkbox", { name: "Select readme.txt" }));
  await fireEvent.click(screen.getByRole("button", { name: "Tag selected…" }));
  await fireEvent.input(screen.getByRole("combobox", { name: "Tag" }), {
    target: { value: "tax" },
  });
  await fireEvent.click(screen.getByRole("option", { name: /^tax \(\d+\)$/ }));
  await fireEvent.click(screen.getByRole("button", { name: "Apply" }));
  await screen.findByRole("button", { name: "Check tag results" });
  changed = true;
  await fireEvent.click(screen.getByRole("button", { name: "Close" }));
  await waitFor(() => expect(screen.queryByText("Inspector unavailable")).toBeNull());
  await waitFor(() =>
    expect(document.querySelector('[aria-label="Assigned tags"]')?.textContent).toContain("tax"),
  );
});

it("uses refreshed live metadata for the selected row and tag actions", async () => {
  prepareSelectionApp();
  const { fetchMock } = installSelectionBackend();
  const backend = fetchMock.getMockImplementation()!;
  const current = { ...selectionNode(3, "renamed.txt", "file", 1, 2), path: "/renamed.txt" };
  const tag = {
    id: "33333333-3333-4333-8333-333333333333",
    name: "tax",
    revision: 1,
    assignment_count: 1,
  };
  const json = (value: unknown) =>
    new Response(JSON.stringify(value), { headers: { "Content-Type": "application/json" } });
  const revisions: (string | null)[] = [];
  fetchMock.mockImplementation(async (input, init) => {
    const url = String(input);
    if (url === "/api/v1/nodes/3") return json(current);
    if (url === "/api/v1/nodes/3/tags?limit=1000&offset=0") {
      return json({ items: [tag], total: 1, limit: 1000, offset: 0 });
    }
    if (url === `/api/v1/nodes/3/tags/${tag.id}` && init?.method === "DELETE") {
      revisions.push(new Headers(init.headers).get("If-Match"));
      return json({
        node: { ...current, revision: 3 },
        tag: { ...tag, revision: 2, assignment_count: 0 },
        changed: true,
      });
    }
    return backend(input, init);
  });
  render(App);
  await fireEvent.click(await screen.findByRole("cell", { name: "readme.txt" }));
  await screen.findByRole("cell", { name: "renamed.txt" });
  expect(screen.getByText("/renamed.txt")).toBeTruthy();
  await fireEvent.click(screen.getByRole("button", { name: "Manage" }));
  const dialog = await screen.findByRole("dialog", { name: "Manage tags for renamed.txt" });
  await fireEvent.click(await within(dialog).findByRole("button", { name: "Remove tag tax" }));
  await screen.findByText("No tags assigned.");
  expect(revisions).toEqual(["2"]);
});

it.each(["before", "during"])(
  "blocks document actions when content changes %s live metadata loading until the view is refreshed",
  async (timing) => {
    prepareSelectionApp();
    const { fetchMock } = installSelectionBackend();
    const backend = fetchMock.getMockImplementation()!;
    const original = selectionNode(3, "readme.txt", "file", 1);
    const bytes = new TextEncoder().encode("synthetic replacement edition");
    const replacement = {
      ...original,
      revision: 2,
      size: bytes.length,
      current_version_id: "44444444-4444-4444-8444-444444444444",
      blob_hash: createHash("sha256").update(bytes).digest("hex"),
    };
    let folderReads = 0;
    let liveRevision = replacement.revision;
    const requests: { revision: number; version_id: string }[] = [];
    const json = (value: unknown, status = 200) =>
      new Response(JSON.stringify(value), {
        status,
        headers: { "Content-Type": "application/json" },
      });
    fetchMock.mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === "/api/v1/nodes/1/children?limit=1000&offset=0") {
        return json({
          directory: selectionNode(1, "", "dir", undefined),
          items: [++folderReads === 1 ? original : replacement],
          total: 1,
          limit: 1000,
          offset: 0,
        });
      }
      if (url === "/api/v1/nodes/3")
        return json({
          ...replacement,
          revision:
            timing === "during" && folderReads === 1 ? liveRevision++ : replacement.revision,
        });
      if (url === "/api/daemon/web-download") {
        const request = JSON.parse(String(init?.body));
        requests.push(request);
        if (
          request.revision !== replacement.revision ||
          request.version_id !== replacement.current_version_id
        ) {
          return json(
            { detail: "The selected document changed; refresh it before downloading" },
            409,
          );
        }
        return new Response(
          `${JSON.stringify({
            phase: "ready",
            received: replacement.size,
            total: replacement.size,
            url: "/api/daemon/web-download/file?ticket=replacement",
            name: replacement.name,
            version_id: replacement.current_version_id,
            blob_hash: replacement.blob_hash,
          })}\n`,
        );
      }
      if (url === "/api/daemon/web-download/file?ticket=replacement") {
        return new Response(bytes, {
          headers: {
            "Content-Type": "text/plain",
            "Content-Length": String(bytes.length),
            "Content-Digest": `sha-256=:${createHash("sha256").update(bytes).digest("base64")}:`,
            "X-Docbank-Content-Version": replacement.current_version_id,
            "X-Docbank-Blob-Hash": replacement.blob_hash,
            "X-Docbank-Blob-Size": String(bytes.length),
          },
        });
      }
      return backend(input, init);
    });
    render(App);

    if (timing === "during") {
      await screen.findByText(
        "The selected node changed while tags were loading; refresh and try again.",
      );
    }
    await screen.findByText(/Refresh the current view before using document actions\./);
    expect((screen.getByRole("button", { name: "Add tag" }) as HTMLButtonElement).disabled).toBe(
      true,
    );
    expect(
      (screen.getByRole("button", { name: "Move to trash" }) as HTMLButtonElement).disabled,
    ).toBe(true);
    expect(screen.queryByRole("button", { name: "All versions" })).toBeNull();
    expect(screen.queryByRole("region", { name: "Verified content of readme.txt" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Download" })).toBeNull();
    expect(
      requests.some(
        (request) => request.revision === 2 && request.version_id === original.current_version_id,
      ),
    ).toBe(false);

    await fireEvent.click(screen.getByRole("button", { name: "Refresh current view" }));
    expect(await screen.findByText("synthetic replacement edition")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Download" })).toBeTruthy();
    expect(
      (screen.getByRole("button", { name: "Move to trash" }) as HTMLButtonElement).disabled,
    ).toBe(false);
    expect(screen.getByRole("button", { name: "All versions" })).toBeTruthy();
  },
);

it("selects displayed files without requests or changing the inspector, then reconciles a refresh", async () => {
  prepareSelectionApp();
  const { fetchMock, getReportsReads } = installSelectionBackend();
  render(App);

  await fireEvent.dblClick(await screen.findByRole("cell", { name: "Reports" }));
  await screen.findByRole("checkbox", { name: "Select alpha.txt" });
  await waitFor(() => expect(getReportsReads()).toBe(1));
  const requestsBeforeSelection = fetchMock.mock.calls.length;

  const selectVisible = screen.getByRole("checkbox", {
    name: "Select visible documents",
  });
  await fireEvent.click(selectVisible);
  expect(screen.getByText("3 selected on this page")).toBeTruthy();
  await fireEvent.click(selectVisible);
  expect(screen.queryByText(/selected on this page/)).toBeNull();
  expect(fetchMock.mock.calls).toHaveLength(requestsBeforeSelection);

  const alpha = screen.getByRole("checkbox", { name: "Select alpha.txt" });
  const beta = screen.getByRole("checkbox", { name: "Select beta.txt" });
  await fireEvent.click(alpha);
  beta.focus();
  await fireEvent.click(beta, { shiftKey: true });

  expect(fetchMock.mock.calls).toHaveLength(requestsBeforeSelection);
  expect(screen.getByLabelText("Document details for alpha.txt")).toBeTruthy();
  expect(screen.getByText("2 selected on this page")).toBeTruthy();
  expect(document.activeElement).toBe(beta);

  await fireEvent.click(screen.getByRole("button", { name: "Refresh current view" }));
  await waitFor(() => expect(getReportsReads()).toBe(2));
  expect(await screen.findByText("1 selected on this page")).toBeTruthy();
  expect(screen.queryByRole("checkbox", { name: "Select beta.txt" })).toBeNull();

  const requestsAfterRefresh = fetchMock.mock.calls.length;
  const gamma = screen.getByRole("checkbox", { name: "Select gamma.txt" });
  gamma.focus();
  await fireEvent.click(gamma, { shiftKey: true });
  expect(screen.getByText("2 selected on this page")).toBeTruthy();
  expect(document.activeElement).toBe(gamma);
  expect(fetchMock.mock.calls).toHaveLength(requestsAfterRefresh);
  await fireEvent.click(gamma);

  expect(screen.getByText("1 selected on this page")).toBeTruthy();
});

it("downloads the selected visible subset in displayed order without another request", async () => {
  prepareSelectionApp();
  const { fetchMock } = installSelectionBackend();
  const downloaded: Blob[] = [];
  const clicked: Array<{ download: string; href: string }> = [];
  const createObjectURL = vi.spyOn(URL, "createObjectURL").mockImplementation((blob) => {
    downloaded.push(blob as Blob);
    return `blob:visible-page-${downloaded.length}`;
  });
  const revokeObjectURL = vi.spyOn(URL, "revokeObjectURL").mockImplementation(() => {});
  vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(function (
    this: HTMLAnchorElement,
  ) {
    clicked.push({ download: this.download, href: this.href });
  });
  render(App);

  await fireEvent.dblClick(await screen.findByRole("cell", { name: "Reports" }));
  await screen.findByRole("checkbox", { name: "Select alpha.txt" });
  await fireEvent.click(screen.getByRole("checkbox", { name: "Select alpha.txt" }));
  await fireEvent.click(screen.getByRole("checkbox", { name: "Select gamma.txt" }));
  await fireEvent.click(screen.getByRole("button", { name: "Size" }));
  const requestsBeforeExport = fetchMock.mock.calls.length;

  const exportButton = screen.getByRole("button", { name: "Export page CSV" });
  await fireEvent.click(exportButton);
  await fireEvent.click(exportButton);

  expect(fetchMock.mock.calls).toHaveLength(requestsBeforeExport);
  expect(createObjectURL).toHaveBeenCalledTimes(2);
  expect(revokeObjectURL.mock.calls).toEqual([["blob:visible-page-1"], ["blob:visible-page-2"]]);
  expect(clicked).toHaveLength(2);
  expect(clicked[0]?.href).toBe("blob:visible-page-1");
  expect(clicked[0]?.download).toMatch(/^docbank-visible-page-\d{4}-\d{2}-\d{2}\.csv$/);
  expect(downloaded[0]?.type).toBe("text/csv;charset=utf-8");

  const bytes = new Uint8Array(await downloaded[0]!.arrayBuffer());
  expect(Array.from(bytes.slice(0, 3))).toEqual([0xef, 0xbb, 0xbf]);

  const records = (await downloaded[0]!.text()).split("\r\n").filter((record) => record !== "");
  expect(records).toHaveLength(3);
  expect(records[1]).toContain('12,"00000012-1111-4111-8111-111111111111",1,"/Reports/gamma.txt"');
  expect(records[1]).toContain(`"${"c".repeat(64)}"`);
  expect(records[2]).toContain('10,"00000010-1111-4111-8111-111111111111",1,"/Reports/alpha.txt"');
  expect(records[2]).toContain(`"${"a".repeat(64)}"`);
});

it("clears page selection across folder, Back, query, tag-filter, and session transitions", async () => {
  prepareSelectionApp();
  installSelectionBackend();
  render(App);

  await screen.findByRole("checkbox", { name: "Select readme.txt" });
  await fireEvent.click(screen.getByRole("checkbox", { name: "Select readme.txt" }));
  expect(screen.getByText("1 selected on this page")).toBeTruthy();

  await fireEvent.dblClick(screen.getByRole("cell", { name: "Reports" }));
  await screen.findByRole("checkbox", { name: "Select alpha.txt" });
  expect(screen.queryByText(/selected on this page/)).toBeNull();

  await fireEvent.click(screen.getByRole("checkbox", { name: "Select alpha.txt" }));
  await fireEvent.click(screen.getByRole("button", { name: "Back to previous directory" }));
  await screen.findByRole("checkbox", { name: "Select readme.txt" });
  expect(screen.queryByText(/selected on this page/)).toBeNull();

  await fireEvent.click(screen.getByRole("checkbox", { name: "Select readme.txt" }));
  const search = screen.getByRole("searchbox", { name: "Search documents" });
  await fireEvent.input(search, { target: { value: "alpha" } });
  await fireEvent.submit(search.closest("form")!);
  await screen.findByRole("cell", { name: "/Reports/alpha.txt" });
  expect(screen.queryByText(/selected on this page/)).toBeNull();

  await fireEvent.click(await screen.findByRole("checkbox", { name: "Select /Reports/alpha.txt" }));
  await fireEvent.click(
    screen.getByRole("combobox", { name: "Browse or filter by tag: All tags" }),
  );
  await fireEvent.click(screen.getByRole("option", { name: "tax (3)" }));
  await waitFor(() => expect(screen.queryByText(/selected on this page/)).toBeNull());

  await fireEvent.click(await screen.findByRole("checkbox", { name: "Select /Reports/alpha.txt" }));
  await fireEvent.click(screen.getByRole("button", { name: "Lock web session" }));
  expect(await screen.findByText("Open your Docbank")).toBeTruthy();
  expect(screen.queryByText(/selected on this page/)).toBeNull();
});

const sortOf = (name: RegExp) =>
  screen.getByRole("columnheader", { name }).getAttribute("aria-sort");
const clickHeader = (name: RegExp) =>
  fireEvent.click(within(screen.getByRole("columnheader", { name })).getByRole("button"));
const openReports = async () => {
  await fireEvent.dblClick(await screen.findByRole("cell", { name: "Reports" }));
  await screen.findByRole("cell", { name: "alpha.txt" });
};

it("restores tag navigation and sort after opening folders or All files", async () => {
  prepareSelectionApp();
  installSelectionBackend();
  render(App);
  await screen.findByRole("cell", { name: "Reports" });
  await fireEvent.click(
    screen.getByRole("combobox", { name: "Browse or filter by tag: All tags" }),
  );
  await fireEvent.click(screen.getByRole("option", { name: "tax (3)" }));
  await screen.findByRole("cell", { name: "/Reports/alpha.txt" });
  await fireEvent.click(
    within(screen.getByRole("columnheader", { name: "Size" })).getByRole("button"),
  );
  expect(screen.getByRole("columnheader", { name: /Size/ }).getAttribute("aria-sort")).toBe(
    "descending",
  );
  await fireEvent.dblClick(screen.getByRole("cell", { name: "/Reports" }));
  await screen.findByRole("cell", { name: "alpha.txt" });
  await fireEvent.click(screen.getByRole("button", { name: "Back to previous directory" }));
  await screen.findByRole("cell", { name: "/Reports/alpha.txt" });
  expect(screen.getByRole("columnheader", { name: /Size/ }).getAttribute("aria-sort")).toBe(
    "descending",
  );
  // A different order picked in the folder is the one the tag shows after Back.
  await fireEvent.dblClick(screen.getByRole("cell", { name: "/Reports" }));
  await screen.findByRole("cell", { name: "alpha.txt" });
  await clickHeader(/Modified/);
  await fireEvent.click(screen.getByRole("button", { name: "Back to previous directory" }));
  await screen.findByRole("cell", { name: "/Reports/alpha.txt" });
  expect(sortOf(/Modified/)).toBe("descending");
  const nav = screen.getByRole("navigation", { name: "Docbank navigation" });
  await fireEvent.click(within(nav).getByRole("button", { name: "All files" }));
  await screen.findByRole("cell", { name: "Reports" });
  await screen.findByRole("combobox", { name: "Browse or filter by tag: All tags" });

  await fireEvent.click(screen.getByRole("button", { name: "Back to previous directory" }));
  await screen.findByRole("cell", { name: "/Reports/alpha.txt" });
  expect(screen.queryByRole("combobox", { name: "Browse or filter by tag: All tags" })).toBeNull();
});

it("keeps the picked sort across tags and a restart", async () => {
  prepareSelectionApp();
  installSelectionBackend();
  const first = render(App);
  await screen.findByRole("cell", { name: "Reports" });
  expect(sortOf(/Document/)).toBe("ascending");
  await clickHeader(/Modified/);
  expect(sortOf(/Modified/)).toBe("descending");
  await fireEvent.click(
    screen.getByRole("combobox", { name: "Browse or filter by tag: All tags" }),
  );
  await fireEvent.click(await screen.findByRole("option", { name: "tax (3)" }));
  await screen.findByRole("cell", { name: "/Reports/alpha.txt" });
  expect(sortOf(/Modified/)).toBe("descending");
  first.unmount();
  prepareSelectionApp();
  render(App);
  await screen.findByRole("cell", { name: "Reports" });
  expect(sortOf(/Modified/)).toBe("descending");
});

it("sorts a tag by full path until a sort is picked", async () => {
  prepareSelectionApp();
  installSelectionBackend();
  render(App);
  await screen.findByRole("cell", { name: "Reports" });
  await fireEvent.click(
    screen.getByRole("combobox", { name: "Browse or filter by tag: All tags" }),
  );
  await fireEvent.click(await screen.findByRole("option", { name: "tax (3)" }));
  await screen.findByRole("cell", { name: "/Reports/alpha.txt" });
  expect(sortOf(/Document/)).toBe("ascending");
  expect(
    screen
      .getAllByRole("cell", { name: /^\/(readme\.txt|Reports\/alpha\.txt)$/ })
      .map((cell) => cell.getAttribute("aria-label")),
  ).toEqual(["/readme.txt", "/Reports/alpha.txt"]);
  expect(await screen.findByLabelText("Folder details for Reports")).toBeTruthy();
});

it("keeps the picked sort when browser storage can't save it", async () => {
  vi.stubGlobal("localStorage", {
    getItem: () => null,
    setItem: () => {
      throw new DOMException("Synthetic quota", "QuotaExceededError");
    },
  });
  prepareSelectionApp();
  installSelectionBackend();
  render(App);
  await screen.findByRole("cell", { name: "Reports" });
  await clickHeader(/Size/);
  await openReports();
  expect(sortOf(/Size/)).toBe("descending");
  // Largest first, so the last file the server lists is the first one shown and selected.
  expect(await screen.findByLabelText("Document details for gamma.txt")).toBeTruthy();
});

it("returns to search results after opening All files", async () => {
  prepareSelectionApp();
  installSelectionBackend();
  render(App);
  await screen.findByRole("cell", { name: "Reports" });
  const search = screen.getByRole("searchbox", { name: "Search documents" }) as HTMLInputElement;
  await fireEvent.input(search, { target: { value: "alpha" } });
  await fireEvent.submit(search.closest("form")!);
  await screen.findByRole("cell", { name: "/Reports/alpha.txt" });
  // A column clicked in search results is the order the folders open in afterward.
  await clickHeader(/Size/);

  const nav = screen.getByRole("navigation", { name: "Docbank navigation" });
  await fireEvent.click(within(nav).getByRole("button", { name: "All files" }));
  await screen.findByRole("cell", { name: "Reports" });
  await waitFor(() => expect(search.value).toBe(""));
  expect(sortOf(/Size/)).toBe("descending");

  await fireEvent.click(screen.getByRole("button", { name: "Back to previous directory" }));
  await screen.findByRole("cell", { name: "/Reports/alpha.txt" });
  expect(search.value).toBe("alpha");
});

it("reruns the submitted search, not unsubmitted text, after Back and a tag rename", async () => {
  prepareSelectionApp();
  const { fetchMock } = installSelectionBackend();
  render(App);
  await screen.findByRole("cell", { name: "Reports" });
  const search = screen.getByRole("searchbox", { name: "Search documents" }) as HTMLInputElement;
  const searched = () =>
    fetchMock.mock.calls
      .map(([url]) => new URL(String(url), location.href))
      .filter((url) => url.pathname === "/api/v1/search")
      .map((url) => url.searchParams.get("q"));
  await searchFor("March");
  await screen.findByRole("cell", { name: "/Reports/alpha.txt" });
  await fireEvent.input(search, { target: { value: "April" } });

  const nav = screen.getByRole("navigation", { name: "Docbank navigation" });
  await fireEvent.click(within(nav).getByRole("button", { name: "All files" }));
  await screen.findByRole("cell", { name: "Reports" });
  await fireEvent.click(screen.getByRole("button", { name: "Back to previous directory" }));
  await screen.findByRole("cell", { name: "/Reports/alpha.txt" });
  expect(searched()).toEqual(["March", "March"]);

  await fireEvent.click(
    screen.getByRole("combobox", { name: "Browse or filter by tag: All tags" }),
  );
  await fireEvent.click(screen.getByRole("button", { name: "Manage tags" }));
  await fireEvent.click(await screen.findByRole("button", { name: "Rename tag tax" }));
  await fireEvent.input(screen.getByRole("textbox", { name: "Rename tax" }), {
    target: { value: "taxes" },
  });
  await fireEvent.click(screen.getByRole("button", { name: "Save renamed tag tax" }));
  await waitFor(() => expect(searched()).toEqual(["March", "March", "March"]));
  expect(search.value).toBe("April");
});

it("shows search results as a count with name and folder, without Add", async () => {
  prepareSelectionApp();
  installSelectionBackend();
  render(App);
  await screen.findByRole("cell", { name: "Reports" });
  expect(screen.getByRole("button", { name: "Add" })).toBeTruthy();
  expect(screen.getByText(/\d+ items?/)).toBeTruthy();

  const search = screen.getByRole("searchbox", { name: "Search documents" });
  await fireEvent.input(search, { target: { value: "alpha" } });
  await fireEvent.submit(search.closest("form")!);
  const cell = await screen.findByRole("cell", { name: "/Reports/alpha.txt" });
  expect(screen.getByText(/^\d+\+? results?$/)).toBeTruthy();
  expect(screen.queryByText("“alpha”")).toBeNull();
  expect(screen.queryByRole("button", { name: "Add" })).toBeNull();
  expect(screen.queryByText(/\d+ items?/)).toBeNull();
  await fireEvent.click(cell);
  expect(await screen.findByText(/^Document 1 of \d+$/)).toBeTruthy();
});

it("reports tag and query screens", async () => {
  prepareSelectionApp();
  vi.spyOn(document, "visibilityState", "get").mockReturnValue("visible");
  installSelectionBackend();
  const telemetry = vi.spyOn(appOpened, "startTelemetryReporting");
  render(App);
  await screen.findByRole("cell", { name: "Reports" });
  const reportScreen = vi.spyOn(telemetry.mock.results[0]!.value, "reportScreen");
  await fireEvent.click(
    screen.getByRole("combobox", { name: "Browse or filter by tag: All tags" }),
  );
  await fireEvent.click(await screen.findByRole("option", { name: "tax (3)" }));
  await waitFor(() => expect(reportScreen).toHaveBeenLastCalledWith("tags"));
  await fireEvent.click(screen.getByRole("button", { name: "Filter" }));
  await waitFor(() => expect(reportScreen).toHaveBeenLastCalledWith("search"));
  await fireEvent.click(screen.getByRole("button", { name: "Settings" }));
  await waitFor(() => expect(reportScreen).toHaveBeenLastCalledWith("settings"));
});

it("ignores a folder lookup that finishes after a newer navigation", async () => {
  prepareSelectionApp();
  const { fetchMock } = installSelectionBackend();
  const backend = fetchMock.getMockImplementation()!;
  let releaseRootLookup!: () => void;
  let rootLookups = 0;
  fetchMock.mockImplementation(async (input, init) => {
    if (String(input) === "/api/v1/path?path=%2F" && ++rootLookups === 2) {
      await new Promise<void>((resolve) => {
        releaseRootLookup = resolve;
      });
    }
    return backend(input, init);
  });
  const rootListings = () =>
    fetchMock.mock.calls.filter(
      ([url]) => String(url) === "/api/v1/nodes/1/children?limit=1000&offset=0",
    ).length;
  render(App);
  await fireEvent.dblClick(await screen.findByRole("cell", { name: "Reports" }));
  await screen.findByRole("cell", { name: "alpha.txt" });

  const breadcrumbs = screen.getByRole("navigation", { name: "Folder path" });
  await fireEvent.click(within(breadcrumbs).getByRole("button", { name: "All files" }));
  await waitFor(() => expect(rootLookups).toBe(2));
  const search = screen.getByRole("searchbox", { name: "Search documents" });
  await fireEvent.input(search, { target: { value: "alpha" } });
  await fireEvent.submit(search.closest("form")!);
  await screen.findByRole("cell", { name: "/Reports/alpha.txt" });

  const listingsBeforeRelease = rootListings();
  releaseRootLookup();
  await new Promise((resolve) => setTimeout(resolve, 0));
  expect(rootListings()).toBe(listingsBeforeRelease);
  expect(screen.getByRole("cell", { name: "/Reports/alpha.txt" })).toBeTruthy();
});

it("offers no select-all in a folder containing only folders", async () => {
  prepareSelectionApp();
  installSelectionBackend(false);
  render(App);
  await screen.findByRole("cell", { name: "Reports" });
  expect(screen.queryByRole("checkbox", { name: "Select visible documents" })).toBeNull();
});

it.each(["folder", "query", "tag"])(
  "keeps selection when loading a new %s fails",
  async (destination) => {
    prepareSelectionApp();
    const { fetchMock } = installSelectionBackend();
    render(App);
    await fireEvent.click(await screen.findByRole("checkbox", { name: "Select readme.txt" }));
    const backend = fetchMock.getMockImplementation()!;
    fetchMock.mockImplementation(async (input, init) => {
      const url = String(input);
      if (
        url.includes("/nodes/2/children?") ||
        url.startsWith("/api/v1/search?") ||
        url.endsWith("&live_only=true")
      ) {
        return new Response(JSON.stringify({ detail: "temporarily unavailable" }), { status: 503 });
      }
      return backend(input, init);
    });
    if (destination === "folder") {
      await fireEvent.dblClick(screen.getByRole("cell", { name: "Reports" }));
    } else if (destination === "query") {
      const search = screen.getByRole("searchbox", { name: "Search documents" });
      await fireEvent.input(search, { target: { value: "alpha" } });
      await fireEvent.submit(search.closest("form")!);
    } else {
      await fireEvent.click(
        screen.getByRole("combobox", { name: "Browse or filter by tag: All tags" }),
      );
      await fireEvent.click(screen.getByRole("option", { name: "tax (3)" }));
    }
    await screen.findByText("temporarily unavailable");
    expect(
      (screen.getByRole("checkbox", { name: "Select readme.txt" }) as HTMLInputElement).checked,
    ).toBe(true);
    expect(screen.getByText("1 selected on this page")).toBeTruthy();
  },
);

it("does not carry Shift from an abandoned gesture into a later toggle", async () => {
  prepareSelectionApp();
  installSelectionBackend();
  render(App);
  await fireEvent.dblClick(await screen.findByRole("cell", { name: "Reports" }));
  await fireEvent.click(await screen.findByRole("checkbox", { name: "Select alpha.txt" }));
  const gamma = screen.getByRole("checkbox", { name: "Select gamma.txt" });
  await fireEvent.pointerDown(gamma, { shiftKey: true });
  await fireEvent.pointerUp(gamma.closest("td")!);
  await fireEvent.click(gamma);
  expect(
    (screen.getByRole("checkbox", { name: "Select beta.txt" }) as HTMLInputElement).checked,
  ).toBe(false);
  expect(screen.getByText("2 selected on this page")).toBeTruthy();
});

it("retains tag selection on refresh and clears it when the tag disappears", async () => {
  prepareSelectionApp();
  const { fetchMock } = installSelectionBackend();
  render(App);
  await screen.findByRole("cell", { name: "Reports" });
  await fireEvent.click(
    screen.getByRole("combobox", { name: "Browse or filter by tag: All tags" }),
  );
  await fireEvent.click(screen.getByRole("option", { name: "tax (3)" }));
  await fireEvent.click(await screen.findByRole("checkbox", { name: "Select /readme.txt" }));
  await fireEvent.click(screen.getByRole("button", { name: "Refresh current view" }));
  await screen.findByRole("checkbox", { name: "Select /readme.txt" });
  expect(screen.getByText("1 selected on this page")).toBeTruthy();

  const backend = fetchMock.getMockImplementation()!;
  fetchMock.mockImplementation(async (input, init) => {
    if (String(input) === "/api/v1/tags?limit=1000&offset=0") {
      return new Response(JSON.stringify({ items: [], total: 0, limit: 1000, offset: 0 }));
    }
    return backend(input, init);
  });
  await fireEvent.click(screen.getByRole("button", { name: "Refresh current view" }));
  await screen.findByRole("cell", { name: "readme.txt" });
  expect(screen.queryByText(/selected on this page/)).toBeNull();
});

const keyboardVaultID = "11111111-1111-4111-8111-111111111111";
const keyboardTagID = "33333333-3333-4333-8333-333333333333";
const keyboardReviewedTagID = "44444444-4444-4444-8444-444444444444";

function prepareKeyboardApp(): Storage {
  prepareSelectionApp();
  localStorage.clear();
  return localStorage;
}

function installKeyboardBackend(
  mutation: "success" | "stale" | "pending" | "same-node-race" = "success",
  empty = false,
) {
  const root = selectionNode(1, "", "dir", undefined);
  const reports = selectionNode(20, "Reports", "dir", 1);
  const zeta = selectionNode(10, "zeta.txt", "file", 1, 3);
  const alpha = selectionNode(30, "alpha.txt", "file", 1, 5);
  const tax = {
    id: keyboardTagID,
    name: "tax",
    revision: 2,
    assignment_count: 0,
  };
  const reviewed = {
    id: keyboardReviewedTagID,
    name: "reviewed",
    revision: 1,
    assignment_count: 1,
  };
  const json = (value: unknown, status = 200) =>
    new Response(JSON.stringify(value), {
      status,
      headers: {
        "Content-Type": status >= 400 ? "application/problem+json" : "application/json",
      },
    });
  let reportsReads = 0;
  let rootReads = 0;
  let tagReads = 0;
  let zetaTagReads = 0;
  const writes: Array<{ url: string; method: string; revision: string | null }> = [];
  let resolveMutation: ((response: Response) => void) | undefined;
  const delayedMutation = new Promise<Response>((resolve) => {
    resolveMutation = resolve;
  });
  let resolveTagReload: ((response: Response) => void) | undefined;
  const delayedTagReload = new Promise<Response>((resolve) => {
    resolveTagReload = resolve;
  });

  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const url = listingURL(input);
    if (url === "/api/v1/path?path=%2F") return json(root);
    if (url === "/api/v1/nodes/1/children?limit=1000&offset=0") {
      rootReads += 1;
      return json({
        directory: root,
        items: empty ? [] : [zeta, reports, alpha],
        total: empty ? 0 : 4,
        limit: 1000,
        offset: 0,
      });
    }
    if (url === "/api/v1/nodes/10") return json(zeta);
    if (url === "/api/v1/nodes/20") return json(reports);
    if (url === "/api/v1/nodes/30") return json(alpha);
    if (url === "/api/v1/nodes/20/children?limit=1000&offset=0") {
      reportsReads += 1;
      return json({
        directory: reports,
        items: [],
        total: 0,
        limit: 1000,
        offset: 0,
      });
    }
    if (url === "/api/v1/tags?limit=1000&offset=0") {
      const items = mutation === "same-node-race" ? [tax, reviewed] : [tax];
      return json({ items, total: items.length, limit: 1000, offset: 0 });
    }
    if (url === "/api/v1/audit/status" || url.startsWith("/api/v1/audit/status?node_id=")) {
      return json({
        enabled: false,
        vault_id: keyboardVaultID,
        operation_sequence_high_water: 0,
        allocation_entry_count: 0,
        scopes: [],
      });
    }
    if (/^\/api\/v1\/nodes\/\d+\/tags\?limit=1000&offset=0$/.test(url)) {
      tagReads += 1;
      // The Reports folder is selected first, so the race counts only reads for zeta.txt.
      if (mutation === "same-node-race" && url.startsWith("/api/v1/nodes/10/")) {
        zetaTagReads += 1;
        if (zetaTagReads === 1) {
          return json({ items: [reviewed], total: 1, limit: 1000, offset: 0 });
        }
        return delayedTagReload;
      }
      return json({ items: [], total: 0, limit: 1000, offset: 0 });
    }
    if (url === `/api/v1/nodes/10/tags/${keyboardTagID}` && init?.method === "PUT") {
      writes.push({
        url,
        method: init.method,
        revision: new Headers(init.headers).get("If-Match"),
      });
      if (mutation === "pending" || mutation === "same-node-race") {
        return delayedMutation;
      }
      if (mutation === "stale") {
        return json(
          {
            status: 412,
            code: "stale_revision",
            detail: "node changed; refresh before using this tag shortcut",
          },
          412,
        );
      }
      return json({
        tag: { ...tax, revision: 3, assignment_count: 1 },
        node: {
          ...zeta,
          revision: 4,
          path: "/zeta.txt",
          modified_at: "2026-09-09T00:01:00Z",
        },
        changed: true,
      });
    }
    if (mutation === "same-node-race" && url === `/api/v1/nodes/10/tags/${keyboardReviewedTagID}`) {
      writes.push({
        url,
        method: init?.method ?? "",
        revision: new Headers(init?.headers).get("If-Match"),
      });
      return json({
        tag: { ...reviewed, revision: 2, assignment_count: 0 },
        node: {
          ...zeta,
          revision: 5,
          path: "/zeta.txt",
          modified_at: "2026-09-09T00:02:00Z",
        },
        changed: true,
      });
    }
    if (
      new URL(url, window.location.href).pathname === "/api/daemon/web-session" &&
      init?.method === "DELETE"
    ) {
      return new Response(null, { status: 204 });
    }
    throw new Error(`unexpected request: ${url}`);
  });

  return {
    alpha,
    tax,
    writes,
    getRootReads: () => rootReads,
    getReportsReads: () => reportsReads,
    getTagReads: () => tagReads,
    resolveMutation: () =>
      resolveMutation?.(
        json({
          tag: { ...tax, revision: 3, assignment_count: 1 },
          node: {
            ...zeta,
            revision: 4,
            path: "/zeta.txt",
            modified_at: "2026-09-09T00:01:00Z",
          },
          changed: true,
        }),
      ),
    resolveTagReload: () =>
      resolveTagReload?.(
        json({
          items: [reviewed, { ...tax, revision: 3, assignment_count: 1 }],
          total: 2,
          limit: 1000,
          offset: 0,
        }),
      ),
  };
}

// The folder shows Reports first, so tests that act on a file pick it.
async function selectZeta() {
  await fireEvent.click(await screen.findByRole("cell", { name: "zeta.txt" }));
  await screen.findByLabelText("Document details for zeta.txt");
}

async function configureFirstTagHotkey(): Promise<void> {
  await fireEvent.click(screen.getByRole("button", { name: "Keyboard shortcuts and tag hotkeys" }));
  const slot = screen.getByRole("combobox", {
    name: "Tag shortcut 1: Unassigned",
  });
  await waitFor(() => expect(slot.hasAttribute("disabled")).toBe(false));
  await fireEvent.click(slot);
  await fireEvent.click(screen.getByRole("option", { name: "tax" }));
  await fireEvent.click(screen.getByRole("button", { name: "Done" }));
}

it("navigates the displayed page, keeps checkbox selection independent, and activates a row once", async () => {
  prepareKeyboardApp();
  const backend = installKeyboardBackend();
  render(App);

  await screen.findByRole("cell", { name: "alpha.txt" });
  await selectZeta();
  const requestsAtBoundary = backend.getRootReads();

  await fireEvent.keyDown(window, { key: "k" });
  expect(screen.getByLabelText("Document details for alpha.txt")).toBeTruthy();
  await fireEvent.keyDown(window, { key: " " });
  expect(
    (
      screen.getByRole("checkbox", {
        name: "Select alpha.txt",
      }) as HTMLInputElement
    ).checked,
  ).toBe(true);
  expect(screen.getByLabelText("Document details for alpha.txt")).toBeTruthy();

  await fireEvent.keyDown(window, { key: "k" });
  expect(screen.getByLabelText("Folder details for Reports")).toBeTruthy();
  await fireEvent.keyDown(window, { key: "k" });
  expect(
    (
      await screen.findByRole("status", {
        name: "Keyboard shortcut status",
      })
    ).textContent,
  ).toContain("First loaded row reached.");
  expect(backend.getRootReads()).toBe(requestsAtBoundary);

  await fireEvent.keyDown(window, { key: "j" });
  expect(screen.getByLabelText("Document details for alpha.txt")).toBeTruthy();
  await fireEvent.keyDown(document.activeElement ?? document.body, { key: "Escape" });
  expect(screen.queryByText(/selected on this page/)).toBeNull();

  await fireEvent.keyDown(window, { key: "/", shiftKey: true });
  expect(screen.getByRole("dialog", { name: "Keyboard shortcuts" })).toBeTruthy();
  await fireEvent.click(screen.getByRole("button", { name: "Done" }));

  await fireEvent.keyDown(window, { key: "?", shiftKey: true });
  expect(screen.getByRole("dialog", { name: "Keyboard shortcuts" })).toBeTruthy();
  await fireEvent.click(screen.getByRole("button", { name: "Done" }));

  await fireEvent.keyDown(window, { key: "/" });
  expect(document.activeElement).toBe(screen.getByRole("searchbox", { name: "Search documents" }));
  await fireEvent.keyDown(document.activeElement!, { key: "j" });
  expect(screen.getByLabelText("Document details for alpha.txt")).toBeTruthy();

  const reportsRow = screen.getByRole("cell", { name: "Reports" }).closest("tr")!;
  reportsRow.focus();
  await fireEvent.keyDown(reportsRow, { key: "Enter" });
  await waitFor(() => expect(backend.getReportsReads()).toBe(1));
});

it("scrolls the table viewport past the selection dock when navigating rows by keyboard", async () => {
  prepareKeyboardApp();
  installKeyboardBackend();
  render(App);

  await screen.findByRole("cell", { name: "alpha.txt" });
  await selectZeta();

  // Select alpha.txt so the selection dock mounts.
  await fireEvent.click(screen.getByRole("checkbox", { name: "Select alpha.txt" }));
  const dock = await waitFor(() => {
    const el = document.querySelector<HTMLElement>(".selection-dock");
    expect(el).toBeTruthy();
    return el!;
  });

  // Move up to alpha.txt first, then mock overlap on zeta.txt before stepping down.
  await fireEvent.keyDown(window, { key: "k" });
  expect(screen.getByLabelText("Document details for alpha.txt")).toBeTruthy();

  const zetaRow = screen.getByRole("cell", { name: "zeta.txt" }).closest<HTMLElement>("tr")!;
  const viewport = zetaRow.closest<HTMLElement>(".kit-table-viewport")!;
  const wrapper = zetaRow.closest<HTMLElement>(".kit-table-wrapper")!;
  expect(viewport).toBeTruthy();
  expect(wrapper).toBeTruthy();

  const viewportScrollBy = vi.fn();
  const wrapperScrollBy = vi.fn();
  viewport.scrollBy = viewportScrollBy;
  wrapper.scrollBy = wrapperScrollBy;
  vi.spyOn(zetaRow, "getBoundingClientRect").mockReturnValue(new DOMRect(0, 480, 400, 40));
  vi.spyOn(dock, "getBoundingClientRect").mockReturnValue(new DOMRect(0, 500, 400, 60));

  await fireEvent.keyDown(window, { key: "j" });
  await waitFor(() => expect(viewportScrollBy).toHaveBeenCalledWith({ top: 28, behavior: "auto" }));
  expect(wrapperScrollBy).not.toHaveBeenCalled();
});

it("persists a vault-scoped tag binding and applies it only to the inspected file", async () => {
  const storage = prepareKeyboardApp();
  const backend = installKeyboardBackend();
  render(App);

  await selectZeta();
  await configureFirstTagHotkey();
  await fireEvent.click(screen.getByRole("checkbox", { name: "Select alpha.txt" }));
  await fireEvent.keyDown(window, { key: "1" });

  await waitFor(() => expect(backend.writes).toHaveLength(1));
  expect(backend.writes[0]).toEqual({
    url: `/api/v1/nodes/10/tags/${keyboardTagID}`,
    method: "PUT",
    revision: "3",
  });
  expect(await screen.findByText("Added tax to zeta.txt.")).toBeTruthy();
  expect(screen.getByText("1 selected on this page")).toBeTruthy();
  expect(storage.getItem(`docbank:tag-hotkeys:v1:${keyboardVaultID}`)).toBe(
    JSON.stringify({ version: 1, bindings: { "1": keyboardTagID } }),
  );
});

it("blocks hidden document actions on the Imports page", async () => {
  prepareKeyboardApp();
  const backend = installKeyboardBackend();
  const fetchMock = vi.mocked(globalThis.fetch);
  const original = fetchMock.getMockImplementation()!;
  fetchMock.mockImplementation(async (input, init) => {
    const url = String(input);
    if (/^\/api\/v1\/(saved-queries|search-exports|collections|trash)\?/.test(url))
      return Response.json({ items: [], total: 0, limit: 100, offset: 0 });
    return original(input, init);
  });
  render(App);
  await selectZeta();
  await configureFirstTagHotkey();
  await fireEvent.click(screen.getByRole("checkbox", { name: "Select zeta.txt" }));
  await fireEvent.click(screen.getByRole("button", { name: "Imports" }));
  const page = await screen.findByRole("main", { name: "Imports" });
  const heading = within(page).getByRole("heading", { name: "Imports", level: 1 });
  for (const key of "0123456789") await fireEvent.keyDown(heading, { key });
  expect(backend.writes).toEqual([]);

  for (const key of ["j", "k", " ", "Escape"]) {
    await fireEvent.keyDown(screen.getByRole("heading", { name: "Imports", level: 1 }), { key });
    history.back();
    await waitFor(() => expect(location.pathname).toBe("/"));
    expect(await screen.findByLabelText("Document details for zeta.txt")).toBeTruthy();
    expect(
      (screen.getByRole("checkbox", { name: "Select zeta.txt" }) as HTMLInputElement).checked,
    ).toBe(true);
    await fireEvent.click(screen.getByRole("button", { name: "Imports" }));
    await screen.findByRole("main", { name: "Imports" });
  }

  history.back();
  await waitFor(() => expect(location.pathname).toBe("/"));
  await fireEvent.click(await screen.findByRole("cell", { name: "Reports" }));
  await screen.findByLabelText("Folder details for Reports");
  await fireEvent.click(screen.getByRole("button", { name: "Imports" }));
  const currentPage = await screen.findByRole("main", { name: "Imports" });
  await fireEvent.keyDown(within(currentPage).getByRole("heading", { name: "Imports", level: 1 }), {
    key: "Enter",
  });
  expect(backend.getReportsReads()).toBe(0);
});

it.each(["Albums", "Map", "People"])(
  "blocks Documents tag shortcuts on the Photos %s view",
  async (view) => {
    const preferences = prepareKeyboardApp();
    preferences.setItem(
      `docbank:tag-hotkeys:v1:${keyboardVaultID}`,
      JSON.stringify({
        version: 1,
        bindings: { "1": keyboardTagID },
      }),
    );
    const backend = installKeyboardBackend();
    const fetchMock = vi.mocked(globalThis.fetch);
    const original = fetchMock.getMockImplementation()!;
    fetchMock.mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === "/api/v1/photos/hidden")
        return new Response(JSON.stringify({ configured: false }));
      if (url === "/api/v1/photos/albums") return new Response("[]");
      if (url.startsWith("/api/v1/people?")) return Response.json({ items: [] });
      if (url === "/api/v1/photos/assets/query")
        return new Response(JSON.stringify({ items: [], total: 0 }));
      return original(input, init);
    });
    // Map appears in the sidebar only once tiles are configured.
    const tiles = document.createElement("meta");
    tiles.name = "docbank-map-tiles";
    tiles.content = JSON.stringify({
      tile_url: "/api/daemon/web-map-tiles/{z}/{x}/{y}",
      host: "tiles.example.org",
      attribution: "Example",
      max_zoom: 19,
      provider: "custom",
    });
    document.head.append(tiles);
    try {
      render(App);

      await fireEvent.click(await screen.findByRole("cell", { name: "zeta.txt" }));
      await fireEvent.click(
        screen.getByRole("button", { name: "Keyboard shortcuts and tag hotkeys" }),
      );
      await screen.findByRole("combobox", { name: "Tag shortcut 1: tax" });
      await fireEvent.click(screen.getByRole("button", { name: "Done" }));
      await waitFor(() =>
        expect(screen.queryByRole("dialog", { name: "Keyboard shortcuts" })).toBeNull(),
      );
      await fireEvent.click(screen.getByRole("button", { name: "Photos" }));
      await fireEvent.click(await screen.findByRole("button", { name: view }));
      await fireEvent.keyDown(window, { key: "1" });
      await new Promise((resolve) => setTimeout(resolve, 0));

      expect(backend.writes).toEqual([]);
    } finally {
      tiles.remove();
    }
  },
);

it.each(["click", "Enter"] as const)(
  "reloads the inspector when %s reactivates the selected file",
  async (interaction) => {
    prepareKeyboardApp();
    const backend = installKeyboardBackend("same-node-race");
    render(App);
    await selectZeta();
    const cell = screen.getByRole("cell", { name: "zeta.txt" });
    await waitFor(() =>
      expect(screen.getByRole("group", { name: "Assigned tags" }).textContent).toContain(
        "reviewed",
      ),
    );
    expect(screen.getByRole("region", { name: "Verified content of zeta.txt" })).toBeTruthy();

    if (interaction === "click") await fireEvent.click(cell);
    else await fireEvent.keyDown(cell.closest("tr")!, { key: "Enter" });
    backend.resolveTagReload();

    await waitFor(() =>
      expect(screen.getByRole("group", { name: "Assigned tags" }).textContent).toContain(
        "reviewed",
      ),
    );
    expect(screen.getByRole("region", { name: "Verified content of zeta.txt" })).toBeTruthy();
  },
);

it("keeps folder metadata while reselecting it and still opens the folder", async () => {
  prepareKeyboardApp();
  const backend = installKeyboardBackend();
  render(App);
  const folder = await screen.findByRole("cell", { name: "Reports" });
  await fireEvent.click(folder);
  const inspector = screen.getByRole("complementary", { name: "Document inspector" });
  await waitFor(() =>
    expect(
      within(inspector).getByRole("button", { name: "Add tag" }).hasAttribute("disabled"),
    ).toBe(false),
  );
  const loaded = backend.getTagReads();

  await fireEvent.click(folder);
  expect(backend.getTagReads()).toBe(loaded);
  expect(within(inspector).getByRole("button", { name: "Add tag" }).hasAttribute("disabled")).toBe(
    false,
  );

  await fireEvent.click(screen.getByRole("button", { name: "Refresh current view" }));
  await waitFor(() => expect(backend.getTagReads()).toBeGreaterThan(loaded));

  await fireEvent.doubleClick(screen.getByRole("cell", { name: "Reports" }));
  await waitFor(() => expect(backend.getReportsReads()).toBe(1));
});

it("retries failed folder metadata when reselecting it", async () => {
  prepareKeyboardApp();
  installKeyboardBackend();
  const fetcher = vi.mocked(globalThis.fetch);
  const original = fetcher.getMockImplementation()!;
  let failed = false;
  fetcher.mockImplementation(async (input, init) => {
    if (String(input) === "/api/v1/nodes/20/tags?limit=1000&offset=0" && !failed) {
      failed = true;
      return Response.json({ detail: "Folder tags unavailable" }, { status: 503 });
    }
    return original(input, init);
  });
  render(App);
  const folder = await screen.findByRole("cell", { name: "Reports" });
  await fireEvent.click(folder);
  await screen.findByText("Folder tags unavailable");

  await fireEvent.click(folder);
  const inspector = screen.getByRole("complementary", { name: "Document inspector" });
  await waitFor(() =>
    expect(
      within(inspector).getByRole("button", { name: "Add tag" }).hasAttribute("disabled"),
    ).toBe(false),
  );
  expect(screen.queryByText("Folder tags unavailable")).toBeNull();
});

it("offers direct upload, watched-folder setup, agent prompt, and docs from an empty vault root", async () => {
  prepareKeyboardApp();
  vi.spyOn(VerifiedUploadChannel.prototype, "connect").mockResolvedValue();
  installKeyboardBackend("success", true);
  const fetchMock = vi.mocked(globalThis.fetch);
  const original = fetchMock.getMockImplementation()!;
  fetchMock.mockImplementation(async (input, init) => {
    const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
    if (url === "/api/v1/settings/watches") {
      return new Response(
        JSON.stringify({ items: [], revision: "rev-1", restart_required: false }),
      );
    }
    return original(input, init);
  });
  render(App);

  await screen.findByText("No documents yet");
  expect(screen.queryByRole("complementary", { name: "Document inspector" })).toBeNull();
  expect(screen.queryByText("Select a document")).toBeNull();
  expect(screen.getByText("Set up with your coding agent")).toBeTruthy();
  expect(screen.getByRole("navigation", { name: "Documentation" })).toBeTruthy();

  const upload = screen.getByRole("button", { name: "Upload files" });
  await waitFor(() => expect(upload.hasAttribute("disabled")).toBe(false));
  await fireEvent.click(upload);
  const uploadDialog = await screen.findByRole("dialog", { name: "Upload documents" });
  expect(uploadDialog).toBeTruthy();
  expect(screen.getByRole("heading", { name: "Upload to /" })).toBeTruthy();
  await fireEvent.click(
    within(uploadDialog).getByRole("button", { name: "Close upload documents" }),
  );
  await waitFor(() =>
    expect(screen.queryByRole("dialog", { name: "Upload documents" })).toBeNull(),
  );

  await fireEvent.click(screen.getByRole("button", { name: "Watch a folder" }));
  const settings = await screen.findByRole("main", { name: "Settings" });
  expect(within(settings).getByRole("button", { current: true }).textContent?.trim()).toBe(
    "Watched folders",
  );
  expect(await within(settings).findByText("No watched folders")).toBeTruthy();
});

it("keeps the subfolder empty state and inspector outside the empty vault root", async () => {
  prepareKeyboardApp();
  installKeyboardBackend("success", false);
  render(App);

  const reports = await screen.findByRole("cell", { name: "Reports" });
  await fireEvent.doubleClick(reports);
  await screen.findByText("Empty folder");
  expect(screen.queryByText("Set up with your coding agent")).toBeNull();
  expect(screen.getByRole("complementary", { name: "Document inspector" })).toBeTruthy();
});

// Serves an empty root until `imported` is set, then a root holding invoice.txt.
function installOutsideImportBackend() {
  installKeyboardBackend("success", true);
  const root = selectionNode(1, "", "dir", undefined);
  const invoice = selectionNode(40, "invoice.txt", "file", 1);
  const backend = {
    imported: false,
    fullRootReads: 0,
    heldCheck: undefined as Promise<void> | undefined,
  };
  const fetchMock = vi.mocked(globalThis.fetch);
  const original = fetchMock.getMockImplementation()!;
  fetchMock.mockImplementation(async (input, init) => {
    const url = String(input);
    const match = /^\/api\/v1\/nodes\/1\/children\?limit=(\d+)&offset=0$/.exec(url);
    if (match) {
      if (match[1] === "1000") backend.fullRootReads += 1;
      if (match[1] === "1") await backend.heldCheck;
      const items = backend.imported ? [invoice] : [];
      return Response.json({
        directory: root,
        items,
        total: items.length,
        limit: Number(match[1]),
        offset: 0,
      });
    }
    if (url === "/api/v1/nodes/40") return Response.json(invoice);
    if (url === "/api/v1/settings/watches") {
      return Response.json({ items: [], revision: "rev-1", restart_required: false });
    }
    return original(input, init);
  });
  return backend;
}

const isRootCheck = ([url]: Parameters<typeof fetch>) =>
  String(url).endsWith("/children?limit=1&offset=0");

async function focusAndSettleRootCheck() {
  const fetchMock = vi.mocked(globalThis.fetch);
  window.dispatchEvent(new Event("focus"));
  await waitFor(() => expect(fetchMock.mock.calls.some(isRootCheck)).toBe(true));
  await fetchMock.mock.results[fetchMock.mock.calls.findIndex(isRootCheck)]!.value;
  await new Promise((resolve) => setTimeout(resolve, 0));
}

it("replaces the empty vault with the listing when the window regains focus after an outside import", async () => {
  prepareKeyboardApp();
  const backend = installOutsideImportBackend();
  const fetchMock = vi.mocked(globalThis.fetch);
  render(App);

  await screen.findByText("No documents yet");
  const readsBeforeCheck = backend.fullRootReads;
  await focusAndSettleRootCheck();
  expect(screen.getByText("No documents yet")).toBeTruthy();
  expect(backend.fullRootReads).toBe(readsBeforeCheck);

  backend.imported = true;
  window.dispatchEvent(new Event("focus"));
  expect(await screen.findByRole("cell", { name: "invoice.txt" })).toBeTruthy();
  expect(screen.queryByText("No documents yet")).toBeNull();
  expect(screen.queryByText("Set up with your coding agent")).toBeNull();

  const checksWithDocuments = fetchMock.mock.calls.filter(isRootCheck).length;
  window.dispatchEvent(new Event("focus"));
  await new Promise((resolve) => setTimeout(resolve, 0));
  expect(fetchMock.mock.calls.filter(isRootCheck).length).toBe(checksWithDocuments);
});

it("checks the empty vault root only while the page is visible", async () => {
  prepareKeyboardApp();
  installKeyboardBackend("success", true);
  const fetchMock = vi.mocked(globalThis.fetch);
  let visibility: DocumentVisibilityState = "hidden";
  vi.spyOn(document, "visibilityState", "get").mockImplementation(() => visibility);
  render(App);
  await screen.findByText("No documents yet");

  window.dispatchEvent(new Event("focus"));
  document.dispatchEvent(new Event("visibilitychange"));
  await new Promise((resolve) => setTimeout(resolve, 0));
  expect(fetchMock.mock.calls.some(isRootCheck)).toBe(false);

  visibility = "visible";
  document.dispatchEvent(new Event("visibilitychange"));
  await waitFor(() => expect(fetchMock.mock.calls.some(isRootCheck)).toBe(true));
});

it("leaves Settings alone on focus and shows an outside import on return to Documents", async () => {
  prepareKeyboardApp();
  const backend = installOutsideImportBackend();
  const fetchMock = vi.mocked(globalThis.fetch);
  render(App);
  await screen.findByText("No documents yet");
  await focusAndSettleRootCheck();

  await fireEvent.click(screen.getByRole("button", { name: "Watch a folder" }));
  await screen.findByRole("main", { name: "Settings" });
  backend.imported = true;
  const checksBeforeFocus = fetchMock.mock.calls.filter(isRootCheck).length;
  const readsBeforeFocus = backend.fullRootReads;
  window.dispatchEvent(new Event("focus"));
  await new Promise((resolve) => setTimeout(resolve, 0));
  expect(fetchMock.mock.calls.filter(isRootCheck).length).toBe(checksBeforeFocus);
  expect(backend.fullRootReads).toBe(readsBeforeFocus);
  expect(screen.getByRole("main", { name: "Settings" })).toBeTruthy();

  await fireEvent.click(screen.getByRole("button", { name: "Documents" }));
  expect(await screen.findByRole("cell", { name: "invoice.txt" })).toBeTruthy();
  expect(screen.queryByText("No documents yet")).toBeNull();
});

it("ignores a root check that finishes after Watch a folder opens Settings", async () => {
  prepareKeyboardApp();
  const backend = installOutsideImportBackend();
  let releaseCheck!: () => void;
  backend.heldCheck = new Promise((resolve) => (releaseCheck = resolve));
  const fetchMock = vi.mocked(globalThis.fetch);
  render(App);
  await screen.findByText("No documents yet");
  window.dispatchEvent(new Event("focus"));
  await waitFor(() => expect(fetchMock.mock.calls.some(isRootCheck)).toBe(true));

  await fireEvent.click(screen.getByRole("button", { name: "Watch a folder" }));
  await screen.findByRole("main", { name: "Settings" });
  const readsBeforeRelease = backend.fullRootReads;
  backend.imported = true;
  releaseCheck();
  await fetchMock.mock.results[fetchMock.mock.calls.findIndex(isRootCheck)]!.value;
  await new Promise((resolve) => setTimeout(resolve, 0));
  expect(backend.fullRootReads).toBe(readsBeforeRelease);
  expect(screen.getByRole("main", { name: "Settings" })).toBeTruthy();
});

it("signs out when the empty vault root check finds the session expired", async () => {
  prepareKeyboardApp();
  installKeyboardBackend("success", true);
  const fetchMock = vi.mocked(globalThis.fetch);
  const original = fetchMock.getMockImplementation()!;
  fetchMock.mockImplementation(async (input, init) => {
    if (String(input).endsWith("/children?limit=1&offset=0")) {
      return Response.json({ detail: "Session expired" }, { status: 401 });
    }
    return original(input, init);
  });
  render(App);
  await screen.findByText("No documents yet");

  window.dispatchEvent(new Event("focus"));
  expect(await screen.findByText(/browser session expired or was rejected/)).toBeTruthy();
  expect(fetchMock.mock.calls.some(isRootCheck)).toBe(true);
  expect(screen.queryByText("No documents yet")).toBeNull();
});

// Holds the first response matching `url`, answered with the data from before its release.
function holdFirstResponse(url: (value: string) => boolean) {
  const fetchMock = vi.mocked(globalThis.fetch);
  const original = fetchMock.getMockImplementation()!;
  let release!: () => void;
  const held = new Promise<void>((resolve) => (release = resolve));
  let requested = false;
  let held_: Response | undefined;
  fetchMock.mockImplementation(async (input, init) => {
    if (requested || !url(String(input))) return original(input, init);
    requested = true;
    const response = await original(input, init);
    held_ = response;
    await held;
    return response;
  });
  return {
    release,
    requested: () => requested,
    // True once the app has read the released response's body.
    consumed: () => held_?.bodyUsed === true,
  };
}

// Serves the keyboard root and its tax tag, each gaining march.txt once `added` is set.
function installOutsideAddBackend() {
  const { alpha } = installKeyboardBackend();
  const march = selectionNode(40, "march.txt", "file", 1);
  const backend = { added: false, listingReads: 0, detailReads: 0, removeAlpha: false };
  const fetchMock = vi.mocked(globalThis.fetch);
  const original = fetchMock.getMockImplementation()!;
  fetchMock.mockImplementation(async (input, init) => {
    const url = listingURL(input);
    if (url === "/api/v1/nodes/30" || url.startsWith("/api/v1/nodes/30/")) backend.detailReads += 1;
    if (url === "/api/v1/nodes/1/children?limit=1000&offset=0") {
      backend.listingReads += 1;
      const response = await original(input, init);
      const page = await response.json();
      let items = backend.added ? [...page.items, march] : page.items;
      if (backend.removeAlpha) items = items.filter((item: { id: number }) => item.id !== 30);
      return Response.json({ ...page, items, total: items.length });
    }
    if (url === `/api/v1/tags/${keyboardTagID}/nodes?limit=1000&offset=0&live_only=true`) {
      const nodes = backend.removeAlpha ? [march] : backend.added ? [alpha, march] : [alpha];
      const items = nodes.map((node) => ({ node, path: `/${node.name}` }));
      return Response.json({ items, total: items.length, limit: 1000, offset: 0 });
    }
    return original(input, init);
  });
  return backend;
}

async function openTaxTag() {
  await fireEvent.click(
    screen.getByRole("combobox", { name: "Browse or filter by tag: All tags" }),
  );
  await fireEvent.click(screen.getByRole("option", { name: /^tax \(\d+\)$/ }));
  await screen.findByRole("cell", { name: "/alpha.txt" });
}

it("lists a file added from outside on return, keeping the selection, checked boxes, and sort", async () => {
  prepareKeyboardApp();
  const backend = installOutsideAddBackend();
  render(App);
  await fireEvent.click(await screen.findByRole("cell", { name: "alpha.txt" }));
  await fireEvent.click(screen.getByRole("checkbox", { name: "Select zeta.txt" }));
  await fireEvent.click(
    within(screen.getByRole("columnheader", { name: "Size" })).getByRole("button"),
  );

  backend.added = true;
  window.dispatchEvent(new Event("focus"));

  expect(await screen.findByRole("cell", { name: "march.txt" })).toBeTruthy();
  expect(screen.getByLabelText("Document details for alpha.txt")).toBeTruthy();
  expect(
    (screen.getByRole("checkbox", { name: "Select zeta.txt" }) as HTMLInputElement).checked,
  ).toBe(true);
  expect(screen.getByRole("columnheader", { name: /Size/ }).getAttribute("aria-sort")).toBe(
    "descending",
  );
});

it("leaves an unchanged list as it is on return", async () => {
  prepareKeyboardApp();
  const backend = installOutsideAddBackend();
  render(App);
  const cell = await screen.findByRole("cell", { name: "alpha.txt" });
  await fireEvent.click(cell);
  // Opening alpha.txt reads its node, versions, and provenance twice, and its tags once.
  await waitFor(() => expect(backend.detailReads).toBe(7));
  const detailReads = backend.detailReads;
  const reads = backend.listingReads;

  window.dispatchEvent(new Event("focus"));
  await waitFor(() => expect(backend.listingReads).toBe(reads + 1));
  await new Promise((resolve) => setTimeout(resolve, 0));

  expect(screen.getByRole("cell", { name: "alpha.txt" })).toBe(cell);
  expect(backend.detailReads).toBe(detailReads);
});

it("lists a newly tagged document on return to a tag", async () => {
  prepareKeyboardApp();
  const backend = installOutsideAddBackend();
  render(App);
  await screen.findByRole("cell", { name: "alpha.txt" });
  await openTaxTag();

  backend.added = true;
  window.dispatchEvent(new Event("focus"));

  expect(await screen.findByRole("cell", { name: "/march.txt" })).toBeTruthy();
  expect(screen.getByText(/2 shown/)).toBeTruthy();
});

it("marks the item count as partial when a full folder gains a file that sorts last", async () => {
  prepareKeyboardApp();
  installKeyboardBackend();
  const fetchMock = vi.mocked(globalThis.fetch);
  const original = fetchMock.getMockImplementation()!;
  let total = 3;
  fetchMock.mockImplementation(async (input, init) => {
    if (String(input) !== "/api/v1/nodes/1/children?limit=3&offset=0") return original(input, init);
    const items = Array.from({ length: 3 }, (_, index) =>
      selectionNode(100 + index, `f${String(index).padStart(4, "0")}.txt`, "file", 1),
    );
    return Response.json({
      directory: selectionNode(1, "", "dir", undefined),
      items,
      total,
      limit: 3,
      offset: 0,
    });
  });
  render(App, { folderPageSize: 3 });
  expect(await screen.findByText("3 items")).toBeTruthy();

  total = 4;
  window.dispatchEvent(new Event("focus"));

  expect(await screen.findByText("3+ items")).toBeTruthy();
});

it("reads a folder that was cut off again in the order picked", async () => {
  prepareKeyboardApp();
  installKeyboardBackend();
  const fetchMock = vi.mocked(globalThis.fetch);
  const original = fetchMock.getMockImplementation()!;
  const early = ["a.txt", "b.txt", "c.txt"].map((name, index) =>
    selectionNode(100 + index, name, "file", 1),
  );
  const largest = { ...selectionNode(200, "zlast.txt", "file", 1), size: 4096 };
  let selectedName = "a.txt";
  const base = "/api/v1/nodes/1/children?limit=3&offset=0";
  fetchMock.mockImplementation(async (input, init) => {
    const url = String(input);
    const items =
      url === base
        ? early
        : url === `${base}&sort=size&direction=desc`
          ? [largest, ...early.slice(1)]
          : undefined;
    if (url === "/api/v1/nodes/100")
      return Response.json({ ...early[0], name: selectedName, path: `/${selectedName}` });
    if (!items) return original(input, init);
    const directory = selectionNode(1, "", "dir", undefined);
    return Response.json({ directory, items, total: 5, limit: 3, offset: 0 });
  });
  render(App, { folderPageSize: 3 });
  await screen.findByRole("cell", { name: "c.txt" });

  await clickHeader(/Size/);

  expect(await screen.findByRole("cell", { name: "zlast.txt" })).toBeTruthy();
  // The selected a.txt isn't among the largest. It stays listed without hiding one that is.
  const listed = () =>
    screen
      .getAllByRole("cell", { name: /^(a|b|c|renamed|zlast)\.txt$/ })
      .map((cell) => cell.textContent?.trim());
  expect(listed()).toEqual(["zlast.txt", "c.txt", "b.txt", "a.txt"]);
  expect(screen.getByText("4+ items")).toBeTruthy();

  // Another program renames it. It is checked again although it is after the page.
  selectedName = "renamed.txt";
  window.dispatchEvent(new Event("focus"));
  await waitFor(() => expect(listed()).toEqual(["zlast.txt", "c.txt", "b.txt", "renamed.txt"]));
  selectedName = "a.txt";

  // It leaves the list once another file is selected.
  await fireEvent.click(screen.getByRole("cell", { name: "b.txt" }));
  window.dispatchEvent(new Event("focus"));
  await waitFor(() => expect(listed()).toEqual(["zlast.txt", "c.txt", "b.txt"]));

  await clickHeader(/Document/);
  await waitFor(() => expect(listed()).toEqual(["a.txt", "b.txt", "c.txt"]));
});

it("checks a return made during a listing load once the load ends", async () => {
  prepareKeyboardApp();
  const backend = installOutsideAddBackend();
  render(App);
  await screen.findByRole("cell", { name: "alpha.txt" });
  const load = holdFirstResponse((url) => url.endsWith("/nodes/1/children?limit=1000&offset=0"));
  await fireEvent.click(screen.getByRole("button", { name: "Refresh current view" }));
  await waitFor(() => expect(load.requested()).toBe(true));

  backend.added = true;
  window.dispatchEvent(new Event("focus"));
  load.release();

  expect(await screen.findByRole("cell", { name: "march.txt" })).toBeTruthy();
});

it("replaces a pending read on a second return", async () => {
  prepareKeyboardApp();
  const backend = installOutsideAddBackend();
  render(App);
  await screen.findByRole("cell", { name: "alpha.txt" });
  const read = holdFirstResponse((url) => url.endsWith("/nodes/1/children?limit=1000&offset=0"));
  window.dispatchEvent(new Event("focus"));
  await waitFor(() => expect(read.requested()).toBe(true));

  backend.added = true;
  window.dispatchEvent(new Event("focus"));

  expect(await screen.findByRole("cell", { name: "march.txt" })).toBeTruthy();
  // Canceling one request can get its replacement for the same URL rejected.
  const listings = () =>
    vi
      .mocked(globalThis.fetch)
      .mock.calls.filter(([url]) => String(url).endsWith("/nodes/1/children?limit=1000&offset=0"));
  expect(listings().some(([, init]) => init?.signal?.aborted)).toBe(false);
  // The older read answers last and must not replace the newer result.
  const count = listings().length;
  read.release();
  await waitFor(() => expect(read.consumed()).toBe(true));
  await new Promise((resolve) => setTimeout(resolve, 0));
  expect(screen.getByRole("cell", { name: "march.txt" })).toBeTruthy();
  expect(listings().length).toBe(count);
});

it("selects nothing in a folder, and the first row in a tag, when the selected file is removed", async () => {
  prepareKeyboardApp();
  const backend = installOutsideAddBackend();
  render(App);
  await fireEvent.click(await screen.findByRole("cell", { name: "alpha.txt" }));
  await screen.findByLabelText("Document details for alpha.txt");

  backend.removeAlpha = true;
  window.dispatchEvent(new Event("focus"));
  await waitFor(() => expect(screen.queryByRole("cell", { name: "alpha.txt" })).toBeNull());
  expect(screen.queryByLabelText(/^Document details for /)).toBeNull();

  backend.removeAlpha = false;
  window.dispatchEvent(new Event("focus"));
  await screen.findByRole("cell", { name: "alpha.txt" });
  await openTaxTag();
  await fireEvent.click(screen.getByRole("cell", { name: "/alpha.txt" }));
  backend.removeAlpha = true;
  window.dispatchEvent(new Event("focus"));

  await waitFor(() => expect(screen.queryByRole("cell", { name: "/alpha.txt" })).toBeNull());
  expect(await screen.findByLabelText("Document details for march.txt")).toBeTruthy();
});

it("reloads the tags of a selected folder whose revision changed", async () => {
  prepareKeyboardApp();
  const backend = installKeyboardBackend();
  const fetchMock = vi.mocked(globalThis.fetch);
  const original = fetchMock.getMockImplementation()!;
  let revision = 1;
  fetchMock.mockImplementation(async (input, init) => {
    const url = String(input);
    if (url === "/api/v1/nodes/20")
      return Response.json({ ...(await (await original(input, init)).json()), revision });
    if (url !== "/api/v1/nodes/1/children?limit=1000&offset=0") return original(input, init);
    const response = await original(input, init);
    const page = await response.json();
    const items = page.items.map((item: { id: number }) =>
      item.id === 20 ? { ...item, revision } : item,
    );
    return Response.json({ ...page, items });
  });
  render(App);
  await fireEvent.click(await screen.findByRole("cell", { name: "Reports" }));
  await waitFor(() => expect(backend.getTagReads()).toBeGreaterThan(0));
  const reads = backend.getTagReads();

  revision = 2;
  window.dispatchEvent(new Event("focus"));

  await waitFor(() => expect(backend.getTagReads()).toBe(reads + 1));
});

it("checks a return made during the empty vault's first load", async () => {
  prepareKeyboardApp();
  const backend = installOutsideImportBackend();
  const load = holdFirstResponse((url) => url.endsWith("/nodes/1/children?limit=1000&offset=0"));
  render(App);
  await waitFor(() => expect(load.requested()).toBe(true));

  backend.imported = true;
  window.dispatchEvent(new Event("focus"));
  load.release();

  expect(await screen.findByRole("cell", { name: "invoice.txt" })).toBeTruthy();
});

it("rechecks the empty vault after a return made during a pending check", async () => {
  prepareKeyboardApp();
  const backend = installOutsideImportBackend();
  let releaseCheck!: () => void;
  backend.heldCheck = new Promise((resolve) => (releaseCheck = resolve));
  render(App);
  await screen.findByText("No documents yet");
  window.dispatchEvent(new Event("focus"));
  await waitFor(() => expect(vi.mocked(globalThis.fetch).mock.calls.some(isRootCheck)).toBe(true));

  backend.imported = true;
  backend.heldCheck = undefined;
  window.dispatchEvent(new Event("focus"));

  expect(await screen.findByRole("cell", { name: "invoice.txt" })).toBeTruthy();
  const checks = vi.mocked(globalThis.fetch).mock.calls.filter(isRootCheck);
  expect(checks.some(([, init]) => init?.signal?.aborted)).toBe(false);
  releaseCheck();
});
it.each(["folder", "tag"])(
  "ends where Refresh would when the open %s is removed outside",
  async (open) => {
    prepareKeyboardApp();
    installOutsideAddBackend();
    const fetchMock = vi.mocked(globalThis.fetch);
    const original = fetchMock.getMockImplementation()!;
    let removed = false;
    fetchMock.mockImplementation(async (input, init) => {
      const url = String(input);
      if (removed && url === "/api/v1/tags?limit=1000&offset=0")
        return Response.json({ items: [], total: 0, limit: 1000, offset: 0 });
      if (
        removed &&
        (url === "/api/v1/nodes/20/children?limit=1000&offset=0" ||
          url.startsWith(`/api/v1/tags/${keyboardTagID}/nodes?`))
      )
        return Response.json({ status: 404, code: "not_found" }, { status: 404 });
      if (url === "/api/v1/nodes/20/children?limit=1000&offset=0") {
        const page = await (await original(input, init)).json();
        const items = [selectionNode(40, "march.txt", "file", 20)];
        return Response.json({
          ...page,
          directory: { ...page.directory, path: "/Reports" },
          items,
          total: 1,
        });
      }
      return original(input, init);
    });
    render(App);
    await screen.findByRole("cell", { name: "alpha.txt" });
    if (open === "tag") await openTaxTag();
    else {
      await fireEvent.dblClick(screen.getByRole("cell", { name: "Reports" }));
      await screen.findByRole("cell", { name: "march.txt" });
    }

    removed = true;
    window.dispatchEvent(new Event("focus"));

    if (open === "tag") expect(await screen.findByRole("cell", { name: "zeta.txt" })).toBeTruthy();
    else {
      expect(await screen.findByText("This folder was moved or removed")).toBeTruthy();
      expect(screen.queryByRole("cell", { name: "march.txt" })).toBeNull();
      const reads = () =>
        fetchMock.mock.calls.filter(([url]) => String(url).startsWith("/api/v1/nodes/20/children"))
          .length;
      // A folder that is still gone is read once, without reloading the view.
      const before = reads();
      window.dispatchEvent(new Event("focus"));
      await new Promise((resolve) => setTimeout(resolve, 0));
      expect(reads()).toBe(before + 1);
      expect(screen.getByText("This folder was moved or removed")).toBeTruthy();

      removed = false;
      window.dispatchEvent(new Event("focus"));
      expect(await screen.findByRole("cell", { name: "march.txt" })).toBeTruthy();
      expect(screen.queryByText("This folder was moved or removed")).toBeNull();
    }
  },
);

it.each([
  ["folder", true],
  ["folder", false],
  ["tag", true],
  ["tag", false],
])(
  "keeps a selected %s document pushed off the first page only while it is there: %s",
  async (open, stillThere) => {
    prepareKeyboardApp();
    const backend = installOutsideAddBackend();
    const fetchMock = vi.mocked(globalThis.fetch);
    const original = fetchMock.getMockImplementation()!;
    let displaced = false;
    fetchMock.mockImplementation(async (input, init) => {
      const url = String(input);
      if (displaced && url === "/api/v1/nodes/30") {
        const node = await (await original(input, init)).json();
        const trashed_at = stillThere || open === "tag" ? undefined : "2026-09-09T00:01:00Z";
        return Response.json({ ...node, path: "/alpha.txt", trashed_at });
      }
      if (displaced && url === "/api/v1/nodes/30/tags?limit=1000&offset=0") {
        const items = stillThere ? [{ id: keyboardTagID, name: "tax", revision: 2 }] : [];
        return Response.json({ items, total: items.length, limit: 1000, offset: 0 });
      }
      const response = await original(input, init);
      if (!displaced || !/\/(children|nodes)\?limit=1000&offset=0/.test(url)) return response;
      const page = await response.json();
      const items = page.items.filter(
        (item: { id?: number; node?: { id: number } }) => (item.node ?? item).id !== 30,
      );
      return Response.json({ ...page, items, total: 1001 });
    });
    render(App);
    await screen.findByRole("cell", { name: "alpha.txt" });
    if (open === "tag") await openTaxTag();
    const name = open === "tag" ? "/alpha.txt" : "alpha.txt";
    await fireEvent.click(screen.getByRole("cell", { name }));
    await screen.findByLabelText("Document details for alpha.txt");

    displaced = true;
    backend.added = true;
    window.dispatchEvent(new Event("focus"));
    await screen.findByRole("cell", { name: open === "tag" ? "/march.txt" : "march.txt" });

    expect(screen.queryByRole("cell", { name }) !== null).toBe(stillThere);
    if (stillThere) expect(screen.getByLabelText("Document details for alpha.txt")).toBeTruthy();
  },
);
it("reports a failed read on return and clears it on the next one", async () => {
  prepareKeyboardApp();
  installOutsideAddBackend();
  render(App);
  await screen.findByRole("cell", { name: "alpha.txt" });
  const fetchMock = vi.mocked(globalThis.fetch);
  const original = fetchMock.getMockImplementation()!;
  let failing = true;
  fetchMock.mockImplementation(async (input, init) => {
    if (failing && String(input) === "/api/v1/nodes/1/children?limit=1000&offset=0")
      return Response.json({ status: 500, detail: "daemon hiccup" }, { status: 500 });
    return original(input, init);
  });

  window.dispatchEvent(new Event("focus"));
  expect(await screen.findByText(/daemon hiccup/)).toBeTruthy();
  expect(screen.getByRole("cell", { name: "alpha.txt" })).toBeTruthy();

  failing = false;
  window.dispatchEvent(new Event("focus"));
  await waitFor(() => expect(screen.queryByText(/daemon hiccup/)).toBeNull());
});

it("loads and edits tag bindings in an empty vault", async () => {
  const storage = prepareKeyboardApp();
  const key = `docbank:tag-hotkeys:v1:${keyboardVaultID}`;
  storage.setItem(key, JSON.stringify({ version: 1, bindings: { "1": keyboardTagID } }));
  installKeyboardBackend("success", true);
  render(App);

  await fireEvent.click(screen.getByRole("button", { name: "Keyboard shortcuts and tag hotkeys" }));
  const slot = await screen.findByRole("combobox", { name: "Tag shortcut 1: tax" });
  expect(slot.hasAttribute("disabled")).toBe(false);
  await fireEvent.click(slot);
  await fireEvent.click(screen.getByRole("option", { name: "Unassigned" }));
  expect(storage.getItem(key)).toBe(JSON.stringify({ version: 1, bindings: {} }));
});

it("shows stale tag conflicts without retrying", async () => {
  prepareKeyboardApp();
  const backend = installKeyboardBackend("stale");
  render(App);

  await selectZeta();
  await configureFirstTagHotkey();
  await fireEvent.keyDown(window, { key: "1" });

  expect(
    await screen.findByText("node changed; refresh before using this tag shortcut"),
  ).toBeTruthy();
  expect(backend.writes).toHaveLength(1);
});

it("waits for a pending tag shortcut before opening tag editors with updated tags", async () => {
  prepareKeyboardApp();
  const backend = installKeyboardBackend("pending");
  render(App);

  await selectZeta();
  await configureFirstTagHotkey();
  const manage = screen.getByRole("button", { name: "Add tag" });
  await fireEvent.click(screen.getByRole("checkbox", { name: "Select zeta.txt" }));
  const editTags = screen.getByRole("button", { name: "Tag selected…" });
  await fireEvent.keyDown(window, { key: "1" });
  expect(editTags.hasAttribute("disabled")).toBe(true);
  editTags.click();
  expect(screen.queryByRole("dialog", { name: "Tag selected documents" })).toBeNull();
  expect(manage.hasAttribute("disabled")).toBe(true);
  manage.click();
  expect(screen.queryByRole("dialog", { name: "Manage tags for zeta.txt" })).toBeNull();

  backend.resolveMutation();
  await screen.findByText("Added tax to zeta.txt.");
  expect(editTags.hasAttribute("disabled")).toBe(false);
  expect(manage.hasAttribute("disabled")).toBe(false);
  await fireEvent.click(manage);
  const dialog = await screen.findByRole("dialog", { name: "Manage tags for zeta.txt" });
  expect(await within(dialog).findByRole("button", { name: "Remove tag tax" })).toBeTruthy();
});

it("suppresses repeated pending tag writes and discards completion after selection changes", async () => {
  prepareKeyboardApp();
  const backend = installKeyboardBackend("pending");
  render(App);

  await selectZeta();
  await configureFirstTagHotkey();
  await fireEvent.keyDown(window, { key: "1" });
  await fireEvent.keyDown(window, { key: "1", repeat: true });
  await fireEvent.keyDown(window, { key: "1" });
  expect(backend.writes).toHaveLength(1);

  await fireEvent.keyDown(window, { key: "k" });
  expect(screen.getByLabelText("Document details for alpha.txt")).toBeTruthy();
  backend.resolveMutation();
  await Promise.resolve();
  expect(screen.queryByText("Added tax to zeta.txt.")).toBeNull();
  expect(screen.getByLabelText("Document details for alpha.txt")).toBeTruthy();
});

it("discards pending tag completion after the session is locked", async () => {
  prepareKeyboardApp();
  const backend = installKeyboardBackend("pending");
  render(App);

  await selectZeta();
  await configureFirstTagHotkey();
  await fireEvent.keyDown(window, { key: "1" });
  await fireEvent.click(screen.getByRole("button", { name: "Lock web session" }));
  expect(await screen.findByText("Open your Docbank")).toBeTruthy();
  backend.resolveMutation();
  await Promise.resolve();
  expect(screen.queryByText("Added tax to zeta.txt.")).toBeNull();
  expect(backend.writes).toHaveLength(1);
});

it.each(["click", "Enter"] as const)(
  "keeps complete tag observations when %s reactivates the inspected row during a pending tag write",
  async (interaction) => {
    const storage = prepareKeyboardApp();
    storage.setItem(
      `docbank:tag-hotkeys:v1:${keyboardVaultID}`,
      JSON.stringify({
        version: 1,
        bindings: {
          "1": keyboardTagID,
          "2": keyboardReviewedTagID,
        },
      }),
    );
    const backend = installKeyboardBackend("same-node-race");
    render(App);

    await selectZeta();
    const nameCell = screen.getByRole("cell", { name: "zeta.txt" });
    await waitFor(() =>
      expect(screen.getByRole("group", { name: "Assigned tags" }).textContent).toContain(
        "reviewed",
      ),
    );
    await fireEvent.keyDown(window, { key: "1" });
    expect(backend.writes).toEqual([
      {
        url: `/api/v1/nodes/10/tags/${keyboardTagID}`,
        method: "PUT",
        revision: "3",
      },
    ]);

    const row = nameCell.closest("tr")!;
    if (interaction === "click") await fireEvent.click(nameCell);
    else await fireEvent.keyDown(row, { key: "Enter" });
    backend.resolveMutation();
    await screen.findByText("Added tax to zeta.txt.");
    backend.resolveTagReload();
    await Promise.resolve();

    await fireEvent.keyDown(window, { key: "2" });
    await waitFor(() => expect(backend.writes).toHaveLength(2));
    expect(backend.writes[1]).toEqual({
      url: `/api/v1/nodes/10/tags/${keyboardReviewedTagID}`,
      method: "DELETE",
      revision: "4",
    });
    // One read for the folder selected first, and one for zeta.txt.
    expect(backend.getTagReads()).toBe(2);
  },
);

it("blocks tag shortcuts when inspected live content has changed", async () => {
  const storage = prepareKeyboardApp();
  storage.setItem(
    `docbank:tag-hotkeys:v1:${keyboardVaultID}`,
    JSON.stringify({
      version: 1,
      bindings: { "1": keyboardTagID },
    }),
  );
  const backend = installKeyboardBackend();
  const fetchMock = vi.mocked(globalThis.fetch);
  const originalFetch = fetchMock.getMockImplementation()!;
  fetchMock.mockImplementation(async (input, init) => {
    if (String(input) === "/api/v1/nodes/10") {
      return new Response(
        JSON.stringify({
          ...selectionNode(10, "zeta.txt", "file", 1, 4),
          current_version_id: "55555555-5555-4555-8555-555555555555",
          blob_hash: "5".repeat(64),
        }),
        { headers: { "Content-Type": "application/json" } },
      );
    }
    return originalFetch(input, init);
  });
  render(App);
  await selectZeta();
  await screen.findByText(/Refresh the current view before using document actions\./);
  await fireEvent.keyDown(window, { key: "1" });
  expect(backend.writes).toEqual([]);
  await screen.findByText("Refresh the current view before using tag shortcuts on this document.");
});

it("refreshes open audit history when a pending tag change completes", async () => {
  const storage = prepareKeyboardApp();
  storage.setItem(
    `docbank:tag-hotkeys:v1:${keyboardVaultID}`,
    JSON.stringify({
      version: 1,
      bindings: { "1": keyboardTagID },
    }),
  );
  const backend = installKeyboardBackend("pending");
  const fetchMock = vi.mocked(globalThis.fetch);
  const originalFetch = fetchMock.getMockImplementation()!;
  const json = (value: unknown) =>
    new Response(JSON.stringify(value), {
      headers: { "Content-Type": "application/json" },
    });
  let committed = false;
  fetchMock.mockImplementation(async (input, init) => {
    const url = String(input);
    if (url.startsWith("/api/v1/audit/status"))
      return json({
        enabled: true,
        vault_id: keyboardVaultID,
        operation_sequence_high_water: committed ? 2 : 1,
        allocation_entry_count: 1,
        scopes: [],
        membership: {
          node_id: 10,
          path: "/zeta.txt",
          trashed: false,
          protected: true,
          scope_ids: [],
          baseline_digests: [],
        },
      });
    if (url.startsWith("/api/v1/audit/history?node_id=10"))
      return json({
        node: selectionNode(10, "zeta.txt", "file", 1, committed ? 4 : 3),
        path: "/zeta.txt",
        total: committed ? 1 : 0,
        limit: 50,
        items: committed
          ? [
              {
                id: "a".repeat(64),
                operation_id: "55555555-5555-4555-8555-555555555555",
                operation_sequence: 2,
                ordinal: 0,
                node_id: 10,
                kind: "tag_assign",
                scope_id: "66666666-6666-4666-8666-666666666666",
                recorded_at: "2026-09-09T00:01:00Z",
                origin: "api",
                prior_node_revision: 3,
                resulting_node_revision: 4,
                attachment: {
                  kind: "tag_assignment",
                  identity: { tag_id: keyboardTagID, node_id: 10 },
                  after: { tag_id: keyboardTagID, tag_name: "tax", node_id: 10 },
                },
              },
            ]
          : [],
      });
    return originalFetch(input, init);
  });
  render(App);
  await selectZeta();
  await waitFor(() =>
    expect(screen.getByRole("button", { name: "Add tag" }).hasAttribute("disabled")).toBe(false),
  );
  await fireEvent.keyDown(window, { key: "1" });
  await waitFor(() => expect(backend.writes).toHaveLength(1));
  await fireEvent.click(screen.getByRole("button", { name: "Protected, open Audit history" }));
  await screen.findByText("No events on this page");
  committed = true;
  backend.resolveMutation();
  await screen.findByText("Added tax to zeta.txt.");
  await screen.findByText("1 recorded event");
  expect(screen.queryByText("No events on this page")).toBeNull();
});

it("shows the search shortcut badge only while the search box is idle", async () => {
  history.replaceState(null, "", "/#web_session=short-lived&web_upload_secret=proof");
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  const root = {
    id: 1,
    name: "",
    kind: "dir",
    size: 0,
    revision: 1,
    created_at: "2026-07-28T12:00:00Z",
    modified_at: "2026-07-28T12:00:00Z",
    path: "/",
  };
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
    const url = String(input);
    const body =
      url === "/api/v1/path?path=%2F"
        ? root
        : url.startsWith("/api/v1/nodes/1/children")
          ? { directory: root, items: [], total: 0, limit: 1000, offset: 0 }
          : { items: [], total: 0, limit: 1000, offset: 0 };
    return new Response(JSON.stringify(body), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    });
  });

  render(App);
  const search = await screen.findByRole("searchbox", { name: "Search documents" });
  expect(screen.getByLabelText("/")).toBeTruthy();

  await fireEvent.focusIn(search);
  expect(screen.queryByLabelText("/")).toBeNull();
  await fireEvent.focusOut(search);
  expect(screen.getByLabelText("/")).toBeTruthy();

  await fireEvent.input(search, { target: { value: "tax" } });
  expect(screen.queryByLabelText("/")).toBeNull();
});

it.each(["before", "after"] as const)(
  "keeps a refreshed tag listing that lands %s a delayed removal receipt",
  async (listing) => {
    prepareKeyboardApp();
    const root = selectionNode(1, "", "dir", undefined);
    const zeta = selectionNode(10, "zeta.txt", "file", 1, 3);
    const tax = {
      id: keyboardTagID,
      name: "tax",
      revision: 1,
      assignment_count: 1,
    };
    const reviewed = {
      id: keyboardReviewedTagID,
      name: "reviewed",
      revision: 1,
      assignment_count: 1,
    };
    const json = (value: unknown) =>
      new Response(JSON.stringify(value), {
        headers: { "Content-Type": "application/json" },
      });
    let revision = 3;
    let tagReads = 0;
    let resolveRemoval: (response: Response) => void = () => {};
    let resolveReload: (response: Response) => void = () => {};
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === "/api/v1/path?path=%2F") return json(root);
      if (url === "/api/v1/nodes/1/children?limit=1000&offset=0") {
        const items = [{ ...zeta, revision }];
        return json({
          directory: root,
          items,
          total: 1,
          limit: 1000,
          offset: 0,
        });
      }
      if (url === "/api/v1/nodes/10") return json({ ...zeta, revision, path: "/zeta.txt" });
      if (url === "/api/v1/tags?limit=1000&offset=0")
        return json({
          items: [tax, reviewed],
          total: 2,
          limit: 1000,
          offset: 0,
        });
      if (url.startsWith("/api/v1/audit/status")) {
        return json({
          enabled: false,
          vault_id: keyboardVaultID,
          operation_sequence_high_water: 0,
          allocation_entry_count: 0,
          scopes: [],
        });
      }
      if (url === "/api/v1/nodes/10/tags?limit=1000&offset=0") {
        tagReads += 1;
        if (tagReads === 1)
          return json({
            items: [reviewed, tax],
            total: 2,
            limit: 1000,
            offset: 0,
          });
        return new Promise<Response>((resolve) => (resolveReload = resolve));
      }
      if (url === `/api/v1/nodes/10/tags/${keyboardTagID}` && init?.method === "DELETE") {
        revision = 4;
        return new Promise<Response>((resolve) => (resolveRemoval = resolve));
      }
      if (url === `/api/v1/nodes/10/tags/${keyboardTagID}` && init?.method === "PUT") {
        return json({
          tag: { ...tax, revision: 3 },
          node: { ...zeta, revision: 5, path: "/zeta.txt" },
          changed: true,
        });
      }
      throw new Error(`unexpected request: ${url}`);
    });
    const finishRemoval = () =>
      resolveRemoval(
        json({
          tag: { ...tax, revision: 2, assignment_count: 0 },
          node: { ...zeta, revision: 4, path: "/zeta.txt" },
          changed: true,
        }),
      );
    const finishReload = () =>
      resolveReload(json({ items: [reviewed], total: 1, limit: 1000, offset: 0 }));

    render(App);
    await fireEvent.click(await screen.findByRole("cell", { name: "zeta.txt" }));
    await configureFirstTagHotkey();
    await fireEvent.click(await screen.findByRole("button", { name: "Remove tag tax" }));
    await fireEvent.click(screen.getByRole("button", { name: "Refresh current view" }));
    await waitFor(() => expect(tagReads).toBe(2));
    if (listing === "before") {
      finishReload();
      await screen.findByRole("button", { name: "Remove tag reviewed" });
      finishRemoval();
    } else {
      finishRemoval();
      await new Promise((resolve) => setTimeout(resolve));
      finishReload();
    }

    const removeReviewed = await screen.findByRole("button", { name: "Remove tag reviewed" });
    await waitFor(() => expect(removeReviewed.hasAttribute("disabled")).toBe(false));
    await fireEvent.keyDown(window, { key: "1" });
    expect(await screen.findByText("Added tax to zeta.txt.")).toBeTruthy();
  },
);

it("drops a selected document trashed after new files pushed it off the first page", async () => {
  prepareKeyboardApp();
  const { alpha } = installKeyboardBackend();
  const added = selectionNode(40, "added.txt", "file", 1);
  const older = [
    selectionNode(41, "older-1.txt", "file", 1),
    selectionNode(42, "older-2.txt", "file", 1),
  ];
  let state: "before" | "displaced" | "trashed" = "before";
  const fetchMock = vi.mocked(globalThis.fetch);
  const original = fetchMock.getMockImplementation()!;
  fetchMock.mockImplementation(async (input, init) => {
    const url = String(input);
    if (url === "/api/v1/nodes/1/children?limit=3&offset=0") {
      const page = await (
        await original("/api/v1/nodes/1/children?limit=1000&offset=0", init)
      ).json();
      const items = state === "before" ? [alpha, ...older] : [added, ...older];
      return Response.json({ ...page, items, total: state === "displaced" ? 5 : 4 });
    }
    if (state !== "before" && url === "/api/v1/nodes/30") {
      const trashed_at = state === "trashed" ? "2026-09-09T00:01:00Z" : undefined;
      return Response.json({ ...alpha, path: "/alpha.txt", trashed_at });
    }
    return original(input, init);
  });
  render(App, { folderPageSize: 3 });
  await fireEvent.click((await screen.findAllByText("alpha.txt"))[0]!);
  await screen.findByLabelText("Document details for alpha.txt");

  state = "displaced";
  window.dispatchEvent(new Event("focus"));
  await screen.findByText("added.txt");
  expect(screen.getByLabelText("Document details for alpha.txt")).toBeTruthy();

  state = "trashed";
  window.dispatchEvent(new Event("focus"));
  await waitFor(() => expect(screen.queryByLabelText("Document details for alpha.txt")).toBeNull());
});

it("keeps the row picked while the lookup for the displaced selection is pending", async () => {
  prepareKeyboardApp();
  const { alpha } = installKeyboardBackend();
  const picked = selectionNode(31, "picked.txt", "file", 1);
  const added = selectionNode(40, "added.txt", "file", 1);
  const older = selectionNode(41, "older.txt", "file", 1);
  let displaced = false;
  let release!: () => void;
  const held = new Promise<void>((resolve) => (release = resolve));
  let lookups = 0;
  const fetchMock = vi.mocked(globalThis.fetch);
  const original = fetchMock.getMockImplementation()!;
  fetchMock.mockImplementation(async (input, init) => {
    const url = String(input);
    if (url === "/api/v1/nodes/1/children?limit=3&offset=0") {
      const page = await (
        await original("/api/v1/nodes/1/children?limit=1000&offset=0", init)
      ).json();
      const items = displaced
        ? [added, older, selectionNode(42, "older-2.txt", "file", 1)]
        : [alpha, picked, older];
      return Response.json({ ...page, items, total: displaced ? 6 : 4 });
    }
    if (displaced && url === "/api/v1/nodes/30") {
      lookups += 1;
      await held;
      return Response.json({ ...alpha, path: "/alpha.txt" });
    }
    if (displaced && url === "/api/v1/nodes/31")
      return Response.json({ ...picked, path: "/picked.txt" });
    return original(input, init);
  });
  render(App, { folderPageSize: 3 });
  await fireEvent.click((await screen.findAllByText("alpha.txt"))[0]!);
  await screen.findByLabelText("Document details for alpha.txt");

  displaced = true;
  window.dispatchEvent(new Event("focus"));
  await waitFor(() => expect(lookups).toBeGreaterThan(0));
  await fireEvent.click(screen.getByText("picked.txt"));
  release();

  await screen.findByText("added.txt");
  expect(screen.getByLabelText("Document details for picked.txt")).toBeTruthy();
});

it("leaves an empty tag that failed a return read once the tag is removed", async () => {
  prepareKeyboardApp();
  installOutsideAddBackend();
  const fetchMock = vi.mocked(globalThis.fetch);
  const original = fetchMock.getMockImplementation()!;
  let phase: "open" | "empty" | "failing" | "removed" = "open";
  fetchMock.mockImplementation(async (input, init) => {
    const url = String(input);
    if (phase === "removed" && url === "/api/v1/tags?limit=1000&offset=0")
      return Response.json({ items: [], total: 0, limit: 1000, offset: 0 });
    if (url.startsWith(`/api/v1/tags/${keyboardTagID}/nodes?`)) {
      if (phase === "removed")
        return Response.json({ status: 404, code: "not_found" }, { status: 404 });
      if (phase === "failing")
        return Response.json({ status: 500, detail: "daemon hiccup" }, { status: 500 });
      if (phase === "empty") return Response.json({ items: [], total: 0, limit: 1000, offset: 0 });
    }
    return original(input, init);
  });
  render(App);
  await screen.findByRole("cell", { name: "alpha.txt" });
  await openTaxTag();

  phase = "empty";
  window.dispatchEvent(new Event("focus"));
  await waitFor(() => expect(screen.queryByRole("cell", { name: "/alpha.txt" })).toBeNull());
  phase = "failing";
  window.dispatchEvent(new Event("focus"));
  await screen.findByText("Error code: 500");

  phase = "removed";
  window.dispatchEvent(new Event("focus"));
  expect(await screen.findByRole("cell", { name: "zeta.txt" })).toBeTruthy();
});

// An empty Reports folder. `listing` and `search` choose how the root listing and searches answer.
function installFailingBackend() {
  prepareSelectionApp();
  installSelectionBackend(false);
  type Answer = "ok" | "refused" | "unreachable";
  const backend = {
    listing: "ok" as Answer,
    search: "ok" as Answer,
    lookup: "ok" as Answer,
    hits: true,
    removed: false,
  };
  const fetchMock = vi.mocked(globalThis.fetch);
  const original = fetchMock.getMockImplementation()!;
  fetchMock.mockImplementation(async (input, init) => {
    const url = String(input);
    const answer = url.startsWith("/api/v1/nodes/1/children?")
      ? backend.listing
      : url.startsWith("/api/v1/search?")
        ? backend.search
        : url.startsWith("/api/v1/path?")
          ? backend.lookup
          : "ok";
    if (url === "/api/v1/processing/profiles") return Response.json([]);
    if (backend.removed && url.startsWith("/api/v1/nodes/2/children?"))
      return Response.json({ detail: "node not found" }, { status: 404 });
    if (answer === "unreachable") throw new TypeError("Failed to fetch");
    if (answer === "refused")
      return Response.json({ detail: "synthetic failure" }, { status: 500 });
    if (url.startsWith("/api/v1/search?") && !backend.hits) {
      const tag_id = new URL(url, "http://example.com").searchParams.get("tag_id") ?? undefined;
      return Response.json({ hits: [], limit: 1000, truncated: false, tag_id });
    }
    if (url === "/api/v1/nodes/2/children?limit=1000&offset=0")
      return Response.json({
        directory: selectionNode(2, "Reports", "dir", 1),
        items: [],
        total: 0,
        limit: 1000,
        offset: 0,
      });
    return original(input, init);
  });
  return backend;
}

async function searchFor(text: string) {
  const search = screen.getByRole("searchbox", { name: "Search documents" });
  await fireEvent.input(search, { target: { value: text } });
  await fireEvent.submit(search.closest("form")!);
}

async function failSearchInEmptyFolder(backend: ReturnType<typeof installFailingBackend>) {
  render(App);
  await fireEvent.doubleClick(await screen.findByRole("cell", { name: "Reports" }));
  await screen.findByText("Empty folder");
  backend.search = "refused";
  await searchFor("alpha");
  await screen.findByText("Can't load documents");
}

it("shows a failed load with its code rather than an empty folder, and loads on Try again", async () => {
  const backend = installFailingBackend();
  backend.listing = "refused";
  render(App);

  await screen.findByText("Can't load documents");
  expect(screen.getByText("Error code: 500")).toBeTruthy();
  expect(screen.queryByText("Empty folder")).toBeNull();
  expect(screen.queryByText("synthetic failure")).toBeNull();
  expect(screen.queryByText(/^0 (items?|results?|shown)/)).toBeNull();
  backend.listing = "ok";
  await fireEvent.click(screen.getByRole("button", { name: "Try again" }));
  expect(await screen.findByRole("cell", { name: "Reports" })).toBeTruthy();
});

it("offers Try again when an empty folder fails to reload on return, and reads it on the next", async () => {
  installFailingBackend();
  const fetchMock = vi.mocked(globalThis.fetch);
  const original = fetchMock.getMockImplementation()!;
  let failing = false;
  fetchMock.mockImplementation(async (input, init) => {
    const url = String(input);
    if (failing && url.startsWith("/api/v1/nodes/2/children?"))
      return Response.json({ code: "maintenance_busy", detail: "busy" }, { status: 503 });
    return original(input, init);
  });
  render(App);
  await fireEvent.doubleClick(await screen.findByRole("cell", { name: "Reports" }));
  await screen.findByText("Empty folder");

  failing = true;
  window.dispatchEvent(new Event("focus"));
  expect(await screen.findByText("Error code: 503 maintenance_busy")).toBeTruthy();
  expect(screen.queryByText("Empty folder")).toBeNull();

  failing = false;
  window.dispatchEvent(new Event("focus"));
  expect(await screen.findByText("Empty folder")).toBeTruthy();
  expect(screen.queryByText("Can't load documents")).toBeNull();
});

it("shows and copies the server's code when a search fails", async () => {
  const backend = installFailingBackend();
  const fetchMock = vi.mocked(globalThis.fetch);
  const original = fetchMock.getMockImplementation()!;
  fetchMock.mockImplementation(async (input, init) =>
    String(input).startsWith("/api/v1/search?")
      ? Response.json({ code: "maintenance_busy", detail: "synthetic busy" }, { status: 503 })
      : original(input, init),
  );
  const writeText = vi.fn().mockResolvedValue(undefined);
  vi.stubGlobal("navigator", { clipboard: { writeText } });
  await failSearchInEmptyFolder(backend);

  expect(screen.getByText("Error code: 503 maintenance_busy")).toBeTruthy();
  await fireEvent.click(screen.getByRole("button", { name: /^Copy details/ }));
  await waitFor(() =>
    expect(writeText).toHaveBeenCalledWith(expect.stringContaining("synthetic busy")),
  );
});

it.each(["open folder", "root that never loaded"])(
  "reloads the %s when a failed search is cleared",
  async (view) => {
    const backend = installFailingBackend();
    if (view === "open folder") await failSearchInEmptyFolder(backend);
    else {
      backend.listing = "refused";
      render(App);
      await screen.findByText("Can't load documents");
      backend.search = "refused";
      await searchFor("alpha");
    }
    const clear = await screen.findByRole("button", { name: "Clear search" });

    backend.listing = "ok";
    await fireEvent.click(clear);
    if (view === "open folder") expect(await screen.findByText("Empty folder")).toBeTruthy();
    else expect(await screen.findByRole("cell", { name: "Reports" })).toBeTruthy();
    expect(screen.queryByText("Can't load documents")).toBeNull();
  },
);

it("keeps the list and shows the error when a listed child folder is gone", async () => {
  const backend = installFailingBackend();
  render(App);
  const cell = await screen.findByRole("cell", { name: "Reports" });

  backend.removed = true;
  await fireEvent.doubleClick(cell);
  expect((await screen.findByRole("alert")).textContent).toContain(
    "This directory was moved to trash or removed. Go back or reload the vault.",
  );
  expect(screen.getByRole("cell", { name: "Reports" })).toBeTruthy();
  expect(screen.queryByText("This folder was moved or removed")).toBeNull();
});

it("shows a later, separate error while the failed load stays up", async () => {
  const backend = installFailingBackend();
  const fetchMock = vi.mocked(globalThis.fetch);
  const original = fetchMock.getMockImplementation()!;
  // With no vault ID learned from the documents, Photos reads it and reports a failure.
  fetchMock.mockImplementation(async (input, init) =>
    String(input).startsWith("/api/v1/audit/status")
      ? Response.json({ detail: "audit unavailable" }, { status: 500 })
      : original(input, init),
  );
  await failSearchInEmptyFolder(backend);

  await fireEvent.click(screen.getByRole("button", { name: "Photos" }));
  // Leaving Photos drops an unanswered read.
  await waitFor(() =>
    expect(fetchMock.mock.calls.some(([url]) => url === "/api/v1/audit/status")).toBe(true),
  );
  await new Promise((resolve) => setTimeout(resolve, 0));
  await fireEvent.click(screen.getByRole("button", { name: "Documents" }));

  expect((await screen.findByRole("alert")).textContent).toContain("audit unavailable");
  expect(screen.getByText("Can't load documents")).toBeTruthy();
});

it("shows a failed breadcrumb lookup over an empty list, and retries that path", async () => {
  const backend = installFailingBackend();
  const fetchMock = vi.mocked(globalThis.fetch);
  const original = fetchMock.getMockImplementation()!;
  // Reports sits under Work, so the lookup is of a folder that can be renamed or removed.
  const work = { ...selectionNode(4, "Work", "dir", 1), path: "/Work" };
  fetchMock.mockImplementation(async (input, init) => {
    const url = String(input);
    if (url === "/api/v1/nodes/2/children?limit=1000&offset=0") {
      const page = await (await original(input, init)).json();
      page.directory.path = "/Work/Reports";
      return Response.json(page);
    }
    if (url === "/api/v1/path?path=%2FWork" && backend.lookup === "ok") return Response.json(work);
    if (url === "/api/v1/nodes/4/children?limit=1000&offset=0")
      return Response.json({
        directory: work,
        items: [selectionNode(5, "plan.txt", "file", 4)],
        total: 1,
        limit: 1000,
        offset: 0,
      });
    return original(input, init);
  });
  await failSearchInEmptyFolder(backend);

  backend.lookup = "unreachable";
  const crumbs = screen.getByRole("navigation", { name: "Folder path" });
  await fireEvent.click(within(crumbs).getByRole("button", { name: "Work" }));
  expect(await screen.findByText("Error code: network", { exact: false })).toBeTruthy();
  backend.lookup = "ok";
  await fireEvent.click(screen.getByRole("button", { name: "Try again" }));
  expect(await screen.findByRole("cell", { name: "plan.txt" })).toBeTruthy();
});

it("leaves the tag view when All files loads only on Try again", async () => {
  const backend = installFailingBackend();
  const fetchMock = vi.mocked(globalThis.fetch);
  const original = fetchMock.getMockImplementation()!;
  fetchMock.mockImplementation(async (input, init) =>
    /^\/api\/v1\/tags\/[^/]+\/nodes\?/.test(String(input))
      ? Response.json({ items: [], total: 0, limit: 1000, offset: 0 })
      : original(input, init),
  );
  render(App);
  await fireEvent.doubleClick(await screen.findByRole("cell", { name: "Reports" }));
  await screen.findByText("Empty folder");
  await fireEvent.click(
    screen.getByRole("combobox", { name: "Browse or filter by tag: All tags" }),
  );
  await fireEvent.click(await screen.findByRole("option", { name: "tax (3)" }));
  await screen.findByText("No documents with this tag");

  backend.listing = "refused";
  await fireEvent.click(screen.getByRole("button", { name: "All files" }));
  await screen.findByText("Can't load documents");
  backend.listing = "ok";
  await fireEvent.click(screen.getByRole("button", { name: "Try again" }));

  expect(
    await screen.findByRole("combobox", { name: "Browse or filter by tag: All tags" }),
  ).toBeTruthy();
  expect(screen.getByRole("cell", { name: "Reports" })).toBeTruthy();
});

it.each(["submitted search", "refresh"])(
  "reports and logs a retried %s only when it was submitted",
  async (attempt) => {
    const submitted = attempt === "submitted search";
    const backend = installFailingBackend();
    const report = vi.spyOn(actions, "reportSearch").mockImplementation(() => {});
    const misses = () =>
      vi.mocked(globalThis.fetch).mock.calls.filter(([url]) => String(url).includes("miss")).length;
    backend.hits = false;
    if (submitted) await failSearchInEmptyFolder(backend);
    else {
      render(App);
      await screen.findByRole("cell", { name: "Reports" });
      await searchFor("nothing");
      await waitFor(() => expect(report).toHaveBeenCalledOnce());
      backend.search = "refused";
      await fireEvent.click(
        screen.getByRole("combobox", { name: "Browse or filter by tag: All tags" }),
      );
      await fireEvent.click(await screen.findByRole("option", { name: "tax (3)" }));
      await screen.findByText("Can't load documents");
    }
    const logged = misses();
    report.mockClear();

    backend.search = "ok";
    await fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    await screen.findByText("Adjust the search or clear filters.");

    if (submitted) {
      await waitFor(() => expect(report).toHaveBeenCalledOnce());
      expect(report.mock.calls[0]![2]).toBe(true);
      expect(misses()).toBeGreaterThan(logged);
    } else {
      expect(report).not.toHaveBeenCalled();
      expect(misses()).toBe(logged);
    }
  },
);

async function openEmptyReports() {
  render(App);
  await fireEvent.doubleClick(await screen.findByRole("cell", { name: "Reports" }));
  await screen.findByText("Empty folder");
}

async function pickTaxTag() {
  await fireEvent.click(
    screen.getByRole("combobox", { name: "Browse or filter by tag: All tags" }),
  );
  await fireEvent.click(await screen.findByRole("option", { name: "tax (3)" }));
}

it.each(["search", "tag", "All files lookup", "All files listing"])(
  "keeps a failed %s on screen when the window is returned to",
  async (attempt) => {
    const backend = installFailingBackend();
    const fetchMock = vi.mocked(globalThis.fetch);
    const original = fetchMock.getMockImplementation()!;
    fetchMock.mockImplementation(async (input, init) =>
      /^\/api\/v1\/tags\/[^/]+\/nodes\?/.test(String(input))
        ? Response.json({ detail: "synthetic failure" }, { status: 500 })
        : original(input, init),
    );
    await openEmptyReports();
    if (attempt === "search") {
      backend.search = "refused";
      await searchFor("alpha");
    } else if (attempt === "tag") {
      await pickTaxTag();
    } else {
      if (attempt === "All files lookup") backend.lookup = "refused";
      else backend.listing = "refused";
      // The sidebar entry comes before the breadcrumb of the same name.
      await fireEvent.click(screen.getAllByRole("button", { name: "All files" })[0]!);
    }
    await screen.findByText("Can't load documents");

    window.dispatchEvent(new Event("focus"));
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(screen.getByText("Can't load documents")).toBeTruthy();
    expect(screen.queryByText("Empty folder")).toBeNull();
  },
);

it.each([
  [404, "Empty folder"],
  [503, "No documents with this tag"],
])("recovers on Try again when a tag fails to load with %i", async (status, shown) => {
  installFailingBackend();
  const fetchMock = vi.mocked(globalThis.fetch);
  const original = fetchMock.getMockImplementation()!;
  let failing = true;
  let deleted = false;
  fetchMock.mockImplementation(async (input, init) => {
    const url = String(input);
    if (deleted && url === "/api/v1/tags?limit=1000&offset=0")
      return Response.json({ items: [], total: 0, limit: 1000, offset: 0 });
    if (!/^\/api\/v1\/tags\/[^/]+\/nodes\?/.test(url)) return original(input, init);
    if (!failing) return Response.json({ items: [], total: 0, limit: 1000, offset: 0 });
    deleted = status === 404;
    return Response.json({ detail: "synthetic failure" }, { status });
  });
  const catalogReads = () =>
    fetchMock.mock.calls.filter(([url]) => url === "/api/v1/tags?limit=1000&offset=0").length;
  await openEmptyReports();
  await pickTaxTag();
  await screen.findByText("Can't load documents");
  const before = catalogReads();

  // The tag answers again only for the transient case; a deleted one stays gone.
  failing = status === 404;
  await fireEvent.click(screen.getByRole("button", { name: "Try again" }));
  expect(await screen.findByText(shown)).toBeTruthy();
  expect(screen.queryByText("Can't load documents")).toBeNull();
  expect(catalogReads() > before).toBe(status === 404);
});

it("asks before a reload or a link to another view would stop a running upload", async () => {
  prepareKeyboardApp();
  vi.spyOn(VerifiedUploadChannel.prototype, "connect").mockResolvedValue();
  const uploadFile = vi
    .spyOn(VerifiedUploadChannel.prototype, "uploadFile")
    .mockImplementation(() => new Promise<never>(() => {}));
  installKeyboardBackend("success", true);
  const unloadBlocked = () => {
    const event = new Event("beforeunload", { cancelable: true });
    window.dispatchEvent(event);
    return event.defaultPrevented;
  };
  render(App);
  const upload = await screen.findByRole("button", { name: "Upload files" });
  await waitFor(() => expect(upload.hasAttribute("disabled")).toBe(false));
  await fireEvent.click(upload);
  const drawer = await screen.findByRole("dialog", { name: "Upload documents" });
  await fireEvent.change(within(drawer).getByLabelText("Choose local files"), {
    target: { files: [new File(["a"], "a.txt")] },
  });
  expect(unloadBlocked()).toBe(false);
  await fireEvent.click(within(drawer).getByRole("button", { name: "Upload 1 file" }));
  await waitFor(() => expect(uploadFile).toHaveBeenCalled());
  expect(unloadBlocked()).toBe(true);

  const before = location.href;
  location.hash = "node=20&version=11111111-1111-4111-8111-111111111111";
  await screen.findByRole("dialog", { name: "Stop uploading 1 remaining file?" });
  await waitFor(() => expect(location.href).toBe(before));
  expect(screen.getByRole("dialog", { name: "Upload documents" })).toBeTruthy();
});

// Opens the keyboard root, its tax tag, or a search that lists alpha.txt and zeta.txt.
async function openList(open: string, hitIDs = () => [10, 30]) {
  const fetchMock = vi.mocked(globalThis.fetch);
  const original = fetchMock.getMockImplementation()!;
  fetchMock.mockImplementation(async (input, init) => {
    if (!String(input).startsWith("/api/v1/search?")) return original(input, init);
    const hits = hitIDs().map(async (id) => {
      const node = await (await original(`/api/v1/nodes/${id}`)).json();
      return { node, path: `/${node.name}`, match: "name" };
    });
    return Response.json({ hits: await Promise.all(hits), limit: 1000, truncated: false });
  });
  render(App);
  await screen.findByRole("cell", { name: "alpha.txt" });
  if (open === "tag") await openTaxTag();
  if (open === "search") {
    await searchFor("txt");
    await screen.findByRole("cell", { name: "/alpha.txt" });
  }
}

function listRequest(open: string) {
  return (url: string) =>
    open === "folder"
      ? url.endsWith("/nodes/1/children?limit=1000&offset=0")
      : open === "tag"
        ? url.includes(`/tags/${keyboardTagID}/nodes?`)
        : url.startsWith("/api/v1/search?");
}

const loadingVault = () => screen.queryByRole("status", { name: "Loading vault" });

it.each(["folder", "tag", "search"])(
  "keeps the %s list and its scroll position while Refresh reloads it",
  async (open) => {
    prepareKeyboardApp();
    installOutsideAddBackend();
    await openList(open);
    const name = open === "folder" ? "alpha.txt" : "/alpha.txt";
    const historyReads = () =>
      vi
        .mocked(globalThis.fetch)
        .mock.calls.filter(([url]) => /\/nodes\/30\/(versions|provenance)\?/.test(String(url)))
        .length;
    await fireEvent.click(screen.getByRole("cell", { name }));
    await screen.findByLabelText("Document details for alpha.txt");
    // Opening alpha.txt reads its history again once the first read lands.
    await new Promise((resolve) => setTimeout(resolve, 0));
    await waitFor(() => expect(screen.queryByText("Loading history…")).toBeNull());
    const before = historyReads();
    const cell = screen.getByRole("cell", { name });
    const viewport = cell.closest<HTMLElement>(".kit-table-viewport")!;
    viewport.scrollTop = 40;
    const load = holdFirstResponse(listRequest(open));

    await fireEvent.click(screen.getByRole("button", { name: "Refresh current view" }));
    await waitFor(() => expect(load.requested()).toBe(true));
    const expectKept = () => {
      expect(loadingVault()).toBeNull();
      expect(screen.getByRole("cell", { name })).toBe(cell);
      expect(cell.closest(".kit-table-viewport")).toBe(viewport);
      expect(viewport.scrollTop).toBe(40);
    };
    expectKept();

    load.release();
    await waitFor(() => expect(load.consumed()).toBe(true));
    await new Promise((resolve) => setTimeout(resolve, 0));
    expectKept();
    expect(historyReads()).toBe(before);
  },
);

// Trashes alpha.txt in the outside-add backend.
function serveAlphaTrash(backend: ReturnType<typeof installOutsideAddBackend>) {
  const fetchMock = vi.mocked(globalThis.fetch);
  const original = fetchMock.getMockImplementation()!;
  fetchMock.mockImplementation(async (input, init) => {
    if (String(input) !== "/api/v1/nodes/30/trash") return original(input, init);
    backend.removeAlpha = true;
    const node = await (await original("/api/v1/nodes/30")).json();
    return Response.json({
      ...node,
      path: "/alpha.txt",
      revision: 6,
      trashed_at: "2026-09-09T00:01:00Z",
    });
  });
}

it("keeps the other rows while Trash reloads the list", async () => {
  prepareKeyboardApp();
  serveAlphaTrash(installOutsideAddBackend());
  render(App);
  await fireEvent.click(await screen.findByRole("cell", { name: "alpha.txt" }));
  await screen.findByLabelText("Document details for alpha.txt");
  const zeta = screen.getByRole("cell", { name: "zeta.txt" });
  const alpha = () => screen.queryByRole("cell", { name: "alpha.txt" });
  const expectKept = () => {
    expect(loadingVault()).toBeNull();
    expect(screen.getByRole("cell", { name: "zeta.txt" })).toBe(zeta);
  };

  const trashLoad = holdFirstResponse(listRequest("folder"));
  await fireEvent.click(screen.getByRole("button", { name: "Move to trash" }));
  await waitFor(() => expect(trashLoad.requested()).toBe(true));
  expect(alpha()).toBeNull();
  expectKept();
  trashLoad.release();
  await waitFor(() => expect(trashLoad.consumed()).toBe(true));
  expect(alpha()).toBeNull();
  expectKept();
});

const isSelected = (name: string) =>
  screen.getByRole("cell", { name }).closest("tr")!.getAttribute("aria-selected");

it.each([
  ["folder", "Refresh", "alpha.txt", "march.txt"],
  ["tag", "Refresh", "/alpha.txt", "/march.txt"],
  ["search", "Refresh", "/alpha.txt", "/zeta.txt"],
  // Trash moves the selection to the next row before it reloads.
  ["folder", "Trash", "alpha.txt", "zeta.txt"],
])("keeps a %s row clicked while %s reloads the list", async (open, action, before, clicked) => {
  prepareKeyboardApp();
  const backend = installOutsideAddBackend();
  backend.added = true;
  serveAlphaTrash(backend);
  await openList(open);
  await fireEvent.click(screen.getByRole("cell", { name: before }));
  await screen.findByLabelText("Document details for alpha.txt");
  const load = holdFirstResponse(listRequest(open));

  const button = action === "Trash" ? "Move to trash" : "Refresh current view";
  await fireEvent.click(screen.getByRole("button", { name: button }));
  await waitFor(() => expect(load.requested()).toBe(true));
  await fireEvent.click(screen.getByRole("cell", { name: clicked }));
  load.release();
  await waitFor(() => expect(load.consumed()).toBe(true));
  await new Promise((resolve) => setTimeout(resolve, 0));

  expect(isSelected(clicked)).toBe("true");
});

it.each(
  ["folder", "tag", "search"].flatMap((open) => [
    [open, "march.txt", "zeta.txt"],
    [open, "zeta.txt", "march.txt"],
  ]),
)("selects the neighbouring %s row after trashing %s", async (open, trashed, next) => {
  prepareKeyboardApp();
  installOutsideAddBackend();
  const files = [
    selectionNode(30, "alpha.txt", "file", 1, 5),
    selectionNode(40, "march.txt", "file", 1),
    selectionNode(10, "zeta.txt", "file", 1, 3),
  ];
  const gone = new Set<number>();
  const listed = () => files.filter((node) => !gone.has(node.id));
  const fetchMock = vi.mocked(globalThis.fetch);
  const original = fetchMock.getMockImplementation()!;
  fetchMock.mockImplementation(async (input, init) => {
    const url = String(input);
    const trashID = Number(/^\/api\/v1\/nodes\/(\d+)\/trash$/.exec(url)?.[1]);
    if (trashID) {
      gone.add(trashID);
      const node = files.find((file) => file.id === trashID)!;
      return Response.json({
        ...node,
        path: `/${node.name}`,
        revision: node.revision + 1,
        trashed_at: "2026-09-09T00:01:00Z",
      });
    }
    if (url === "/api/v1/nodes/40") return Response.json(files[1]);
    if (url === "/api/v1/nodes/1/children?limit=1000&offset=0") {
      const page = await (await original(input, init)).json();
      return Response.json({ ...page, items: listed(), total: listed().length });
    }
    if (url.startsWith(`/api/v1/tags/${keyboardTagID}/nodes?`)) {
      const items = listed().map((node) => ({ node, path: `/${node.name}` }));
      return Response.json({ items, total: items.length, limit: 1000, offset: 0 });
    }
    return original(input, init);
  });
  await openList(open, () => listed().map((node) => node.id));
  const prefix = open === "folder" ? "" : "/";
  await fireEvent.click(screen.getByRole("cell", { name: `${prefix}${trashed}` }));
  await screen.findByLabelText(`Document details for ${trashed}`);
  const load = holdFirstResponse(listRequest(open));

  await fireEvent.click(screen.getByRole("button", { name: "Move to trash" }));
  await waitFor(() => expect(load.requested()).toBe(true));
  expect(isSelected(`${prefix}${next}`)).toBe("true");
  load.release();
  await waitFor(() => expect(load.consumed()).toBe(true));
  await new Promise((resolve) => setTimeout(resolve, 0));

  expect(isSelected(`${prefix}${next}`)).toBe("true");
});

it.each(["opening another folder", "submitting the search already shown"])(
  "shows the spinner when %s",
  async (action) => {
    prepareKeyboardApp();
    installOutsideAddBackend();
    const search = action === "submitting the search already shown";
    await openList(search ? "search" : "folder");
    const load = holdFirstResponse(
      search
        ? listRequest("search")
        : (url) => url.endsWith("/nodes/20/children?limit=1000&offset=0"),
    );

    if (search) await searchFor("txt");
    else await fireEvent.dblClick(screen.getByRole("cell", { name: "Reports" }));

    await waitFor(() => expect(loadingVault()).toBeTruthy());
    load.release();
  },
);

it.each(["in the tag catalog", "outside", "outside under a filtered search"])(
  "shows the spinner, not its rows, after the open tag is deleted %s",
  async (where) => {
    prepareKeyboardApp();
    installOutsideAddBackend();
    const filtered = where === "outside under a filtered search";
    const fetchMock = vi.mocked(globalThis.fetch);
    const original = fetchMock.getMockImplementation()!;
    let deleted = false;
    fetchMock.mockImplementation(async (input, init) => {
      const url = String(input);
      if (url === `/api/v1/tags/${keyboardTagID}` && init?.method === "DELETE") {
        deleted = true;
        const tag = { id: keyboardTagID, name: "tax", revision: 2, assignment_count: 0 };
        return Response.json({ tag, removed_assignments: 0 });
      }
      if (deleted && url === "/api/v1/tags?limit=1000&offset=0")
        return Response.json({ items: [], total: 0, limit: 1000, offset: 0 });
      if (!url.startsWith("/api/v1/search?")) return original(input, init);
      const tagID = new URL(url, "http://vault").searchParams.get("tag_id") ?? undefined;
      const node = await (await original("/api/v1/nodes/30")).json();
      const hits = [{ node, path: "/alpha.txt", match: "name" }];
      return Response.json({ hits, limit: 1000, truncated: false, tag_id: tagID });
    });
    render(App);
    await screen.findByRole("cell", { name: "alpha.txt" });
    await openTaxTag();
    if (filtered) {
      await searchFor("txt");
      await screen.findByRole("cell", { name: "/alpha.txt" });
    }
    // A filtered search reruns without its tag once the catalog drops it.
    const load = holdFirstResponse(
      filtered
        ? (url) => listRequest("search")(url) && !url.includes("tag_id=")
        : listRequest("folder"),
    );

    if (where === "in the tag catalog") {
      await fireEvent.click(screen.getByRole("combobox", { name: "Browse or filter by tag: tax" }));
      await fireEvent.click(screen.getByRole("button", { name: "Manage tags" }));
      await fireEvent.click(await screen.findByRole("button", { name: "Delete tag tax" }));
    } else {
      deleted = true;
      await fireEvent.click(screen.getByRole("button", { name: "Refresh current view" }));
    }

    await waitFor(() => expect(load.requested()).toBe(true));
    expect(loadingVault()).toBeTruthy();
    expect(screen.queryByRole("cell", { name: "/alpha.txt" })).toBeNull();
    load.release();
    const name = filtered ? "/alpha.txt" : "zeta.txt";
    expect(await screen.findByRole("cell", { name })).toBeTruthy();
    expect(loadingVault()).toBeNull();
  },
);

it("clears ticked rows with Escape from the checkbox and the selection bar", async () => {
  prepareSelectionApp();
  installSelectionBackend();
  render(App);
  const row = await screen.findByRole<HTMLInputElement>("checkbox", { name: "Select readme.txt" });
  await fireEvent.click(row);
  expect(screen.getByText("1 selected on this page")).toBeTruthy();
  await fireEvent.keyDown(row, { key: "Escape" });
  expect(row.checked).toBe(false);

  await fireEvent.click(row);
  await fireEvent.click(screen.getByRole("button", { name: "Tag selected…" }));
  await screen.findByRole("dialog", { name: "Tag selected documents" });
  await fireEvent.keyDown(document.body, { key: "Escape" });
  expect(screen.queryByRole("dialog", { name: "Tag selected documents" })).toBeNull();
  expect(row.checked).toBe(true);
  await fireEvent.keyDown(screen.getByRole("button", { name: "Tag selected…" }), { key: "Escape" });
  expect(row.checked).toBe(false);
});
